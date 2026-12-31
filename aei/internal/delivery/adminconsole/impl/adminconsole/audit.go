package adminconsole

import (
	"context"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// SearchAudit 检索审计与决策链记录。
//
// 本站不裁剪字段、不缓存结果：检索永远实时问 C21，回带的就是审计本体。
// 租户维度取会话租户——管理员可以跨用户检索，但跨租户检索需要平台侧
// 会话（其 TenantID 本身就是平台租户），不为控制台另开「全能检索」通道。
func (s *Service) SearchAudit(ctx context.Context, req contract.SearchAuditRequest) (contract.AuditPage, error) {
	start := s.now()
	defer func() {
		s.meter.Histogram(contract.MetricViewLatencyMS).Observe(float64(s.now().Sub(start).Milliseconds()))
	}()
	if err := req.Validate(); err != nil {
		return contract.AuditPage{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.AuditPage{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.AuditPage{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:audit"); err != nil {
		return contract.AuditPage{}, err
	}
	if s.auditSearch == nil {
		return contract.AuditPage{}, missing("auditsearch")
	}
	res, err := s.auditSearch.Search(ctx, auditcontract.SearchQuery{
		Actor: req.Actor, Action: req.Kind, Object: req.Object,
		From: req.From, To: req.To, Cursor: req.Cursor,
		Limit: contract.EffectiveLimit(req.Limit), TenantID: sess.TenantID,
	})
	if err != nil {
		// 平台错误走安全类别翻译；非平台错误一律按检索源故障处理——
		// 审计检索哑掉时界面必须看到「不可用」，不是一个说不清的字符串。
		if _, ok := perrors.As(err); ok {
			return contract.AuditPage{}, downstream("auditsearch", err)
		}
		return contract.AuditPage{}, unavailable("auditsearch")
	}
	return contract.AuditPage{Entries: res.Items, NextCursor: res.NextCursor}, nil
}
