// Package contract 定义 **C14 Agent 创建代理**（Agent Creator）的接口契约。
//
// 本组件只服务「大语言模型 LLM + 专家技能
// Expertise」两个模块的对话式创建——三个必填槽位（scenario / materials /
// output）、无通道选择、无复杂度判定、无幂等重放、无试跑门禁、无导入落地。
//
//   - 职责：系统内置的 AI 对话入口，承接**唯一的对话式创建方式**——提问引导、
//     澄清收敛、自动完成装配（模块、组件、流程），并生成 Agent 实例
//   - 接口：Start(session) / Answer(sessionID, utterance) / Commit(sessionID, confirm) /
//     Transit(agentID, to, reason)
//   - 错误码：CRE-400-001 意图无法收敛／CRE-422-002 必填业务信息缺失
//     （返回缺失清单）／CRE-403-003 请求以编程方式创建／CRE-503-004 装配依赖组件
//     不可用／CRE-409-005 非法状态转换（回带当前状态与允许的目标状态）
//   - 超时：单轮对话 15s（含模型调用），重试 1 次；Commit 不自动重试
//   - 降级：装配任一步失败即中止创建并**保留会话可续**，绝不产出半成品 Agent；
//     **不提供、也不对外暴露任何编程式创建接口**（此类请求一律 CRE-403-003）；
//     每一步对话留下可回溯的装配记录；用户未确认不落实例
//   - 指标：aei_creator_session_total / aei_creator_commit_total /
//     aei_creator_abandon_total / aei_creator_time_to_agent_ms
//   - 版本：契约 v1；生命周期八态枚举与 4.7 一致且冻结；「先选模块及顺序、再选组件」
//     的装配顺序冻结，`modules_order` 字段不得移除
package contract

import (
	"context"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Component 组件编号。
const Component = "C14"

// Domain 错误码域。
const Domain = "CRE"

// 契约卡定义的错误码（五枚）。
var (
	// ErrNoModuleCombo 意图无法收敛为任一模块组合。
	//
	// **不猜场景**：猜一个场景再按它装一套组件，比明确说「这几次追问都没问出来
	// 你要它做什么」更危险。判据是**连续 MaxUnproductiveTurns 轮毫无进展**
	ErrNoModuleCombo = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "意图无法收敛为任一模块组合").AsRetryable(false)

	// ErrMissingInfo 必填业务信息缺失。
	//
	// **必须回带缺失清单**：三个槽位是冻结的，缺哪几个是确定的事实
	ErrMissingInfo = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "必填业务信息缺失").AsRetryable(false)

	// ErrProgrammatic 请求以编程方式创建（**不支持，仅对话**）。
	//
	// 落到实现上的判据是**会话里必须至少有一轮用户话语**
	ErrProgrammatic = errors.New(errors.NewCode(Domain, errors.Forbidden, 3), "请求以编程方式创建，仅支持对话式创建").AsRetryable(false)

	// ErrAssemblyUnavailable 装配依赖组件不可用（C17 / C22 等）。
	//
	// **绝不产出半成品 Agent**：装配任一步失败即中止，实例不落、会话保留可续
	ErrAssemblyUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "装配依赖组件不可用")

	// ErrIllegalTransition 非法状态转换。
	//
	// **响应必须回带当前状态与允许的目标状态**
	ErrIllegalTransition = errors.New(errors.NewCode(Domain, errors.Conflict, 5), "非法状态转换").AsRetryable(false)
)

// 工程补充错误码。
var (
	// ErrBadRequest 请求非法（**逐项点名**：user_id 为空 / session_id 为空 /
	// utterance 为空或超长 / reason 或 operator 为空 / to 非法）。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 6), "请求非法").AsRetryable(false)

	// ErrSessionNotFound 会话不存在。
	ErrSessionNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 7), "创建会话不存在").AsRetryable(false)

	// ErrSessionExpired 会话已过期。
	ErrSessionExpired = errors.New(errors.NewCode(Domain, errors.NotFound, 8), "创建会话已过期").AsRetryable(false)

	// ErrAgentNotFound Agent 不存在。
	ErrAgentNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 9), "Agent 不存在").AsRetryable(false)

	// ErrNotPreviewed 尚未产出 Preview 即提交。
	ErrNotPreviewed = errors.New(errors.NewCode(Domain, errors.Unprocessable, 11), "尚未产出预览，不可提交").AsRetryable(false)

	// ErrNotConfirmed 用户未确认，不落实例。
	ErrNotConfirmed = errors.New(errors.NewCode(Domain, errors.Unprocessable, 12), "用户未确认，不落实例").AsRetryable(false)

	// ErrStoreUnavailable 会话与实例存储不可用（fail-closed）。
	ErrStoreUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 14), "创建会话存储不可用")

	// ErrInterpreterUnavailable 意图理解服务（C01 侧）不可用。
	ErrInterpreterUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 15), "意图理解服务不可用")

	// ErrIsolatorUnavailable 实例与租户隔离器（C22）不可用。
	ErrIsolatorUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 16), "实例与租户隔离器不可用")

	// ErrRuntimeUnavailable 执行引擎（C17）不可用或不健康。
	ErrRuntimeUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 17), "执行引擎不可用")

	// ErrChainUnavailable 决策链（C19）不可用。
	ErrChainUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 19), "决策链不可用")

	// ErrAuditUnavailable 审计（C21）不可用。
	ErrAuditUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 20), "审计不可用")

	// ErrNotAuthorized 未通过授权（C26 判否）。
	ErrNotAuthorized = errors.New(errors.NewCode(Domain, errors.Forbidden, 21), "未通过创建授权").AsRetryable(false)

	// ErrAuthorizerUnavailable 授权服务（C26）不可用（fail-closed）。
	ErrAuthorizerUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 22), "授权服务不可用")

	// ErrSnapshotNotFound 装配版本快照不存在。
	ErrSnapshotNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 23), "装配版本快照不存在").AsRetryable(false)

	// ErrSessionClosed 创建会话已结束（已提交或已放弃）。
	ErrSessionClosed = errors.New(errors.NewCode(Domain, errors.Conflict, 24), "创建会话已结束").AsRetryable(false)

	// ErrFlowUnavailable 流程生成失败。
	ErrFlowUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 25), "流程生成失败")

	// ErrSpecNotFound 业务规约不存在。
	ErrSpecNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 27), "业务规约不存在").AsRetryable(false)
)

// 契约卡声明的阈值。
const (
	// TimeoutTurn 单轮对话阈值（含模型调用）。
	TimeoutTurn = 15 * time.Second
	// TurnRetries 对话重试次数。
	TurnRetries = 1
	// TimeoutAssembly 一次装配（Commit）的窗口。
	TimeoutAssembly = 30 * time.Second
	// SessionTTL 创建会话的保留时长（24h）。
	SessionTTL = 24 * time.Hour
)

// 规模与轮次上限。
const (
	// MaxUtteranceLen 一句用户话语的长度上限。
	MaxUtteranceLen = 8192
	// MaxTurns 一次会话的对话轮次上限。
	MaxTurns = 64
	// MaxUnproductiveTurns 连续毫无进展的轮次上限，超过即 `CRE-400-001`。
	MaxUnproductiveTurns = 3
	// MaxHints 会话里累积的场景线索条数上限。
	MaxHints = 32
	// MaxSlots 一次返回的待填槽位条数上限（**Lite：三必填**）。
	MaxSlots = 3
	// MaxComponents 一次装配的组件条数上限（33 个组件，留有余量）。
	MaxComponents = 96
	// DefaultListLimit 列表缺省条数。
	DefaultListLimit = 50
	// MaxListLimit 列表条数上限。
	MaxListLimit = 500
)

// 指标名（契约四枚 + 工程补充三枚）。
const (
	MetricSessionTotal = "aei_creator_session_total"
	MetricCommitTotal  = "aei_creator_commit_total"
	MetricAbandonTotal = "aei_creator_abandon_total"
	MetricTimeToAgent  = "aei_creator_time_to_agent_ms"

	// 工程补充三枚。
	MetricProgrammaticRejects = "aei_creator_programmatic_reject_total"
	MetricTransitTotal        = "aei_creator_transit_total"
	MetricAssemblyFails       = "aei_creator_assembly_fail_total"
)

// 审计动作（C21 侧）。
const (
	// OpCreate 创建提交。
	OpCreate = "create"
	// OpTransit 状态转换。
	OpTransit = "transit"
	// OpAbandon 放弃创建会话。
	OpAbandon = "abandon"
	// OpRestore 按快照回滚。
	OpRestore = "restore"
)

// ---------- 冻结枚举 ----------

// AgentState 生命周期状态（**八值，冻结，与 4.7 一致**）。
type AgentState string

const (
	StateDraft       AgentState = "draft"        // 创建中：对话未走完，实例尚未落定
	StateConfiguring AgentState = "configuring"  // 已创建待装配：业务配置尚未确认生效
	StatePendingTech AgentState = "pending_tech" // 等待技术对接
	StateReady       AgentState = "ready"        // 对接完成待启用
	StateActive      AgentState = "active"       // 已启用，正常运转
	StateSuspended   AgentState = "suspended"    // 已停用：数据与配置全部保留
	StateRetired     AgentState = "retired"      // 已退役：不可再启用（终态）
	StateDiscarded   AgentState = "discarded"    // 已放弃：实例被清理（终态）
)

// States 给出全部八态（顺序即 4.7 状态机表的行序）。
func States() []AgentState {
	return []AgentState{
		StateDraft, StateConfiguring, StatePendingTech, StateReady,
		StateActive, StateSuspended, StateRetired, StateDiscarded,
	}
}

// Valid 报告该状态是否为八种允许取值之一。
func (s AgentState) Valid() bool {
	for _, v := range States() {
		if v == s {
			return true
		}
	}
	return false
}

// Terminal 报告该状态是否为终态（`retired` / `discarded`）。
func (s AgentState) Terminal() bool {
	return s == StateRetired || s == StateDiscarded
}

// Serviceable 报告该状态可否对外服务（**只有 `active`**）。
func (s AgentState) Serviceable() bool { return s == StateActive }

// Module 模块（**Lite：二值，冻结**）。
//
// Lite 版只保留大语言模型（生成）与专家技能（领域深度）——
// ML/DL、Input、Execution、Document 四个模块整体删除。
type Module string

const (
	ModuleLLM       Module = "llm"       // 模块 1：大语言模型（LLM）
	ModuleExpertise Module = "expertise" // 模块 2：专家技能（Expertise）
)

// Modules 给出全部两模块。
func Modules() []Module {
	return []Module{ModuleLLM, ModuleExpertise}
}

// Valid 报告该模块是否为两种允许取值之一。
func (m Module) Valid() bool {
	for _, v := range Modules() {
		if v == m {
			return true
		}
	}
	return false
}

// ---------- 业务槽位（三必填） ----------

// Slot 业务信息槽位。
//
// Lite 版只保留三个必填槽：它做什么（scenario）、拿什么做（materials）、
// 做出什么（output）。三者缺一即不产出 Preview，缺哪项让用户补哪项。
type Slot string

const (
	// SlotScenario 你要它做什么（一句话场景）。
	SlotScenario Slot = "scenario"
	// SlotMaterials 你有什么资料与经验（喂给它的东西）。
	SlotMaterials Slot = "materials"
	// SlotOutput 要产出什么（成品形态）。
	SlotOutput Slot = "output"
)

// Slots 给出必填三槽（**顺序即提问顺序**）。
func Slots() []Slot { return []Slot{SlotScenario, SlotMaterials, SlotOutput} }

// Required 报告该槽位是否必填（Lite 三槽全部必填）。
func (s Slot) Required() bool {
	for _, v := range Slots() {
		if v == s {
			return true
		}
	}
	return false
}

// Valid 报告该槽位是否为三槽之一。
func (s Slot) Valid() bool { return s.Required() }

// ---------- 端口 ----------

// Store 创建会话、Agent 实例与装配记录的存储。
type Store interface {
	// PutSession 写入创建会话（同 session_id 覆盖）。
	PutSession(ctx context.Context, s Session) error
	// GetSession 按标识取回创建会话。
	GetSession(ctx context.Context, sessionID string) (Session, bool, error)
	// ListSessions 列出创建会话（按最近更新时刻倒序）。
	ListSessions(ctx context.Context, userID string, limit int) ([]Session, error)
	// DropSession 删除创建会话（**仅放弃与运维**）。
	DropSession(ctx context.Context, sessionID string) error

	// PutAgent 写入 Agent 实例（同 agent_id 覆盖）。
	PutAgent(ctx context.Context, a AgentInstance) error
	// GetAgent 按标识取回 Agent 实例。
	GetAgent(ctx context.Context, agentID string) (AgentInstance, bool, error)
	// ListAgents 列出 Agent 实例（按最近更新时刻倒序）。
	ListAgents(ctx context.Context, userID string, limit int) ([]AgentInstance, error)
	// ListAgentsByTenant 列出某租户的 Agent 实例。
	ListAgentsByTenant(ctx context.Context, tenantID string, limit int) ([]AgentInstance, error)

	// PutSnapshot 写入装配版本快照。
	PutSnapshot(ctx context.Context, snap Snapshot) error
	// GetSnapshot 按引用取回装配版本快照。
	GetSnapshot(ctx context.Context, ref string) (Snapshot, bool, error)

	// PutSpec 写入一份业务规约（`spec_ref` 指向的那一份）。
	PutSpec(ctx context.Context, ref string, spec BusinessSpec, tenantID string) error
	// GetSpec 按引用取回业务规约（**只读回看**，不回带任何判定结论）。
	GetSpec(ctx context.Context, ref string) (BusinessSpec, bool, error)
}

// UnderstandRequest 一次「意图理解」请求（C01 侧投影）。
type UnderstandRequest struct {
	// Utterance 用户这一轮的原话。
	Utterance string
	// Locale 语言（透传，不在此处猜）。
	Locale string
	// Filled 已填好的槽位（键为 `Slot` 取值）。
	Filled map[string]string
	// Missing 还缺的**必填**槽位。
	Missing []Slot
	// Asking 本轮问的是哪一槽（**空即无特定槽位**）。
	Asking Slot
	// TraceID 追踪标识。
	TraceID string
	// TimeoutMS 本次窗口。
	TimeoutMS int
}

// Understanding 一次「意图理解」的结论。
type Understanding struct {
	// Scenario 一句话场景（**收敛的核心产物**：这个 Agent 是干什么的）。
	Scenario string
	// Filled 本轮填上的槽位（键为 `Slot` 取值）。
	Filled map[string]string
	// Questions 还要追问的槽位。
	Questions []Question
	// Hints 场景线索（用于判模块，如「要处理图像」「要写进 ERP」）。
	Hints []string
	// Detail 说明（模型侧给出的整体说明）。
	Detail string
}

// Interpreter 「意图理解」端口（C01 侧投影）。
//
// **不可为 nil**：拿不到理解结论就收敛不了意图。
type Interpreter interface {
	Understand(ctx context.Context, req UnderstandRequest) (Understanding, error)
}

// Isolator 实例与租户隔离器（C22 侧投影，**向下**）。
type Isolator interface {
	Register(ctx context.Context, instanceID, tenantID, boundary string) error
	Scope(ctx context.Context, c iso.Context) (iso.TenantScope, error)
	Purge(ctx context.Context, instanceID string) (iso.PurgeResult, error)
}

// Runtime 执行引擎（C17 侧投影，**向下**）。
//
// 只问健康：「引擎病了」与「算不出图」是两件事，
// 前者该拦在装配之前，后者该报 `CRE-503-025`。
type Runtime interface {
	Health() health.Report
}

// Authorizer 授权（C26 侧投影，**向下**）。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// ChainSink 决策链（C19 侧投影）。
type ChainSink interface {
	Record(ctx context.Context, ev dc.DecisionEvent) (string, error)
}

// Auditor 审计（C21 侧投影）。
type Auditor interface {
	Emit(ctx context.Context, ev auditcontract.Event) error
}

// Alerter 告警（工程补充；可为 nil）。
type Alerter interface {
	Warn(ctx context.Context, message string)
}

// ---------- 数据结构 ----------

// Question 一次提问（`Question{ seq*, text*, options?[], filled?[] }`）。
type Question struct {
	// Seq 提问序号（第几道题，从 1 起）。
	Seq int `json:"seq"`
	// Text 提问文本。
	Text string `json:"text"`
	// Options 可选答案（可空；**给出选项不等于只能选这些**）。
	Options []string `json:"options,omitempty"`
	// Filled 本轮已填上的槽位（由调用方回带；本组件不写）。
	Filled []Slot `json:"filled,omitempty"`
	// Slot 本题针对哪一槽（**空即「已齐全」的收尾话术**，不是提问）。
	Slot Slot `json:"slot,omitempty"`
}

// Valid 报告该提问是否成立。
func (q Question) Valid() bool { return q.Seq > 0 && q.Text != "" }

// Preview 装配预览（`Preview{ modules_enabled[], modules_order*, components[] }`）。
type Preview struct {
	// ModulesEnabled 启用的模块。
	ModulesEnabled []Module `json:"modules_enabled"`
	// ModulesOrder 模块顺序（**冻结字段，不得移除**）。
	ModulesOrder []Module `json:"modules_order"`
	// Components 组件清单（编号，如 `C01`）。
	Components []string `json:"components"`
}

// AssemblyStep 装配记录的一行。
type AssemblyStep struct {
	// Seq 序号（从 1 起，单调递增）。
	Seq int `json:"seq"`
	// At 发生时刻。
	At time.Time `json:"at"`
	// Step 动作名（冻结取值见 `AssemblySteps()`）。
	Step string `json:"step"`
	// Detail 说明。
	Detail string `json:"detail,omitempty"`
	// Component 涉及的组件编号（可空）。
	Component string `json:"component,omitempty"`
}

// 装配动作的冻结取值。
const (
	StepCreated     = "created"     // 会话建立
	StepClarified   = "clarified"   // 一轮澄清
	StepConverged   = "converged"   // 意图收敛出场景
	StepPreviewed   = "previewed"   // 产出装配预览
	StepAuthorized  = "authorized"  // 授权通过
	StepProvisioned = "provisioned" // 隔离边界建出
	StepCommitted   = "committed"   // 实例落定
	StepActivated   = "activated"   // 转 `active`
	StepTransited   = "transited"   // 一般状态转换
	StepPurged      = "purged"      // 清理
)

// AssemblySteps 给出全部冻结动作名。
func AssemblySteps() []string {
	return []string{
		StepCreated, StepClarified, StepConverged, StepPreviewed, StepAuthorized,
		StepProvisioned, StepCommitted, StepActivated, StepTransited, StepPurged,
	}
}

// AgentInstance 一个 Agent 实例。
type AgentInstance struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// Version 装配版本号（**从 1 起，每次装配变更递增**）。
	Version int `json:"version"`
	// Modules 启用的模块。
	Modules []Module `json:"modules"`
	// ModulesOrder 模块顺序（**冻结字段**）。
	ModulesOrder []Module `json:"modules_order"`
	// Components 组件清单。
	Components []string `json:"components"`
	// Status 生命周期状态。
	Status AgentState `json:"status"`
	// CreatedAt 创建时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次变更时刻。
	UpdatedAt time.Time `json:"updated_at"`
	// AssemblyLogRef 装配记录引用（**必填**：每一步都可回溯）。
	AssemblyLogRef string `json:"assembly_log_ref"`
	// SnapshotRef 当前装配版本快照引用。
	SnapshotRef string `json:"snapshot_ref,omitempty"`
	// FlowRef 流程引用。
	FlowRef string `json:"flow_ref,omitempty"`
	// SpecRef 业务规约引用（`creator:spec:<agentID>:v<版本>`，**可选**）。
	SpecRef string `json:"spec_ref,omitempty"`
	// FlowSpec 本次装配的**事实**：生成流程的完整输入。
	FlowSpec *rtm.FlowSpec `json:"flow_spec,omitempty"`
	// Scenario 一句话场景。
	Scenario string `json:"scenario,omitempty"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id,omitempty"`
	// OwnerID 归属主体。
	OwnerID string `json:"owner_id,omitempty"`
	// Filled 业务槽位的最终取值。
	Filled map[string]string `json:"filled,omitempty"`
	// Fingerprint 装配内容指纹。
	Fingerprint string `json:"fingerprint"`
}

// Snapshot 装配版本快照（4.7：由 C14 负责生成与回滚）。
type Snapshot struct {
	// Ref 快照引用。
	Ref string `json:"ref"`
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// Version 装配版本号。
	Version int `json:"version"`
	// Modules 启用的模块。
	Modules []Module `json:"modules"`
	// ModulesOrder 模块顺序。
	ModulesOrder []Module `json:"modules_order"`
	// Components 组件清单。
	Components []string `json:"components"`
	// Fingerprint 配置指纹。
	Fingerprint string `json:"fingerprint"`
	// TenantID 归属租户。
	TenantID string `json:"tenant_id,omitempty"`
	// CreatedAt 生成时刻。
	CreatedAt time.Time `json:"created_at"`
	// FlowRef 那一版的流程引用（`flow://<生成器版本>/<指纹>`）。
	FlowRef string `json:"flow_ref,omitempty"`
	// FlowSpec 那一版的装配事实（回滚后运行入口据此重算同一份流程）。
	FlowSpec *rtm.FlowSpec `json:"flow_spec,omitempty"`
}

// BusinessSpec 一次创建收敛出的业务规约（`AgentInstance.spec_ref` 指向它）。
//
// **只记当时真有的值**：每个字段都可空，空即"当时没有这一项"。
// 它**不参与任何判定**，也不进装配指纹。
type BusinessSpec struct {
	// Scenario 一句话场景（当时收敛出来的那一句）。
	Scenario string `json:"scenario,omitempty"`
	// Slots 已填槽位（键为槽位名，**只含真填过的**）。
	Slots map[string]string `json:"slots,omitempty"`
	// Hints 场景线索（会话里累积下来的那些）。
	Hints []string `json:"hints,omitempty"`
	// Modules 判出的模块。
	Modules []Module `json:"modules,omitempty"`
	// ModulesOrder 模块顺序。
	ModulesOrder []Module `json:"modules_order,omitempty"`
	// Components 组件清单。
	Components []string `json:"components,omitempty"`
	// AssembledAt 落定时刻（记录本身的时间，不是对话里说过的话）。
	AssembledAt time.Time `json:"assembled_at"`
}

// Session 一次创建会话。
type Session struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// UserID 发起主体。
	UserID string `json:"user_id"`
	// Locale 语言。
	Locale string `json:"locale,omitempty"`
	// Intent 最初的一句话意图（可空）。
	Intent string `json:"intent,omitempty"`
	// Seq 当前轮次（从 0 起）。
	Seq int `json:"seq"`
	// Turns 已发生的话语轮次数（**编程式创建的判据**：为 0 即 `CRE-403-003`）。
	Turns int `json:"turns"`
	// Questions 已出题数（**题号的唯一来源**）。
	Questions int `json:"questions"`
	// Unproductive 连续毫无进展的轮次。
	Unproductive int `json:"unproductive"`
	// Filled 已填槽位（键为 `Slot` 取值）。
	Filled map[string]string `json:"filled,omitempty"`
	// Scenario 收敛出的一句话场景。
	Scenario string `json:"scenario,omitempty"`
	// Hints 场景线索（**逐轮累积**）。
	Hints []string `json:"hints,omitempty"`
	// Modules 已判定的模块组合。
	Modules []Module `json:"modules,omitempty"`
	// ModulesOrder 已判定的模块顺序。
	ModulesOrder []Module `json:"modules_order,omitempty"`
	// Preview 装配预览（**为空即不可提交**）。
	Preview *Preview `json:"preview,omitempty"`
	// Status 会话状态（`draft` / `configuring` / `discarded`）。
	Status AgentState `json:"status"`
	// AgentID 已落定的实例标识（提交后非空）。
	AgentID string `json:"agent_id,omitempty"`
	// Log 装配记录（**可回溯**：每一步都在）。
	Log []AssemblyStep `json:"log,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id,omitempty"`
	// CreatedAt 建立时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次推进时刻。
	UpdatedAt time.Time `json:"updated_at"`
	// ExpiresAt 过期时刻。
	ExpiresAt time.Time `json:"expires_at"`
}

// ---------- 请求 ----------

// StartRequest 开一次创建会话（`session{ user_id*, locale?, intent? }`）。
type StartRequest struct {
	// UserID 发起主体（**必填**）。
	UserID string `json:"user_id"`
	// Locale 语言（可空）。
	Locale string `json:"locale,omitempty"`
	// Intent 最初的一句话意图（可空；给了就当第一轮话语预填）。
	Intent string `json:"intent,omitempty"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// AnswerRequest 回答一轮（`Answer{ session_id*, utterance*, attachments?[] }`）。
type AnswerRequest struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// Utterance 用户这一轮的原话。
	Utterance string `json:"utterance"`
	// Attachments 附件引用（可空）。
	Attachments []string `json:"attachments,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// AnswerResult 一轮回答的结果（`Question | Preview`）。
//
// **两者必有且仅有一个非空**。
type AnswerResult struct {
	// Question 下一轮提问（澄清中）。
	Question *Question `json:"question,omitempty"`
	// Preview 装配预览（已收敛）。
	Preview *Preview `json:"preview,omitempty"`
}

// CommitRequest 提交创建（`Commit{ session_id*, confirmed*(bool) }`）。
type CommitRequest struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// Confirmed 用户确认位（**false 即 `CRE-422-012`，绝不静默返回**）。
	Confirmed bool `json:"confirmed"`
	// Operator 操作主体（**必填**：审计要记谁确认的）。
	Operator string `json:"operator"`
	// Bindings 本次装配的绑定（模型与技能包，装配输入）。
	Bindings rtm.Bindings `json:"bindings,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// TransitRequest 一次状态转换。
type TransitRequest struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// To 目标状态（**不含 `draft`**：`draft` 由创建会话进入，不是转换目标）。
	To AgentState `json:"to"`
	// Reason 原因（**必填**）。
	Reason string `json:"reason"`
	// Operator 操作主体（**必填**）。
	Operator string `json:"operator"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// AbandonRequest 放弃一次创建会话。
type AbandonRequest struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// Reason 原因。
	Reason string `json:"reason"`
	// Operator 操作主体。
	Operator string `json:"operator"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// ListRequest 列表请求（工程补充）。
type ListRequest struct {
	// UserID 归属主体。
	UserID string `json:"user_id"`
	// Limit 条数（缺省 `DefaultListLimit`，上限 `MaxListLimit`）。
	Limit int `json:"limit,omitempty"`
}

// ListTenantRequest 按租户列实例的请求。
type ListTenantRequest struct {
	// TenantID 租户（**必填**：空值不表示"全库"，直接按坏请求拒）。
	TenantID string `json:"tenant_id"`
	// Limit 条数（缺省 `DefaultListLimit`，上限 `MaxListLimit`）。
	Limit int `json:"limit,omitempty"`
}

// PlatformTenant 平台租户标识。
const PlatformTenant = "platform"

// ---------- 服务 ----------

// Service 是 C14 的对外契约。
type Service interface {
	// Start 开一次创建会话并返回第一个提问（契约卡）。
	Start(ctx context.Context, req StartRequest) (Session, Question, error)

	// Answer 回答一轮，返回下一个提问或一份装配预览（契约卡）。
	Answer(ctx context.Context, req AnswerRequest) (AnswerResult, error)

	// Commit 提交创建（契约卡）。
	Commit(ctx context.Context, req CommitRequest) (AgentInstance, error)

	// Transit 一次生命周期状态转换（契约卡，承载 4.7 状态机）。
	Transit(ctx context.Context, req TransitRequest) (AgentInstance, error)

	// Abandon 放弃创建会话（工程补充；对应 4.7 的 `discarded`）。
	Abandon(ctx context.Context, req AbandonRequest) (Session, error)

	// Snapshot 生成装配版本快照（工程补充；4.7 明确由 C14 负责）。
	Snapshot(ctx context.Context, agentID string) (Snapshot, error)

	// Restore 按快照回滚装配（工程补充；4.7 明确由 C14 负责）。
	Restore(ctx context.Context, ref string, operator string) (AgentInstance, error)

	// GetSession 取回创建会话（工程补充）。
	GetSession(ctx context.Context, sessionID string) (Session, error)

	// GetAgent 取回 Agent 实例（工程补充）。
	GetAgent(ctx context.Context, agentID string) (AgentInstance, error)

	// GetSpec 按引用取回业务规约。
	GetSpec(ctx context.Context, ref string) (BusinessSpec, error)

	// ListAgents 列出某主体的 Agent 实例（工程补充）。
	ListAgents(ctx context.Context, req ListRequest) ([]AgentInstance, error)

	// ListAgentsByTenant 列出某租户的 Agent 实例。
	ListAgentsByTenant(ctx context.Context, req ListTenantRequest) ([]AgentInstance, error)

	// Health 三态健康检查。
	Health() health.Report
}
