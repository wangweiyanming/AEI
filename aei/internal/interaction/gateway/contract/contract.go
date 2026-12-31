// Package contract 定义 **C16 开放接口网关**（Open API & WebSocket Gateway）的接口契约。
//
// 契约来源：设计文档 5.18（组件契约卡）+ 4.5（把 Agent 嵌入既有业务流程）
// + 5.14（统一错误结构）。
//
//   - 职责：对外提供 REST / WebSocket / 回调能力——以系统对系统方式调用已创建的
//     Agent、接收执行回执与事件、把 Agent 嵌入既有业务流程
//   - 接口：`POST /v1/agents/{id}/invoke`；`GET /v1/tasks/{id}`；
//     WebSocket `/v1/stream`；Webhook 回调。同步调用 + 异步事件推送
//   - 错误码：OAG-401-001 鉴权失败（API Key 无效或过期）／OAG-403-002
//     该密钥无权调用此 Agent，或试图创建 Agent／OAG-429-003 超出调用配额
//     （限流）／OAG-503-004 上游执行引擎不可用
//   - 超时：同步调用阈值 30s（长任务转异步 + 回调）；回调投递重试 5 次
//     指数退避且带幂等键；WebSocket 心跳间隔 30s
//   - 降级：**鉴权失败一律拒绝，绝不降级为匿名访问**；
//     **不能用于创建另一个 Agent**（此类请求一律 `OAG-403-002`）；
//     回调可重放且幂等；限流触发时返回明确 `429`，绝不静默丢弃请求
//   - 指标：aei_apigw_invoke_total / aei_apigw_auth_fail_total /
//     aei_apigw_callback_retry_total / aei_apigw_latency_ms
//   - 版本：契约 v1
//
// # 本组件最重要的一条边界
//
// C16 是**统一的后端出口**：界面（C15）走的也是对外这一套，而不是界面有一条
// 内部捷径。这条边界决定了两件事——
//
//  1. **C16 不生成答案**。它不持有 C01 的位置，执行由 C17 承担；C16 负责的是
//     「谁能调、调了几次、结果送到哪儿」。没有生成能力就没有什么可以伪造，
//     这与 C15 那条「不持有任何生成答案的端口」是同一个道理
//  2. **C16 不是创建入口**。契约卡的 `OAG-403-002` 里点名了「或试图创建 Agent」
//     这一种情形——Agent 只能由对话式创建（C14）产生，网关上任何带创建形状
//     的请求一律拒绝，且**这一条判定排在所有业务判定之前**（见 `Validate`）
//
// # 与 C15 的形状关系
//
// C15 的 `Backend` 端口就是本组件的侧投影。为了让「统一后端出口」在类型层面成立，
// 本组件的任务状态**直接复用 C15 的 `TaskState` 类型**（`type ... =` 是别名不是
// 新类型）。另起一个 `GatewayTaskState` 之后，界面上的状态与网关返回的状态
// 就是两个枚举，而「一致」只剩下注释里的那句话在守。
package contract

import (
	"context"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
)

// Component 组件编号。
const Component = "C16"

// Domain 错误码域。
const Domain = "OAG"

// 契约卡定义的错误码（四枚）。
var (
	// ErrUnauthorized 鉴权失败（API Key 无效或过期）。
	//
	// **绝不降级为匿名访问**：契约卡把这一条写在降级要求的第一位。
	// 凭据判不了或判出来不合法时只有两个方向——放行或拒绝，
	// 而「放行」的等价物是「任何人都可以不凭身份调用别人的 Agent」。
	// 这里连「先用匿名跑一次再说」的口子都不留
	ErrUnauthorized = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 1), "鉴权失败：API Key 无效或已过期").AsRetryable(false)

	// ErrNotPermitted 该密钥无权调用此 Agent，或试图创建 Agent。
	//
	// **两种情形合成一码是契约卡原文的意思**：「这个密钥碰不到这个 Agent」
	// 与「这个密钥想用网关造一个 Agent」在网关上的处置完全相同——拒绝，
	// 且不透露目标存不存在。
	//
	// 后一条是红线（Agent 只能由对话式创建产生）：网关上**永远不存在**
	// 一个能产出新 Agent 的形状——没有入口、没有参数、也没有兜底分支
	ErrNotPermitted = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "该密钥无权调用此 Agent，或试图创建 Agent").AsRetryable(false)

	// ErrThrottled 超出调用配额（限流）。
	//
	// **限流是明确拒绝，不是丢弃**：契约卡点名「绝不静默丢弃请求」。
	// 静默丢弃的后果是调用方以为调用成功了，而这件事在系统里
	// 任何一处都查不到——它比返回 429 糟得多
	ErrThrottled = errors.New(errors.NewCode(Domain, errors.TooManyRequests, 3), "超出调用配额").AsRetryable(true)

	// ErrExecutorUnavailable 上游执行引擎（C17）不可用。
	//
	// **fail-closed**：C16 自己没有执行能力，引擎不在位时它编不出一个
	// 「看起来跑过了」的结果
	ErrExecutorUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "上游执行引擎（C17）不可用").AsRetryable(true)
)

// 工程补充错误码（十四枚）。
//
// 为什么补：四枚契约码只覆盖了「网关上要显示哪一类结论」，而 C16 有一半的职责
// 是把外部调用从**非法凭据与后端故障里摘出来**——凭据缺失、目标不存在、
// 端口未装配、回调送不出去，这些都不是业务结论而是
// **能不能给出结论**，逐项分开才点得名。
var (
	// ErrNoCredential 缺少 API Key（未提供凭据）。
	//
	// 与 `ErrUnauthorized` 分码：**没带凭据**与**带了但不对**是两件事——
	// 前者多半是调用方漏了头，后者可能是密钥轮换没跟上。
	// 合成一码之后，两种完全不同的排障路径会被同一句提示盖掉
	ErrNoCredential = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 5), "缺少 API Key").AsRetryable(false)

	// ErrBadRequest 请求非法（**逐项点名**：主体为空 / agent_id 为空 /
	// tenant_id 为空 / input 为空 / idempotency_key 为空 /
	// metadata 键数超限 / callback_url 超长 / locale 非法）。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 6), "请求非法").AsRetryable(false)

	// ErrAgentNotFound Agent 不存在。
	//
	// **与 `ErrNotPermitted` 分码，但只在对目标已有权时才报**（见 `Validate`）：
	// 无权的人一律拿 `ErrNotPermitted`，避免他靠遍历标识摸出「哪些 Agent 存在」
	ErrAgentNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 7), "Agent 不存在").AsRetryable(false)

	// ErrTaskNotFound 任务不存在。
	ErrTaskNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 8), "任务不存在").AsRetryable(false)

	// ErrInputInvalid 输入未通过校验（结构不合法或超过体积上限）。
	ErrInputInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 10), "输入未通过校验").AsRetryable(false)

	// ErrCallbackURLInvalid 回调地址非法。
	//
	// **三条判据（SSRF 红线）**：① 必须是 `http` 或 `https`；
	// ② 主机名不得是回环、链路本地、私网或本域保留段；
	// ③ 不得带凭据（userinfo）。三条都在**落库之前**判，
	// 落进去之后再判，那条记录已经是一张可以被用来打内网的票
	ErrCallbackURLInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 11), "回调地址非法").AsRetryable(false)

	// ErrSignatureInvalid 回调签名校验失败。
	//
	// **不因为「对端可能算错了」而放行**：签名是回调唯一的所有权证明，
	// 验签失败的回执一律不采信，且不回退到「没有签名也认」
	ErrSignatureInvalid = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 12), "回调签名校验失败").AsRetryable(false)

	// ErrAuthorizerUnavailable 授权服务（C26）未装配。
	//
	// **fail-closed**，理由与 旧C33 / C14 / C15 / 旧C49 一致：授权判不了的时候
	// 放行，等于任何人可以调任何 Agent
	ErrAuthorizerUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 13), "授权服务（C26）未装配").AsRetryable(false)

	// ErrIsolatorUnavailable 实例与租户隔离器（C22）未装配。
	//
	// **fail-closed**：隔离判不了的时候放行，等于跨租户调用敞开
	ErrIsolatorUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 14), "实例与租户隔离器（C22）未装配").AsRetryable(false)

	// ErrStoreUnavailable 任务／事件／订阅台账存储不可用。
	ErrStoreUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 16), "网关台账存储不可用").AsRetryable(false)

	// ErrDeliveryDead 回调投递彻底失败（重试预算耗尽）。
	//
	// **绝不静默丢弃**：预算耗尽的事件留在台账里，状态置 `dead`，
	// 走 error 级告警，等待人工或补投递。`Replay` 入口就是为这件事留的
	ErrDeliveryDead = errors.New(errors.NewCode(Domain, errors.Unavailable, 17), "回调投递彻底失败").AsRetryable(true)

	// ErrStreamUnavailable 流式通道（WebSocket）不可用。
	ErrStreamUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 18), "流式通道不可用").AsRetryable(true)

	// ErrAgentsUnavailable Agent 台账（C14）不可用，**确认不了目标是否存在**。
	//
	// 与 `ErrAgentNotFound` 分码：「查无此 Agent」与「查不了」是两件事。
	// 合成一码之后，台账抖一下就会让调用方以为自己的 Agent 被删了——
	// 而这正好会触发「重新建一个」的误操作
	ErrAgentsUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 19), "Agent 台账不可用").AsRetryable(true)
)

// 阈值与规模上限。
const (
	// TimeoutInvoke 同步调用阈值（契约卡原文 30s）。
	//
	// 超阈值转异步 + 回调，而不是继续挂住连接——挂住的连接在调用方看来
	// 与「请求丢了」没有区别，而回调至少把结果留了下来
	TimeoutInvoke = 30 * time.Second

	// HeartbeatInterval WebSocket 心跳间隔（契约卡原文 30s）。
	HeartbeatInterval = 30 * time.Second

	// MaxCallbackRetries 回调投递重试次数（契约卡原文 5 次）。
	MaxCallbackRetries = 5

	// CallbackBackoffBase 回调重试的退避基数（工程补充）。
	//
	// 指数退避：第 n 次等待 `base * 2^(n-1)`（0.5 / 1 / 2 / 4 / 8s）。
	// 契约卡只给了次数，没给节奏——不给节奏的话重试会挤在一起，
	// 而对端刚刚才拒绝过一次，挤在一起只会再撞一次
	CallbackBackoffBase = 500 * time.Millisecond

	// MaxInputBytes 单次调用的输入体积上限（工程补充）。
	MaxInputBytes = 1 << 20 // 1MiB

	// MaxMetadataKeys 元数据键数上限（工程补充）。
	MaxMetadataKeys = 32

	// MaxCallbackURLLen 回调地址长度上限（工程补充）。
	MaxCallbackURLLen = 2048

	// SignatureSkew 回调签名的时间戳容差（工程补充）。
	//
	// 超出容差即拒：时间戳存在的唯一目的是防重放，
	// 容差放宽到「反正差不多」等于没有时间戳
	SignatureSkew = 5 * time.Minute

	// EventTTL 事件台账保留期（工程补充）。
	EventTTL = 7 * 24 * time.Hour

	// MaxSubscriptions 单个 Agent 的订阅数上限（工程补充）。
	MaxSubscriptions = 16

	// QuotaWindow 配额统计窗口（工程补充）。
	QuotaWindow = time.Minute
	// DefaultQuotaPerWindow 单个密钥在每个窗口内的调用配额（工程补充）。
	//
	// 契约卡只说「超出调用配额（限流）」而没给数；取一个明确的缺省值
	// 是为了让「限流」这件事**真的会发生**——
	// 一个取不到的配额等于没有配额
	DefaultQuotaPerWindow = 60

	// TimeoutCallback 单次回调投递超时（工程补充）。
	TimeoutCallback = 5 * time.Second

	// DefaultListLimit 列表缺省条数。
	DefaultListLimit = 50
	// MaxListLimit 列表条数上限。
	MaxListLimit = 200
)

// 指标名（契约卡四枚 + 工程补充三枚）。
const (
	MetricInvokeTotal       = "aei_apigw_invoke_total"
	MetricAuthFailTotal     = "aei_apigw_auth_fail_total"
	MetricCallbackRetries   = "aei_apigw_callback_retry_total"
	MetricLatencyMS         = "aei_apigw_latency_ms"
	MetricThrottleTotal     = "aei_apigw_throttle_total"
	MetricDeliveryDeadTotal = "aei_apigw_callback_dead_total"
	MetricStreamTotal       = "aei_apigw_stream_total"
)

// ---------- 冻结枚举 ----------

// TaskState 任务状态（六值，与 C15 的 `TaskState` 是**同一个类型**）。
//
// 为什么是别名而不是另起一个：契约卡把 C16 定义为「**统一后端出口**」，
// 界面走的也是对外这一套。两边各持一个枚举之后，界面上的状态与网关返回的
// 状态就成了两个东西，而「一致」只剩下注释里的那句话在守。
// 取值与 C17 的 `RunState` 逐值对齐，由契约测试守住。
type TaskState = wbp.TaskState

// 任务状态取值（透出 C15 的冻结取值，方便调用方点名）。
const (
	StateQueued    = wbp.StateQueued
	StateRunning   = wbp.StateRunning
	StateSucceeded = wbp.StateSucceeded
	StateFailed    = wbp.StateFailed
	StateAborted   = wbp.StateAborted
	StatePaused    = wbp.StatePaused
)

// TaskStates 返回全部冻结取值（顺序即冻结顺序）。
func TaskStates() []TaskState { return wbp.TaskStates() }

// Transport 对外通道形态（三值，契约卡原文「REST / WebSocket / 回调」）。
type Transport string

const (
	// TransportREST 同步 REST 调用（`POST /v1/agents/{id}/invoke`）。
	TransportREST Transport = "rest"
	// TransportWebSocket WebSocket 流（`/v1/stream`）。
	TransportWebSocket Transport = "websocket"
	// TransportCallback Webhook 回调。
	TransportCallback Transport = "callback"
)

// Transports 返回全部冻结取值（顺序即契约卡列举顺序）。
func Transports() []Transport {
	return []Transport{TransportREST, TransportWebSocket, TransportCallback}
}

// Valid 是否为合法取值。
func (t Transport) Valid() bool {
	for _, v := range Transports() {
		if v == t {
			return true
		}
	}
	return false
}

// EventType 回调与流上推送的事件类型（六值，与 `TaskState` **逐值对应**）。
//
// 为什么一一对应而不另立一套：事件推送的是「任务状态变了」这一件事。
// 另立一套之后，「状态有六种」与「事件有六种」要靠两处同步维护，
// 而不同步的那天，某一种状态变化会没有事件，或者出现一个没有状态的事件。
//
// 取值带 `task.` 前缀是为了与系统级事件（审计、告警）区分开——
// 收件人需要一眼看出这条事件属于哪一次执行
type EventType string

const (
	// EventQueued 任务已受理。
	EventQueued EventType = "task.queued"
	// EventRunning 任务开始执行。
	EventRunning EventType = "task.running"
	// EventSucceeded 任务成功完成（带 `result`）。
	EventSucceeded EventType = "task.succeeded"
	// EventFailed 任务失败（带 `error`）。
	EventFailed EventType = "task.failed"
	// EventAborted 任务被中止（带 `reason`）。
	EventAborted EventType = "task.aborted"
	// EventPaused 任务挂起（等待人工或外部回执）。
	EventPaused EventType = "task.paused"
)

// EventTypes 返回全部冻结取值（顺序与 `TaskStates()` 一致）。
func EventTypes() []EventType {
	return []EventType{EventQueued, EventRunning, EventSucceeded, EventFailed, EventAborted, EventPaused}
}

// Valid 是否为合法取值。
func (t EventType) Valid() bool {
	for _, v := range EventTypes() {
		if v == t {
			return true
		}
	}
	return false
}

// EventTypeOfState 把一个任务状态映射成对应的事件类型。
//
// 非法状态返回 `EventQueued` 与 `false`——**不静默挑一个**：
// 状态枚举是冻结的，映射不到就说明上游给了一个不该出现的取值，
// 这个时候悄悄挑一个等于把一次数据错误埋进事件流
func EventTypeOfState(s TaskState) (EventType, bool) {
	switch s {
	case wbp.StateQueued:
		return EventQueued, true
	case wbp.StateRunning:
		return EventRunning, true
	case wbp.StateSucceeded:
		return EventSucceeded, true
	case wbp.StateFailed:
		return EventFailed, true
	case wbp.StateAborted:
		return EventAborted, true
	case wbp.StatePaused:
		return EventPaused, true
	}
	return EventQueued, false
}

// DeliveryState 回调投递状态（四值）。
type DeliveryState string

const (
	// DeliveryPending 待投递（或重试中）。
	DeliveryPending DeliveryState = "pending"
	// DeliveryDelivered 已送达（收到 2xx）。
	DeliveryDelivered DeliveryState = "delivered"
	// DeliveryFailed 本次失败，仍在重试预算内。
	DeliveryFailed DeliveryState = "failed"
	// DeliveryDead 预算耗尽，**留在台账里等人工**——绝不静默丢弃。
	DeliveryDead DeliveryState = "dead"
)

// DeliveryStates 返回全部冻结取值（顺序即生命周期顺序）。
func DeliveryStates() []DeliveryState {
	return []DeliveryState{DeliveryPending, DeliveryDelivered, DeliveryFailed, DeliveryDead}
}

// Valid 是否为合法取值。
func (s DeliveryState) Valid() bool {
	for _, v := range DeliveryStates() {
		if v == s {
			return true
		}
	}
	return false
}

// Terminal 是否终态（`delivered` 与 `dead`，都不可再自动重试）。
func (s DeliveryState) Terminal() bool {
	return s == DeliveryDelivered || s == DeliveryDead
}

// SubscriptionStatus 订阅状态（二值）。
type SubscriptionStatus string

const (
	// SubActive 生效中。
	SubActive SubscriptionStatus = "active"
	// SubRevoked 已吊销（不再投递，台账保留）。
	SubRevoked SubscriptionStatus = "revoked"
)

// SubscriptionStatuses 返回全部冻结取值。
func SubscriptionStatuses() []SubscriptionStatus {
	return []SubscriptionStatus{SubActive, SubRevoked}
}

// Valid 是否为合法取值。
func (s SubscriptionStatus) Valid() bool {
	for _, v := range SubscriptionStatuses() {
		if v == s {
			return true
		}
	}
	return false
}

// TaskRecord 一次任务的完整台账记录（工程结构，不出现在契约卡输出 Schema 里）。
//
// 为什么台账要记 `Subject` / `TenantID` / `APIKeyFP`：查一次任务要先判
// 「是不是你发起的」，而判定只能拿台账里记的那一次发起者去比——
// **不能用请求里带的主体去顶**，那等于让调用方自己声明自己是谁。
//
// 为什么记 `APIKeyFP` 而不记原文：**台账里不出现凭据原文**。
// 指纹足以回答「这两次调用是不是同一个密钥」，而它反推不出密钥
type TaskRecord struct {
	// TaskID 任务标识（= 执行层的 `run_id`）。
	TaskID string `json:"task_id"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id"`
	// Subject 发起主体（由凭据解析，台账为准）。
	Subject string `json:"subject"`
	// APIKeyFP 调用凭据指纹（不存原文）。
	APIKeyFP string `json:"api_key_fp,omitempty"`
	// State 当前状态。
	State TaskState `json:"state"`
	// Result 终态成功时的产出。
	Result any `json:"result,omitempty"`
	// Error 失败或中止时的原因。
	Error string `json:"error,omitempty"`
	// ConfigFingerprint 本次执行所依据的配置指纹。
	ConfigFingerprint string `json:"config_fingerprint,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id"`
	// CreatedAt 受理时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次状态变化时刻。
	UpdatedAt time.Time `json:"updated_at"`
	// ExpiresAt 台账保留到期时刻。
	ExpiresAt time.Time `json:"expires_at"`
}

// Expired 这条任务台账是否已过保留期。
func (r TaskRecord) Expired(now time.Time) bool { return now.After(r.ExpiresAt) }

// Terminal 这个任务状态是不是终态。
//
// 与 C17 的 `RunState.Terminal()` 同口径（succeeded / failed / aborted）。
// `paused` 不是终态——它是「等一个人或一个回执」，还能继续跑下去
func Terminal(s TaskState) bool {
	switch s {
	case wbp.StateSucceeded, wbp.StateFailed, wbp.StateAborted:
		return true
	}
	return false
}

// ---------- 结构 ----------

// InvokeResponse 一次调用的返回（契约卡
// `InvokeResponse{ task_id*, state*, result?, error? }`）。
//
// 四条口径：
//  1. **`task_id` 与执行层的 `run_id` 是同一个值**——C16 不新造一套任务标识，
//     否则「网关上的任务」与「引擎里的执行」要靠一张映射表去对，
//     而那张表迟早有对不上的时候
//  2. **`state` 直接透传执行层的状态**，不翻译、不合并（类型见 `TaskState`）
//  3. **`result` 与 `error` 不同时有值**：终态成功才有 `result`，
//     失败或中止才有 `error`
//  4. **`result` 空不是故障**：一次成功但没有产出物的执行，
//     与「执行还没结束」是两件事，后者由 `state` 表达
type InvokeResponse struct {
	// TaskID 任务标识（= 执行层的 `run_id`）。
	TaskID string `json:"task_id"`
	// State 当前状态。
	State TaskState `json:"state"`
	// Result 终态成功时的产出；失败或中止时为空。
	Result any `json:"result,omitempty"`
	// Error 失败或中止时的原因；成功时为空。
	Error string `json:"error,omitempty"`
	// FlowID / FlowRef / FlowSource 这次跑的是哪一份流程。
	//
	// **发起的那一刻就要说清楚**：`TaskView` 里的 `config_fingerprint` 要等到查的时候
	// 才答得准，而「跑的是装出来的那份还是开发态临时那份」在发起时就已经定了。
	// 三个入口（C15 / C16 / 旧C52）对同一个 Agent 必须给出同一个 `flow_id` 与同一个指纹
	FlowID     string `json:"flow_id,omitempty"`
	FlowRef    string `json:"flow_ref,omitempty"`
	FlowSource string `json:"flow_source,omitempty"`
}

// TaskView 一次任务的对外视图（契约卡 `GET /v1/tasks/{id}`）。
//
// 与 `InvokeResponse` 的关系：后者是「发起」的回执，前者是「查」的回执。
// 两者都带 `state`，但**只有 `TaskView` 带 `config_fingerprint`**——
// 「这次执行是按哪一份配置跑的」只有查的时候才答得准，
// 发起的那一刻配置还在生效的路上
type TaskView struct {
	// TaskID 任务标识。
	TaskID string `json:"task_id"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id"`
	// State 当前状态。
	State TaskState `json:"state"`
	// Result 终态成功时的产出。
	Result any `json:"result,omitempty"`
	// Error 失败或中止时的原因。
	Error string `json:"error,omitempty"`
	// ConfigFingerprint 本次执行所依据的配置指纹；执行层未给出时为空。
	//
	// 留它的理由是「事后对得上」：出事之后第一个问题永远是
	// 「当时那份配置是什么」，而这个信息只有指纹能锚定
	ConfigFingerprint string `json:"config_fingerprint,omitempty"`
	// TraceID 追踪标识（与决策链互查）。
	TraceID string `json:"trace_id"`
	// CreatedAt 受理时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次状态变化时刻。
	UpdatedAt time.Time `json:"updated_at"`
	// ExpiresAt 台账保留到期时刻（超过即可清理）。
	ExpiresAt time.Time `json:"expires_at"`
}

// EventEnvelope 回调与流上推送的信封（契约卡
// `EventEnvelope{ event_id*, type*, ts*, data*, signature* }`）。
//
// 三条口径：
//  1. **`signature` 必带**：契约卡把它标成 `signature*`。签名只在**出港那一
//     刻**算（`BuildEnvelope`），不在落库时算——落库时的签名会在密钥轮换
//     之后变成一张对不上的旧票
//  2. **`data` 随事件类型变**：成功事件带 `result`、失败事件带 `error`、
//     中止事件带 `reason`。信封本身不解释 `data`，解释权在事件类型
//  3. **`event_id` 即幂等键**：同一个 `event_id` 重复投递被幂等吸收，
//     这正是「回调可重放且幂等」的落点
type EventEnvelope struct {
	// EventID 事件标识（幂等键）。
	EventID string `json:"event_id"`
	// Type 事件类型。
	Type EventType `json:"type"`
	// Ts 事件发生时刻。
	Ts time.Time `json:"ts"`
	// Data 事件载荷（结构由事件类型决定）。
	Data any `json:"data"`
	// Signature HMAC-SHA256 签名（`X-AEI-Signature`）。
	Signature string `json:"signature"`
}

// EventRecord 一条事件的台账记录（工程结构，不出现在契约卡输出 Schema 里）。
//
// 为什么台账要记 `Attempts` 与 `LastError`：投递是异步的，
// 「送没送到」这件事只能从台账上读。不记的话，调用方说「没收到回调」
// 时系统里没有任何一处能证明送过几次、最后一次为什么失败
type EventRecord struct {
	// EventID 事件标识（幂等键）。
	EventID string `json:"event_id"`
	// TaskID 所属任务。
	TaskID string `json:"task_id"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id"`
	// Type 事件类型。
	Type EventType `json:"type"`
	// Data 事件载荷。
	Data any `json:"data"`
	// State 投递状态。
	State DeliveryState `json:"state"`
	// Attempts 已尝试次数。
	Attempts int `json:"attempts"`
	// LastError 最近一次失败原因。
	LastError string `json:"last_error,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id"`
	// CreatedAt 产生时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次投递尝试时刻。
	UpdatedAt time.Time `json:"updated_at"`
	// ExpiresAt 保留到期时刻。
	ExpiresAt time.Time `json:"expires_at"`
}

// Subscription 一个回调订阅（工程结构）。
//
// 为什么存 `SecretRef` 而不存密钥原文：**台账里不出现凭据原文**——
// 台账会被导出、会被打印、会被贴到工单里，而密钥一旦离开 C20 就再也收不回
type Subscription struct {
	// SubscriptionID 订阅标识。
	SubscriptionID string `json:"subscription_id"`
	// AgentID 订阅的目标 Agent。
	AgentID string `json:"agent_id"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id"`
	// CallbackURL 回调地址（**落库前已过三条判据**）。
	CallbackURL string `json:"callback_url"`
	// SecretRef 签名密钥引用（不存原文）。
	SecretRef string `json:"secret_ref"`
	// Events 订阅的事件类型；空表示全部。
	Events []EventType `json:"events,omitempty"`
	// Status 订阅状态。
	Status SubscriptionStatus `json:"status"`
	// CreatedAt 创建时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近变更时刻。
	UpdatedAt time.Time `json:"updated_at"`
}

// ---------- 请求 ----------

// InvokeRequest 发起一次调用（契约入口一，`POST /v1/agents/{id}/invoke`）。
//
// 契约卡原文：`InvokeRequest{ agent_id*, input*{}, idempotency_key*,
// callback_url?, metadata?{} }`。
//
// `api_key` 与 `subject` 是工程补充：`api_key` 是对外调用方的凭据
// （**必填**，契约卡的 Schema 里没有它，因为它走的是 HTTP 头而不是消息体）；
// `subject` 由 C26 从凭据解析出来，**调用方不得自行填写**。
type InvokeRequest struct {
	// APIKey 调用方凭据（**必填**）。
	//
	// 为什么必填而不是「缺省匿名」：契约卡把「鉴权失败一律拒绝，
	// 绝不降级为匿名访问」写在降级要求的第一位
	APIKey string `json:"api_key"`
	// Subject 凭据解析出的主体（**由 C26 回填，调用方填了也不认**）。
	//
	// 为什么留这个字段：内部调用（例如 C15 走统一出口）也需要一个主体来判
	// 隔离与授权。但**它不绕过鉴权**——它只在凭据已合法解析之后才被使用
	Subject string `json:"subject,omitempty"`
	// AgentID 目标 Agent（必填）。
	AgentID string `json:"agent_id"`
	// TenantID 租户（必填，隔离维度）。
	TenantID string `json:"tenant_id"`
	// Input 调用入参（必填，非空）。
	Input any `json:"input"`
	// CallbackURL 本次调用专属回调地址；为空时用订阅里的地址。
	//
	// **同样要过三条判据**（见 `ErrCallbackURLInvalid`）
	CallbackURL string `json:"callback_url,omitempty"`
	// Intent 调用方声明的意图（工程补充，可空）。
	//
	// **为什么要这一位**：契约卡把「或试图创建 Agent」写进了 `OAG-403-002`，
	// 而「试图创建」这件事必须能被**显式拦下**——不能靠「网关上恰好没有
	// 这个入口」去守。后者守的是「没人想到」，前者守的是「想到了也过不去」。
	//
	// 取值落在 `CreateIntents()` 里的一律 `ErrNotPermitted`（403）而不是
	// `ErrBadRequest`（400）：400 给人的暗示是「改一改参数就能成」，
	// 而这件事改多少次都不该成
	Intent string `json:"intent,omitempty"`
	// Metadata 调用方自带的元数据（工程补充，键数上限 `MaxMetadataKeys`）。
	//
	// **不落审计原文**：元数据是调用方的自由文本，
	// 审计只记指纹与条数，不记内容
	Metadata map[string]any `json:"metadata,omitempty"`
	// TraceID 追踪标识（可空，缺省生成）。
	TraceID string `json:"trace_id,omitempty"`
	// Locale 返回文案语言（错误提示经 C29 取词）。
	Locale string `json:"locale,omitempty"`
}

// GetTaskRequest 查一次任务（契约入口二，`GET /v1/tasks/{id}`）。
type GetTaskRequest struct {
	APIKey   string `json:"api_key"`
	Subject  string `json:"subject,omitempty"`
	TaskID   string `json:"task_id"`
	TenantID string `json:"tenant_id"`
	TraceID  string `json:"trace_id,omitempty"`
	Locale   string `json:"locale,omitempty"`
}

// StreamRequest 打开一条流（契约入口三，WebSocket `/v1/stream`）。
//
// 为什么形状里带 `TaskID` 而不是「开一条新执行」：流是**已经存在的那次执行**
// 的输出通道。让 `OpenStream` 顺手发起一次执行，等于给网关开一个绕过授权的
// 配额的后门
//
// `AgentID` 要带：隔离与授权都要落在「哪个 Agent」上，
// 而任务标识在网关这一侧还不知道属于谁
type StreamRequest struct {
	APIKey   string `json:"api_key"`
	Subject  string `json:"subject,omitempty"`
	AgentID  string `json:"agent_id"`
	TaskID   string `json:"task_id"`
	TenantID string `json:"tenant_id"`
	TraceID  string `json:"trace_id,omitempty"`
	Locale   string `json:"locale,omitempty"`
}

// StreamEndpoint 一条流的端点。
//
// 为什么与 C15 的 `StreamEndpoint` 同形：C15 的后端出口就是本组件，
// 端点是从网关流向界面的同一个对象。另起一个结构之后，
// 界面拿到的端点与网关给出的端点要靠一次字段级转换，
// 而转换就是「两份口径」的起点
type StreamEndpoint struct {
	// URL 端点地址。
	URL string `json:"url"`
	// ExpiresAt 端点失效时刻。
	ExpiresAt time.Time `json:"expires_at"`
	// HeartbeatMS 心跳间隔（毫秒）。
	HeartbeatMS int `json:"heartbeat_ms"`
}

// SubscribeRequest 注册一个回调订阅（工程入口）。
type SubscribeRequest struct {
	APIKey      string      `json:"api_key"`
	Subject     string      `json:"subject,omitempty"`
	AgentID     string      `json:"agent_id"`
	TenantID    string      `json:"tenant_id"`
	CallbackURL string      `json:"callback_url"`
	SecretRef   string      `json:"secret_ref"`
	Events      []EventType `json:"events,omitempty"`
	TraceID     string      `json:"trace_id,omitempty"`
	Locale      string      `json:"locale,omitempty"`
}

// UnsubscribeRequest 吊销一个回调订阅（工程入口）。
//
// **只吊销不删除**：台账保留，理由见 `SubscriptionStatus`。
// 删除之后，「这个地址曾经收过什么」就无从查起
type UnsubscribeRequest struct {
	APIKey         string `json:"api_key"`
	Subject        string `json:"subject,omitempty"`
	SubscriptionID string `json:"subscription_id"`
	TenantID       string `json:"tenant_id"`
	Reason         string `json:"reason"`
	TraceID        string `json:"trace_id,omitempty"`
	Locale         string `json:"locale,omitempty"`
}

// DeliverRequest 投递一条事件（工程入口，由事件产生侧驱动）。
//
// 为什么分开 `Deliver` 与 `Replay`：`Deliver` 是**第一次送**，
// 受重试预算约束；`Replay` 是**预算耗尽或人工要求之后的重送**，
// 会**重置**预算。合成一个入口之后，「这一条还能自动重试几次」
// 这件事就答不上来了
type DeliverRequest struct {
	EventID string `json:"event_id"`
	TraceID string `json:"trace_id,omitempty"`
}

// ReplayRequest 重放一条事件（工程入口，人工介入用）。
type ReplayRequest struct {
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
	TraceID string `json:"trace_id,omitempty"`
}

// DeliverResult 一次投递的结果。
type DeliverResult struct {
	// EventID 事件标识。
	EventID string `json:"event_id"`
	// State 投递后的状态。
	State DeliveryState `json:"state"`
	// Attempts 累计尝试次数。
	Attempts int `json:"attempts"`
	// Error 最近一次失败原因；送达时为空。
	Error string `json:"error,omitempty"`
}

// ListEventsRequest 列出事件（工程入口）。
type ListEventsRequest struct {
	APIKey   string        `json:"api_key"`
	Subject  string        `json:"subject,omitempty"`
	AgentID  string        `json:"agent_id,omitempty"`
	TaskID   string        `json:"task_id,omitempty"`
	TenantID string        `json:"tenant_id"`
	State    DeliveryState `json:"state,omitempty"`
	Limit    int           `json:"limit,omitempty"`
	Locale   string        `json:"locale,omitempty"`
}

// ListSubscriptionsRequest 列出订阅（工程入口）。
type ListSubscriptionsRequest struct {
	APIKey   string             `json:"api_key"`
	Subject  string             `json:"subject,omitempty"`
	AgentID  string             `json:"agent_id"`
	TenantID string             `json:"tenant_id"`
	Status   SubscriptionStatus `json:"status,omitempty"`
	Limit    int                `json:"limit,omitempty"`
	Locale   string             `json:"locale,omitempty"`
}

// ---------- 端口 ----------

// ExecutionRequest 交给执行层的一次调用请求（工程结构）。
//
// 与 `InvokeRequest` 的关系：前者是对外形状（带凭据、带回调地址），
// 后者是交给执行层的形状（只有「跑什么、跑给谁」）。
// **凭据不进执行层**——执行层不该知道调用方是谁的密钥
type ExecutionRequest struct {
	AgentID  string `json:"agent_id"`
	TenantID string `json:"tenant_id"`
	Subject  string `json:"subject"`
	Input    any    `json:"input"`
	TraceID  string `json:"trace_id,omitempty"`
}

// ExecutionResult 执行层返回的结果。
type ExecutionResult struct {
	TaskID string    `json:"task_id"`
	State  TaskState `json:"state"`
	Result any       `json:"result,omitempty"`
	Error  string    `json:"error,omitempty"`
	// FlowID / FlowRef / FlowSource 这次跑的是哪一份流程。
	//
	// 与 C15 的句柄同口径：三条运行入口对同一个 Agent 必须给出同一个
	// `flow_id` 与同一个指纹；开发态降级由 `flow_source=dev` 自报。
	// **只在本组件转述执行层给的结论**——网关不猜、不补默认值
	FlowID     string `json:"flow_id,omitempty"`
	FlowRef    string `json:"flow_ref,omitempty"`
	FlowSource string `json:"flow_source,omitempty"`
}

// ExecutionTrace 执行层返回的一次执行轨迹。
type ExecutionTrace struct {
	TaskID            string    `json:"task_id"`
	State             TaskState `json:"state"`
	Error             string    `json:"error,omitempty"`
	ConfigFingerprint string    `json:"config_fingerprint,omitempty"`
}

// Executor 执行引擎（C17 的侧投影）。
//
// 为什么收 `ExecutionRequest` 而不是 `rtm.RunRequest`：**C16 不编流程**。
// 「这个 Agent 该怎么跑」是配置（旧C37 / 旧C38）与装配（C14）的事；
// 网关自己拼一份 flow 去跑，跑出来的与真正生效的那份不是同一份——
// 这正是 C15 那条「不编流程」的道理，而网关更没有理由编。
// 执行层在装配期由适配器落到 C17（开发态沿用最小形状并如实报告）
type Executor interface {
	// InvokeAgent 执行某个 Agent 的一次调用。
	InvokeAgent(ctx context.Context, req ExecutionRequest) (ExecutionResult, error)
	// TraceTask 查一次执行的结果与所用配置指纹。
	TraceTask(ctx context.Context, taskID string) (ExecutionTrace, error)
	// AbortTask 中止一次执行。
	AbortTask(ctx context.Context, taskID, reason string) (ExecutionResult, error)
	// Health 三态健康检查。
	Health() health.Report
}

// Authorizer 身份与访问（C26）。
//
// 两个方法都要：`Authenticate` 把凭据换成主体（**主体只能由它给出**），
// `Authorize` 判这个主体能不能做这个动作。系统对系统调用 Agent 是
// `execute`，属四类必检操作之一——`operator` 一类泛化授权放行不了，
// 必须显式授权
type Authorizer interface {
	Authenticate(ctx context.Context, c iam.Credential) (iam.Session, error)
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// Isolator 实例与租户隔离（C22）。
type Isolator interface {
	Scope(ctx context.Context, c iso.Context) (iso.TenantScope, error)
}

// AgentRef Agent 台账里网关判得上的那几个字段。
type AgentRef struct {
	// AgentID Agent 标识。
	AgentID string `json:"agent_id"`
	// TenantID 所属租户。
	TenantID string `json:"tenant_id,omitempty"`
	// OwnerID 归属主体。
	OwnerID string `json:"owner_id,omitempty"`
	// Status 台账里的状态（只用于提示，不参与放行判定）。
	Status string `json:"status,omitempty"`
}

// Agents Agent 台账（C14）。
//
// 为什么要有这个端口：**网关不能对一个不存在的 Agent 返回成功**。
// 台账只有一份，在 C14 里；网关自己记一份之后，「Agent 已退役」要
// 两边同步，而不同步的那天，外部系统会一直调到一个已经不在的目标上，
// 而且每次都得到「成功了」。
//
// 为什么它是**软**端口（缺了只降级、不拒服务）：这不属于安全边界
// （那由鉴权与隔离守），而属于「能不能提前把话说准」。缺了它，
// 这一层退化成「不判存在」，结果由执行层给出——健康态会点名，
// 但不会因此把所有调用都拒掉。
type Agents interface {
	// Exists 这个 Agent 在不在。`(ref, true, nil)` 表示在。
	Exists(ctx context.Context, agentID string) (AgentRef, bool, error)
}

// Quota 配额计数（C24 缓存与会话存储的侧投影，只取自增这一个行为）。
//
// 为什么不把限流做成组件内部计数器：**计数必须跨实例**。
// 进程内的计数在多副本部署下等于把配额翻了 N 倍，
// 而限流要防的恰恰是「同一个密钥短时间内的海量调用」
type Quota interface {
	Incr(ctx context.Context, req cachecontract.IncrRequest) (cachecontract.IncrResult, error)
}

// Secrets 凭据解析（C20 的侧投影）。
//
// 为什么要有这个端口：回调签名要用到密钥，而**密钥原文不得离开 C20**。
// 这里只取「把引用换成明文用于签名」，取完即用，不落任何结构
type Secrets interface {
	Resolve(ctx context.Context, ref string) ([]byte, error)
}

// Store 网关台账（工程端口，生产替换点接 C23）。
type Store interface {
	// PutTask 写入（或覆盖）一条任务台账。
	PutTask(ctx context.Context, rec TaskRecord) error
	// GetTask 按任务标识读一条台账。
	GetTask(ctx context.Context, taskID string) (TaskRecord, bool, error)
	// ListTasks 列出任务台账（按创建时间倒序）。
	ListTasks(ctx context.Context, req ListEventsRequest) ([]TaskRecord, error)

	// PutEvent 写入（或覆盖）一条事件台账。
	PutEvent(ctx context.Context, rec EventRecord) error
	// GetEvent 按事件标识读一条台账。
	GetEvent(ctx context.Context, eventID string) (EventRecord, bool, error)
	// ListEvents 列出事件台账（按创建时间倒序）。
	ListEvents(ctx context.Context, req ListEventsRequest) ([]EventRecord, error)

	// PutSubscription 写入（或覆盖）一条订阅台账。
	PutSubscription(ctx context.Context, rec Subscription) error
	// GetSubscription 按订阅标识读一条台账。
	GetSubscription(ctx context.Context, subID string) (Subscription, bool, error)
	// ListSubscriptions 列出订阅台账（按创建时间倒序）。
	ListSubscriptions(ctx context.Context, req ListSubscriptionsRequest) ([]Subscription, error)

	// FindSubByCallback 按 Agent + 回调地址查一条订阅（**同一地址不重复登记**）。
	FindSubByCallback(ctx context.Context, agentID, callbackURL string) (Subscription, bool, error)

	// DropEvent 删除一条事件台账（**只由保留期清理调用**）。
	DropEvent(ctx context.Context, eventID string) error
}

// Localizer 取词（C29）。
//
// 与 旧C49 同口径：**不分界面形态**。C16 的错误提示经它取词——
// 「界面术语与文档一致」这条验收标准唯一能成立的做法就是文案不硬编码
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
}

// Auditor 审计（C21）。
//
// 为什么 C16 自己要落审计：网关是**外部系统的入口**，
// 「谁从外面调了哪个 Agent、被拒了没有」这件事 C17 看不到
// （被拒的请求根本没进执行层）
type Auditor interface {
	Emit(ctx context.Context, ev auditcontract.Event) error
}

// Alerter 告警通道。
type Alerter interface {
	Alert(ctx context.Context, level string, message string)
}

// Streamer 流式通道（工程端口，开发态留空并如实报告不支持）。
//
// 为什么单独一个端口：流是**传输形态**而不是执行能力。把流塞进 `Executor`
// 之后，换一个不带流的执行实现就得把流一起换掉——而这两件事本无关系
type Streamer interface {
	// StreamCapable 这个部署支不支持流式。
	//
	// **能力属性，与某一次任务无关**，因此在发起之前就被问一次。
	// 这是「要了流就必须给得出」这条能成立的前提
	StreamCapable() bool
	// Open 打开某一次任务的流端点。
	Open(ctx context.Context, taskID string) (StreamEndpoint, error)
}

// Dispatcher 回调投递出口（工程端口）。
//
// 为什么单独一个端口而不把 HTTP 直接写进实现：投递是**唯一的外部副作用**，
// 抽成端口之后才能在测试里注入「这一条送不通」而不必真的起一个坏服务
type Dispatcher interface {
	// Send 送一次；`ok=false` 表示没送到（可重试）。
	Send(ctx context.Context, req DispatchRequest) (DispatchOutcome, error)
}

// DispatchRequest 一次回调投递请求。
type DispatchRequest struct {
	// URL 目标地址（**已过三条判据**）。
	URL string `json:"url"`
	// Envelope 信封（含签名）。
	Envelope EventEnvelope `json:"envelope"`
	// SecretRef 签名密钥引用。
	SecretRef string `json:"secret_ref"`
	// Timeout 单次超时。
	Timeout time.Duration `json:"timeout,omitempty"`
}

// DispatchOutcome 一次投递的结果。
type DispatchOutcome struct {
	// OK 是否收到 2xx。
	OK bool `json:"ok"`
	// Status 对端返回码；没连上时为空串。
	Status string `json:"status,omitempty"`
	// Error 失败原因；送达时为空。
	Error string `json:"error,omitempty"`
	// Retryable 这次失败值不值得重试。
	Retryable bool `json:"retryable"`
}

// Service 是 C16 的对外契约。
type Service interface {
	// Invoke 发起一次调用（契约入口一，`POST /v1/agents/{id}/invoke`）。
	//
	// 判定顺序固定：**凭据存在 → 凭据合法（C26，fail-closed）
	// → 隔离（C22，fail-closed）→ 授权（C26，`execute`，fail-closed）
	// → 请求校验 → 配额 → 目标存在（C14）→ 交执行层 → 落台账 → 审计**。
	//
	// 最容易写反的一条：**授权排在交执行层之前**（无权的人不该拿到一个
	// 已经跑起来的执行）。Lite 已删除 旧C34 幂等与补偿器，同键不再重放
	Invoke(ctx context.Context, req InvokeRequest) (InvokeResponse, error)

	// GetTask 查一次任务（契约入口二，`GET /v1/tasks/{id}`）。
	//
	// **无权的人一律拿 `ErrNotPermitted` 而不是 `ErrTaskNotFound`**——
	// 否则他可以靠遍历任务标识摸出系统里在跑些什么
	GetTask(ctx context.Context, req GetTaskRequest) (TaskView, error)

	// OpenStream 打开一条流（契约入口三，WebSocket `/v1/stream`）。
	//
	// **要了流就必须给得出**：不支持的时候报 `ErrStreamUnavailable`，
	// 而不是给一个连不上的假端点——假端点在调用方那里就是一个
	// 永远没有数据的连接
	OpenStream(ctx context.Context, req StreamRequest) (StreamEndpoint, error)

	// Subscribe 注册一个回调订阅（工程入口）。
	//
	// **回调地址在落库之前就要过三条判据**（见 `ErrCallbackURLInvalid`）：
	// 落进去之后再判，那条记录已经是一张可以被用来打内网的票
	Subscribe(ctx context.Context, req SubscribeRequest) (Subscription, error)

	// Unsubscribe 吊销一个回调订阅（工程入口，**只吊销不删除**）。
	Unsubscribe(ctx context.Context, req UnsubscribeRequest) (Subscription, error)

	// Deliver 投递一条事件（工程入口，第一次送；预算耗尽即置 `dead` 并告警）。
	Deliver(ctx context.Context, req DeliverRequest) (DeliverResult, error)

	// Replay 重放一条事件（工程入口，**重置**重试预算，人工介入用）。
	Replay(ctx context.Context, req ReplayRequest) (DeliverResult, error)

	// ListEvents 列出事件台账（工程入口）。
	ListEvents(ctx context.Context, req ListEventsRequest) ([]EventRecord, error)

	// ListSubscriptions 列出订阅台账（工程入口）。
	ListSubscriptions(ctx context.Context, req ListSubscriptionsRequest) ([]Subscription, error)

	// Health 三态健康检查。
	Health() health.Report
}
