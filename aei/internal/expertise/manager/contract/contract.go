// Package contract 定义 **C07 Expertise 管理器**（Expertise Manager）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：解析专业技能包，在运行期把命中的经验条目提供给推理环节
//   - 接口：`Load(packageRef) -> Package`；`Match(context) -> []Entry`；
//     `GetVersion()`。同步调用；**支持热加载**
//   - 输入：`package_ref*`（如 `legal/contract_review@2.1`）；
//     `context{ text?, features{} }`
//   - 输出：`Package{ version*, entries[], rules[], prompts[], tools[] }`；
//     `Match → []Entry{ id*, score*, locator* }`；失败：统一错误结构
//   - 错误码：`EXP-400-001` YAML 非法（**报错指向具体字段**）；
//     `EXP-404-002` 包或条目不存在；`EXP-409-003` 版本冲突
//   - 超时与重试：加载超时 1s、重试 1 次；**热加载新版本不影响在途推理**
//   - 降级：加载失败→**沿用上一个可用版本并告警**；**绝不加载非法包**；
//     **所加载版本号必须可被查询**（决策链需要）
//   - 依赖：C11 专业技能包仓库、C12 Expertise 触发器、
//     C08 原始经验库、C09 精华萃取器
//   - 健康与指标：`aei_expertise_load_total`、`aei_expertise_load_failed_total`、
//     `aei_expertise_match_total`
//   - 契约 v1。包结构 Schema 与 3.3.2 一致；字段新增向后兼容
//
// 四条本组件自己的硬边界：
//
//  1. **热加载不碰在途推理。** 每次加载产出一个**不可变快照**（条目在加载时
//     一次性展开完），对外只靠一次原子指针替换生效。在途推理握着的是加载那
//     一刻的快照指针，新版本发布只是换指针，旧快照随引用释放。
//     绝不原地改写已加载内容——原地改写会让"这一轮判断依据的是哪一版经验"
//     变成说不清的事，而契约卡恰恰要求版本号必须可查
//  2. **绝不加载非法包，且不允许它污染当前生效版本。** 解析、校验、条目展开
//     全部在替换指针**之前**做完；任何一步失败，已生效的旧版本原封不动继续
//     服务，新内容一个字节都不落地。静默换上一个坏包比加载失败更糟：
//     前者让判断质量悄悄变差且无人察觉，后者立刻可见
//  3. **沿用旧版本时不冒充成功。** 加载失败且有旧版本时，返回旧快照的同时
//     **必须**返回错误与降级标记（`LoadResult.Degraded`）——
//     只返回旧快照不报错，调用方会以为是刚加载的新版本。
//     没有旧版本时返回零值 + 错误，**绝不返回空包**：
//     空包会让调用方以为"这套专业技能本来就是空的"
//  4. **Match 只给候选，不替调用方做决定。** 返回的是排序后的条目与命中依据
//     （score + locator + matched_on），"用不用、用哪条"由推理环节决定。
//     C12 的触发结论只作为**独立维度**标出来（`Entry.Triggered`），
//     不混进 score，也不用来过滤——"该不该启用某个包"是 C12 的职责，
//     在两处各判一次必然分叉
//
// **本组件不 import C12 的包**：C07 与 C12 同为 L3，编译期不得互相依赖，
// 触发侧只留端口投影，形状差异在装配层抹平（见 `Trigger`）。
// C11（L2）、C19（L1）、C21（L0）是向下依赖，直接复用其契约类型。
package contract

import (
	"context"
	"time"

	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	audit "github.com/aei/aei/internal/governance/audit/contract"
	decisionchain "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
)

// Component 组件编号。
const Component = "C07"

// Domain 错误码域。
const Domain = "EXP"

// 契约卡声明的阈值。
const (
	// LoadTimeout 加载超时。
	//
	// 与 C12 同口径：实现**不在内部起定时器**——加载截断会让"现在生效的
	// 是哪一版"变成不确定的，那正好毁掉"版本号必须可查"这条硬要求。
	// 预算由调用方设进 ctx，实现只负责度量与暴露。
	LoadTimeout = time.Second
	// MaxLoadRetries 加载重试次数。
	//
	// 只重试**取不到**（依赖抖动），不重试"取到了但不合法"：
	// 后者重试一万次也还是那个坏包，只会把 1s 预算耗光。
	MaxLoadRetries = 1
)

// 规模上限（工程补充：契约卡未给，但运行期常驻的内容必须有界）。
const (
	// MaxPackages 同时加载的包数上限。
	MaxPackages = 256
	// MaxEntries 单个包展开出的条目数上限。
	MaxEntries = 512
	// MaxResults 单次 Match 返回的条目数上限。
	MaxResults = 256
	// MaxTextLen 参与匹配的文本上限（字节）。
	//
	// 与 C12 同值：整篇文档参与子串扫描既慢又没必要，
	// "是不是提到了某个关键词"在 64KB 以内已经有答案了。
	MaxTextLen = 64 * 1024
	// MaxTerms 单个条目的检索词上限。
	MaxTerms = 64
	// MaxTermLen 单个检索词的长度上限（字节）。
	MaxTermLen = 128
	// MaxFeatures 上下文特征键上限。
	MaxFeatures = 256
	// MaxEvents 上下文事件名上限。
	MaxEvents = 64
	// MaxMisses 保留的未命中原因条数（超出丢弃最旧的）。
	MaxMisses = 64
	// MaxPendingAudit 待补写的审计事件上限（超出丢弃最旧的，并告警）。
	MaxPendingAudit = 32
	// MaxChainEntries 单次 Match 落链时携带的条目摘要条数。
	//
	// 一次匹配可能有上百条候选，全量塞进决策链 payload 会把链撑大；
	// 链上要回答的是"当时参照了哪几条"，前几条足矣。
	MaxChainEntries = 8
)

// 契约卡定义的指标名。
const (
	MetricLoadTotal       = "aei_expertise_load_total"
	MetricLoadFailedTotal = "aei_expertise_load_failed_total"
	MetricMatchTotal      = "aei_expertise_match_total"
)

// 契约卡定义的错误码。
var (
	// ErrInvalid 包内容非法（契约卡原文"YAML 非法"）。
	//
	// **报错必须指向具体字段**（契约卡明写）。只说"包不合法"等于让包作者
	// 自己逐字段去试；说 `rules[2].confidence 必须落在 [0,1]` 才是可修的。
	//
	// 注：YAML 到结构的解析在 C11 完成（解析失败是 `PKG-422-004`），
	// 本组件面对的是结构；校验仍按字段定位报错，判据见 `ValidatePackage`。
	ErrInvalid = errors.New(errors.NewCode(Domain, errors.BadRequest, 1),
		"包内容非法")
	// ErrNotFound 包或条目不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 2),
		"包或条目不存在")
	// ErrVersionConflict 版本冲突。
	//
	// 两种情形（判据见实现，此处只定语义）：
	//   - 热加载的待载入版本**低于**当前已加载版本，且未声明 `allow_downgrade`；
	//   - 同一包的**同一版本号**出现了两份内容不同的快照（指纹不等）。
	//
	// 两者都不能静默放行：前者会让判断质量悄悄变差，
	// 后者意味着"同一个版本号"有两份真相，版本号从此不再能标识内容。
	ErrVersionConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3),
		"版本冲突")
	// ErrUnavailable 包仓库不可用（工程补充）。
	//
	// 契约卡没列这个码，但"加载失败→沿用上一个可用版本并告警"这条降级要求
	// 必须有个载体：取不到包时若返回一个空包，调用方会以为加载成功了。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4),
		"包仓库不可用")
	// ErrBadRequest 请求入参非法（工程补充）。
	//
	// 与 400-001 分开：400-001 说的是"这份**包内容**有问题"（改包），
	// 400-005 说的是"这次**请求**有问题"（ref 写法非法、上下文超限）。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 5),
		"加载请求非法")
)

// 条目类型——与 3.3.2 的包结构对应，**冻结**。
const (
	// KindTrigger 触发条件。
	KindTrigger = "trigger"
	// KindRule 经验规则。
	KindRule = "rule"
	// KindPrompt 提示词模板。
	KindPrompt = "prompt"
	// KindTool 领域专用工具。
	KindTool = "tool"
	// KindWorkflow 工作流步骤。
	KindWorkflow = "workflow"
	// KindCase 评估用例。
	KindCase = "case"
)

// 三类命中信号的分值——**冻结**，取值与 C12 同源。
//
// 沿用 C12 的理由：C07 与 C12 判定的是同一件事的两面
// （C12 判"这个包该不该启用"，C07 判"这条经验像不像"），
// 两套分值会让"命中"这个词在两个组件里含义不同。
const (
	// ScoreEvent 事件名命中：外部系统**显式声明**的，不是从文本里猜的。
	ScoreEvent = 1.0
	// ScoreFeature 特征键命中：上下文明明确给出了这个量。
	ScoreFeature = 0.9
	// ScoreKeyword 关键词命中：文本里**提到**，不等于真的适用。
	ScoreKeyword = 0.6
)

// ConfidenceUnknown 置信度未知的取值。
//
// 与 旧C28 的 `confidence = -1` 同口径：**0 是"给了，但完全没把握"**，
// -1 是"这个条目根本没有置信度这个概念"。混成一个值，
// 排序时"没给"就会和"给了 0"挤在一起。
const ConfidenceUnknown = -1

// ---------- 内容 ----------

// Entry 包内一条经验条目——`Match` 的输出单元。
//
// 契约卡给的输出是 `[]Entry{ id*, score*, locator* }`；
// 其余字段是工程补充，理由逐条写在字段注释里。
type Entry struct {
	// ID 条目标识，写法 `domain/name@version#<path>`（如 `…@2.1#rules/3`）。
	//
	// 带上版本是因为条目会随版本变化：同一下标在不同版本里可能是两条
	// 完全不同的经验。不带版本回指，复盘时对不上。
	ID string `json:"id"`
	// PackageRef 所属包（`domain/name@version`）。
	PackageRef string `json:"package_ref"`
	// Version 所属包版本。
	Version string `json:"version"`
	// Kind 条目类型（见 Kind* 常量）。
	Kind string `json:"kind"`
	// Path 包内逻辑路径，如 `rules/3`、`prompts/diagnosis`。
	//
	// 与 C13 的 `Entry.Path` 同形：编辑态与运行期看的是同一套坐标，
	// "命中了哪一条"才能直接跳到编辑器里那一条去改。
	Path string `json:"path"`
	// Text 条目的正文摘要（人读，供复核与展示）。
	Text string `json:"text,omitempty"`
	// Terms 检索词（加载时从正文抽取，见 `ExtractTerms`）。
	Terms []string `json:"terms,omitempty"`
	// Confidence 条目自带置信度；非规则类条目为 `ConfidenceUnknown`（-1）。
	Confidence float64 `json:"confidence"`
	// Estimated 置信度是否为估计值。
	//
	// 规则类条目为 false——`Rule.Confidence` 是包里**显式声明**的值，
	// 可查可改，不是本组件估计出来的；其余类型为 true
	// （本组件没有依据给它们置信度，标 -1 并声明是估计）。
	Estimated bool `json:"estimated"`
	// Score 本次匹配得分（见 `match.go` 的评分口径）。
	Score float64 `json:"score"`
	// Matched 命中的信号条数（同一条目可能被多个信号命中）。
	Matched int `json:"matched"`
	// MatchedOn 命中依据（人读 + 可回指到上下文）。
	MatchedOn []string `json:"matched_on,omitempty"`
	// Triggered 所属包是否被 C12 判定为本次该启用。
	//
	// 这是**独立维度**，不进 score：启用与否由 C12 负责，
	// 混进一个数就分不清"像"和"该用"了（硬边界第 4 条）。
	Triggered bool `json:"triggered"`
	// Locator 来源定位，必填（契约卡明列）。
	Locator locator.Ref `json:"locator"`
}

// Package 加载后的包——`Load` 的输出。
//
// 契约卡给的是 `Package{ version*, entries[], rules[], prompts[], tools[] }`；
// `Ref` / `Checksum` / `LoadedAt` 是工程补充：
// 版本号可查（契约卡硬要求）要有个载体，
// 而 `Checksum` 是"同一版本号是否来了两份不同内容"的判据（409-003）。
type Package struct {
	// Ref 包引用（`domain/name@version`）。
	Ref string `json:"ref"`
	// Version 生效版本号，必填。
	Version string `json:"version"`
	// Domain 领域。
	Domain string `json:"domain"`
	// Name 包名。
	Name string `json:"name"`
	// Description 说明。
	Description string `json:"description,omitempty"`
	// Entries 展开后的条目（供推理环节检索）。
	Entries []Entry `json:"entries"`
	// Rules 经验规则原文。
	Rules []pkgrepo.Rule `json:"rules"`
	// Prompts 提示词模板（名 → 正文）。
	Prompts map[string]string `json:"prompts,omitempty"`
	// Tools 领域专用工具。
	Tools []pkgrepo.Tool `json:"tools,omitempty"`
	// Checksum 内容指纹。
	Checksum string `json:"checksum"`
	// LoadedAt 加载时间（UTC）。
	LoadedAt time.Time `json:"loaded_at"`
}

// LoadedVersion 一个已加载包的版本信息——`GetVersion` 的输出。
//
// 单独一个结构而不是直接返回字符串，是因为"决策链需要"的那句
// 实际要三个东西：**哪一版**（Version）、**什么时候生效的**（LoadedAt）、
// **当时那份内容**（Checksum）。只有版本号时，
// 事后看到 `2.1` 也无法确认它是不是出事那天加载的那一份。
type LoadedVersion struct {
	// Ref 包引用（`domain/name@version`）。
	Ref string `json:"ref"`
	// Version 生效版本号。
	Version string `json:"version"`
	// Checksum 内容指纹。
	Checksum string `json:"checksum"`
	// Entries 条目数。
	Entries int `json:"entries"`
	// LoadedAt 加载时间（UTC）。
	LoadedAt time.Time `json:"loaded_at"`
	// Degraded 当前生效的是否为"沿用旧版本"的降级状态。
	Degraded bool `json:"degraded"`
}

// ---------- 请求与结果 ----------

// LoadRequest 加载请求。
type LoadRequest struct {
	// Ref 包引用（`domain/name` 或 `domain/name@version`）。
	//
	// 带版本时加载**那个确定版本**；不带时取当前生效版本（日常热加载的用法）。
	Ref string `json:"ref"`
	// AllowDowngrade 允许载入比当前已加载更旧的版本。
	//
	// 默认 false：回退是一次有后果的变更（判断依据变旧了），
	// 必须显式声明。静默接受降级会让"为什么最近判断变差了"无从查起。
	AllowDowngrade bool `json:"allow_downgrade,omitempty"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// LoadResult 加载结果。
//
// **失败时也可能带内容**（硬边界第 3 条）：`Degraded=true` 时 `Package`
// 是沿用的上一个可用版本，调用方据此继续服务并告警。
type LoadResult struct {
	// Package 生效中的包（新加载的或沿用的）。
	Package Package `json:"package"`
	// Version 本次生效的版本号。
	Version string `json:"version"`
	// Previous 上一个生效版本；首次加载为空。
	Previous string `json:"previous,omitempty"`
	// Degraded 是否为"沿用旧版本"的降级结果。
	Degraded bool `json:"degraded"`
	// Reason 降级原因（人读，进审计与健康态）。
	Reason string `json:"reason,omitempty"`
}

// MatchContext 一次匹配的上下文。
//
// 契约卡给的是 `context{ text?, features{} }`；`Events` 是工程补充，
// 理由与 C12 一致：`api_event` 的比对对象就是事件名，
// 把它塞进 `features` 意味着"这条经验靠什么命中"要取决于包作者挑了哪个键。
type MatchContext struct {
	// Text 参与关键词匹配的文本。
	Text string `json:"text,omitempty"`
	// Features 通用特征值（字符串键 → 任意值）。
	//
	// **只比键，不比值**：本组件判定的是"这条经验是否相关"，
	// 不是"这个特征值是否超阈值"——Lite 不含传感器量阈值判定与
	// 旧C26 的校验规则该做的事。
	Features map[string]any `json:"features,omitempty"`
	// Events 本次携带的事件名（工程补充）。
	Events []string `json:"events,omitempty"`
}

// MatchRequest 匹配请求。
type MatchRequest struct {
	// Context 上下文，必填（至少一个字段非空）。
	Context MatchContext `json:"context"`
	// Packages 限定候选包（可空表示全部已加载的包）。
	Packages []string `json:"packages,omitempty"`
	// Kinds 限定条目类型（可空表示全部类型）。
	Kinds []string `json:"kinds,omitempty"`
	// MinScore 得分下限（0 表示不过滤）。
	MinScore float64 `json:"min_score,omitempty"`
	// Limit 最多返回几条（0 表示不限，仍受 `MaxResults` 约束）。
	Limit int `json:"limit,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id,omitempty"`
}

// Miss 一条未命中原因。
//
// 与 C12 的 `Miss` 对称：C12 记"这个包为什么没被触发"，
// 本组件记"这条经验为什么没被选中"。只留命中列表的话，
// "我明明写了这条经验，为什么没用上"就只能靠猜。
type Miss struct {
	// PackageRef 被判定的包。
	PackageRef string `json:"package_ref"`
	// EntryID 被判定的条目标识。
	EntryID string `json:"entry_id,omitempty"`
	// Kind 条目类型。
	Kind string `json:"kind,omitempty"`
	// Reason 未命中原因。
	Reason string `json:"reason"`
}

// ---------- 端口 ----------

// PackageStore 包内容来源（C11 侧投影）。
//
// 只取一个 `Load`：本组件是包的**使用方**，不是管理方——
// 发布、回滚、三种存储模式的差异都归 C11。
// 本组件若自己去分辨 system/local/hybrid，等于绕开了
// "本地/私有模式绝不产生任何上传行为"这条硬约束的执行者。
type PackageStore interface {
	// Load 按引用加载包；ref 带版本时取该版本，不带时取当前生效版本。
	Load(ctx context.Context, ref string) (pkgrepo.Package, error)
}

// TriggerContext 触发判定上下文（C12 侧投影）。
type TriggerContext struct {
	// Text 参与关键词匹配的文本。
	Text string `json:"text,omitempty"`
	// Features 特征值。
	Features map[string]any `json:"features,omitempty"`
	// Events 事件名。
	Events []string `json:"events,omitempty"`
	// Packages 限定候选包。
	Packages []string `json:"packages,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// TriggerHit 一条触发命中（C12 侧投影）。
type TriggerHit struct {
	// PackageRef 命中的包（`domain/name@version`）。
	PackageRef string `json:"package_ref"`
	// TriggerID 命中的条件标识。
	TriggerID string `json:"trigger_id,omitempty"`
	// Kind 触发类型。
	Kind string `json:"kind,omitempty"`
	// Score 命中分值。
	Score float64 `json:"score"`
}

// Trigger 触发判定（C12 侧投影）。
//
// C07 与 C12 同为 L3，**编译期不得互相依赖**；运行期的联动由本端口承担。
//
// **端口可为 nil**：未装配时不标注 `Triggered`，匹配照常进行。
// **端口出错时不阻断**：记 `warning` 后按"全部未触发"继续。
// C12 自己的"不可用→不触发"说的是"该不该启用某个包"，
// 本组件做的是"检索条目"——检索这件事不该被另一个组件的抖动卡住，
// 而且本组件本来也不替调用方做启用决定（硬边界第 4 条）。
type Trigger interface {
	Evaluate(ctx context.Context, c TriggerContext) ([]TriggerHit, error)
}

// ChainSink 决策链（C19 侧投影）。可为 nil（不落链）。
type ChainSink interface {
	Record(ctx context.Context, ev decisionchain.DecisionEvent) (string, error)
}

// AuditSink 审计（C21 侧投影）。
type AuditSink interface {
	Emit(ctx context.Context, ev audit.Event) error
}

// ---------- 对外契约 ----------

// Manager 是 C07 的对外契约。
type Manager interface {
	// Load 加载（或热加载）一个专业技能包。
	//
	// **热加载不影响在途推理**（契约卡明列，见硬边界第 1 条）：
	// 已发出的 `Package` 值在本次调用之后不会被改写。
	Load(ctx context.Context, req LoadRequest) (LoadResult, error)
	// Match 检索与上下文相关的经验条目。
	//
	// 返回**空数组**表示"没有相关经验"，这是合法且常见的结果；
	// 返回错误表示"检索没工作"——调用方必须区分这两者。
	Match(ctx context.Context, req MatchRequest) ([]Entry, error)
	// GetVersion 查询一个包当前生效的版本（契约卡：决策链需要）。
	//
	// **未加载的包报 404-002，不返回空串**：空串会被当成"版本未知但照常用"，
	// 而"版本号必须可被查询"要求的正是"说不出来就不能用"。
	GetVersion(ctx context.Context, ref string) (LoadedVersion, error)
	// Versions 列出全部已加载包的版本（工程补充，供运维与 `aei doctor`）。
	Versions(ctx context.Context) []LoadedVersion
	// Misses 最近一次匹配的未命中原因（工程补充，供排查）。
	Misses() []Miss
	// Health 三态健康检查。
	Health() health.Report
}
