// Package contract 定义 **C03 上下文管理器**（Context Manager）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：管理对话窗口与历史裁剪，把记忆注入上下文，并执行 token 预算控制。
//     Lite 无向量检索与文档模块，注入退化为**关键词命中**，来源只有 C18 记忆
//   - 接口：Build(request) -> Context；Trim(context, budget) -> Context。同步调用
//   - 输入：`{ session_id*, messages*[], sources?[]{ type: memory, ref, query },
//     token_budget*(int) }`
//   - 输出：`Context{ messages[], injected[]{ source_ref*, locator* }, token_used,
//     truncated(bool) }`（locator 结构见 5.14）；**注入内容必须可溯源**
//   - 错误码：CTX-400-001 token_budget 非法；CTX-422-002 预算过小无法容纳必需内容；
//     CTX-503-003 记忆或检索不可用（已标记 partial）
//   - 超时：检索依赖超时 2s、重试 1 次；裁剪为本地计算不重试
//   - 降级：检索不可用→跳过注入并置 `truncated/partial` 标记，**不阻塞生成**；
//     裁剪顺序固定：系统提示与最近对话优先保留，中间历史按重要性裁剪
//   - 依赖：C18 记忆组件、C01（Lite 不再装配 旧C42 文档检索与 旧C25 来源端口）
//   - 健康与指标：aei_context_token_used／aei_context_trimmed_total／
//     aei_context_build_latency_ms
//   - 版本：契约 v1。`locator` 统一采用 5.14 的全局结构
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
)

// Component 组件编号。
const Component = "C03"

// Domain 错误码域。
const Domain = "CTX"

// 契约卡定义的错误码。
var (
	// ErrBadBudget token_budget 非法。
	ErrBadBudget = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "token_budget 非法")
	// ErrBudgetTooSmall 预算过小无法容纳必需内容。
	ErrBudgetTooSmall = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "预算过小无法容纳必需内容")
	// ErrSourceUnavailable 记忆或检索不可用（已标记 partial）。
	ErrSourceUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 3), "记忆或检索不可用")
)

// 契约卡声明的阈值。
const (
	// RetrieveTimeout 检索依赖超时。
	RetrieveTimeout = 2 * time.Second
	// MaxRetrieveRetries 检索重试次数。
	MaxRetrieveRetries = 1
	// TrimTimeout 裁剪为本地计算。
	TrimTimeout = 50 * time.Millisecond
)

// 指标名。
const (
	MetricTokenUsed      = "aei_context_token_used"
	MetricTrimmedTotal   = "aei_context_trimmed_total"
	MetricBuildLatencyMS = "aei_context_build_latency_ms"
)

// Role 消息角色（与 C01 保持同一套枚举，避免两套口径）。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// IsValidRole 角色枚举校验。
func IsValidRole(r Role) bool {
	switch r {
	case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		return true
	}
	return false
}

// Message 一条消息。
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
	// Important 为 true 表示本条在裁剪时优先保留（如用户显式要求的约束）。
	Important bool `json:"important,omitempty"`
	// Tokens 由实现计算并回填。
	Tokens int `json:"tokens,omitempty"`
}

// SourceType 注入来源类型——Lite 只有记忆一类（C18）。
type SourceType string

const (
	// SourceMemory 记忆（C18）。
	SourceMemory SourceType = "memory"
)

// IsValidSourceType 来源类型校验。
func IsValidSourceType(t SourceType) bool {
	switch t {
	case SourceMemory:
		return true
	}
	return false
}

// Source 一处注入来源。
type Source struct {
	// Type 来源类型，必填。
	Type SourceType `json:"type"`
	// Ref 来源定位（记忆的 entry_id）；留空时取命中条目自身的 EntryID。
	Ref string `json:"ref"`
	// Query 检索查询词；留空时取最后一条用户消息。
	Query string `json:"query,omitempty"`
	// TopK 该来源最多取几条。
	TopK int `json:"top_k,omitempty"`
	// Required 为 true 表示本来源为必需内容，预算不足时报 CTX-422-002
	// 而不是静默丢弃。
	Required bool `json:"required,omitempty"`
}

// Injected 一条已注入的内容——**必须可溯源**。
type Injected struct {
	// SourceRef 来源定位，必填。
	SourceRef string `json:"source_ref"`
	// Locator 5.14 全局 locator 结构，必填。
	Locator locator.Locator `json:"locator"`
	// Type 来源类型。
	Type SourceType `json:"type"`
	// Content 注入的正文。
	Content string `json:"content"`
	// Tokens 占用 token 数。
	Tokens int `json:"tokens,omitempty"`
	// Score 检索相似度；非检索来源为 0。
	Score float64 `json:"score,omitempty"`
}

// BuildRequest 构建请求。
type BuildRequest struct {
	// SessionID 会话标识，必填。
	SessionID string `json:"session_id"`
	// Messages 对话历史，必填且非空。
	Messages []Message `json:"messages"`
	// Sources 注入来源。
	Sources []Source `json:"sources,omitempty"`
	// TokenBudget token 预算，必填且 > 0。
	TokenBudget int `json:"token_budget"`
	// AgentID 归属智能体（检索时的隔离维度）。
	AgentID string `json:"agent_id,omitempty"`
	// UserID 归属用户（检索时的隔离维度）。
	UserID string `json:"user_id,omitempty"`
}

// Context 构建结果。
type Context struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// Messages 裁剪后的对话历史。
	Messages []Message `json:"messages"`
	// Injected 已注入的内容——**每条都可溯源**。
	Injected []Injected `json:"injected"`
	// TokenUsed 实际占用 token。
	TokenUsed int `json:"token_used"`
	// TokenBudget 预算。
	TokenBudget int `json:"token_budget"`
	// Truncated 是否发生了裁剪。
	Truncated bool `json:"truncated"`
	// Partial 为 true 表示部分来源不可用（检索失败等），
	// **不阻塞生成**，由上层据此标注置信度。
	Partial bool `json:"partial"`
	// Degraded 降级原因清单。
	Degraded []string `json:"degraded,omitempty"`
}

// MemorySource C18 记忆端口。
type MemorySource interface {
	// Retrieve 按查询取记忆；隔离维度由调用方给出。
	Retrieve(ctx context.Context, agentID, userID, query string, topK int) ([]MemoryHit, error)
}

// MemoryHit 一条记忆命中。
type MemoryHit struct {
	EntryID string          `json:"entry_id"`
	Content string          `json:"content"`
	Score   float64         `json:"score,omitempty"`
	Loc     locator.Locator `json:"locator"`
}

// Tokenizer token 计量端口。默认实现按字符数估算，接入真实模型时替换。
type Tokenizer interface {
	Count(text string) int
}

// Manager 是 C03 的对外契约。
type Manager interface {
	// Build 构建上下文：注入来源 → 计算预算 → 必要时裁剪。
	Build(ctx context.Context, req BuildRequest) (Context, error)
	// Trim 按新预算裁剪已有上下文。
	Trim(ctx context.Context, c Context, budget int) (Context, error)
	// Health 三态健康检查。
	Health() health.Report
}
