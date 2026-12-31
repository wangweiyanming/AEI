package userportal

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// SubmitExperience 归档文字或语音经验。
//
// 语音原件已经在 media_ref 指向的对象存储里；转写失败只省掉 transcript，
// 原件仍随 Append 归档并标 pending_transcript。本站绝不用一段空转写替换原件。
func (s *Service) SubmitExperience(ctx context.Context, req contract.ExperienceRequest) (contract.Ref, error) {
	if err := req.Validate(); err != nil {
		return contract.Ref{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.Ref{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionCreate, "portal:experience"); err != nil {
		s.emit(ctx, sess, "experience", "portal:experience", auditcontract.ResultDenied, nil)
		return contract.Ref{}, err
	}
	if s.records == nil {
		return contract.Ref{}, missing("records")
	}
	// 归属以 agent_id 为权威：解析出稳定 domain，避免改名后经验断链。
	scope, err := s.scopeFor(ctx, sess, req.AgentID, req.Domain)
	if err != nil {
		return contract.Ref{}, err
	}
	req.Domain = scope.Domain
	fingerprint := contract.Fingerprint(
		"experience", string(req.Kind), req.Domain, req.AgentID, req.MediaRef, req.SourceRef,
		contract.NormalizeMediaType(req.ContentType), req.Content,
	)
	rec, replay, err := s.claim(ctx, sess, "experience", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.Ref{}, err
	}
	if replay {
		return s.experienceRef(ctx, sess, rec.RefID)
	}
	committed := false
	defer func() {
		if !committed {
			s.release(ctx, sess, "experience", req.IdempotencyKey)
		}
	}()

	transcript := req.Content
	transcriptState := contract.TranscriptNotRequired
	switch req.Kind {
	case contract.ExperienceVoice:
		transcriptState = contract.TranscriptPending
		if strings.TrimSpace(transcript) == "" && s.transcriber != nil {
			if text, terr := s.transcriber.Transcribe(ctx, req.MediaRef, contract.NormalizeMediaType(req.ContentType)); terr == nil && strings.TrimSpace(text) != "" {
				transcript = text
			}
		}
		if strings.TrimSpace(transcript) != "" {
			transcriptState = contract.TranscriptReady
		}
	}
	metadata := map[string]string{"portal": contract.Component}
	if req.AgentID != "" {
		metadata["agent_id"] = req.AgentID
	}
	if req.SourceRef != "" {
		metadata["source_ref"] = req.SourceRef
	}
	appendReq := raw.AppendRequest{
		Domain: req.Domain, Author: sess.Subject, CreatedAt: s.now(), Transcript: transcript,
		Metadata: metadata, TenantID: sess.TenantID, TraceID: req.TraceID,
	}
	if req.Kind == contract.ExperienceText {
		appendReq.Source = raw.SourceText
		appendReq.Content = []byte(req.Content)
		appendReq.ContentType = "text/plain"
		appendReq.Transcript = ""
	} else {
		appendReq.ContentRef = req.MediaRef
		appendReq.ContentType = contract.NormalizeMediaType(req.ContentType)
		appendReq.Source = raw.SourceVoice
	}
	recordID, err := s.records.Append(ctx, appendReq)
	if err != nil {
		return contract.Ref{}, downstream("records", err)
	}
	committed = true
	if err := s.complete(ctx, sess, "experience", req.IdempotencyKey, recordID); err != nil {
		return contract.Ref{}, err
	}
	ref, err := s.experienceRef(ctx, sess, recordID)
	if err != nil {
		return contract.Ref{}, err
	}
	// 转写结论以实际归档记录为准；若实现没有返回 transcript，也绝不把 pending 写成 ready。
	if req.Kind == contract.ExperienceVoice && ref.TranscriptStatus == contract.TranscriptPending {
		transcriptState = contract.TranscriptPending
	}
	ref.TranscriptStatus = transcriptState
	// 自动萃取：归档已成功，萃取只到草稿；
	// 任何失败都不推翻归档，只如实标状态与原因。
	ref.DistillStatus = s.autoDistill(ctx, sess, req, recordID, &ref)
	// 根据 Agent 名下经验自动刷新专业范围；标签归纳失败只降级，不推翻归档。
	if scope.AgentID != "" {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoDistillTimeout)
		_ = s.refreshSpecialty(tctx, sess, scope)
		cancel()
	}
	s.meter.Counter(contract.MetricExperienceTotal).Inc()
	s.emit(ctx, sess, "experience", "raw:"+recordID, auditcontract.ResultSuccess, map[string]any{
		"kind": string(req.Kind), "transcript_status": string(ref.TranscriptStatus), "degraded": ref.Degraded,
	})
	return ref, nil
}

func (s *Service) experienceRef(ctx context.Context, sess iam.Session, recordID string) (contract.Ref, error) {
	if recordID == "" {
		return contract.Ref{}, contract.ErrNotFound.Clone().WithDetail("record_id", recordID)
	}
	record, err := s.records.Get(ctx, raw.GetRequest{ID: recordID, TenantID: sess.TenantID})
	if err != nil {
		return contract.Ref{}, downstream("records", err)
	}
	if record.Author != sess.Subject || record.TenantID != sess.TenantID {
		return contract.Ref{}, contract.ErrDenied.Clone().WithDetail("record_id", recordID)
	}
	state := contract.TranscriptNotRequired
	if record.Source == raw.SourceVoice {
		state = contract.TranscriptPending
		if record.TranscriptRef != "" || strings.TrimSpace(record.Transcript) != "" {
			state = contract.TranscriptReady
		}
	}
	return contract.Ref{
		RecordID: record.ID, ArchivedAt: record.CreatedAt, Fingerprint: record.Hash,
		TranscriptStatus: state, Degraded: record.Degraded,
	}, nil
}
