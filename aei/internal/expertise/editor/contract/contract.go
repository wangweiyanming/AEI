// Package contract 定义 **C13 Expertise 编辑器**（Expertise Editor）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：面向专家的可视化编辑与浏览工具，用于查看与修订专业技能包内容
//   - 接口：`Open(ref) -> PackageView`；`Edit(entry, patch) -> PackageView`；
//     `Save -> Version`；`Diff(v1, v2)`。同步调用
//   - 输入：`ref*（domain/name@version）`、`patch*（JSON Patch：{ op, path, value }）`、
//     `idempotency_key*（应用 patch 时必填）`
//   - 输出：包视图 / 新版本号 / 差异结果
//   - 错误码：`EDT-403-001` 非专家角色修改受治理字段；`EDT-400-002` patch 非法；
//     `EDT-409-003` 版本已被他人更新（需合并）
//   - 超时与重试：本地操作 1s；保存需幂等键，**冲突时要求合并而非覆盖**
//   - 降级：不可用→**只读浏览仍可用，编辑阻断**；
//     **所见必须与运行期实际加载一致**，不得出现编辑态与运行态分叉
//   - 依赖：C11 专业技能包仓库、C26 身份与访问服务、C21 审计服务
//   - 指标：`aei_editor_save_total`、`aei_editor_denied_total`、`aei_editor_conflict_total`
//   - 契约 v1。**编辑后内容与 YAML 双向一致是硬要求**；受治理字段清单由 C26 策略决定
//
// 四条本组件自己的硬边界：
//
//  1. **视图不是另一份数据。** `PackageView` 由包内容当场渲染得出，
//     不缓存、不持有自己的副本。缓存一份"视图"就会立刻出现两份真相：
//     运行期加载的是包内容，专家看到的是缓存里的那份——
//     这正是契约卡禁止的"编辑态与运行态分叉"
//  2. **保存按"我打开的那个版本"校验，而不是按"最新的那个版本"。**
//     保存前重新取一次当前版本，与打开时的版本与内容指纹比对；
//     不一致就报 409 要求合并。**覆盖别人刚提交的改动是本组件最严重的错**，
//     因为它丢的是别人的经验，而且丢得无声无息
//  3. **授权先行，改动在后。** patch 在应用之前先过一遍受治理字段判定，
//     被拒的改动一个字节都不会落到内容上——
//     先改后判的话，"改到一半被拒"留下的半成品比没改更糟
//  4. **审计绝不丢弃。** 保存写不进审计时，事件压进待补队列并在健康态里暴露，
//     下一次写操作前先补写。改包内容是一次带后果的变更，
//     没有留痕的变更等于没发生过，事后谁也说不清是谁改的
//
// **本组件不 import C11 / C26 / C21 的包**：契约自带端口投影，由装配层适配
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C13"

// Domain 错误码域。
const Domain = "EDT"

// LocalOpTimeout 契约卡给出的"本地操作 1s"。
//
// 实现**不在内部起定时器**（同 C12 的口径）：截断会让"改到哪一步了"变成不确定的。
// 预算由调用方设进 ctx，实现只负责度量与暴露。
const LocalOpTimeout = time.Second

// 规模上限（工程补充：契约卡未给，但编辑器面对的是人写的内容，必须有界）。
const (
	// MaxPatchOps 单次 Edit 的 patch 条数上限。
	MaxPatchOps = 200
	// MaxSessions 同时打开的编辑会话上限。
	//
	// 会话持有"打开时的版本与指纹"，是内存里的东西；
	// 无上限地留着等于让人开一百个标签页就能把内存吃干。
	MaxSessions = 128
	// MaxSessionAge 会话最长存活时间；超期的会话在下次访问时被回收。
	//
	// 为什么要有期限：会话里锁的是"打开时的版本"，放得越久，
	// 保存时撞上他人更新的概率越高；到期回收是提醒，不是惩罚。
	MaxSessionAge = 4 * time.Hour
	// MaxPendingAudit 待补审计事件上限（超出丢弃最旧的，并告警）。
	MaxPendingAudit = 32
	// MaxDiffChanges 单次 Diff 返回的差异条数上限。
	MaxDiffChanges = 1000
)

// 契约卡定义的指标名。
const (
	MetricSaveTotal     = "aei_editor_save_total"
	MetricDeniedTotal   = "aei_editor_denied_total"
	MetricConflictTotal = "aei_editor_conflict_total"
)

// 契约卡定义的错误码。
var (
	// ErrDenied 非专家角色修改受治理字段。
	//
	// **授权不可用时也走这个码**（fail-closed）：查不出"能不能改"的时候，
	// 按"不能改"处理。放行一次未经授权的改动，代价是受治理字段被随手改掉；
	// 拒绝一次本该放行的改动，代价只是专家多点一次。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 1),
		"无权修改受治理字段")
	// ErrPatchInvalid patch 非法。
	//
	// 涵盖三类：JSON Pointer 写不出来、op 不支持、
	// **应用之后内容不合法**（改出来的包过不了 Schema 校验）。
	// 第三类最容易漏：patch 本身挑不出毛病，但它把包改坏了——
	// 那同样是"这次编辑不能生效"。
	ErrPatchInvalid = errors.New(errors.NewCode(Domain, errors.BadRequest, 2),
		"patch 非法")
	// ErrVersionConflict 版本已被他人更新（**需合并而非覆盖**）。
	ErrVersionConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3),
		"版本已被他人更新，需合并后再保存")
	// ErrPackageNotFound 包不存在（工程补充）。
	//
	// 契约卡没列，但 `Open` 一个不存在的包必须有个明确的说法：
	// 混在 400 里会让调用方以为是自己传错了参数，实际是包根本不在库里。
	ErrPackageNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 4),
		"包不存在")
	// ErrBadRequest 请求入参非法（工程补充）。
	//
	// 与 400-002 分开：400-002 说的是"这份 **patch** 有问题"（改 patch），
	// 400-005 说的是"这次**请求**有问题"（缺幂等键、会话不存在、条目不存在）。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 5),
		"编辑请求非法")
	// ErrUnavailable 依赖不可用（工程补充）。
	//
	// "不可用→只读浏览仍可用，编辑阻断"这条降级要求必须有个载体：
	// 取不到包内容时若返回一个空视图，专家会以为这个包本来就是空的。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 6),
		"编辑依赖不可用")
)

// ---------- 内容投影 ----------

// VersionedPackage 带版本的包内容（C11 侧投影）。
type VersionedPackage struct {
	// Ref 包引用（`domain/name@version`）。
	Ref string `json:"ref"`
	// Version 当前生效版本号。
	Version string `json:"version"`
	// Content 包内容。
	Content PackageContent `json:"content"`
	// Checksum 内容指纹（见 `PackageContent.Checksum`）。
	Checksum string `json:"checksum"`
}

// PublishRequest 发布新版本（C11 侧投影）。
type PublishRequest struct {
	// Ref 包引用（`domain/name`）。
	Ref string `json:"ref"`
	// Content 编辑后的完整内容。
	Content PackageContent `json:"content"`
	// IdempotencyKey 幂等键，必填。
	IdempotencyKey string `json:"idempotency_key"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Version 保存结果——**新旧版本都带**，便于回滚与复盘。
type Version struct {
	// Ref 包引用（版本为本次生效版本）。
	Ref string `json:"ref"`
	// Version 本次生效的版本号。
	Version string `json:"version"`
	// Previous 上一个生效版本。
	Previous string `json:"previous,omitempty"`
	// CreatedAt 生效时间。
	CreatedAt time.Time `json:"created_at"`
}

// ---------- 视图 ----------

// Entry 包内一个可编辑条目。
//
// 条目索引的存在理由：`Edit(entry, patch)` 里的 `entry` 要给得出来，
// 而"包里有哪些条目、各自叫什么"不该让调用方自己去遍历内容猜。
type Entry struct {
	// Kind 条目类型：`trigger` / `prompt` / `rule` / `tool` / `workflow` / `evaluation`。
	Kind string `json:"kind"`
	// Path 逻辑路径，如 `rules/0`、`prompts/diagnosis`。
	//
	// 它不是 JSON Pointer（不带前导 `/`）：给人和 UI 定位用的，
	// patch 里的 `path` 才是标准 JSON Pointer。
	Path string `json:"path"`
	// Label 人读摘要（如规则的条件式、提示词的首行）。
	Label string `json:"label,omitempty"`
	// Governed 是否落在受治理字段下（由装配层的策略决定）。
	Governed bool `json:"governed"`
}

// PackageView 包视图——`Open` 与 `Edit` 的返回。
//
// **视图由内容当场渲染，不缓存**（硬边界第 1 条）。
// 会话里只留"打开时的版本与指纹"这两个用于并发校验的锚点。
type PackageView struct {
	// SessionID 编辑会话标识。
	SessionID string `json:"session_id"`
	// Ref 包引用（`domain/name@version`）。
	Ref string `json:"ref"`
	// BaseVersion 打开时的版本号（**保存时的比对锚点**）。
	BaseVersion string `json:"base_version"`
	// BaseChecksum 打开时的内容指纹（**版本相同但内容被改时也能发现**）。
	BaseChecksum string `json:"base_checksum"`
	// Content 当前内容（含已应用但未保存的改动）。
	Content PackageContent `json:"content"`
	// Checksum 当前内容指纹（与 BaseChecksum 不等即表示有未保存的改动）。
	Checksum string `json:"checksum"`
	// Entries 条目索引。
	Entries []Entry `json:"entries"`
	// Dirty 是否有未保存的改动。
	Dirty bool `json:"dirty"`
	// Patches 已应用的 patch 条数（累计）。
	Patches int `json:"patches"`
	// UpdatedAt 最后一次改动时间（UTC）。
	UpdatedAt time.Time `json:"updated_at"`
}

// Change 一处差异（Diff 的输出）。
//
// 用 JSON Patch 的形态表达，是为了让"差异"与"改动"共用一套结构——
// 看差异的人和做改动的人读的是同一种东西。
type Change struct {
	// Op `add` / `remove` / `replace`。
	Op string `json:"op"`
	// Path JSON Pointer。
	Path string `json:"path"`
	// Before 改前的值（add 时为空）。
	Before any `json:"before,omitempty"`
	// After 改后的值（remove 时为空）。
	After any `json:"after,omitempty"`
}

// ---------- 请求 ----------

// OpenRequest 打开请求。
type OpenRequest struct {
	// Ref 包引用（`domain/name` 或 `domain/name@version`）。
	//
	// 带版本时打开**那个确定版本**（供 Diff 与复盘）；
	// 不带版本时打开当前生效版本（日常编辑的用法）。
	Ref string `json:"ref"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// PatchOp 一条 JSON Patch 操作（RFC 6902 **子集**）。
//
// 只支持 `add` / `remove` / `replace` / `test`：
// `move` 与 `copy` 需要 `from` 字段，而契约卡给的输入 Schema 只有
// `{ op, path, value }`——**形状对不上就不做**，报 400-002 并说明原因，
// 而不是自作主张扩展输入格式。
type PatchOp struct {
	// Op 操作。
	Op string `json:"op"`
	// Path JSON Pointer（相对包根）。
	Path string `json:"path"`
	// Value 值（`add` / `replace` / `test` 必填）。
	Value any `json:"value,omitempty"`
}

// EditRequest 编辑请求。
type EditRequest struct {
	// SessionID 会话标识，必填。
	SessionID string `json:"session_id"`
	// Entry 条目逻辑路径（如 `rules/0`）；**可空**表示包级编辑。
	//
	// 它与 patch 的 `path` 分工明确：`entry` 说明"我在改哪一条"（定位与留痕），
	// `path` 是标准 JSON Pointer、始终相对包根。
	// 让 `path` 相对 `entry` 会立刻产生两套坐标，那是 bug 的温床。
	Entry string `json:"entry,omitempty"`
	// Patch 改动，必填（至少一条）。
	Patch []PatchOp `json:"patch"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// SaveRequest 保存请求。
type SaveRequest struct {
	// SessionID 会话标识，必填。
	SessionID string `json:"session_id"`
	// IdempotencyKey 幂等键，必填（契约卡：应用 patch 时必填）。
	IdempotencyKey string `json:"idempotency_key"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// DiffRequest 差异请求。
type DiffRequest struct {
	// Ref 包引用（`domain/name`）。
	Ref string `json:"ref"`
	// From 起始版本，必填。
	From string `json:"from"`
	// To 目标版本，必填。
	To string `json:"to"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// ---------- 端口 ----------

// Store 包内容的来源与落点（C11 侧投影）。
type Store interface {
	// Load 按引用加载包；ref 带版本时取该版本，不带时取当前生效版本。
	Load(ctx context.Context, ref string) (VersionedPackage, error)
	// Publish 发布新版本（**不重试**，靠幂等键去重）。
	Publish(ctx context.Context, req PublishRequest) (Version, error)
}

// AuthorizeRequest 受治理字段判定请求。
type AuthorizeRequest struct {
	// Actor 操作者。
	Actor string `json:"actor"`
	// PackageRef 包引用。
	PackageRef string `json:"package_ref"`
	// Paths 本次改动命中的路径（JSON Pointer）。
	Paths []string `json:"paths"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// AuthorizeResult 判定结果。
type AuthorizeResult struct {
	// Allowed 是否全部允许。
	Allowed bool `json:"allowed"`
	// DeniedPaths 被拒的路径。
	DeniedPaths []string `json:"denied_paths,omitempty"`
	// Reason 理由（人读，进审计）。
	Reason string `json:"reason,omitempty"`
}

// Policy 受治理字段与修改权限（C26 侧投影）。
//
// **清单由策略决定，不由本组件硬编码**：哪些字段算"受治理"
// （`triggers` 影响何时启用、`rules` 影响判断依据、`evaluation` 影响放行门槛…）
// 随部署形态与合规要求变。写死在代码里，等于让策略以后改不动。
type Policy interface {
	// GovernedFields 返回该包的受治理字段清单（顶层字段名）。
	//
	// 单独开一个方法，是因为"哪些字段受治理"这件事既要给编辑前的判定用，
	// 也要在**条目索引上标出来**让专家一眼看到——
	// 看不出来哪些能动、哪些要权限，专家就只能靠试。
	//
	// 出错时返回空清单：真正的拦截由 `Authorize` 的 fail-closed 兜住，
	// 两处都按"不许改"收敛，不会出现一处放行一处拒绝。
	GovernedFields(ctx context.Context, packageRef string) ([]string, error)
	// Authorize 判定 actor 能否修改这些路径。
	//
	// **出错即拒绝**（fail-closed）：拿不到策略结论时按"不许改"处理，
	// 理由见 `ErrDenied` 的注释。
	Authorize(ctx context.Context, req AuthorizeRequest) (AuthorizeResult, error)
}

// AuditEvent 一条审计事件（C21 侧投影）。
type AuditEvent struct {
	// Ts 时间（UTC）。
	Ts time.Time `json:"ts"`
	// Actor 操作者。
	Actor string `json:"actor"`
	// Action 动作：`open` / `edit` / `save` / `denied` / `conflict`。
	Action string `json:"action"`
	// Target 目标（包引用）。
	Target string `json:"target"`
	// Result 结果：`success` / `denied` / `conflict` / `failed`。
	Result string `json:"result"`
	// Reason 理由。
	Reason string `json:"reason,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// Details 明细（patch 摘要等）。
	Details map[string]any `json:"details,omitempty"`
}

// AuditSink 审计落点（C21 侧投影）。
type AuditSink interface {
	Emit(ctx context.Context, ev AuditEvent) error
}

// ---------- 对外契约 ----------

// Editor 是 C13 的对外契约。
type Editor interface {
	// Open 打开一个包的编辑会话，返回包视图。
	Open(ctx context.Context, req OpenRequest) (PackageView, error)
	// Edit 应用一条或多条 patch，返回改动后的包视图。
	//
	// **改动只落在会话里**：保存之前包内容一个字节都不会变，
	// 这是"专家可以放心试"的前提。
	Edit(ctx context.Context, req EditRequest) (PackageView, error)
	// Save 把会话里的改动发布为新版本。
	Save(ctx context.Context, req SaveRequest) (Version, error)
	// Diff 对比两个版本的内容差异。
	Diff(ctx context.Context, req DiffRequest) ([]Change, error)
	// PendingAudit 待补写的审计事件（工程补充：审计绝不丢弃，见硬边界第 4 条）。
	PendingAudit() []AuditEvent
	// Health 三态健康检查。
	Health() health.Report
}

// ---------- 内部小工具 ----------

// TopSegment 取 JSON Pointer 的首段（受治理判定按顶层字段做）。
//
// `/rules/0/condition` → `rules`；`/` 或空 → 空串。
func TopSegment(pointer string) string {
	p := pointer
	if len(p) > 0 && p[0] == '/' {
		p = p[1:]
	}
	if p == "" {
		return ""
	}
	if i := indexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return p
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func itoa(v int) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
