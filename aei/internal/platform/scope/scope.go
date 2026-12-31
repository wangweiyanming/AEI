// Package scope 提供隔离维度在上下文中的透传。
//
// 依据 5.14 与 5.18 的隔离硬约束：C18 记忆（agent_id / user_id）、C23 业务表（tenant_id）、
// C25 对象桶（隔离域）都必须带隔离维度，跨主体访问一律拒绝——判定失败即拒绝，绝不 fail-open。
//
// 本包只做"载体"：把 tenant_id / agent_id / user_id / trace_id 放进 context 并沿途透传。
// 判定逻辑在 C22 实例与租户隔离器（internal/governance/isolation），本包不含任何策略。
package scope

import "context"

type ctxKey struct{}

// Scope 是一次调用的主体与隔离维度。中括号内为是否必填：
// tenant_id 必填（除平台级引导流程），其余按需。
type Scope struct {
	TenantID string `json:"tenant_id"`          // 租户
	AgentID  string `json:"agent_id,omitempty"` // Agent 实例
	UserID   string `json:"user_id,omitempty"`  // 用户
	Subject  string `json:"subject,omitempty"`  // 调用主体（用户 ID 或组件编号，见 C22 契约）
	TraceID  string `json:"trace_id,omitempty"` // 贯穿全链的追踪标识
}

// With 把 Scope 放入 context。
func With(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

// From 取出 Scope；不存在返回零值与 false。
// 调用方须自行决定"缺失即拒绝"还是"按平台级处理"——C22 的判据是缺失即拒绝。
func From(ctx context.Context) (Scope, bool) {
	if ctx == nil {
		return Scope{}, false
	}
	s, ok := ctx.Value(ctxKey{}).(Scope)
	return s, ok
}

// Must 取出 Scope；不存在返回零值。仅用于日志与指标等非判定路径。
func Must(ctx context.Context) Scope {
	s, _ := From(ctx)
	return s
}

// HasTenant 报告 Scope 是否携带租户维度。
func (s Scope) HasTenant() bool { return s.TenantID != "" }

// Sub 派生一个仅替换 AgentID 的 Scope（如一次 Agent 装配过程内部）。
func (s Scope) Sub(agentID string) Scope {
	c := s
	if agentID != "" {
		c.AgentID = agentID
	}
	return c
}
