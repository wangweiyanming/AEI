// Package contract 定义 **C21 审计服务**（Audit Service）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。
//
//   - 职责：汇聚各组件的结构化日志与关键事件，提供检索与导出，满足合规取证要求
//   - 接口：Emit(event) 异步写入（走事件总线）；Search(query) 同步检索；
//     Export(query, format) -> JobID 异步导出，完成后发 audit.export_finished
//   - 错误码：AUD-400-001 事件缺必填字段／AUD-403-002 非审计角色发起导出／
//     AUD-429-003 导出频率超限／AUD-404-004 job_id 不存在
//   - 超时：写入为异步持久化队列，失败重试 5 次后进入死信队列并告警；Search 超时 3s 重试 1 次
//   - 降级：队列不可用→本地落盘缓冲，恢复后补写，**禁止丢弃审计事件**；
//     业务角色不可删除或改写审计记录；死信条目需人工介入处理
//   - 指标：aei_audit_emit_total / aei_audit_deadletter_total /
//     aei_audit_export_jobs_total / aei_audit_search_latency_ms
//   - 版本：契约 v1；事件结构向后兼容，action 枚举新增需同步 6.8.2
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C21"

// Domain 错误码域。
const Domain = "AUD"

// 契约卡定义的错误码。
var (
	// ErrIncomplete 事件缺必填字段。
	ErrIncomplete = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "事件缺必填字段")
	// ErrExportDenied 非审计角色发起导出。
	ErrExportDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "非审计角色发起导出")
	// ErrExportThrottled 导出频率超限。
	ErrExportThrottled = errors.New(errors.NewCode(Domain, errors.TooManyRequests, 3), "导出频率超限")
	// ErrJobNotFound job_id 不存在。
	ErrJobNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 4), "job_id 不存在")
)

// Action 是审计事件类型枚举。
type Action string

const (
	ActionConfigChange     Action = "config_change"
	ActionPermissionChange Action = "permission_change"
	ActionLimitBlock       Action = "limit_block"
	ActionDeniedAction     Action = "denied_action"
	ActionDataExport       Action = "data_export"
	ActionCredentialAccess Action = "credential_access"
	ActionLifecycleChange  Action = "lifecycle_change"
	ActionAssemblyChange   Action = "assembly_change"
	// ActionToolInvoke 工具 / 技能被调用（旧C51，见 5.18）。
	//
	// 为什么单独加这一类：旧C51 的降级口径要求"调用日志完整写入 C21"，
	// 而一次**成功的**调用既不是配置变更、也不是生命周期变更——
	// 借这两类来记会让审计查询把"改了什么"和"跑了什么"混在一起。
	// 被拒与失败同样用这一类，靠 `Result` 区分（denied / error）。
	ActionToolInvoke Action = "tool_invoke"

	// ActionSkillInvoke 通用技能被调用（旧C54，见 5.18）。
	//
	// 为什么不复用 `tool_invoke`：技能经 旧C51 注册后，旧C51 那一侧已经记了一条
	// `tool_invoke`（那是容器侧的记录，带授权结论与版本）。本类是**能力侧**的记录，
	// 带尝试次数、耗时与产物。合在一类之后，"这个 Agent 跑过哪些通用技能"
	// 就只能靠解析对象名去猜——而清单里登记的技能名与工具名并不总是一回事。
	ActionSkillInvoke Action = "skill_invoke"

	// ActionModelInfer 专用模型推理：旧C9 每次真正调用一个推理模型记一条
	//
	// 为什么单列：`tool_invoke` 记的是「容器调了一个工具」（带授权结论与版本），
	// 而运维要回答的是**「跑这一趟的时候，到底是哪个模型在做判定」**——
	// 登记了 detect 模型、配了路由，任务跑完却只有 `model.add` 与
	// `boot model.register` 两类登记事件，从审计上证明不了模型被调用过。
	// 合进 `tool_invoke` 之后，模型 id 只能藏在 Details 里靠约定去找，
	// 而"这次判定依据的是哪个模型"对火灾预警一类场景是合规问题，不是实现细节。
	//
	// 对象是 `model:<模型 id>`；`Details` 带 `route`（路由来源）、
	// `findings`（检出条数）、`max_level`、`elapsed_ms`。
	ActionModelInfer Action = "model_infer"

	// ActionIdemGuard 幂等守门：旧C34 的 Begin / Commit / Compensate 三个入口共用一类。
	//
	// 与上面两类的理由同源：本类记的是「一次外部动作的尝试、确认与撤销」，
	// 既不是配置变更也不是生命周期变更。借前两类来记，审计查询会把
	// 「改了什么」「跑了什么」「撤销了什么」混在一处，而第三件恰恰是
	// 安全强制项里最需要被单独问到的那一件。
	ActionIdemGuard Action = "idem_guard"

	// ActionReceiptCollect 回执收集：旧C35 的 Collect / Await 超时补记共用一类。
	//
	// 为什么不复用 `idem_guard`：那一类记的是「尝试前与撤销时」，
	// 本类记的是「执行后」——同一次派发在链上会先有一条 idem_guard、
	// 再有一条 receipt_collect，这两条恰好拼出「派发—执行—回执」的闭环。
	// 合成一类之后，闭环断在哪一环就只能靠解析事件内容去猜；
	// 而「派发了却没有回执」正是契约卡要求必须能被单独问出来的那一件事。
	ActionReceiptCollect Action = "receipt_collect"

	// ActionChannelDispatch 通道派发：旧C31 人员通道的派发 / 升级 / 撤回 / 判超时共用一类。
	//
	// 为什么单列：同一次派发在链上会先有一条 `idem_guard`（旧C34 发号与守门）、
	// 再有一条 `channel_dispatch`（通道真的对着人派出去了）、最后有一条
	// `receipt_collect`（收到回执）。这三条恰好拼出「派发—执行—回执」闭环；
	// 合成一类之后，闭环断在哪一环就只能靠解析事件内容去猜。
	//
	// 为什么四类操作不再细分：它们都是**对一个人做了一次外部动作**
	// （派给他 / 转给他 / 撤回来 / 判他超时），把这四件事分开会让人为了查
	// 「这张工单经历了什么」而查四次；同类里靠 `Details["op"]` 区分即可。
	//
	// 旧C32 设备通道与 旧C33 软件通道落地时直接复用这一类，不再各造一个。
	ActionChannelDispatch Action = "channel_dispatch"

	// ActionDryRun 干跑与仿真：旧C59 的 `Run` / `GetReport` / `List` 共用一类。
	//
	// 为什么单列：一次试跑既不是配置变更（它什么都没改），也不是生命周期变更
	// （它什么都没创建），更不是通道派发（它明确**没有**派出去）。借前三类来记，
	// 会让「这次配置改了什么」的查询结果里混进一批「什么都没改」的记录，
	// 而试跑恰恰是上线门禁上最需要被单独问到的那一件事——
	// 「这个草稿到底做过试跑没有、结论是什么」。
	//
	// 三类入口靠 `Details["op"]` 区分（`run` / `get` / `list`）；
	// 模式与结论分别放在 `Details["mode"]` 与 `Details["passed"]`。
	ActionDryRun Action = "dry_run"

	// ActionNotifySend 通知发送：旧C65 的受理 / 投递 / 回执共用一类。
	//
	// 为什么不并入 `channel_dispatch`：通道派发记的是「把一条指令派给了谁」，
	// 而通知记的是「把一件事告诉了谁」——后者不是指令，收件人也不必回执。
	// 混在一类里，「这次到底派发出去了没有」的查询结果会混进一批
	// 「只是通知了一下」的记录，而升级链查的正是前者。
	//
	// 三类入口靠 `Details["op"]` 区分（`send` / `dispatch` / `ack`）；
	// 订阅偏好变更另立 `ActionNotifyPreference`——它改的是「以后还通不通知」，
	// 与「这一次通知了没有」是两件事
	ActionNotifySend Action = "notify_send"

	// ActionNotifyPreference 订阅偏好变更：旧C65 的 `SetPreference`。
	ActionNotifyPreference Action = "notify_preference"

	// ActionAgentInvoke 经开放接口网关调用一次 Agent：C16 的 `Invoke`（见 5.18）。
	//
	// 为什么不复用 `tool_invoke`：那一类记的是**工具 / 技能被调用**
	// （容器侧的记录，带授权结论与版本），而这一类记的是
	// **外部系统经由网关调用了一个 Agent**（入口侧的记录，
	// 带凭据指纹、配额与回调落点）。合在一类之后，
	// 「这个 Agent 跑过哪些工具」与「哪个外部系统调了这个 Agent」
	// 就只能靠解析对象名去猜——而这两者的对象名恰好都是某个标识串
	ActionAgentInvoke Action = "agent_invoke"

	// ActionInstallDeploy 安装与交付：C30 的安装 / 升级 / 卸载 / 清数据 /
	// 离线包导出与导入（见 5.19）。
	//
	// 为什么是**一类而不是六类**：这六件事都是「一次对某台机器的交付动作」，
	// 而查「这台机器经历过什么」的人要的是一条按时间排好的链——分成六类之后，
	// 他得查六次再自己拼。六者靠 `Details["op"]` 区分
	// （`install` / `upgrade` / `uninstall` / `purge` / `bundle_export` / `bundle_import`）。
	//
	// 为什么不并入 `config_change`：配置变更是**对运行中的系统**改一项设置，
	// 而安装是**让这个系统存在**。混在一类里，「这台机器是什么时候装上的」
	// 会与「装好之后改过哪些配置」变成同一批记录，
	// 而前者恰恰是出事时第一个要被确认的问题。
	//
	// `purge`（清除数据）也走这一类而不是单列：它是**同一条卸载链的最后一步**，
	// 单列之后「卸载了但没清数据」与「卸载并清了数据」会被拆成两条互不相干的记录，
	// 而它们本该是同一件事的两个深度
	ActionInstallDeploy Action = "install_deploy"

	// ActionAssetPort 数据资产导入导出：旧C70 的导出 / 导入 / 回滚
	// （见 5.19 与 6.14）。
	//
	// **一类而不是三类**：导出与导入是同一件事的两个方向，分开之后
	// 「这份资产是从哪来的」要靠把两份表 join 起来才能回答，
	// 而 6.14.6 第四条要求的是"谁在何时导出了什么、导入了什么"可检索可取证。
	// 六种操作用 `Details["op"]` 区分（`export` / `import` / `rollback`）。
	//
	// **不并入 `config_change`**：资产包里带配置快照，但导入的动作对象是
	// 一个资产而不是一项配置；合进去之后「装好之后改过哪些配置」
	// 会与「导入了哪个 Agent」混成一批
	ActionAssetPort Action = "asset_port"

	// ActionAgentManage Agent 清单管理：C31 的创建发起 / 修改 / 复制 /
	// 状态转换 / 版本切换 / 退役（见 5.19 与 4.7）。
	//
	// **一类而不是六类**：这六件事都是"某人对某一个 Agent 做了一次管理动作"，
	// 而 4.7 要求的是"这个 Agent 的一生"能被按时间排成一条链。分成六类之后，
	// 查这件事要查六次再自己拼，而拼出来的顺序还得靠时间戳去猜。
	// 六者靠 `Details["op"]` 区分（`start_create` / `update` / `clone` /
	// `transit` / `version` / `retire`）。
	//
	// **为什么不并入 `lifecycle_change`**：那一类记的是**状态本身变了**
	// （`active -> suspended`），而本类记的是**有人对它做了一次管理动作**。
	// 一次 `Update` 改的是名字，状态没变；一次 `Clone` 建出了一个新 Agent，
	// 它自己的状态是从无到有而不是"变了"。混在一类里，
	// 「这个 Agent 什么时候被停用的」会与「谁改过它的名字」变成同一批记录，
	// 而前者是 4.7 状态机要单独回答的问题。
	//
	// **为什么不并入 `config_change`**：C31 的 `Update` 只改名称、描述与业务配置，
	// 而配置**版本化**那一步由 旧C38 自己记 `config_change`。两处都记同一个动作，
	// 「发布了几次配置」就会数出两倍
	ActionAgentManage Action = "agent_manage"

	// ActionUserPortal 用户站点的关键动作：注册、登录、经验录入、Agent 创建与退役、
	// 资产导入导出及偏好变更。
	//
	// 单列而不是复用 asset_port / agent_manage：那两类记录的是下游组件实际完成的
	// 动作，本类记录的是「谁从用户站点发起了它」。同一动作两侧都可查，但回答的
	// 问题不同；靠 Details["op"] 区分入口，不为每个入口再造一类。
	ActionUserPortal Action = "user_portal"

	// ActionAdminConsole 管理控制台的全部管理动作：Act 的九个动作、配置变更、
	// 确认令牌签发，以及所有被拒的访问。
	//
	// 单列而不是复用 config_change / agent_manage：那些类记录的是下游组件实际
	// 完成的动作，本类记录的是「哪位管理员从控制台发起了它、有没有被放行」。
	// 6.15.4 要求 C32 的全部管理动作一律留痕；同类多入口靠 Details["op"]
	// 区分（act / set_config / confirm / denied）， Details["action"] 带动作名。
	// Metrics 与 SearchAudit 是只读视图，不写审计——否则每一次翻页都会
	// 淹掉真正要取证的动作。
	ActionAdminConsole Action = "admin_console"
)

// Result 是事件结果枚举。
type Result string

const (
	ResultSuccess Result = "success"
	ResultDenied  Result = "denied"
	ResultError   Result = "error"
)

// Event 是审计事件。带 * 的字段为必填。
type Event struct {
	ID       string         `json:"id"`               // uuidv7，由实现生成
	Ts       time.Time      `json:"ts"`               // RFC3339，必填
	Actor    string         `json:"actor"`            // 主体（用户 ID 或组件编号），必填
	Action   Action         `json:"action"`           // 必填
	Object   string         `json:"object"`           // 对象，必填
	Result   Result         `json:"result"`           // 必填
	Reason   string         `json:"reason,omitempty"` // 原因
	TraceID  string         `json:"trace_id,omitempty"`
	TenantID string         `json:"tenant_id"` // 必填：隔离维度
	Details  map[string]any `json:"details,omitempty"`
}

// SearchQuery 检索条件。
type SearchQuery struct {
	Actor    string    `json:"actor,omitempty"`
	Action   Action    `json:"action,omitempty"`
	Object   string    `json:"object,omitempty"`
	From     time.Time `json:"from,omitempty"`
	To       time.Time `json:"to,omitempty"`
	Cursor   string    `json:"cursor,omitempty"`
	Limit    int       `json:"limit,omitempty"` // 默认 50，上限 200
	TenantID string    `json:"tenant_id,omitempty"`
}

// SearchResult 检索结果。
type SearchResult struct {
	Items      []Event `json:"items"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// ExportFormat 导出格式。
type ExportFormat string

const (
	FormatJSON ExportFormat = "json"
	FormatCSV  ExportFormat = "csv"
)

// AuditorRoles 是有权发起导出的角色。契约卡 AUD-403-002：非审计角色发起导出一律拒绝。
var AuditorRoles = []string{"auditor", "security_admin", "tenant_admin"}

// IsAuditorRole 判定角色是否有权导出。
func IsAuditorRole(role string) bool {
	for _, r := range AuditorRoles {
		if r == role {
			return true
		}
	}
	return false
}

// ExportQuery 导出请求（条件同 Search，另加格式与发起角色）。
type ExportQuery struct {
	SearchQuery
	Format        ExportFormat `json:"format"`
	RequesterRole string       `json:"requester_role"`
}

// Job 是异步导出任务。
type Job struct {
	ID         string     `json:"job_id"`
	Status     JobStatus  `json:"status"`
	Data       []byte     `json:"data,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// JobStatus 导出任务状态。
type JobStatus string

const (
	JobQueued   JobStatus = "queued"
	JobRunning  JobStatus = "running"
	JobFinished JobStatus = "finished"
	JobFailed   JobStatus = "failed"
)

// Audit 是 C21 的对外契约。
type Audit interface {
	// Emit 异步写入；至少一次投递。
	Emit(ctx context.Context, ev Event) error
	// Search 同步检索。
	Search(ctx context.Context, q SearchQuery) (SearchResult, error)
	// Export 异步导出，返回 job_id。
	Export(ctx context.Context, q ExportQuery) (string, error)
	// GetJob 查询导出任务。
	GetJob(ctx context.Context, jobID string) (Job, error)
	// DeadLetters 返回进入死信队列的条目，供人工介入。
	DeadLetters() []Event
	Health() health.Report
}

// Store 审计台账持久化端口。
//
// 审计台账此前只存进程内：Emit 的事件随 serve 重启全部消失，
// 「可审计、可追责」在跨进程口径下从未成立过。注入后**库是台账
// 真相**，进程内索引只是查询加速副本；真相通道三级降级——库写不
// 进去转 WAL 落盘缓冲（既不静默丢、也不静默当写成了），WAL 也不
// 可用进死信，恢复后由 Recover 把 WAL 补写进库。查询侧同理：注入
// 后 Search 走库，库读不出来原样上抛、**绝不静默回落内存**——回落
// 的形状正是「报告是对的、结论是错的」（探针比对了一个内存副本，
// 库里空空如也）。未注入时纯内存仍是合法的单机演练形态。
type Store interface {
	// Append 追加一条事件。只追加：审计不可删改（降级语义第 2 条）。
	Append(ctx context.Context, ev Event) error
	// Query 按检索条件查询，语义与 Audit.Search 相同
	//（过滤、时间倒序、cursor 分页、limit 收敛）。
	Query(ctx context.Context, q SearchQuery) (SearchResult, error)
}

// 契约卡声明的阈值。
const (
	TimeoutSearch = 3 * time.Second
	MaxRetries    = 5 // 失败重试 5 次后进入死信队列并告警
	DefaultLimit  = 50
	MaxLimit      = 200
)

// 指标名。
const (
	MetricEmitTotal       = "aei_audit_emit_total"
	MetricEmitFailTotal   = "aei_audit_emit_fail_total"
	MetricDeadLetterTotal = "aei_audit_deadletter_total"
	MetricExportJobsTotal = "aei_audit_export_jobs_total"
	MetricSearchLatencyMS = "aei_audit_search_latency_ms"
)
