package userportal

// 经验萃取的交付面。
//
// 三个入口（手动发起 / 查草稿 / 确认固化）加一条自动触发（在 experience.go）。
// 本文件只做归属与编排，萃取与固化的权威判定全在 C09；确认权判定在 C26——
// 「装配在位、链路缺位」的反面不是把判定搬过来，而是把链路真的接通。

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	ext "github.com/aei/aei/internal/expertise/distiller/contract"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// refSafeDomain 把用户领域名洗成能进包 ref 的一段。
//
// 包 ref 冻结为 `domain/name@version`（C11 ParseRef）：domain 段里出现 `/`
// 会被切成三段、出现 `@` 会被当成版本分隔——都让 ref 非法。领域名来自真人
// 输入（未命名助手的显示名形如「未命名 · 12/21 14:11」就带 `/`），不能要求
// 用户懂这套机器语法。这里把这两个分隔符换成连字符，映射是纯字符串替换、
// 稳定可复现（同一领域每次都得到同一 ref），且不改 domain 元数据本身——
// 记录归属校验（ownRawRecord）仍用原始 domain，不受影响。
func refSafeDomain(domain string) string {
	replacer := strings.NewReplacer("/", "-", "@", "-")
	return strings.TrimSpace(replacer.Replace(domain))
}

// distillTarget 拼目标包引用；包名未配置时回空——那是「部署没开萃取」，
// 调用方按端口缺失处理，不拼一个半个的引用。domain 段经 refSafeDomain 洗净，
// 保证拼出的 ref 合法（见 refSafeDomain 注释）。
func (s *Service) distillTarget(domain string) string {
	if strings.TrimSpace(s.distillPackage) == "" {
		return ""
	}
	return refSafeDomain(domain) + "/" + s.distillPackage
}

// ensurePackage 首次萃取前确保目标包存在。
//
// C11 的 Commit 不接受不存在的包（「凭空造包等于绕过发布治理」），
// 而用户的领域是运行期才知道的，部署期 seed 预投不了。因此首次萃取前
// 由本站按**部署事实**发布初始包——
// 走的是 C11 的正式 Publish（幂等、留痕、版本化），不是写存储。
// 已存在则原样返回；Fetch 的非 404 失败如实上抛，不擅初始。
func (s *Service) ensurePackage(ctx context.Context, sess iam.Session, target, domain string) error {
	if s.packages == nil {
		return missing("packages")
	}
	_, err := s.packages.Fetch(ctx, target)
	if err == nil {
		return nil
	}
	e, ok := perrors.As(err)
	if !ok || e.Code.Category() != perrors.NotFound {
		return downstream("packages", err)
	}
	_, perr := s.packages.Publish(ctx, pkg.PublishRequest{
		Package: pkg.Package{
			Name: s.distillPackage,
			// 与 target 用同一份洗净的 domain：包 ref 的 domain 段不能带 / 或 @，
			// 否则刚发布的包按 target 去 Fetch 会找不到（两者 key 不一致）。
			// 原始领域名仍在 rawexp 记录里供归属校验，不丢。
			Domain:      refSafeDomain(domain),
			Version:     "1.0.0",
			Contributor: sess.Subject,
			Description: "由用户站点按部署事实初始化的经验包（首次萃取前）",
		},
		Mode:           pkg.ModeSystem,
		IdempotencyKey: "portal-init:" + target,
		Actor:          sess.Subject,
		TraceID:        "",
	})
	if perr != nil {
		// 并发首次萃取：另一个请求已发布同名包。幂等键相同，C11 判重放；
		// 仍报冲突才再 Fetch 一次核实——核实得到就当成功，核实不到如实失败。
		if fe, ok := perrors.As(perr); ok && fe.Code.Category() == perrors.Conflict {
			if _, ferr := s.packages.Fetch(ctx, target); ferr == nil {
				return nil
			}
		}
		return downstream("packages", perr)
	}
	s.emit(ctx, sess, "init_package", "package:"+target, auditcontract.ResultSuccess, nil)
	return nil
}

// ownRawRecord 取原料并判归属与可萃取形态。
//
// 三样都在这一处判，因为它们是同一件事的三面：「这条记录能不能进**我的**萃取」——
// 不是本人的不行（越权）、领域不一致的不行（跨域固化等于把别人的经验写进别人的包）、
// 语音还没转写的不行（没变成文字的经验不能萃，C09 同一口径）。
func (s *Service) ownRawRecord(ctx context.Context, sess iam.Session, id, domain string) error {
	rec, err := s.records.Get(ctx, raw.GetRequest{ID: id, TenantID: sess.TenantID})
	if err != nil {
		return downstream("records", err)
	}
	if rec.Author != sess.Subject || rec.TenantID != sess.TenantID {
		return contract.ErrDenied.Clone().WithDetail("record_id", id)
	}
	if rec.Domain != domain {
		return contract.ErrBadRequest.Clone().WithDetail("record_id", id).
			WithDetail("why", "原料领域与萃取领域不一致")
	}
	if rec.Source == raw.SourceVoice && rec.TranscriptRef == "" && strings.TrimSpace(rec.Transcript) == "" {
		return contract.ErrExperienceInvalid.Clone().WithDetail("record_id", id).
			WithDetail("why", "语音原料尚未转写，不能萃取")
	}
	if rec.Source == raw.SourceFile && rec.TranscriptRef == "" && strings.TrimSpace(rec.Transcript) == "" {
		return contract.ErrExperienceInvalid.Clone().WithDetail("record_id", id).
			WithDetail("why", "文件原料尚未文本化（转写/解析），不能萃取")
	}
	return nil
}

// DistillExperience 手动发起一次萃取。
func (s *Service) DistillExperience(ctx context.Context, req contract.DistillRequest) (ext.Draft, error) {
	if err := req.Validate(); err != nil {
		return ext.Draft{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return ext.Draft{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionCreate, "portal:distill"); err != nil {
		s.emit(ctx, sess, "distill", "portal:distill", auditcontract.ResultDenied, nil)
		return ext.Draft{}, err
	}
	if s.distiller == nil {
		return ext.Draft{}, missing("distiller")
	}
	scope, err := s.scopeFor(ctx, sess, req.AgentID, req.Domain)
	if err != nil {
		return ext.Draft{}, err
	}
	req.Domain = scope.Domain
	target := s.distillTarget(req.Domain)
	if target == "" {
		return ext.Draft{}, missing("distill_package")
	}
	fingerprint := contract.Fingerprint("distill", req.Domain, req.AgentID, strings.Join(req.RawIDs, ","))
	rec, replay, err := s.claim(ctx, sess, "distill", req.IdempotencyKey, fingerprint)
	if err != nil {
		return ext.Draft{}, err
	}
	if replay {
		return s.distiller.GetDraft(ctx, rec.RefID)
	}
	committed := false
	defer func() {
		if !committed {
			s.release(ctx, sess, "distill", req.IdempotencyKey)
		}
	}()

	for _, id := range req.RawIDs {
		if err := s.ownRawRecord(ctx, sess, id, req.Domain); err != nil {
			return ext.Draft{}, err
		}
	}
	if err := s.ensurePackage(ctx, sess, target, req.Domain); err != nil {
		return ext.Draft{}, err
	}
	draft, err := s.distiller.Distill(ctx, ext.DistillRequest{
		RawIDs: req.RawIDs, TargetPackage: target,
		// 去重与冲突检测恒开：这是站点策略，不是用户可关的选项——
		// 「冲突不被静默覆盖」没有商量余地。
		Options: ext.DistillOptions{Dedupe: true, ConflictCheck: true},
		Actor:   sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return ext.Draft{}, downstream("distiller", err)
	}
	committed = true
	if err := s.complete(ctx, sess, "distill", req.IdempotencyKey, draft.ID); err != nil {
		return ext.Draft{}, err
	}
	s.meter.Counter(contract.MetricDistillTotal).Inc()
	s.emit(ctx, sess, "distill", "draft:"+draft.ID, auditcontract.ResultSuccess, map[string]any{
		"entries": len(draft.Entries), "conflicts": draft.PendingConflicts(), "replayed": draft.Replayed,
	})
	return draft, nil
}

// GetDistillDraft 查一份草稿；他人的草稿按越权拒绝。
//
// 归属判据是「发起者 + 租户」双符——只有租户判不到人（同租户别人的草稿会漏出来），
// 只有发起者判不到边界（跨租户同账号名）。判不了的一律 403，不做存在性探针。
func (s *Service) GetDistillDraft(ctx context.Context, req contract.DraftRequest) (ext.Draft, error) {
	if err := req.Validate(); err != nil {
		return ext.Draft{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return ext.Draft{}, err
	}
	if s.distiller == nil {
		return ext.Draft{}, missing("distiller")
	}
	draft, err := s.distiller.GetDraft(ctx, req.DraftID)
	if err != nil {
		return ext.Draft{}, downstream("distiller", err)
	}
	if draft.Actor != sess.Subject || draft.TenantID != sess.TenantID {
		return ext.Draft{}, contract.ErrDenied.Clone().WithDetail("draft_id", req.DraftID)
	}
	return draft, nil
}

// ConfirmDistill 本人确认后固化。
//
// 两道闸的分工：本站判「这份草稿是不是你的」（归属），C09 判「你能不能确认
// 这个领域的条目」（确认权，走 C26 的 configure 必检）。两道都不能省——
// 省了前者能替别人的草稿做决定，省了后者谁都能往任何领域的包里写。
func (s *Service) ConfirmDistill(ctx context.Context, req contract.ConfirmDistillRequest) (ext.ConfirmResult, error) {
	if err := req.Validate(); err != nil {
		return ext.ConfirmResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return ext.ConfirmResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionWrite, "portal:distill"); err != nil {
		s.emit(ctx, sess, "confirm_distill", "portal:distill", auditcontract.ResultDenied, nil)
		return ext.ConfirmResult{}, err
	}
	if s.distiller == nil {
		return ext.ConfirmResult{}, missing("distiller")
	}
	draft, err := s.distiller.GetDraft(ctx, req.DraftID)
	if err != nil {
		return ext.ConfirmResult{}, downstream("distiller", err)
	}
	if draft.Actor != sess.Subject || draft.TenantID != sess.TenantID {
		return ext.ConfirmResult{}, contract.ErrDenied.Clone().WithDetail("draft_id", req.DraftID)
	}
	res, err := s.distiller.Confirm(ctx, ext.ConfirmRequest{
		DraftID: req.DraftID, Decisions: req.Decisions, IdempotencyKey: req.IdempotencyKey,
		Actor: sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return ext.ConfirmResult{}, downstream("distiller", err)
	}
	// 规则固化后按 Agent 名下经验重新标记专业范围；失败只降级，不推翻固化结果。
	s.refreshSpecialtyAfterConfirm(ctx, sess, draft.RawIDs)
	s.meter.Counter(contract.MetricConfirmTotal).Inc()
	s.emit(ctx, sess, "confirm_distill", "package:"+draft.TargetPackage, auditcontract.ResultSuccess, map[string]any{
		"entries": len(res.EntryIDs), "version": res.PackageVersion, "replayed": res.Replayed,
	})
	return res, nil
}

// AutoConfirmDraft 对已有草稿重跑「AI 排解冲突 → 自动固化」。
//
// 用于自动链路偶发失败或历史草稿的人工触发兜底：用户仍不需要逐条做决定。
func (s *Service) AutoConfirmDraft(ctx context.Context, req contract.AutoConfirmDraftRequest) (ext.ConfirmResult, error) {
	if err := req.Validate(); err != nil {
		return ext.ConfirmResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return ext.ConfirmResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionWrite, "portal:distill"); err != nil {
		s.emit(ctx, sess, "auto_confirm_draft", "portal:distill", auditcontract.ResultDenied, nil)
		return ext.ConfirmResult{}, err
	}
	if s.distiller == nil || s.resolver == nil {
		return ext.ConfirmResult{}, missing("resolver")
	}
	draft, err := s.distiller.GetDraft(ctx, req.DraftID)
	if err != nil {
		return ext.ConfirmResult{}, downstream("distiller", err)
	}
	if draft.Actor != sess.Subject || draft.TenantID != sess.TenantID {
		return ext.ConfirmResult{}, contract.ErrDenied.Clone().WithDetail("draft_id", req.DraftID)
	}
	res, err := s.autoResolveAndConfirm(ctx, sess, draft, "")
	if err != nil {
		return ext.ConfirmResult{}, downstream("distiller", err)
	}
	s.refreshSpecialtyAfterConfirm(ctx, sess, draft.RawIDs)
	s.emit(ctx, sess, "auto_confirm_draft", "package:"+draft.TargetPackage, auditcontract.ResultSuccess,
		map[string]any{"entries": len(res.EntryIDs), "version": res.PackageVersion})
	return res, nil
}

// autoDistill 录入后的自动萃取与自动固化（Lite 口径：人只管录入）。
//
// 链路：归档 → 自动萃取草稿 → AI 排解冲突 → 走 C09 Confirm 自动固化。
// C09 的授权、冲突闸、评估与版本写入一道不省；decisions 由 AutoResolver
// 给出（冲突条目只能改写或驳回，绝不原样采纳）。
// 任何失败都不推翻归档（归档在此之前已经 committed），只如实标状态与原因，
// 并保留草稿供人工兜底。
//
// 改了两处：
//   - **解绑调用方的 ctx**。归档已经 committed，萃取是站内的后续动作；
//     用调用方的 ctx 意味着「浏览器关标签页 / 网关超时」能把一个已经
//     付过成本的动作掐掉一半——回执从此永远标 failed，原因写着
//     context canceled，而用户重试一次又拿到同一份草稿指纹。
//   - **失败原因带可判类别**（DistillHint）。只有一个 EXT-422-006 的
//     回执，用户不知道该改配置还是该改正文。
func (s *Service) autoDistill(ctx context.Context, sess iam.Session, req contract.ExperienceRequest, recordID string, ref *contract.Ref) contract.DistillState {
	if s.distiller == nil || s.packages == nil {
		return contract.DistillNotRequired
	}
	target := s.distillTarget(req.Domain)
	if target == "" {
		return contract.DistillNotRequired
	}
	// 没变成文字的经验不能萃——跳过，如实标；转写完成后可手动发起。
	if ref.TranscriptStatus == contract.TranscriptPending {
		return contract.DistillPendingTranscript
	}
	// 值仍要带下去（主体、trace 都在 ctx 的 value 里），只解绑取消与截止时间。
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoDistillTimeout)
	defer cancel()
	if err := s.ensurePackage(dctx, sess, target, req.Domain); err != nil {
		return failDistill(ref, err)
	}
	draft, err := s.distiller.Distill(dctx, ext.DistillRequest{
		RawIDs: []string{recordID}, TargetPackage: target,
		Options: ext.DistillOptions{Dedupe: true, ConflictCheck: true},
		Actor:   sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return failDistill(ref, err)
	}
	ref.DistillDraftID = draft.ID
	if s.resolver != nil {
		if _, err := s.autoResolveAndConfirm(dctx, sess, draft, req.TraceID); err != nil {
			ref.DistillReason = codeOf(err)
			s.emit(ctx, sess, "auto_confirm", "draft:"+draft.ID, auditcontract.ResultError,
				map[string]any{"why": ref.DistillReason})
			return contract.DistillDrafted
		}
		s.emit(ctx, sess, "auto_confirm", "draft:"+draft.ID, auditcontract.ResultSuccess,
			map[string]any{"auto": true})
		return contract.DistillConfirmed
	}
	return contract.DistillDrafted
}

// autoDistillTimeout 自动萃取＋AI 排解＋固化的外层包线。
//
// 内层（C09）已按 DistillTimeout 收敛萃取模型调用；外层留出余量把
// 「首次建包 + 读原料 + 落草稿 + AI 排解决策 + 固化」算进去。**必须有上限**：
// 解绑了调用方 ctx 之后，没有自己的截止时间就变成「永远挂着的工作」。
const autoDistillTimeout = ext.DistillTimeout + 60*time.Second

// failDistill 把失败原因摊成「错误码 + 可判类别」。
func failDistill(ref *contract.Ref, err error) contract.DistillState {
	ref.DistillReason = codeOf(err)
	ref.DistillHint = distillHintOf(err)
	return contract.DistillFailed
}

// distillHintOf 按错误码定类别——判据取 C09 的码常量，不抄字符串：
// 码改了一处，这里跟着改；抄一份字面量则只在运行期对不上。
func distillHintOf(err error) contract.DistillHint {
	e, ok := perrors.As(err)
	if !ok {
		return contract.DistillHintDependency
	}
	switch e.Code {
	case ext.ErrModelOutput.Code:
		return contract.DistillHintModelOutput
	case ext.ErrRawMissing.Code:
		return contract.DistillHintRawNotTextual
	}
	switch e.Code.Category() {
	case perrors.Unavailable, perrors.TooManyRequests:
		return contract.DistillHintDependency
	}
	return contract.DistillHintNone
}

// refreshSpecialtyAfterConfirm 从原料元数据里的 agent_id 找到归属投影并重算标签。
func (s *Service) refreshSpecialtyAfterConfirm(ctx context.Context, sess iam.Session, rawIDs []string) {
	if s.records == nil || s.store == nil || len(rawIDs) == 0 {
		return
	}
	rec, err := s.records.Get(ctx, raw.GetRequest{ID: rawIDs[0], TenantID: sess.TenantID})
	if err != nil || rec.Author != sess.Subject {
		return
	}
	agentID := strings.TrimSpace(rec.Metadata["agent_id"])
	if agentID == "" {
		return
	}
	scope, ok, err := s.store.GetAgentScope(ctx, sess.TenantID, sess.Subject, agentID)
	if err != nil || !ok {
		return
	}
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), autoDistillTimeout)
	defer cancel()
	_ = s.refreshSpecialty(tctx, sess, scope)
}

// codeOf 取错误码串作状态原因：给调用方一个可判的类别，不泄露内部细节。
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "unknown"
}
