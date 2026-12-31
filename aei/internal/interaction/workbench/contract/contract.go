// Package contract 定义 **C15 工作台与门户**（Workbench & Portal）的接口契约。
//
// 契约来源：设计文档 5.18（组件契约卡）+ 4.4（一次请教的完整链路）+ 5.14（统一错误结构）。
//
// 口径：
//
//   - 职责：承载日常使用的 Web UI——发起请教、查看任务状态
//   - 接口：Ask(agentID, question) / GetTask(taskID)
//   - 材料上传、决策链查询、任务中止、任务列表已随 Lite 裁剪：
//     它们依赖的文档模块（旧C43）与列表页都不再保留，前端也不调用
//   - 错误码：WBP-401-001 未登录或会话过期／WBP-403-002 无权访问该 Agent
//     （被 C22 阻断）／WBP-404-003 Agent 或任务不存在／WBP-503-004 后端依赖
//     不可用（**须同时给出可自助恢复的指引**）
//   - 超时：交互请求阈值 5s
//   - 降级：后端不可用→展示明确错误与自助恢复指引，**绝不展示空白页或伪造
//     结果**；界面术语与文档一致；操作失败提示必须指明具体环节
//   - 指标：aei_portal_ask_total / aei_portal_error_total /
//     aei_portal_latency_ms
//   - 版本：契约 v1。**前端与 C16 共用同一套 API 契约，前端不享有任何额外
//     特权接口**
package contract

import (
	"context"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C15"

// Domain 错误码域。
const Domain = "WBP"

// 契约卡定义的错误码（四枚）。
var (
	// ErrUnauthenticated 未登录或会话过期。
	//
	// **主体是第一步判定**：后续所有判定都要用到「是谁」，主体都没有的时候
	// 讨论「他有没有权」没有意义，而讨论「这个 Agent 存不存在」更没有意义——
	// 后者会把存在性泄露给一个连身份都没有的调用方
	ErrUnauthenticated = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 1), "未登录或会话已过期").AsRetryable(false)

	// ErrForbidden 无权访问该 Agent（被 C22 阻断）。
	//
	// **与「不存在」分码**：无权是一个可以被修好的状态（找管理员要权限），
	// 不存在不是。合成一个 404 之后，用户会去找一个不存在的 Agent，
	// 而真正的问题是权限没开
	ErrForbidden = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "无权访问该 Agent").AsRetryable(false)

	// ErrNotFound Agent 或任务不存在。
	//
	// **排在授权之后**（见落地口径第 2 条）：判定的先后不是排版，
	// 排在前面的那条决定了「一个外人能打听到什么」
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "Agent 或任务不存在").AsRetryable(false)

	// ErrBackendUnavailable 后端依赖不可用。
	//
	// **必须同时给出可自助恢复的指引**（契约卡原文）：没有指引的 503
	// 在界面上就是一句「服务不可用」，而用户能做的事情（等一下重试、
	// 换个 Agent、联系管理员）一件事都没有被说出来。
	//
	// 指引写进 `Details["recovery"]`，且**必须经 C29 取词**——
	// 硬编码在代码里的中文提示，与「界面术语与文档一致」这条验收标准
	// 天然对不上：文档会改，代码里的那句不会
	ErrBackendUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "后端依赖不可用")
)

// 工程补充错误码。
//
// 为什么补：四枚契约码只覆盖了「界面上要显示哪一类结论」，而 C15 有一半的
// 职责是**把界面从后端故障里摘出来**——端口没装、要了流式却给不出流，
// 这些都不是业务结论而是**能不能给出结论**，逐项分开才点得名。
//
// 编号沿用完整版；已随 Lite 裁剪的错误码（9–13、16–19）不再定义。
var (
	// ErrBadRequest 请求非法（**逐项点名**：主体为空 / agent_id 为空 /
	// question 为空或超长 / task_id 为空 / locale 非法）。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 5), "请求非法").AsRetryable(false)

	// ErrStoreUnavailable 工作台存储不可用（任务台账读不出来）。
	ErrStoreUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 6), "工作台存储不可用")

	// ErrGatewayUnavailable 后端出口（C16）未装配。
	//
	// **fail-closed**：出口都没有的时候，发起一次请教只能得到一句
	// 「我不知道有没有发出去」——那正是「伪造结果」的入口。
	// 宁可明确报不可用，也不返回一个看起来排队中的任务
	ErrGatewayUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 7), "后端出口（C16）未装配").AsRetryable(false)

	// ErrRuntimeUnavailable 执行引擎（C17）不可用。
	ErrRuntimeUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 8), "执行引擎（C17）不可用")

	// ErrIsolatorUnavailable 实例与租户隔离器（C22）未装配。
	//
	// **fail-closed**：隔离判不了的时候放行，等于任何人可以看到任何 Agent
	ErrIsolatorUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 14), "实例与租户隔离器（C22）未装配").AsRetryable(false)

	// ErrAuthorizerUnavailable 授权服务（C26）未装配。
	//
	// **fail-closed**，理由与 旧C33 / 旧C59 / C14 一致：授权判不了的时候
	// 只有两个方向——放行或拒绝，而放行的代价是一次越权访问
	ErrAuthorizerUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 15), "授权服务（C26）未装配").AsRetryable(false)

	// ErrAgentNotConfigured 这个 Agent 的装配还不完整（节点缺必填配置 / 流程不成图），
	// 跑不起来——**不是「后端没响应」，重试一万次也一样**。
	//
	// 与 ErrBackendUnavailable 分码：那个是 503「稍后重试」，这个是 422「去补配置」。
	// 混成一枚，用户会在一个改配置才能解决的错误上等一个永远不会来的重试
	// （实测：界面上只剩一句 `RTM-422-002`，还配着「请稍后重试」的指引）。
	ErrAgentNotConfigured = errors.New(errors.NewCode(Domain, errors.Unprocessable, 20), "Agent 装配尚未完成，不能请教").AsRetryable(false)

	// ErrAgentModelMissing 这个 Agent 绑定的模型已经不在本机配置里。
	//
	// 与 ErrAgentNotConfigured 分码的理由是**救法不同**：那条说「去补配置」，
	// 指的可能是任意一个必填项；这一条只有一个原因——模型被从 `models.json`
	// 里删掉了，而实例的装配事实仍指着它。原来的实现把它归进「装配没配完」，
	// 于是提示让管理员「补齐配置」，可他打开配置页看到的是一切正常
	// （模型确实不在了，只是他不知道自己该把它加回来）。
	ErrAgentModelMissing = errors.New(errors.NewCode(Domain, errors.Unprocessable, 21), "Agent 绑定的模型已不在配置里，不能请教").AsRetryable(false)
)

// 契约卡声明的阈值与工程补充的规模上限。
const (
	// TimeoutInteractive 交互请求阈值（契约卡原文 5s）。
	TimeoutInteractive = 5 * time.Second

	// MaxQuestionLen 单条提问长度上限。
	MaxQuestionLen = 8192
)

// 指标名。
const (
	MetricAskTotal      = "aei_portal_ask_total"
	MetricErrorTotal    = "aei_portal_error_total"
	MetricLatencyMS     = "aei_portal_latency_ms"
	MetricRecoveryShown = "aei_portal_recovery_shown_total"
)

// ---------- 冻结枚举 ----------

// TaskState 任务状态（六值，与 C17 的 `RunState` 取值一致且冻结）。
//
// 为什么不直接复用 C17 的 `RunState` 类型：前端契约是给浏览器看的，
// 引擎内部改一次结构就让前端契约跟着变，等于把「界面显示什么」的决定权
// 交给了执行层。取值对齐由测试守住（`TaskStates()` 与 C17 逐值比对）。
type TaskState string

const (
	StateQueued    TaskState = "queued"
	StateRunning   TaskState = "running"
	StateSucceeded TaskState = "succeeded"
	StateFailed    TaskState = "failed"
	StateAborted   TaskState = "aborted"
	StatePaused    TaskState = "paused"
)

// TaskStates 返回全部冻结取值（顺序即冻结顺序）。
func TaskStates() []TaskState {
	return []TaskState{StateQueued, StateRunning, StateSucceeded, StateFailed, StateAborted, StatePaused}
}

// Valid 是否为合法取值。
func (s TaskState) Valid() bool {
	for _, v := range TaskStates() {
		if v == s {
			return true
		}
	}
	return false
}

// Terminal 是否为终态。
func (s TaskState) Terminal() bool {
	return s == StateSucceeded || s == StateFailed || s == StateAborted
}

// Surface 界面形态（二值）。
//
// 为什么要记：同一份错误在 Web 与 CLI 上的自助恢复指引不是同一句话——
// Web 上可以点「重试」，CLI 上是「重新执行上一条命令」。
// 指引经 C29 取词时按形态分键，这里给出分键的依据。
type Surface string

const (
	SurfaceWeb Surface = "web"
	SurfaceCLI Surface = "cli"
)

// Surfaces 返回全部冻结取值。
func Surfaces() []Surface {
	return []Surface{SurfaceWeb, SurfaceCLI}
}

// Valid 是否为合法取值。
func (s Surface) Valid() bool {
	for _, v := range Surfaces() {
		if v == s {
			return true
		}
	}
	return false
}

// ---------- 结构 ----------

// TaskHandle 一次请教的句柄（契约卡输出 Schema）。
type TaskHandle struct {
	TaskID    string    `json:"task_id"`
	AgentID   string    `json:"agent_id"`
	State     TaskState `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`
	// Error 终态为 failed / aborted 时的原因。
	Error string `json:"error,omitempty"`
	// FlowID / FlowRef / FlowSource 这次跑的是哪一份流程。
	FlowID     string `json:"flow_id,omitempty"`
	FlowRef    string `json:"flow_ref,omitempty"`
	FlowSource string `json:"flow_source,omitempty"`
	// Paused 挂起时的解释。
	Paused *PauseView `json:"paused,omitempty"`
	// Answer 这次请教的回答正文。界面主区域直接呈现；机器细节仍在折叠区。
	Answer string `json:"answer,omitempty"`
}

// PauseView 一次挂起的两个事实：停在哪个环节、从什么时候开始等。
//
// 为什么不是「暂停原因」一句话：原因是**环节的性质**，而那是界面语言，
// 该由前端按 i18n 说出来；后端只给事实，不给话术。
type PauseView struct {
	// Node 挂起节点（执行轨迹里状态为 paused 的那一个）。
	Node string `json:"node"`
	// Since 该节点开始等待的时刻。
	Since time.Time `json:"since"`
}

// TaskRecord 一次请教的完整台账记录（工程结构，不出现在契约卡输出 Schema 里）。
//
// 为什么台账要记 `Subject` 与 `TenantID`：查一次任务要先判「是不是你发起的」，
// 而判定只能拿台账里记的那一次发起者去比——**不能用请求里带的主体去顶**，
// 那等于让调用方自己声明自己是谁。
type TaskRecord struct {
	Task     TaskHandle `json:"task"`
	Subject  string     `json:"subject"`
	TenantID string     `json:"tenant_id"`
	// Question 原始提问。留它的理由是「回看」。
	Question  string    `json:"question"`
	TraceID   string    `json:"trace_id"`
	RunID     string    `json:"run_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// ---------- 请求 ----------

// AskRequest 发起一次请教。
type AskRequest struct {
	// Subject 发起者主体，必填。
	Subject string `json:"subject"`
	// AgentID 目标 Agent，必填。
	AgentID string `json:"agent_id"`
	// TenantID 租户，必填（隔离维度之一）。
	TenantID string `json:"tenant_id"`
	// Question 提问内容，必填。
	Question string `json:"question"`
	// TraceID 追踪标识（可空，缺省生成）。
	TraceID string `json:"trace_id,omitempty"`
	// Locale 界面语言。
	Locale string `json:"locale,omitempty"`
	// Surface 界面形态。
	Surface Surface `json:"surface,omitempty"`
}

// AskResult 发起请教的结果。
type AskResult struct {
	Task TaskHandle `json:"task"`
}

// GetTaskRequest 查一次任务的状态。
type GetTaskRequest struct {
	Subject  string  `json:"subject"`
	TaskID   string  `json:"task_id"`
	TenantID string  `json:"tenant_id"`
	Locale   string  `json:"locale,omitempty"`
	Surface  Surface `json:"surface,omitempty"`
}

// ---------- 端口 ----------

// Store 工作台台账（工程端口，生产替换点接 C23）。
type Store interface {
	// PutTask 写入（或覆盖）一条任务记录。
	PutTask(ctx context.Context, rec TaskRecord) error
	// GetTask 按任务标识读一条记录。
	GetTask(ctx context.Context, taskID string) (TaskRecord, bool, error)
}

// BackendRequest 后端调用请求。
//
// **形状对齐 C16**：`agent_id` / `input` 两个字段与 C16 的 `InvokeRequest`
// 同名同义，另加 `trace_id`（链路追踪）与 `tenant_id` / `subject`（隔离与授权的落点）。
type BackendRequest struct {
	AgentID  string `json:"agent_id"`
	Input    any    `json:"input"`
	TraceID  string `json:"trace_id"`
	TenantID string `json:"tenant_id"`
	Subject  string `json:"subject"`
}

// BackendResult 后端调用结果。
type BackendResult struct {
	RunID string    `json:"run_id"`
	State TaskState `json:"state"`
	Error string    `json:"error,omitempty"`
	// FlowID 本次实际跑的流程标识。
	FlowID string `json:"flow_id,omitempty"`
	// FlowRef 本次流程引用（`flow://<生成器版本>/<指纹>`）；开发态降级时为空。
	FlowRef string `json:"flow_ref,omitempty"`
	// FlowSource 流程来路：`spec`（按装配事实生成）或 `dev`（开发态显式降级）。
	FlowSource string `json:"flow_source,omitempty"`
	// Answer 本次执行的最终回答文本；由执行引擎的输出带出，不在此处生成。
	Answer string `json:"answer,omitempty"`
}

// BackendTrace 一次执行的轨迹（后端视角）。
type BackendTrace struct {
	RunID             string    `json:"run_id"`
	State             TaskState `json:"state"`
	Error             string    `json:"error,omitempty"`
	ConfigFingerprint string    `json:"config_fingerprint,omitempty"`
	// Node 状态为 paused 时的挂起节点。
	Node string `json:"node,omitempty"`
	// Since 该节点开始等待的时刻（同上）。
	Since time.Time `json:"since,omitempty"`
	// Answer 与 BackendResult.Answer 同源：状态刷新时一并带回。
	Answer string `json:"answer,omitempty"`
}

// Backend 后端出口（C16 的侧投影；C16 未落地前由开发态适配器落到 C17）。
//
// 为什么 C15 不直接依赖 C17：契约卡写的出口是 **C16 开放接口网关**——
// 「统一后端出口」这句话的意思是界面走的也是对外那一套，
// 而不是界面有一条内部捷径。开发态适配器只是把同一形状的调用落在 C17 上，
// **不新增字段、不绕过鉴权**（鉴权与隔离在 C15 侧已经做完）。
type Backend interface {
	// Invoke 发起一次执行。
	Invoke(ctx context.Context, req BackendRequest) (BackendResult, error)
	// Trace 查一次执行的结果。
	Trace(ctx context.Context, runID string) (BackendTrace, error)
	// Health 三态健康检查。
	Health() health.Report
}

// AgentRef 一个 Agent 的最小登记项（只含判定需要的三个字段）。
type AgentRef struct {
	AgentID  string `json:"agent_id"`
	TenantID string `json:"tenant_id"`
	OwnerID  string `json:"owner_id,omitempty"`
	// Status 生命周期状态（4.7 八态的字符串形式）。
	Status string `json:"status,omitempty"`
}

// Agents 查「这个 Agent 在不在、属于谁」（C14 的侧投影）。
//
// 装配层的落点是**延迟适配器**（只持 `*System`）：C14 与本组件同为 L5，
// 同层编译期不得互赖，由装配期抹平。
type Agents interface {
	// Exists 查一个 Agent；第二返回值 `ok=false` 表示不存在。
	//
	// **排在授权之后调用**（见落地口径第 2 条）。
	Exists(ctx context.Context, agentID string) (AgentRef, bool, error)
}

// Isolator 实例与租户隔离（C22）。
type Isolator interface {
	Scope(ctx context.Context, c iso.Context) (iso.TenantScope, error)
}

// Authorizer 授权（C26）。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// Localizer 取词（C29）。
//
// 为什么要有这个端口：契约卡的验收标准里写着「**界面术语与文档一致**」，
// 而唯一能让这句话成立的做法是文案不在代码里硬编码。
// 装配层未注入时**如实留空**（用键名兜底并告警），不因此让组件停摆——
// 真正该拒绝的是后端不可用，那才是「给不出结论」。
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
}

// Alerter 告警通道。
type Alerter interface {
	Alert(ctx context.Context, level string, message string)
}

// Service 是 C15 的对外契约（Lite：问答 + 任务查询）。
type Service interface {
	// Ask 发起一次请教。
	Ask(ctx context.Context, req AskRequest) (AskResult, error)
	// GetTask 查一次任务的状态。
	GetTask(ctx context.Context, req GetTaskRequest) (TaskHandle, error)
	// Health 三态健康检查。
	Health() health.Report
}
