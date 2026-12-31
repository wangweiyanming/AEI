// Package contract 定义 **C02 智能路由器**（Model Router）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：根据任务复杂度、延迟要求、成本预算与数据敏感度选择目标模型，并给出降级链
//   - 接口：Route(task) -> RouteDecision；Fallback(current) -> RouteDecision。
//     同步调用，无副作用
//   - 错误码：RTR-400-001 任务描述缺字段；RTR-404-002 无满足约束的模型；
//     RTR-503-003 能力表与静态表均不可用
//   - 超时：判定为本地策略计算，阈值 50ms，**不重试**；
//     能力表缺失时回落平台预置静态能力表
//   - 降级：无可用模型→返回明确错误交由上层处理；
//     **除策略显式允许并留痕外，不静默降级到低精度模型**；每次路由决策记录进 C19
//   - 依赖：旧C7 模型注册中心、
//     C19 决策链、C21 审计
//   - 健康与指标：aei_router_decision_total／aei_router_fallback_total／
//     aei_router_latency_ms
//   - 版本：契约 v1。**不得硬依赖旧C7**——旧C7 属按需启用组件，
//     未装配时必须能靠静态能力表工作
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C02"

// Domain 错误码域。
const Domain = "RTR"

// 契约卡定义的错误码。
var (
	// ErrBadTask 任务描述缺字段。
	ErrBadTask = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "任务描述缺字段")
	// ErrNoModel 无满足约束的模型（含降级链耗尽）。
	ErrNoModel = errors.New(errors.NewCode(Domain, errors.NotFound, 2), "无满足约束的模型")
	// ErrUnavailable 能力表与静态表均不可用。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 3), "能力表与静态表均不可用")
)

// 契约卡声明的阈值。
const (
	// Timeout 判定阈值——本地策略计算，不重试。
	Timeout = 50 * time.Millisecond
)

// 指标名。
const (
	MetricDecisionTotal = "aei_router_decision_total"
	MetricFallbackTotal = "aei_router_fallback_total"
	MetricLatencyMS     = "aei_router_latency_ms"
)

// Complexity 任务复杂度。
type Complexity string

const (
	ComplexityLow    Complexity = "low"
	ComplexityMedium Complexity = "medium"
	ComplexityHigh   Complexity = "high"
)

// IsValidComplexity 复杂度枚举校验。
func IsValidComplexity(c Complexity) bool {
	switch c {
	case ComplexityLow, ComplexityMedium, ComplexityHigh:
		return true
	}
	return false
}

// Rank 给出复杂度的序，用于"能力够不够"的比较（实现层需要它做筛选）。
func (c Complexity) Rank() int {
	switch c {
	case ComplexityLow:
		return 1
	case ComplexityMedium:
		return 2
	case ComplexityHigh:
		return 3
	}
	return 0
}

// Sensitivity 数据敏感度。
type Sensitivity string

const (
	SensitivityPublic       Sensitivity = "public"
	SensitivityInternal     Sensitivity = "internal"
	SensitivityConfidential Sensitivity = "confidential"
)

// IsValidSensitivity 敏感度枚举校验。
func IsValidSensitivity(s Sensitivity) bool {
	switch s {
	case SensitivityPublic, SensitivityInternal, SensitivityConfidential:
		return true
	}
	return false
}

// Rank 给出敏感度的序，用于"能不能碰这份数据"的比较（实现层需要它做筛选）。
func (s Sensitivity) Rank() int {
	switch s {
	case SensitivityPublic:
		return 1
	case SensitivityInternal:
		return 2
	case SensitivityConfidential:
		return 3
	}
	return 0
}

// Task 任务描述。
type Task struct {
	// Complexity 复杂度。
	Complexity Complexity `json:"complexity,omitempty"`
	// LatencyBudgetMS 延迟预算（毫秒）。
	LatencyBudgetMS int `json:"latency_budget_ms,omitempty"`
	// CostBudget 成本预算（本次调用的估算上限，单位与 Capability.CostPerKToken 一致）。
	CostBudget float64 `json:"cost_budget,omitempty"`
	// Sensitivity 数据敏感度。
	Sensitivity Sensitivity `json:"sensitivity,omitempty"`
	// RequiredCapabilities 必须具备的能力。
	RequiredCapabilities []string `json:"required_capabilities,omitempty"`
	// TraceID 贯穿全链的追踪标识；留痕时回带。
	TraceID string `json:"trace_id,omitempty"`
	// AgentID 归属智能体；留痕时回带。
	AgentID string `json:"agent_id,omitempty"`
}

// Capability 一条模型能力记录——旧C7 提供，静态表同样用这个结构。
type Capability struct {
	// ModelID 模型标识。
	ModelID string `json:"model_id"`
	// Provider 厂商标识。
	Provider string `json:"provider"`
	// Capabilities 具备的能力清单。
	Capabilities []string `json:"capabilities,omitempty"`
	// MaxComplexity 能胜任的最高复杂度。
	MaxComplexity Complexity `json:"max_complexity"`
	// LatencyMS 典型延迟（毫秒）。
	LatencyMS int `json:"latency_ms"`
	// CostPerKToken 每千 token 成本。
	CostPerKToken float64 `json:"cost_per_ktoken"`
	// MaxSensitivity 能处理的最高敏感度。
	MaxSensitivity Sensitivity `json:"max_sensitivity"`
	// Enabled 是否启用；未启用不参与路由。
	Enabled bool `json:"enabled"`
	// GrayPercent 灰度比例：0 或 100 为全量；
	// 其余值只放行这个百分比——按**请求指纹**滚点（同一请求结果稳定），
	// 不用随机数（重试不能一会儿在灰度内、一会儿在灰度外）。
	GrayPercent int `json:"gray_percent,omitempty"`
	// LocalOnly 为 true 表示只在本地/私有化环境可用（敏感数据的兜底）。
	LocalOnly bool `json:"local_only,omitempty"`
}

// RouteDecision 路由决策。
type RouteDecision struct {
	// ModelID 选中的模型。
	ModelID string `json:"model_id"`
	// Provider 厂商标识。
	Provider string `json:"provider"`
	// Reason 选择理由——**可解释**，不许只给结果。
	Reason string `json:"reason"`
	// EstimatedCost 估算成本。
	EstimatedCost float64 `json:"estimated_cost"`
	// FallbackChain 降级链：按优先级排列的备选模型。
	FallbackChain []string `json:"fallback_chain,omitempty"`
	// CapabilityMatched 命中模型实际具备的能力（便于上层核对）。
	CapabilityMatched Complexity `json:"capability_matched"`
	// Source 能力表来源：registry（旧C7）/ static（平台预置静态表）。
	Source string `json:"source"`
	// Degraded 为 true 表示本次是降级后的选择（低精度模型）。
	Degraded bool `json:"degraded,omitempty"`
	// DecidedAt 决策时间。
	DecidedAt time.Time `json:"decided_at"`
}

// Current 当前模型，用于求下一个降级目标。
type Current struct {
	// ModelID 当前模型。
	ModelID string `json:"model_id"`
	// Reason 切换原因（如"厂商限流"），留痕用。
	Reason string `json:"reason,omitempty"`
	// Task 原始任务约束；为空时沿用上一次决策的约束。
	Task Task `json:"task,omitempty"`
}

// CapabilityTable 能力表端口——**旧C7 可选**。
//
// 契约明确：不得硬依赖 旧C7。未装配（或 旧C7 不可用）时必须回落平台预置静态能力表。
type CapabilityTable interface {
	List(ctx context.Context) ([]Capability, error)
}

// DecisionRecord 交给 C19 记入决策链的记录。
type DecisionRecord struct {
	Action    string        `json:"action"` // route | fallback
	TraceID   string        `json:"trace_id,omitempty"`
	AgentID   string        `json:"agent_id,omitempty"`
	Task      Task          `json:"task"`
	Decision  RouteDecision `json:"decision"`
	CreatedAt time.Time     `json:"created_at"`
}

// DecisionChain C19 决策链端口。
type DecisionChain interface {
	Record(ctx context.Context, rec DecisionRecord) error
}

// AuditEvent 交给 C21 留痕的事件。
type AuditEvent struct {
	Action  string    `json:"action"` // route | fallback | rejected
	TraceID string    `json:"trace_id,omitempty"`
	AgentID string    `json:"agent_id,omitempty"`
	Result  string    `json:"result"`
	Detail  string    `json:"detail,omitempty"`
	At      time.Time `json:"at"`
}

// Auditor C21 留痕端口。
type Auditor func(ctx context.Context, ev AuditEvent)

// Router 是 C02 的对外契约。
type Router interface {
	// Route 按任务约束选模型并给出降级链。
	Route(ctx context.Context, task Task) (RouteDecision, error)
	// Fallback 求当前模型的下一个降级目标。
	Fallback(ctx context.Context, cur Current) (RouteDecision, error)
	// Health 三态健康检查。
	Health() health.Report
}
