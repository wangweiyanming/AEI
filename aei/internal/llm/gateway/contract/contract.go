// Package contract 定义 **C01 模型网关**（Model Gateway）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：统一接入开源与闭源大模型，屏蔽厂商差异，负责协议适配、鉴权、
//     故障转移、负载均衡与 A/B 测试
//   - 接口：Chat(request) -> Completion（同步与流式两种）；Embed(texts) -> []Vector；
//     Health(provider)
//   - 输入：ChatRequest{ model*, messages*[], temperature?, max_tokens?, tools?[],
//     response_format?, stream?(bool), metadata{ trace_id, agent_id } }
//     EmbedRequest{ model*, input*([]string) }
//   - 输出：Completion{ id, model, choices[]{ message, finish_reason },
//     usage{ prompt_tokens, completion_tokens }, provider }；流式按 SSE 增量输出
//   - 错误码：MGW-401-001 厂商鉴权失败；MGW-422-002 请求参数不被目标模型支持；
//     MGW-429-003 厂商限流；MGW-503-004 全部可用厂商均不可用
//   - 超时：默认超时 30s（长输出可放宽至 120s）；限流与 5xx 重试 2 次指数退避；
//     **跨厂商切换同一请求不超过 2 次**，避免成本放大
//   - 降级：主厂商不可用→按 C02 给出的降级链切换；全部不可用→返回 MGW-503-004，
//     由上层转人工或中止，**不得返回空内容伪装成功**；
//     凭据一律经 C20 引用，本组件不持有任何密钥
//   - 依赖：C02 智能路由器、C20 凭据库、C19 决策链、C21 审计服务
//   - 健康与指标：aei_gateway_request_total／aei_gateway_latency_ms／
//     aei_gateway_failover_total／aei_gateway_token_total
//   - 版本：契约 v1。OpenAI 兼容子集冻结；新增字段向后兼容；
//     厂商专有能力通过 `metadata` 扩展，不污染主结构
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C01"

// Domain 错误码域。
const Domain = "MGW"

// 契约卡定义的错误码。
var (
	// ErrAuthFailed 厂商鉴权失败。
	ErrAuthFailed = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 1), "厂商鉴权失败")
	// ErrUnsupportedParam 请求参数不被目标模型支持。
	ErrUnsupportedParam = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "请求参数不被目标模型支持")
	// ErrRateLimited 厂商限流。
	ErrRateLimited = errors.New(errors.NewCode(Domain, errors.TooManyRequests, 3), "厂商限流")
	// ErrUnavailable 全部可用厂商均不可用——**不得返回空内容伪装成功**。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "全部可用厂商均不可用")
)

// 契约卡声明的阈值。
const (
	// DefaultTimeout 默认超时。
	DefaultTimeout = 30 * time.Second
	// LongTimeout 长输出放宽后的超时。
	LongTimeout = 120 * time.Second
	// MaxRetries 限流与 5xx 的重试次数（指数退避）。
	MaxRetries = 2
	// MaxFailover **跨厂商切换同一请求不超过 2 次**，避免成本放大。
	MaxFailover = 2
)

// 指标名。
const (
	MetricRequestTotal  = "aei_gateway_request_total"
	MetricLatencyMS     = "aei_gateway_latency_ms"
	MetricFailoverTotal = "aei_gateway_failover_total"
	MetricTokenTotal    = "aei_gateway_token_total"
)

// Role 消息角色（OpenAI 兼容子集，冻结）。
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
	Role       Role   `json:"role"`
	Content    string `json:"content"`
	Name       string `json:"name,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// Tool 工具声明（OpenAI 兼容子集）。
type Tool struct {
	Type     string         `json:"type"`
	Function ToolFunction   `json:"function"`
	Extra    map[string]any `json:"-"`
}

// ToolFunction 工具函数声明。
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ResponseFormat 响应格式约束。
type ResponseFormat struct {
	Type       string         `json:"type"` // text | json_object | json_schema
	JSONSchema map[string]any `json:"schema,omitempty"`
}

// Metadata 请求元数据——**厂商专有能力一律走这里，不污染主结构**。
type Metadata struct {
	TraceID string         `json:"trace_id,omitempty"`
	AgentID string         `json:"agent_id,omitempty"`
	Extra   map[string]any `json:"extra,omitempty"`
}

// ChatRequest 聊天请求。
type ChatRequest struct {
	// Model 模型标识，必填。
	Model string `json:"model"`
	// Messages 消息列表，必填且非空。
	Messages []Message `json:"messages"`
	// Temperature 采样温度。
	Temperature *float64 `json:"temperature,omitempty"`
	// TopP 核采样阈值。
	// OpenAI 兼容契约的标准采样参数，与 temperature 并列；
	// 此前只能靠 Metadata.Extra 传，而 Extra 又没有被透传。
	TopP *float64 `json:"top_p,omitempty"`
	// Seed 随机种子；厂商忽略它时按无种子处理。
	Seed *int64 `json:"seed,omitempty"`
	// MaxTokens 最大输出 token。
	MaxTokens int `json:"max_tokens,omitempty"`
	// Tools 工具声明。
	Tools []Tool `json:"tools,omitempty"`
	// ResponseFormat 响应格式约束。
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	// Stream 是否流式。
	Stream bool `json:"stream,omitempty"`
	// Metadata 元数据。Extra 里放厂商专有参数（如 reasoning_effort、
	// max_completion_tokens），openaicompat 会把它们合入请求体顶层。
	Metadata Metadata `json:"metadata,omitempty"`
	// IdempotencyKey 有外部副作用的写接口必须带幂等键（5.14）。
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Usage token 用量。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Total 全部 token 数。
func (u Usage) Total() int { return u.PromptTokens + u.CompletionTokens }

// Choice 一条候选输出。
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Completion 一次完整输出。
type Completion struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`
	// Provider 实际服务的厂商（故障转移后与原请求可能不同）。
	Provider string `json:"provider"`
	// Failovers 本次请求发生的跨厂商切换次数。
	Failovers int `json:"failovers,omitempty"`
}

// Empty 判定是否为"空内容"——**空内容一律视为失败，不得伪装成功**。
func (c Completion) Empty() bool {
	if len(c.Choices) == 0 {
		return true
	}
	for _, ch := range c.Choices {
		if ch.Message.Content != "" {
			return false
		}
	}
	return true
}

// StreamChunk 流式增量输出（SSE 的一帧）。
type StreamChunk struct {
	ID       string `json:"id"`
	Model    string `json:"model"`
	Delta    string `json:"delta"`
	Finish   string `json:"finish_reason,omitempty"`
	Provider string `json:"provider"`
	Usage    *Usage `json:"usage,omitempty"`
}

// EmbedRequest 向量化请求。
type EmbedRequest struct {
	// Model 模型标识，必填。
	Model string `json:"model"`
	// Input 待向量化文本，必填且非空。
	Input []string `json:"input"`
	// Dimensions 目标向量维数。
	// text-embedding-3 一类模型支持降维；不支持降维的厂商按原维返回。
	Dimensions *int `json:"dimensions,omitempty"`
	// Metadata 元数据。Extra 同 ChatRequest 的口径，由 openaicompat 透传。
	Metadata Metadata `json:"metadata,omitempty"`
}

// EmbedResult 向量化结果。
type EmbedResult struct {
	Model    string      `json:"model"`
	Provider string      `json:"provider"`
	Vectors  [][]float32 `json:"vectors"`
	Usage    Usage       `json:"usage"`
}

// Provider 厂商适配器端口——**三种线上协议**：OpenAI 兼容（默认）、
// Anthropic Messages、Google Gemini。
//
// 端口本身只有四个方法，协议差异全在 impl 里：这正是「换模型只改配置」
// 能从"只有一种协议成立"推广到"三种协议都成立"的原因——换协议换的是
// `kind`，不是这里的形状。厂商专有能力仍通过 Metadata.Extra 扩展。
type Provider interface {
	// ID 厂商标识。
	ID() string
	// Chat 发起一次对话。stream 为 true 时通过 out 逐帧输出。
	Chat(ctx context.Context, req ChatRequest) (Completion, error)
	// ChatStream 流式对话：逐帧写入 out。
	ChatStream(ctx context.Context, req ChatRequest, out func(StreamChunk) error) error
	// Embed 向量化。
	Embed(ctx context.Context, req EmbedRequest) (EmbedResult, error)
	// Health 该厂商的健康状态。
	Health() health.Report
}

// Router C02 路由端口——降级链由它给出。
type Router interface {
	// Fallback 求当前模型的下一个降级目标；返回空字符串表示降级链耗尽。
	Fallback(ctx context.Context, current, reason string) (next string, ok bool)
}

// CredentialRef 凭据引用——**本组件不持有任何密钥**，只持有 `vault://` 引用。
type CredentialRef string

// IsVaultRef 判定是否为合法的凭据引用。
func (c CredentialRef) IsVaultRef() bool {
	const prefix = "vault://"
	return len(c) >= len(prefix) && string(c[:len(prefix)]) == prefix
}

// Vault C20 凭据库端口。
type Vault interface {
	// Resolve 解析凭据引用为可用凭据；解析失败即鉴权失败。
	Resolve(ctx context.Context, ref CredentialRef) (string, error)
}

// AuditEvent 交给 C21 留痕的事件。
type AuditEvent struct {
	Action   string    `json:"action"` // chat | embed | failover | rejected
	TraceID  string    `json:"trace_id,omitempty"`
	AgentID  string    `json:"agent_id,omitempty"`
	Provider string    `json:"provider,omitempty"`
	Model    string    `json:"model,omitempty"`
	Result   string    `json:"result"`
	Detail   string    `json:"detail,omitempty"`
	At       time.Time `json:"at"`
}

// Auditor C21 留痕端口。
type Auditor func(ctx context.Context, ev AuditEvent)

// Gateway 是 C01 的对外契约。
type Gateway interface {
	// Chat 同步对话；内部按降级链做故障转移。
	Chat(ctx context.Context, req ChatRequest) (Completion, error)
	// ChatStream 流式对话。
	ChatStream(ctx context.Context, req ChatRequest, out func(StreamChunk) error) error
	// Embed 向量化。
	Embed(ctx context.Context, req EmbedRequest) (EmbedResult, error)
	// Health 三态健康检查；带 provider 参数时查单个厂商。
	Health(provider string) health.Report
}
