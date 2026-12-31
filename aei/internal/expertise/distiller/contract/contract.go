// Package contract 定义 **C09 精华萃取器**（Experience Distiller）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：从原始输入中识别可复用经验要素（判断逻辑、阈值、处置路径、误区与例外），
//     并做去重消歧与冲突检测
//   - 接口：`Distill(rawIDs, options) -> Draft`；`Confirm(draftID, decisions) -> EntryIDs`。
//     萃取可长耗时，确认同步
//   - 输入：`Distill{ raw_ids*, target_package*, options{ dedupe, conflict_check } }`；
//     `Confirm{ decisions*[]{ entry_id, action: accept|reject|modify, content? }, idempotency_key* }`
//   - 输出：`Draft{ entries[]{ id, type: logic|threshold|path|pitfall|exception,
//     content, conflicts[], source_refs[] } }`；确认后返回固化条目 ID
//   - 错误码：`EXT-400-001` 原料不存在；`EXT-422-002` 存在未解决冲突（**阻断固化**）；
//     `EXT-409-003` 草稿已被确认
//   - 超时与重试：萃取 30—120s（含模型调用），确定性可重放；**确认操作需幂等键**
//   - 降级：**萃取结果必须经专家确认才生效，绝不自动写入**；
//     模型不可用→返回失败而非半成品；冲突条目高亮且不被静默覆盖
//   - 依赖：C08 原始经验库、C07 Expertise 管理器、C01 模型网关、C10 经验评估器
//   - 指标：`aei_distill_draft_total`、`aei_distill_conflict_total`、`aei_distill_confirmed_total`
//   - 契约 v1。`Draft` 与固化条目结构一致，便于对比回滚；萃取前后可对比是硬要求
//
// 四条本组件自己的硬边界：
//  1. **绝不自动写入**：`Distill` 只产出 `Draft`，包内容一个字节都不动。
//     "专家确认"是固化路径上唯一的开关，没有它就没有任何写入发生——
//     这是 3.3.4「萃取结果须经专家确认才可写入，不得自动生效」落在代码里的那一处
//  2. **模型不可用时返回失败，绝不返回半成品**：萃取做了一半的草稿比没有草稿更危险，
//     它会让专家以为"系统已经看懂了这些经验"。空输出、不可解析的输出、
//     来源说不清的条目，一律整批失败，不挑出"看起来还行"的几条凑数
//  3. **来源必须是本次原料的子集**：条目不带 `source_refs` 或引用了本次之外的记录，
//     一律判非法。经验之所以可信，是因为能追回原始输入；追不回的条目宁可不要
//  4. **冲突不被静默覆盖**：`ConflictCheck` 检出的冲突挂在条目上，
//     确认时对该条目 accept 即阻断固化——
//     要么 reject 要么 modify，没有"知道了但照旧"这个选项
//
// 关于固化落点：契约卡写的是"依赖 C07 Expertise 管理器"，
// 但 C07 的接口是 `Load/Match/GetVersion`——**它不提供写入**。
// 真正的写入落到专业技能包。
// 因此本组件把固化目标抽象成 `Target` 端口：
//   - 运行期由 C07 承接（C07 知道包的热加载与版本语义）
//   - C07 未落地前由装配层接到 C11 包仓库
//
// 这样"条目写进包的哪个字段"这类包结构知识留在该知道它的组件里，
// 本组件只管"专家确认了哪些条目"。
//
// **本组件不 import C08 / C07 / C11 / C01 / C05 / C10 / C26 / C21 / C25 的包**：
// 契约自带端口投影，由装配层适配。
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C09"

// Domain 错误码域。
const Domain = "EXT"

// 契约卡定义的错误码。
var (
	// ErrRawMissing 原料不存在。
	ErrRawMissing = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "萃取原料不存在")
	// ErrConflict 存在未解决冲突，**阻断固化**。
	//
	// 判据：条目上仍挂着冲突、而专家对它的决定是 accept——
	// "看见了冲突还要照原样收下"就是被阻断的那一种。
	ErrConflict = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "存在未解决的冲突，不得固化")
	// ErrAlreadyConfirmed 草稿已被确认。
	ErrAlreadyConfirmed = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "草稿已被确认")
)

// 工程补充的错误码。
var (
	// ErrBadInput 请求入参非法（raw_ids 为空、target_package 写法非法、
	// 决定项引用了草稿中不存在的条目、modify 没给 content）。
	//
	// 与 ErrRawMissing 的判据：**那是"原料在库里查不到"，这是"请求本身写得不对"**。
	ErrBadInput = errors.New(errors.NewCode(Domain, errors.BadRequest, 4), "请求入参非法")
	// ErrNoDraft 草稿不存在（工程补充：契约卡只给了 draftID，
	// 没有它就无法对"确认一个不存在的草稿"给出可判的答复）。
	ErrNoDraft = errors.New(errors.NewCode(Domain, errors.NotFound, 5), "草稿不存在")
	// ErrModelOutput 模型输出不可用（工程补充：空输出、解析失败、
	// 条目来源越界或缺失、产出的条目数为 0）。
	//
	// **这是"模型不可用→返回失败而非半成品"那一条的落点**。
	// 与 ErrUnavailable 的判据：那是"根本没调通"，这是"调通了但说的不是人话"。
	ErrModelOutput = errors.New(errors.NewCode(Domain, errors.Unprocessable, 6), "模型输出不可用")
	// ErrUnavailable 依赖不可用（工程补充：C08 读不到、C25 读不到、
	// C01 调用失败、固化目标写入失败）。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 7), "萃取依赖不可用")
	// ErrEvalBlocked 评估未通过（工程补充：C10 注入时，指标下降的条目不得沉淀）。
	ErrEvalBlocked = errors.New(errors.NewCode(Domain, errors.Unprocessable, 8), "经验评估未通过")
	// ErrForbidden 无确认权（工程补充：授权判定注入时，非本域专家不得确认）。
	ErrForbidden = errors.New(errors.NewCode(Domain, errors.Forbidden, 9), "无权确认该领域的经验条目")
)

// 契约卡声明的阈值与容量上限。
const (
	// DistillTimeout 萃取超时（契约卡：30—120s，含模型调用）。
	DistillTimeout = 120 * time.Second
	// ConfirmTimeout 确认超时（契约卡：确认同步）。
	ConfirmTimeout = 5 * time.Second
	// ReadTimeout 读取单条原料的超时。
	ReadTimeout = 2 * time.Second

	// MaxRawRecords 一次萃取的原料条数上限。
	//
	// 原料越多提示词越长，条目质量反而下降；超限即要求分批。
	MaxRawRecords = 32
	// MaxEntries 一次萃取产出的条目数上限。
	MaxEntries = 128
	// MaxSourceRefs 单条条目的来源条数上限。
	MaxSourceRefs = 32
	// MaxContentLen 单条条目正文字符数上限。
	MaxContentLen = 4096
	// MaxReasonLen 冲突原因长度上限。
	MaxReasonLen = 512
	// MaxUnparsedConflicts 单条条目保留的「读不成结构的冲突原文」条数上限。
	//
	// 模型有可能一口气吐几十条字符串冲突，草稿里跟着涨到没人看。保留前几条
	// 足够让人判断「它在说什么」，超出的并成一句「另有 N 条」——**不静默丢**，
	// 也不让一条草稿被噪声撑爆。
	MaxUnparsedConflicts = 5
	// MaxRawBytes 读回的单条原料文本字节上限。
	MaxRawBytes = 1 << 20
	// MaxDecisions 一次确认的决定项条数上限。
	MaxDecisions = 128
	// MaxRepair 模型输出解析失败后的修正次数（与 C05 契约一致：最多 1 次）。
	MaxRepair = 1
	// MaxPackageLen 目标包引用长度上限。
	MaxPackageLen = 256
	// MaxIDLen 标识长度上限（草稿 ID / 条目 ID / 已有条目 ID）。
	MaxIDLen = 128
)

// EntryType 经验要素类型——**冻结五类**。
type EntryType string

const (
	// TypeLogic 判断逻辑。
	TypeLogic EntryType = "logic"
	// TypeThreshold 阈值与指标。
	TypeThreshold EntryType = "threshold"
	// TypePath 典型处置路径。
	TypePath EntryType = "path"
	// TypePitfall 常见误区。
	TypePitfall EntryType = "pitfall"
	// TypeException 例外情形。
	TypeException EntryType = "exception"
)

// IsValidEntryType 类型取值校验。
func IsValidEntryType(t EntryType) bool {
	switch t {
	case TypeLogic, TypeThreshold, TypePath, TypePitfall, TypeException:
		return true
	}
	return false
}

// DraftStatus 草稿状态——**冻结两态**。
type DraftStatus string

const (
	// StatusDraft 待确认。
	StatusDraft DraftStatus = "draft"
	// StatusConfirmed 已确认（固化完成）。
	StatusConfirmed DraftStatus = "confirmed"
)

// DecisionAction 专家对单条条目的决定——**冻结三值**。
type DecisionAction string

const (
	// ActionAccept 采纳。
	ActionAccept DecisionAction = "accept"
	// ActionReject 驳回。
	ActionReject DecisionAction = "reject"
	// ActionModify 修改后采纳。
	ActionModify DecisionAction = "modify"
)

// IsValidAction 决定取值校验。
func IsValidAction(a DecisionAction) bool {
	switch a {
	case ActionAccept, ActionReject, ActionModify:
		return true
	}
	return false
}

// Conflict 与包内已有条目的冲突。
type Conflict struct {
	// ExistingEntryID 包内已有条目的标识。
	ExistingEntryID string `json:"existing_entry_id"`
	// Reason 冲突原因（模型给出，人类可读）。
	Reason string `json:"reason"`
	// Similarity 相似度（0—1）；模型未给时置 0 并由 `Estimated` 标记。
	Similarity float64 `json:"similarity,omitempty"`
	// Estimated 相似度是否为估计值（模型未给即 true）。
	Estimated bool `json:"estimated,omitempty"`
}

// Entry 一条萃取出的经验要素。
//
// `Content` 是条目本体（人类可读表述，必填）；
// `Condition` / `Conclusion` 只在 `logic` / `threshold` 两类上有意义——
// 固化成经验规则需要这两个字段。
// **模型没拆出条件与结论时，本组件不替它拆**：那样得到的规则是编造的。
type Entry struct {
	// ID 条目标识，草稿内唯一。
	ID string `json:"id"`
	// Type 要素类型，必填。
	Type EntryType `json:"type"`
	// Content 条目正文，必填。
	Content string `json:"content"`
	// Condition 判断条件（logic / threshold 用）。
	Condition string `json:"condition,omitempty"`
	// Conclusion 结论（logic / threshold 用）。
	Conclusion string `json:"conclusion,omitempty"`
	// Confidence 置信度；缺失置 0（**不是 0.5**——0.5 是假信号，
	// 0 会在"取最小值"的聚合里自然不过关，与 C11 同口径）。
	Confidence float64 `json:"confidence,omitempty"`
	// Conflicts 与已有条目的冲突；空数组即无冲突。
	Conflicts []Conflict `json:"conflicts,omitempty"`
	// UnparsedConflicts 模型给过、但读不成结构的冲突原文。
	//
	// 真实模型常把 `conflicts` 写成字符串数组（「与条目 X 重复」），也可能给一个单对象。
	// 形状不对**不等于没有冲突**——早先这里一个元素不是对象就整批 `EXT-422-006`，
	// 一次 JSON 偏差把「同领域继续积累经验」整路堵死，而报错指向的
	// `entries[0].conflicts[0]` 在界面上无处可改。
	//
	// 但直接丢掉更坏：冲突没被高亮，专家点「采纳」就等于原样覆盖包内已有条目，
	// 而 C09 的硬边界正是「不得静默覆盖」。所以走第三条路——原文留在这里，
	// `HasConflict` 认它，确认时被同一条闸拦下：改写即作废、驳回即放行，草稿照出。
	//
	// **边界只到「形状」**：引用了包里不存在的条目、缺 `existing_entry_id`、缺 `reason`
	// 仍然整批失败——那三种是模型对包内容判断错了，不是格式没写对；把它当成可容忍的
	// 形状问题，等于让一条凭空造出来的冲突一路走到草稿里。
	UnparsedConflicts []string `json:"conflicts_unparsed,omitempty"`
	// SourceRefs 来源的原始经验记录标识（C08 的 `RecordID`），必填且非空。
	SourceRefs []string `json:"source_refs"`
}

// HasConflict 是否仍挂着未解决的冲突。
//
// 「读不成结构的冲突」也算——**这是这一版的关键一句**：如果只认 `Conflicts`，
// 那么解析器容错之后，一条带着读不出来的冲突的条目就能被原样采纳，
// 那等于把「不静默覆盖」换成了「静默覆盖得看不出来」。
func (e Entry) HasConflict() bool {
	return len(e.Conflicts) > 0 || len(e.UnparsedConflicts) > 0
}

// Clean 正文与来源的规范化副本（去首尾空白、来源去重排序）。
//
// 只用于比较与指纹计算，**不改写原条目**。
func (e Entry) Clean() Entry {
	out := e
	out.Content = strings.TrimSpace(e.Content)
	out.Condition = strings.TrimSpace(e.Condition)
	out.Conclusion = strings.TrimSpace(e.Conclusion)
	out.SourceRefs = dedupSorted(e.SourceRefs)
	return out
}

// Key 同批内去重用键：类型 + 正文 + 条件 + 结论。
func (e Entry) Key() string {
	c := e.Clean()
	return string(c.Type) + "|" + c.Content + "|" + c.Condition + "|" + c.Conclusion
}

// Draft 一次萃取的产物——**与固化条目结构一致，便于对比回滚**。
type Draft struct {
	// ID 草稿标识。
	ID string `json:"id"`
	// TargetPackage 目标专业技能包引用（`domain/name`）。
	TargetPackage string `json:"target_package"`
	// RawIDs 本次萃取的原料记录标识。
	RawIDs []string `json:"raw_ids"`
	// Entries 萃取出的条目；**顺序稳定**（按模型输出顺序，去重后保留最先出现的）。
	Entries []Entry `json:"entries"`
	// Model 实际使用的模型标识（复盘"按哪个模型萃的"要靠它）。
	Model string `json:"model"`
	// Options 本次萃取选项。
	Options DistillOptions `json:"options"`
	// CreatedAt 草稿生成时刻。
	CreatedAt time.Time `json:"created_at"`
	// Status 草稿状态。
	Status DraftStatus `json:"status"`
	// Fingerprint 萃取请求指纹（原料 + 目标包 + 选项 + 模型）。
	//
	// **确定性可重放靠它**：同一批输入重复萃取必须得到同一份草稿。
	Fingerprint string `json:"fingerprint"`
	// Evaluated 是否经过 C10 评估；未注入评估端口时为 false。
	Evaluated bool `json:"evaluated"`
	// Replayed 是否为重放返回（同一指纹的重复萃取）。
	Replayed bool `json:"replayed,omitempty"`
	// ConfirmedAt 确认时刻；未确认为零值。
	ConfirmedAt time.Time `json:"confirmed_at,omitempty"`
	// ConfirmedBy 确认者。
	ConfirmedBy string `json:"confirmed_by,omitempty"`
	// Actor 萃取发起者。
	//
	// 与 ConfirmedBy 分工：这位答「是谁发起的萃取」，那位答「是谁确认的固化」。
	// 交付面（C33）按它判草稿归属——只有 TenantID 判不到人，同租户里
	// 别人的草稿会漏出来；判不了归属的入口宁可 403，不做存在性探针。
	Actor string `json:"actor,omitempty"`
	// PreviousVersion 固化前的包版本（回滚用）。
	PreviousVersion string `json:"previous_version,omitempty"`
	// PackageVersion 固化后的包版本。
	PackageVersion string `json:"package_version,omitempty"`
	// EntryIDs 固化后的条目标识。
	EntryIDs []string `json:"entry_ids,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// PendingConflicts 仍挂着的冲突总数（指标与告警用）。
func (d Draft) PendingConflicts() int {
	n := 0
	for _, e := range d.Entries {
		n += len(e.Conflicts)
	}
	return n
}

// DistillOptions 萃取选项（契约卡：`options{ dedupe, conflict_check }`）。
type DistillOptions struct {
	// Dedupe 是否对同批条目做去重（内容相同的合并，来源并入）。
	Dedupe bool `json:"dedupe"`
	// ConflictCheck 是否与包内已有条目做冲突检测。
	ConflictCheck bool `json:"conflict_check"`
}

// DistillRequest 萃取请求。
type DistillRequest struct {
	// RawIDs 待萃取的原始经验记录标识（C08 `RecordID`），必填且非空。
	RawIDs []string `json:"raw_ids"`
	// TargetPackage 目标专业技能包引用，必填。
	TargetPackage string `json:"target_package"`
	// Options 萃取选项。
	Options DistillOptions `json:"options,omitempty"`
	// Model 指定模型；为空时用装配层默认模型。
	Model string `json:"model,omitempty"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 入参校验：只有形态问题在这里拦，语义问题（原料在不在）交给实现。
func (r DistillRequest) Validate() error {
	if len(r.RawIDs) == 0 {
		return errors.Wrap(ErrBadInput.Code, "缺少 raw_ids", nil)
	}
	if len(r.RawIDs) > MaxRawRecords {
		return errors.Wrap(ErrBadInput.Code, "一次萃取的原料不得超过 "+itoa(MaxRawRecords)+" 条", nil)
	}
	seen := map[string]bool{}
	for _, id := range r.RawIDs {
		if strings.TrimSpace(id) == "" {
			return errors.Wrap(ErrBadInput.Code, "raw_ids 含空值", nil)
		}
		if len(id) > MaxIDLen {
			return errors.Wrap(ErrBadInput.Code, "原料标识过长："+id, nil)
		}
		if seen[id] {
			return errors.Wrap(ErrBadInput.Code, "raw_ids 重复："+id, nil)
		}
		seen[id] = true
	}
	if strings.TrimSpace(r.TargetPackage) == "" {
		return errors.Wrap(ErrBadInput.Code, "缺少 target_package", nil)
	}
	if len(r.TargetPackage) > MaxPackageLen {
		return errors.Wrap(ErrBadInput.Code, "target_package 过长", nil)
	}
	return nil
}

// Decision 专家对单条条目的决定。
type Decision struct {
	// EntryID 条目标识，必填。
	EntryID string `json:"entry_id"`
	// Action 决定，必填。
	Action DecisionAction `json:"action"`
	// Content `modify` 时的新正文，必填。
	Content string `json:"content,omitempty"`
}

// ConfirmRequest 确认请求。
type ConfirmRequest struct {
	// DraftID 草稿标识，必填。
	DraftID string `json:"draft_id"`
	// Decisions 决定项，必填且非空。
	Decisions []Decision `json:"decisions"`
	// IdempotencyKey 幂等键，必填（契约卡：确认操作需幂等键）。
	IdempotencyKey string `json:"idempotency_key"`
	// Actor 确认者，必填——**是谁确认的必须留痕**。
	Actor string `json:"actor"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 入参校验。
func (r ConfirmRequest) Validate() error {
	if strings.TrimSpace(r.DraftID) == "" {
		return errors.Wrap(ErrBadInput.Code, "缺少 draft_id", nil)
	}
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return errors.Wrap(ErrBadInput.Code, "缺少 idempotency_key", nil)
	}
	if strings.TrimSpace(r.Actor) == "" {
		return errors.Wrap(ErrBadInput.Code, "缺少 actor", nil)
	}
	if len(r.Decisions) == 0 {
		return errors.Wrap(ErrBadInput.Code, "缺少 decisions", nil)
	}
	if len(r.Decisions) > MaxDecisions {
		return errors.Wrap(ErrBadInput.Code, "一次确认的决定项不得超过 "+itoa(MaxDecisions)+" 条", nil)
	}
	seen := map[string]bool{}
	for i, d := range r.Decisions {
		if strings.TrimSpace(d.EntryID) == "" {
			return errors.Wrap(ErrBadInput.Code, "decisions["+itoa(i)+"] 缺少 entry_id", nil)
		}
		if !IsValidAction(d.Action) {
			return errors.Wrap(ErrBadInput.Code, "decisions["+itoa(i)+"].action 非法："+string(d.Action), nil)
		}
		if d.Action == ActionModify && strings.TrimSpace(d.Content) == "" {
			return errors.Wrap(ErrBadInput.Code, "decisions["+itoa(i)+"] 为 modify 但没给 content", nil)
		}
		if len(d.Content) > MaxContentLen {
			return errors.Wrap(ErrBadInput.Code, "decisions["+itoa(i)+"].content 超过正文上限", nil)
		}
		if seen[d.EntryID] {
			return errors.Wrap(ErrBadInput.Code, "decisions 对同一条目重复决定："+d.EntryID, nil)
		}
		seen[d.EntryID] = true
	}
	return nil
}

// ConfirmResult 确认结果。
type ConfirmResult struct {
	// EntryIDs 固化后的条目标识（**顺序与决定项一致，驳回的不在此列**）。
	EntryIDs []string `json:"entry_ids"`
	// PackageVersion 固化后的包版本。
	PackageVersion string `json:"package_version"`
	// PreviousVersion 固化前的包版本——**萃取前后可对比回滚靠它**。
	PreviousVersion string `json:"previous_version,omitempty"`
	// Replayed 是否为幂等重放。
	Replayed bool `json:"replayed,omitempty"`
}

// ---------- 端口投影 ----------

// RawMaterial 原始经验材料的投影（C08 / C25 侧）。
//
// `Text` 是可直接送模型的文本：文本类原料就是原文，
// 语音类原料是转写文本——**没有转写的语音原料不能用于萃取**，
// 那是"还没变成文字的经验"，硬送模型等于让它猜音频。
type RawMaterial struct {
	// ID 记录标识。
	ID string `json:"id"`
	// Domain 所属领域。
	Domain string `json:"domain,omitempty"`
	// Text 可萃取的文本。
	Text string `json:"text"`
	// SourceRef 原始内容的对象引用。
	//
	// 文本类原料的原文在 C25 里（`Get` 给转写不给本体），
	// 没有转写时按这个引用读回原文；语音与文件类没有转写就是没有可萃取文本——
	// 硬把音频字节当文本送模型，等于让它猜。
	SourceRef string `json:"source_ref,omitempty"`
	// Source 记录来源（text / voice / file）。
	Source string `json:"source,omitempty"`
	// Author 输入者。
	Author string `json:"author,omitempty"`
	// CreatedAt 输入时刻。
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// RawArchive 原始经验库端口（C08 投影）。
type RawArchive interface {
	// Get 取一条原始经验记录。
	Get(ctx context.Context, id string) (RawMaterial, error)
}

// RawContent 原始内容端口（C25 投影）。
//
// C08 的 `Get` **给转写不给原始本体**，文本类原料的原文要按引用取回。
type RawContent interface {
	// Get 按对象引用读回内容。
	Get(ctx context.Context, ref string) ([]byte, error)
}

// ModelRequest 模型调用请求的投影（C01 侧）。
type ModelRequest struct {
	// Model 模型标识。
	Model string `json:"model"`
	// System 系统提示。
	System string `json:"system"`
	// User 用户提示。
	User string `json:"user"`
	// Temperature 采样温度（萃取恒为 0：确定性可重放）。
	Temperature float64 `json:"temperature"`
	// MaxTokens 输出上限。
	MaxTokens int `json:"max_tokens,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// ModelReply 模型回复的投影。
type ModelReply struct {
	// Text 助手回复正文。
	Text string `json:"text"`
	// Model 实际服务的模型。
	Model string `json:"model,omitempty"`
	// Provider 实际服务的厂商。
	Provider string `json:"provider,omitempty"`
}

// Model 模型端口（C01 投影）。
type Model interface {
	// Chat 同步对话。
	Chat(ctx context.Context, req ModelRequest) (ModelReply, error)
}

// Parser 输出解析端口（C05 投影）。
//
// 目标结构由本组件固定（`ExtractSchema`），不在调用侧传——
// "萃取结果长什么样"是本组件的契约，不是调用方能改的参数。
type Parser interface {
	// Parse 按萃取结构解析模型输出；`maxRepair` 为允许的修正次数。
	Parse(ctx context.Context, raw string, maxRepair int) (map[string]any, error)
}

// ExistingEntry 包内已有条目（冲突检测的输入，C07 / C11 侧）。
type ExistingEntry struct {
	// ID 条目标识。
	ID string `json:"id"`
	// Type 要素类型。
	Type EntryType `json:"type,omitempty"`
	// Content 条目正文。
	Content string `json:"content"`
}

// CommitEntry 待固化的条目。
type CommitEntry struct {
	// ID 条目标识（草稿内标识，固化后由目标侧给出最终标识）。
	ID string `json:"id"`
	// Type 要素类型。
	Type EntryType `json:"type"`
	// Content 正文。
	Content string `json:"content"`
	// Condition 判断条件。
	Condition string `json:"condition,omitempty"`
	// Conclusion 结论。
	Conclusion string `json:"conclusion,omitempty"`
	// Confidence 置信度。
	Confidence float64 `json:"confidence,omitempty"`
	// SourceRefs 来源。
	SourceRefs []string `json:"source_refs"`
}

// CommitRequest 固化请求。
type CommitRequest struct {
	// PackageRef 目标包引用。
	PackageRef string `json:"package_ref"`
	// Entries 待固化条目；**只含专家 accept / modify 的条目**。
	Entries []CommitEntry `json:"entries"`
	// Actor 确认者。
	Actor string `json:"actor,omitempty"`
	// IdempotencyKey 幂等键。
	IdempotencyKey string `json:"idempotency_key"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// CommitResult 固化结果。
type CommitResult struct {
	// EntryIDs 固化后的条目标识。
	EntryIDs []string `json:"entry_ids"`
	// PackageVersion 固化后的包版本。
	PackageVersion string `json:"package_version"`
	// PreviousVersion 固化前的包版本。
	PreviousVersion string `json:"previous_version,omitempty"`
}

// Target 固化目标端口（C07 投影；C07 未落地前由 C11 包仓库承接）。
type Target interface {
	// Load 取包内已有条目（冲突检测用）；包不存在时返回空切片与 nil。
	Load(ctx context.Context, packageRef string) ([]ExistingEntry, error)
	// Commit 固化确认后的条目；返回新版本与上一版本。
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}

// EvaluateRequest 评估请求投影（C10 侧）。
type EvaluateRequest struct {
	// PackageRef 目标包引用。
	PackageRef string `json:"package_ref"`
	// EntryIDs 待评估条目。
	EntryIDs []string `json:"entry_ids"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// EvaluateReport 评估报告投影（C10 侧）。
type EvaluateReport struct {
	// Passed 是否通过。
	Passed bool `json:"passed"`
	// Reason 未通过原因。
	Reason string `json:"reason,omitempty"`
	// Evaluated 是否**真的评估过**。
	//
	// 为什么需要这个字段：`Passed=true` 有两种截然不同的来源——
	// "评过了且通过"与"压根没评（目标包没配评估用例集）"。
	// 只看 Passed 会把后者当成前者，草稿因此被标成 `Evaluated=true`，
	// 下游就会以为这批条目已经过验证。
	// **"没评估"必须可查**，与"注入端口时标 false"是同一条原则的两处落地。
	Evaluated bool `json:"evaluated"`
}

// Evaluator 经验评估端口（C10 投影，可选）。
//
// 未注入时本组件不做评估判定，草稿标记 `Evaluated=false`——
// **"没评估"必须可查**，不能让下游以为这批条目已经过验证。
type Evaluator interface {
	// Evaluate 验证待固化条目是否提升判断质量。
	Evaluate(ctx context.Context, req EvaluateRequest) (EvaluateReport, error)
}

// Authorizer 确认权判定端口（C26 投影，可选）。
//
// 契约卡把固化挂在"专家确认"上，谁算本域专家由授权系统说了算。
// 取不到判定时按"不允许"处理（fail-closed），绝不把权限系统关掉。
type Authorizer interface {
	// CanConfirm 判定 actor 能否确认该领域的经验条目。
	CanConfirm(ctx context.Context, actor, domain, tenantID string) (bool, string, error)
}

// AuditEvent 审计事件投影（C21 侧）。
type AuditEvent struct {
	// Action 动作（distill / confirm / confirm_blocked）。
	Action string `json:"action"`
	// Actor 操作者。
	Actor string `json:"actor"`
	// Target 目标（`draft:<id>` 或 `package:<ref>`）。
	Target string `json:"target"`
	// Detail 详情。
	Detail string `json:"detail,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Auditor 审计端口（C21 投影）。
type Auditor interface {
	// Emit 写一条审计事件。
	Emit(ctx context.Context, ev AuditEvent) error
}

// Alerter 告警端口。
type Alerter interface {
	// Alert 发一条告警。
	Alert(ctx context.Context, level, message string)
}

// Store 草稿存储端口（C23 投影）。
//
// 萃取与确认之间可能隔着很久（专家隔天再来确认），草稿必须能落盘。
type Store interface {
	// Put 写入或覆盖一份草稿（同一 id 的演进：draft → confirmed）。
	Put(ctx context.Context, d Draft) error
	// Get 取一份草稿；不存在返回错误。
	Get(ctx context.Context, id string) (Draft, error)
	// ByFingerprint 按指纹查草稿（确定性可重放用）；不存在返回零值与 false。
	ByFingerprint(ctx context.Context, fingerprint string) (Draft, bool, error)
	// Health 存储健康态。
	Health() health.Report
}

// Distiller 是 C09 的对外契约。
type Distiller interface {
	// Distill 从原始经验中萃取条目，产出**待确认**的草稿。
	Distill(ctx context.Context, req DistillRequest) (Draft, error)
	// GetDraft 取一份草稿（工程补充：契约卡只给了 draftID，
	// 没有读取路径就无法对"确认哪一个草稿"给出可判的答复）。
	GetDraft(ctx context.Context, id string) (Draft, error)
	// Confirm 专家确认后固化；**未确认的条目一个都不写入**。
	Confirm(ctx context.Context, req ConfirmRequest) (ConfirmResult, error)
	// Health 三态健康检查。
	Health() health.Report
}

// 常量。
const (
	// ManagerVersion 萃取口径版本（随草稿回带，便于事后对账"按哪版口径萃的"）。
	ManagerVersion = "distill@1"
	// MetricDraft 草稿总数指标。
	MetricDraft = "aei_distill_draft_total"
	// MetricConflict 冲突总数指标。
	MetricConflict = "aei_distill_conflict_total"
	// MetricConfirmed 已确认条目总数指标。
	MetricConfirmed = "aei_distill_confirmed_total"
)

// ExtractSchema 萃取输出的目标结构（JSON Schema 子集）。
//
// **结构属于本组件的契约**：调用方不能换，装配层只负责把它交给 C05。
// 放在契约里而不是实现里，是因为 C05 的适配器（装配层）也要读它——
// 两份实现各写一份 schema 迟早会长歪。
func ExtractSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"entries"},
		"properties": map[string]any{
			"entries": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					// **source_refs 故意不列为必填**：单条原料时来源唯一可推断，
					// 让解析层直接拒绝反而断了这条路径。缺来源由本组件判（见 `collect`）。
					"required": []string{"type", "content"},
					"properties": map[string]any{
						"type": map[string]any{
							"type": "string",
							"enum": []string{
								string(TypeLogic), string(TypeThreshold),
								string(TypePath), string(TypePitfall), string(TypeException),
							},
						},
						"content":     map[string]any{"type": "string"},
						"condition":   map[string]any{"type": "string"},
						"conclusion":  map[string]any{"type": "string"},
						"confidence":  map[string]any{"type": "number"},
						"source_refs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"conflicts": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type":     "object",
								"required": []string{"existing_entry_id", "reason"},
								"properties": map[string]any{
									"existing_entry_id": map[string]any{"type": "string"},
									"reason":            map[string]any{"type": "string"},
									"similarity":        map[string]any{"type": "number"},
								},
							},
						},
					},
				},
			},
		},
	}
}

// 动作常量（审计留痕用）。
const (
	// ActionDistill 萃取。
	ActionDistill = "distill"
	// ActionConfirm 确认固化。
	ActionConfirm = "confirm"
	// ActionBlocked 被阻断（冲突未解决 / 评估未过 / 无权确认）。
	ActionBlocked = "confirm_blocked"
)

// 辅助。

func dedupSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
