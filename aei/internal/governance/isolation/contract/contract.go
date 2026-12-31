// Package contract 定义 **C22 实例与租户隔离器**（Instance & Tenant Isolator）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。安全强制项之一。
//
//   - 职责：保证 Agent 实例之间、用户之间的存储与运行隔离，企业场景下数据留在企业边界内
//   - 接口：Scope(ctx) / Enforce(ctx, resource, action) / Purge(instanceID)；同步，无副作用（除 Purge）
//   - 错误码：ISO-403-001 跨租户 / 跨实例访问被拒／ISO-404-002 实例或资源不存在／
//     ISO-409-003 实例已标记删除／ISO-400-004 ctx 缺字段
//   - 超时：判定为本地计算，阈值 10ms，**不重试**——失败即按拒绝处理
//   - 降级：**fail-closed（判定失败 = 拒绝）**，绝不 fail-open；Purge 中断时保留待清理清单并告警；
//     所有拒绝计入 C21
//   - 指标：aei_isolation_deny_total / aei_isolation_check_latency_ms / aei_isolation_purge_pending
//   - 版本：契约 v1；resource.type 与 action 枚举扩展需同步 6.7.5；隔离语义变更属破坏性变更
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C22"

// Domain 错误码域。
const Domain = "ISO"

// 契约卡定义的错误码。
var (
	// ErrDenied 跨租户 / 跨实例访问被拒。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 1), "跨租户或跨实例访问被拒")
	// ErrNotFound 实例或资源不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 2), "实例或资源不存在")
	// ErrMarkedDeleted 实例已标记删除。
	ErrMarkedDeleted = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "实例已标记删除")
	// ErrBadContext ctx 缺字段。
	ErrBadContext = errors.New(errors.NewCode(Domain, errors.BadRequest, 4), "ctx 缺字段")
	// ErrPurgeUnimplemented 清理实现未注入。
	//
	// 没有任何数据被真正删除时，Purge **绝不能报清理成功**——
	// 「报删 1 条、实际零清理」会把残留数据永久藏在「已清」的假象后面。
	// 默认钩子以此拒签，全部类别挂入待清理清单，原因点名装配缺口。
	ErrPurgeUnimplemented = errors.New(errors.NewCode(Domain, errors.Unavailable, 5),
		"清理实现未注入：没有任何数据被真正删除")
)

// ResourceType 资源类型枚举。
type ResourceType string

const (
	ResourceMemory        ResourceType = "memory"
	ResourceDocument      ResourceType = "document"
	ResourceExpertise     ResourceType = "expertise"
	ResourceConnection    ResourceType = "connection"
	ResourceCredential    ResourceType = "credential"
	ResourceDecisionChain ResourceType = "decision_chain"
	// ResourceAgent 一个 Agent 资产（旧C70 导出 / 导入的 `.aei`）。
	//
	// 为 旧C70 补的值：在此之前"隔离判定发生在什么对象上"只覆盖运行期的数据
	// （记忆 / 文档 / 技能包 / 连接 / 凭据 / 决策链），而**一个可导出可导入的
	// Agent 整体**没有对应类型。没有它的话，旧C70 只能借 `expertise` 去判——
	// 于是"能不能导出这个 Agent"会被一个关于技能包的策略回答，
	// 而这个答案在多数情况下恰好是放行。
	ResourceAgent ResourceType = "agent"
)

// Action 动作枚举。
type Action string

const (
	ActionRead    Action = "read"
	ActionWrite   Action = "write"
	ActionDelete  Action = "delete"
	ActionExecute Action = "execute"
)

// Context 是判定所需的主体与隔离维度。
type Context struct {
	Subject  string `json:"subject"`
	TenantID string `json:"tenant_id"`
	AgentID  string `json:"agent_id,omitempty"`
}

// Resource 是被访问的资源。
type Resource struct {
	Type ResourceType `json:"type"`
	ID   string       `json:"id"`
	// OwnerTenant / OwnerAgent 由资源登记方写入；缺失时按"无人认领"处理，一律拒绝。
	OwnerTenant string `json:"owner_tenant,omitempty"`
	OwnerAgent  string `json:"owner_agent,omitempty"`
}

// TenantScope 是 Scope 的输出。
type TenantScope struct {
	TenantID     string `json:"tenant_id"`
	AgentID      string `json:"agent_id,omitempty"`
	DataBoundary string `json:"data_boundary"` // shared | dedicated
	QuotaRef     string `json:"quota_ref,omitempty"`
}

// Decision 是判定结果。Denied 时 Reason 必填（供 C21 留痕）。
type Decision struct {
	Allowed  bool   `json:"allowed"`
	Reason   string `json:"reason,omitempty"`
	PolicyID string `json:"policy_id"`
}

// PurgeResult 清理结果。
type PurgeResult struct {
	InstanceID    string         `json:"instance_id"`
	DeletedCounts map[string]int `json:"deleted_counts"`
	Pending       []string       `json:"pending,omitempty"` // 中断时保留待清理清单
}

// Isolator 是 C22 的对外契约。
type Isolator interface {
	Scope(ctx context.Context, c Context) (TenantScope, error)
	Enforce(ctx context.Context, c Context, r Resource, a Action) (Decision, error)
	Purge(ctx context.Context, instanceID string) (PurgeResult, error)
	Health() health.Report
}

// 契约卡声明的阈值：本地计算，10ms，不重试。
const TimeoutEnforce = 10 * time.Millisecond

// 指标名。
const (
	MetricDenyTotal      = "aei_isolation_deny_total"
	MetricCheckLatencyMS = "aei_isolation_check_latency_ms"
	MetricPurgePending   = "aei_isolation_purge_pending"
)
