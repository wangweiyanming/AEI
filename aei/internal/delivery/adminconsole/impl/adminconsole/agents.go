package adminconsole

// Agent 清单。
//
// 这条入口存在的原因是**管理员拿不到 id**：退役与转态都是"已知标识的定向
// 动作"，而界面上没有任何地方能列出这个租户里有哪些 Agent——想停用一个
// Agent，得先去用户站点里把它找出来。清单补的就是这一步。
//
// 本站只做三件事：把会话的身份交给 C31、把它回的摘要原样投影出去、
// 说清"这一页属于哪个租户"。不自己过滤、不自己排序、不编总数——
// 那些都是 C31 的清单入口已经答过的（`ListTenant` 与用户视角共用同一套
// 匹配规则，见契约层的 `TenantFilter.Filter`）。

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// ListAgents 按会话租户列 Agent。
//
// 判定顺序与其余只读视图同形：**请求校验 → 会话 → 管理员门槛 →
// 动作级授权（read，`admin:agents`）→ 委派 C31 的租户清单**。
//
// 租户**只来自会话**：请求里没有这个字段可填，因此"看别人的租户"
// 不是靠传参能试出来的（5.19 口径 1）。
func (s *Service) ListAgents(ctx context.Context, req contract.AgentListRequest) (contract.AgentListReply, error) {
	start := s.now()
	defer func() {
		s.meter.Histogram(contract.MetricViewLatencyMS).Observe(float64(s.now().Sub(start).Milliseconds()))
	}()
	if err := req.Validate(); err != nil {
		return contract.AgentListReply{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.AgentListReply{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.AgentListReply{}, err
	}
	// 只读视图逐次问 C26（与态势、审计、进度同一条口径）：管理员角色不是免检牌。
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:agents"); err != nil {
		return contract.AgentListReply{}, err
	}
	if s.agents == nil {
		return contract.AgentListReply{}, missing("agents")
	}
	states := make([]cre.AgentState, 0, len(req.States))
	for _, st := range req.States {
		if v := strings.TrimSpace(st); v != "" {
			states = append(states, cre.AgentState(v))
		}
	}
	f := agm.TenantFilter{
		TenantID: sess.TenantID, States: states,
		Keyword: req.Keyword, ExcludeTerminal: req.ExcludeTerminal, Limit: req.Limit,
		Actor: sess.Subject,
	}
	items, err := s.agents.ListAgents(ctx, f)
	if err != nil {
		return contract.AgentListReply{}, downstream("agents", err)
	}
	return contract.AgentListReply{
		TenantID: sess.TenantID,
		Items:    items,
		Limit:    f.EffectiveLimit(),
	}, nil
}
