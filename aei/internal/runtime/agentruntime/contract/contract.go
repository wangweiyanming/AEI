// Package contract 定义 C17 智能体执行引擎（Agent Runtime）的对外契约（Lite 版）。
//
// Lite 只有 LLM 与 Expertise 两个模块，流程恒为两个节点：
// C07（专家技能检索）→ C01（通用大模型生成）。被删除的 tool / skill / validate /
// dispatch / branch / parallel 节点类型及其端口随之移除，引擎只保留
// `llm` 与 `expertise` 两类节点。
package contract

import (
	"context"
	"time"

	mgrc "github.com/aei/aei/internal/expertise/manager/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	gw "github.com/aei/aei/internal/llm/gateway/contract"
	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C17"

// Domain 错误码域。
const Domain = "RTM"

// 重试口径与规模上限。
const (
	// MaxRetries 节点级重试次数。
	MaxRetries = 3
	// RetryBackoff 指数退避的基数。
	RetryBackoff = 200 * time.Millisecond
	// MaxNodes 单个流程的节点数上限。
	MaxNodes = 256
	// MaxEdges 单个流程的边数上限。
	MaxEdges = 1024
	// MaxNodeIDLen 节点标识长度上限（字节）。
	MaxNodeIDLen = 64
	// MaxFlowIDLen 流程标识长度上限（字节）。
	MaxFlowIDLen = 128
	// MaxRunIDLen 运行标识长度上限（字节）。
	MaxRunIDLen = 128
	// MaxSteps 单次 run 保留的轨迹步数上限。
	MaxSteps = 512
	// MaxCheckpoints 保留的 checkpoint 条数。
	MaxCheckpoints = 16
	// MaxConfigKeys 单个节点 config 的键数上限。
	MaxConfigKeys = 64
	// MaxSnapshotsPerRun 单个 run 保留的执行快照份数上限。
	MaxSnapshotsPerRun = 64
	// DefaultSnapshotRuns 默认保留最近多少次执行的快照。
	DefaultSnapshotRuns = 8
)

// 契约指标名。
const (
	MetricRunTotal        = "aei_runtime_run_total"
	MetricNodeFailTotal   = "aei_runtime_node_fail_total"
	MetricDurationMS      = "aei_runtime_duration_ms"
	MetricCheckpointTotal = "aei_runtime_checkpoint_total"
	// MetricActiveRuns 未到终态的 run 数。
	MetricActiveRuns = "aei_runtime_active_runs"
	// MetricSnapshotTotal 执行快照的份数。
	MetricSnapshotTotal = "aei_runtime_snapshot_total"
	// MetricReplayTotal 回放次数。
	MetricReplayTotal = "aei_runtime_replay_total"
)

// 错误码。
var (
	// ErrBadFlow 流程定义非法（节点或边不成图）。
	ErrBadFlow = errors.New(errors.NewCode(Domain, errors.BadRequest, 1),
		"流程定义非法")
	// ErrNodeConfig 节点配置缺必填项。
	ErrNodeConfig = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2),
		"节点配置缺必填项")
	// ErrConcurrent 同一 run 已在执行（并发冲突）。
	ErrConcurrent = errors.New(errors.NewCode(Domain, errors.Conflict, 3),
		"同一 run 已在执行")
	// ErrDependency 依赖组件不可用（C01 / C07 等）。
	ErrDependency = errors.New(errors.NewCode(Domain, errors.Unavailable, 4),
		"依赖组件不可用")
	// ErrRejected 节点被内容安全过滤判定拦下。
	ErrRejected = errors.New(errors.NewCode(Domain, errors.Unprocessable, 7),
		"流程被安全过滤判定拦下")
	// ErrBadState 当前状态不允许该操作。
	ErrBadState = errors.New(errors.NewCode(Domain, errors.Conflict, 6),
		"当前状态不允许该操作")
	// ErrRunNotFound 运行不存在。
	ErrRunNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 5),
		"运行不存在")
	// ErrReplayMismatch 回放与决策链对不上。
	ErrReplayMismatch = errors.New(errors.NewCode(Domain, errors.Conflict, 11),
		"回放与决策链不一致").AsRetryable(false)
	// ErrSnapshotNotFound 执行快照不存在。
	ErrSnapshotNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 9),
		"执行快照不存在").AsRetryable(false)
	// ErrSnapshotBad 执行快照内容不合法。
	ErrSnapshotBad = errors.New(errors.NewCode(Domain, errors.Unprocessable, 10),
		"执行快照内容不合法").AsRetryable(false)
)

// ---------- 冻结的枚举 ----------

// NodeType 节点类型——Lite 只保留两类。
type NodeType string

// Lite 的两类节点。
const (
	// NodeLLM 调通用大模型（C01）。
	NodeLLM NodeType = "llm"
	// NodeExpertise 检索专业技能包的经验条目（C07）。
	NodeExpertise NodeType = "expertise"
)

// IsValidNodeType 节点类型校验。
func IsValidNodeType(t NodeType) bool {
	switch t {
	case NodeLLM, NodeExpertise:
		return true
	}
	return false
}

// RequiredKeys 这一类节点的 config 必填键（**缺失即 `RTM-422-002`**）。
func (t NodeType) RequiredKeys() []string {
	switch t {
	case NodeLLM:
		return []string{"model_ref"}
	case NodeExpertise:
		return []string{"package_ref"}
	}
	return nil
}

// External 该类型是否会产生外部副作用（Lite 两类节点都不产生）。
func (t NodeType) External() bool { return false }

// When 边的触发条件。
type When string

// 边触发条件取值。
const (
	// WhenAlways 无条件。
	WhenAlways When = "always"
	// WhenPassed 上一节点通过。
	WhenPassed When = "passed"
	// WhenFailed 上一节点未通过。
	WhenFailed When = "failed"
	// WhenOnError 上一节点出错。
	WhenOnError When = "on_error"
)

// IsValidWhen 触发条件校验。
func IsValidWhen(w When) bool {
	switch w {
	case WhenAlways, WhenPassed, WhenFailed, WhenOnError:
		return true
	}
	return false
}

// ---------- 运行态 ----------

// RunState 一次 run 的状态——6 态。
type RunState string

// 冻结的 6 个状态。
const (
	// StateQueued 已受理，等待调度。
	StateQueued RunState = "queued"
	// StateRunning 正在执行某个节点。
	StateRunning RunState = "running"
	// StatePaused 挂起。
	StatePaused RunState = "paused"
	// StateSucceeded 全部节点完成。
	StateSucceeded RunState = "succeeded"
	// StateFailed 节点失败且无可用分支。
	StateFailed RunState = "failed"
	// StateAborted 被用户或管理员中止。
	StateAborted RunState = "aborted"
)

// IsValidRunState 状态校验。
func IsValidRunState(s RunState) bool {
	switch s {
	case StateQueued, StateRunning, StatePaused, StateSucceeded, StateFailed, StateAborted:
		return true
	}
	return false
}

// Terminal 是否终态（终态不可再转换）。
func (s RunState) Terminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateAborted:
		return true
	}
	return false
}

// StepStatus 一个节点在本次 run 里的落点。
type StepStatus string

// 节点落点。
const (
	// StepPassed 通过。
	StepPassed StepStatus = "passed"
	// StepFailed 失败或未通过。
	StepFailed StepStatus = "failed"
	// StepPaused 挂起。
	StepPaused StepStatus = "paused"
	// StepSkipped 被跳过。
	StepSkipped StepStatus = "skipped"
)

// IsValidStepStatus 落点校验。
func IsValidStepStatus(s StepStatus) bool {
	switch s {
	case StepPassed, StepFailed, StepPaused, StepSkipped:
		return true
	}
	return false
}

// ---------- 流程定义 ----------

// Node 一个流程节点。
type Node struct {
	// ID 节点标识，必填且流程内唯一。
	ID string `json:"id"`
	// Type 节点类型，必填且必须是 llm / expertise 之一。
	Type NodeType `json:"type"`
	// Config 节点配置；必填项由类型决定（见 `NodeType.RequiredKeys`）。
	Config map[string]any `json:"config"`
	// Retry 该节点的重试次数上限；nil 取 `MaxRetries`。
	Retry *int `json:"retry,omitempty"`
	// TimeoutMS 该节点的阈值（毫秒）；0 表示沿用被调组件自身的契约超时。
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
}

// Edge 一条有向边。
type Edge struct {
	// From 起点节点，必须在 `nodes` 中。
	From string `json:"from"`
	// To 终点节点，必须在 `nodes` 中。
	To string `json:"to"`
	// When 触发条件；为空按 `always` 处理。
	When When `json:"when,omitempty"`
}

// WhenOrDefault 触发条件；未声明按 `always` 处理。
func (e Edge) WhenOrDefault() When {
	if e.When == "" {
		return WhenAlways
	}
	return e.When
}

// Timeout 流程级超时口径。
type Timeout struct {
	// TotalMS 流程总阈值（毫秒）；0 表示不设总阈值。
	TotalMS int64 `json:"total_ms,omitempty"`
	// NodeDefaultMS 节点默认阈值（毫秒）；0 表示沿用被调组件自身的契约超时。
	NodeDefaultMS int64 `json:"node_default_ms,omitempty"`
}

// Flow 一次执行的流程定义。
type Flow struct {
	// ID 流程标识，必填。
	ID string `json:"flow_id"`
	// Version 流程版本；为空按 "1.0" 处理。
	Version string `json:"version,omitempty"`
	// Nodes 节点清单，必填且非空。
	Nodes []Node `json:"nodes"`
	// Edges 边清单；必须构成有向无环图且端点都在 `nodes` 中。
	Edges []Edge `json:"edges"`
	// Timeout 超时口径；可选。
	Timeout Timeout `json:"timeout,omitempty"`
}

// VersionOrDefault 流程版本；未声明按 "1.0" 处理。
func (f Flow) VersionOrDefault() string {
	if f.Version == "" {
		return "1.0"
	}
	return f.Version
}

// ---------- 输入与输出 ----------

// Input 一次执行的入口数据。
type Input struct {
	// TaskID 任务标识，必填。
	TaskID string `json:"task_id"`
	// Payload 载荷内容（结构由流程决定）。
	Payload any `json:"payload"`
	// TraceID 追踪标识，必填（轨迹与决策链靠它互查）。
	TraceID string `json:"trace_id"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// RunRequest 启动一次执行。
type RunRequest struct {
	// RunID 运行标识；为空则生成 UUIDv7。
	RunID string `json:"run_id,omitempty"`
	// Flow 流程定义，必填。
	Flow Flow `json:"flow"`
	// Input 入口数据，必填。
	Input Input `json:"input"`
	// SnapshotAfter 在这些节点跑完之后各落一份执行快照。
	SnapshotAfter []string `json:"snapshot_after,omitempty"`
}

// ResumeRequest 从 checkpoint 续跑。
type ResumeRequest struct {
	// RunID 运行标识，必填。
	RunID string `json:"run_id"`
	// FromCheckpoint 是否自最近 checkpoint 继续。
	FromCheckpoint bool `json:"from_checkpoint,omitempty"`
}

// AbortRequest 中止一次执行。
type AbortRequest struct {
	// RunID 运行标识，必填。
	RunID string `json:"run_id"`
	// Reason 中止原因，必填。
	Reason string `json:"reason"`
}

// RunHandle 一次执行的句柄。
type RunHandle struct {
	// RunID 运行标识。
	RunID string `json:"run_id"`
	// State 当前状态。
	State RunState `json:"state"`
	// CurrentNode 当前（或最后）节点；queued 时为空。
	CurrentNode string `json:"current_node,omitempty"`
	// Error 终态为 failed / aborted 时的原因。
	Error string `json:"error,omitempty"`
	// Answer 本次执行的最终回答文本（从引用环境的最后一个成功节点取）。
	// 未产出或失败时为空；不猜、不拿错误信息顶替。
	Answer string `json:"answer,omitempty"`
}

// Step 一条执行轨迹。
type Step struct {
	// NodeID 节点标识。
	NodeID string `json:"node_id"`
	// Seq 序号（从 1 开始，按执行顺序）。
	Seq int `json:"seq"`
	// StartedAt 开始时刻。
	StartedAt time.Time `json:"started_at"`
	// EndedAt 结束时刻；skipped 时与 StartedAt 相同。
	EndedAt time.Time `json:"ended_at"`
	// Status 落点。
	Status StepStatus `json:"status"`
	// Attempts 实际尝试次数。
	Attempts int `json:"attempts"`
	// IORefs 输入输出的引用。
	IORefs []string `json:"io_refs,omitempty"`
	// Error 失败原因；仅 failed 时有值。
	Error string `json:"error,omitempty"`
}

// Checkpoint 一个续跑点。
type Checkpoint struct {
	// NodeID 已完成节点。
	NodeID string `json:"node_id"`
	// Seq 该节点在轨迹里的序号。
	Seq int `json:"seq"`
	// Status 该节点的落点。
	Status StepStatus `json:"status"`
	// At 落点时刻。
	At time.Time `json:"at"`
	// Ref checkpoint 存储的引用（C24 的键）。
	Ref string `json:"ref"`
}

// RunTrace 一次执行的完整轨迹。
type RunTrace struct {
	// RunID 运行标识。
	RunID string `json:"run_id"`
	// State 当前状态。
	State RunState `json:"state"`
	// Steps 逐节点轨迹，按执行顺序。
	Steps []Step `json:"steps"`
	// Checkpoints 续跑点，按时间升序。
	Checkpoints []Checkpoint `json:"checkpoints"`
	// Answer 本次执行的最终回答文本；与 RunHandle.Answer 同源。
	Answer string `json:"answer,omitempty"`
}

// ---------- 端口 ----------

// Gateway 模型网关（C01 侧投影）。
type Gateway interface {
	Chat(ctx context.Context, req gw.ChatRequest) (gw.Completion, error)
}

// Expertise 专业技能包检索（C07 侧投影）。
type Expertise interface {
	Match(ctx context.Context, req mgrc.MatchRequest) ([]mgrc.Entry, error)
}

// SafetyFilter 内容安全过滤器（C06 侧投影，安全强制：未装配即不得调用模型）。
type SafetyFilter interface {
	Filter(ctx context.Context, req saf.FilterRequest) (saf.FilterResult, error)
}

// Checkpoints 续跑点存储（C24 侧投影）。
type Checkpoints interface {
	// Save 写入（覆盖）该 run 的最近续跑点。
	Save(ctx context.Context, runID string, cp Checkpoint) error
	// Load 读回该 run 的最近续跑点；第二个返回值为 false 表示没有。
	Load(ctx context.Context, runID string) (Checkpoint, bool, error)
	// Delete 清理该 run 的续跑点（终态之后调用）。
	Delete(ctx context.Context, runID string) error
}

// ChainSink 决策链（C19 侧投影）。可为 nil（不落链）。
type ChainSink interface {
	Record(ctx context.Context, ev dc.DecisionEvent) (string, error)
}

// Alerter 告警通道。可为 nil。
type Alerter interface {
	Alert(ctx context.Context, level string, message string)
}

// ---------- 对外契约 ----------

// Runtime 是 C17 的对外契约。
type Runtime interface {
	// Run 启动一次执行。
	Run(ctx context.Context, req RunRequest) (RunHandle, error)
	// Resume 自最近 checkpoint 续跑，不重跑已完成节点。
	Resume(ctx context.Context, req ResumeRequest) (RunHandle, error)
	// Abort 中止一次执行。
	Abort(ctx context.Context, req AbortRequest) (RunHandle, error)
	// Trace 查一次执行的完整轨迹。
	Trace(ctx context.Context, runID string) (RunTrace, error)
	// Capture 截一份执行中的快照（只读）。
	Capture(ctx context.Context, req CaptureRequest) (ExecutionSnapshot, error)
	// GetExecutionSnapshot 按标识读回一份执行快照。
	GetExecutionSnapshot(ctx context.Context, snapshotID string) (ExecutionSnapshot, error)
	// Replay 由快照重建轨迹并与决策链逐条核对。
	Replay(ctx context.Context, req ReplayRequest) (ReplayResult, error)
	// Health 三态健康检查。
	Health() health.Report
}
