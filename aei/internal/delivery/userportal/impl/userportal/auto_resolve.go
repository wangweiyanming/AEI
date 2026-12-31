package userportal

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	ext "github.com/aei/aei/internal/expertise/distiller/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

const autoModifyMaxRunes = 2000

// errAutoResolverUnavailable 表示 AI 排解端口未装配或输出不可用；
// 调用方据此保留草稿做人工兜底，不推翻已归档的经验。
var errAutoResolverUnavailable = errors.New("auto resolver unavailable")

// FallbackAutoDecisions 是 AI 排解的确定性兜底：无冲突条目采纳，
// 冲突条目一律驳回。它绝不会静默覆盖包内已有规则，也不会把
// 「读不成结构的冲突」放行——与 C09 的硬边界一致。
func FallbackAutoDecisions(draft ext.Draft) []ext.Decision {
	out := make([]ext.Decision, 0, len(draft.Entries))
	for _, e := range draft.Entries {
		if e.HasConflict() {
			out = append(out, ext.Decision{EntryID: e.ID, Action: ext.ActionReject})
			continue
		}
		out = append(out, ext.Decision{EntryID: e.ID, Action: ext.ActionAccept})
	}
	return out
}

// validateAutoDecisions 校验 AI 给出的决定集，保证它不能绕开冲突闸或伪造条目。
// 校验通过后仍走 C09 的 Confirm，由 C09 再做一次权威判定。
func validateAutoDecisions(draft ext.Draft, decisions []ext.Decision) error {
	if len(decisions) != len(draft.Entries) {
		return errAutoResolverUnavailable
	}
	byID := make(map[string]ext.Entry, len(draft.Entries))
	for _, e := range draft.Entries {
		byID[e.ID] = e
	}
	seen := make(map[string]bool, len(decisions))
	for _, d := range decisions {
		entry, ok := byID[d.EntryID]
		if !ok || seen[d.EntryID] {
			return errAutoResolverUnavailable
		}
		seen[d.EntryID] = true
		if !ext.IsValidAction(d.Action) {
			return errAutoResolverUnavailable
		}
		if entry.HasConflict() && d.Action == ext.ActionAccept {
			return errAutoResolverUnavailable
		}
		if d.Action == ext.ActionModify {
			text := strings.TrimSpace(d.Content)
			if text == "" || utf8.RuneCountInString(text) > autoModifyMaxRunes {
				return errAutoResolverUnavailable
			}
		}
	}
	return nil
}

// autoResolveAndConfirm 在归档之后把「AI 排解 → 自动固化」接上。
//
// 与 C09 Confirm 的关系：本站只负责生成 decisions（由 AutoResolver 给出），
// 授权、冲突、评估、版本写入与审计仍全由 C09 判定；Actor 用本人主体，
// 不让 AI 借一个不存在的身份绕过 C26 确认权。
func (s *Service) autoResolveAndConfirm(ctx context.Context, sess iam.Session, draft ext.Draft, traceID string) (ext.ConfirmResult, error) {
	if s.resolver == nil || s.distiller == nil {
		return ext.ConfirmResult{}, errAutoResolverUnavailable
	}
	decisions, err := s.resolver.Resolve(ctx, draft)
	if err != nil {
		return ext.ConfirmResult{}, err
	}
	if err := validateAutoDecisions(draft, decisions); err != nil {
		return ext.ConfirmResult{}, err
	}
	res, err := s.distiller.Confirm(ctx, ext.ConfirmRequest{
		DraftID:        draft.ID,
		Decisions:      decisions,
		IdempotencyKey: "portal-auto-confirm:" + draft.ID,
		Actor:          sess.Subject,
		TenantID:       sess.TenantID,
		TraceID:        traceID,
	})
	if err != nil {
		if e, ok := perrors.As(err); ok && e.Code == ext.ErrAlreadyConfirmed.Code {
			// 幂等重放：这份草稿此前已经固化过，按成功处理。
			return ext.ConfirmResult{Replayed: true}, nil
		}
		return ext.ConfirmResult{}, err
	}
	return res, nil
}
