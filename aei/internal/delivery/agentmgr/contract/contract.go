// Package contract 定义 **C31 Agent 管理器**（Agent Manager）的接口契约。
//
// 契约来源：设计文档 5.19（组件契约卡）+ 4.7（Agent 生命周期：状态、版本与
// 装配变更）+ 5.13（插拔）+ 5.14（统一错误结构）。
//
//   - 职责：管理同一主体持有的**多个 Agent** 的生命周期——清单、详情、修改、
//     复制、启停、版本切换与退役清理。**创建委派 C14，状态转换委派 C14**
//   - 对外接口：`StartCreate / List / Get / Update / Clone / Transit /
//     UseVersion / Retire`；`Clone` 与 `Retire` 转异步，进度经 `Progress` 查询
//   - 错误码：`AGM-404-001` Agent 不存在或不属于当前主体／`AGM-409-002` 状态机
//     不允许该转换／`AGM-422-003` 装配变更未通过校验或缺变更原因／
//     `AGM-403-004` 无权操作该 Agent／`AGM-400-005` 名称冲突或参数非法
//   - 超时：查询 2s；变更 15s；Clone / Retire 120s（异步）。**状态转换不重试**
//     ——须由人重新发起；创建沿用 C14 的阈值
//   - 降级：`suspended` 保留全部数据、可原样恢复，**停用不等于删除**；`retired`
//     才按 C22 彻底清理且不可恢复（须先取得 `confirm_token`）；版本切换失败自动
//     回退到当前生效版本；**不接受任何形式的装配描述入参**
//   - 指标：aei_agent_total（按 state 分）/ aei_agent_state_change_total /
//     aei_agent_retire_total / aei_agent_update_fail_total
//   - 版本：契约 v1。**状态枚举与 4.7 的生命周期八态完全一致且冻结**；
//     `Transit` 是唯一转换接口，本组件不得另设
//
// # 三条边界，决定了本组件的全部形状
//
// 一、**C31 不持有第二套生命周期判定**。4.7 的「允许的下一状态」那张表只存在于
// 一个地方——C14。本包**刻意不提供** `ValidNext(state)` 之类的函数：一旦提供了，
// 系统里就有两张状态机表，而它们不一致的那天，C31 会先放行一次转换，
// 再被 C14 拒掉（或者更糟：C31 先拒掉一次完全合法的 `ready -> active`，
// 而用户看到的是"启不了用"却说不出为什么）。因此 `Transit` 的判定分工是：
// **C31 只判终态**（`cre.AgentState.Terminal()`——这是 C14 的同一个方法，
// 不是抄过来的一张表），**其余一律交给 `C14.Transit` 判**，把它回的
// `CRE-409-005` 换成 `AGM-409-002` 并**原样透传「当前状态 + 允许的目标状态」**。
// 换码而不换详情，是因为调用方拿到的错误码要属于本组件（AGM 域），
// 而它需要的诊断信息（我现在是什么状态、能去哪）只能来自那张唯一的表。
//
// 二、**C31 不持有 Agent 实例本体**。清单与详情从 `C14.Store` 读，实现层一个字段
// 都不复制——本组件自己只存**C14 没有的那部分**：用户给 Agent 起的名字、描述、
// 以及它与主体的绑定关系（`Profile`）。理由与第一条同源：一旦 C31 也存一份
// 「这个 Agent 装着哪些模块」，插拔一次（5.13）之后两份就必然不同，
// 而"哪一份是真的"这个问题没有任何技术手段能回答。
// 于是 `AgentDetail` 的两个来源必须分清：`State / Version / ModulesOrder /
// Components / SnapshotRef` 来自 C14，`Name / Description` 来自本组件的 `Store`。
//
// 三、**创建只有一条路，且 `StartCreate` 只产出一个会话标识**。它接受的是
// `intent`（一句自然语言），**不接受 `modules` / `components` / `config` /
// `assembly`** —— 后者一旦被接受，5.18 的「只有对话式创建一种方式」就多了一处
// 需要各自守住的判据，而漏掉的那一处就是一条可编程创建通道。
// 本包把这个判据落成**可验证的事**：`Patch` 与 `StartCreateRequest` 都实现了
// `UnmarshalJSON`，把装配类键名记进 `AssemblyKeys()`，`Validate` 据此直接拒绝
// （`AGM-422-003` / `AGM-400-005`）。写在注释里的话，下一个写调用方的人不会读到。
//
// # 与 C14 / 旧C70 的分工
//
// C14「建一个」，C31「管多个」。旧C70 搬资产（导出与导入整份装配），C31 管身份与
// 生命周期。三者都碰 Agent，但各有各的对象：C14 的对象是**一次创建会话**，
// C31 的对象是**一个主体的 Agent 清单**，旧C70 的对象是**一份可携带的包**。
// 把其中任意两个合并，"谁负责状态转换"这个问题就会在合并后的组件里出现两次答案。
package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C31"

// Domain 错误码域。
const Domain = "AGM"

// 契约卡声明的阈值与指标（五枚）。
const (
	// TimeoutQuery 查询类入口（`List` / `Get` / `Progress`）的超时。
	//
	// 2s 而不是 15s：查询没有外部副作用，慢了就该如实慢——把它的超时放宽到
	// 与变更同级，会让"列表页转圈"变成一件要等 15 秒才能报错的事
	TimeoutQuery = 2 * time.Second
	// TimeoutChange 变更类入口（`Update` / `Transit` / `UseVersion`）的超时。
	TimeoutChange = 15 * time.Second
	// TimeoutLong 长任务（`Clone` / `Retire`）的超时，转异步。
	TimeoutLong = 2 * time.Minute

	// MetricAgentTotal Agent 数量（按 state 分）。
	MetricAgentTotal = "aei_agent_total"
	// MetricStateChangeTotal 状态转换次数。
	MetricStateChangeTotal = "aei_agent_state_change_total"
	// MetricRetireTotal 退役次数（含清理成功与失败）。
	MetricRetireTotal = "aei_agent_retire_total"
	// MetricUpdateFailTotal 变更失败次数。
	MetricUpdateFailTotal = "aei_agent_update_fail_total"
)

// 分页与名称的工程口径。
const (
	// DefaultListLimit 未指定 `Limit` 时的条数。
	DefaultListLimit = 50
	// MaxListLimit `Limit` 的上限。**超出即截断而不是报错**：
	// 一个要"全部"的调用方拿到 200 条与拿到一个报错，前者的后续动作
	// （用 cursor 翻页）与后者完全不同，而它其实只想把清单读出来
	MaxListLimit = 200
	// MaxNameLength 名称长度上限（按 rune 计，不按字节）。超过即拒绝，**不截断**。
	//
	// 按 rune 而不是 byte：按 byte 截断会把一个中文字截成半个，
	// 而半个字符在日志与界面里都渲染成一个问号，追查时看不出是截断造成的
	MaxNameLength = 64
	// MaxDescriptionLength 描述长度上限（按 rune 计）。
	MaxDescriptionLength = 512
)

// 契约卡定义的错误码（五枚）。
var (
	// ErrNotFound Agent 不存在或不属于当前主体。
	//
	// **"不存在"与"不是你家的"对外同码**（与 C22 / 旧C70 的口径一致）：分开报的话，
	// 一个 `agent_id` 就变成了一支可以扫描"这台机器上有哪些 Agent"的探针。
	// 这是本组件**唯一**一条覆盖两种真实情况的码，也是唯一一条允许在
	// 拿不到归属结论时直接返回的码——因为它的对外含义恰好是"我什么都不告诉你"
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 1), "Agent 不存在或不属于当前主体").AsRetryable(false)

	// ErrBadTransit 状态机不允许该转换。
	//
	// **必须回带当前状态与允许的目标状态**（4.7 原文）。只回一句"不允许"的话，
	// 调用方唯一能做的是一次次试，而"能去哪"是个确定的事实——
	// 它就在 C14 那张表里，没有理由不说出来。
	//
	// 本组件产出的这一枚只有两种来源：① 目标是终态（`Terminal()` 为真）；
	// ② `C14.Transit` 回了 `CRE-409-005`，换码后原样透传它的详情。
	// **第二种来源是常态**——第一条边界（不持有第二套判定）就是为了让它成为常态
	ErrBadTransit = errors.New(errors.NewCode(Domain, errors.Conflict, 2), "状态机不允许该转换").AsRetryable(false)

	// ErrInvalidChange 装配变更未通过校验或缺变更原因。
	//
	// 三种真实形态：① 变更请求里带了装配描述（`modules` / `components` /
	// `assembly` 一类）；② `reason` 为空（4.7「状态转换一律留痕，含操作人、
	// 时间与原因」——变更同理）；③ 装配内容自相矛盾（模块顺序里出现了
	// 未启用的模块）。
	//
	// 为什么"带了装配描述"要报 422 而不是 400：请求的**形状**没错，错的是
	// 它想通过这个入口做一件入口不负责的事。400 会让调用方以为改改参数
	// 就能走通，而它其实应该去 `C14` 的插拔入口（5.13）
	ErrInvalidChange = errors.New(errors.NewCode(Domain, errors.Unprocessable, 3), "装配变更未通过校验或缺变更原因").AsRetryable(false)

	// ErrDenied 无权操作该 Agent。
	//
	// **判定失败即拒绝，绝不 fail-open**。这是本组件唯一一条"拿不到结论时的
	// 默认动作"——其余所有软端口缺失都只是降级（少一个运行状态、少一句本地化
	// 文案），唯独授权与隔离必须 fail-closed
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 4), "无权操作该 Agent").AsRetryable(false)

	// ErrBadRequest 名称冲突或参数非法。
	//
	// "名称冲突"与"参数非法"共码，是因为它们对调用方的处置动作相同：
	// **换一个名字或换一组参数再试**。分成两码之后，调用方要写两个分支，
	// 而两个分支做的事一模一样
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 5), "名称冲突或参数非法").AsRetryable(false)
)

// 工程补充错误码（七枚）。
var (
	// ErrConfirmRequired 退役缺少或不匹配的确认令牌。
	//
	// 令牌由**实例标识 + 当前装配版本 + 是否清数据**共同派生（`ConfirmToken`），
	// 证明的是"我知道我要退役哪一个、它现在是哪一版、清不清数据"，
	// 而不是"我很确定"。只绑实例标识的话，一份昨天打开的详情页上的令牌
	// 就能退役一个今天刚升过版的 Agent——而退役是终态，不可恢复
	ErrConfirmRequired = errors.New(errors.NewCode(Domain, errors.BadRequest, 6), "退役需要确认令牌").AsRetryable(false)

	// ErrStaleVersion 携带的版本号已过期（乐观锁冲突）。
	//
	// **409 而不是 422**：参数本身没错，是"这个 Agent 在你读它之后变过了"
	// 这个状态让这次调用不成立。409 指向的是"重新读一遍再改"，
	// 而 422 会让调用方去翻自己的参数——那里没有问题
	ErrStaleVersion = errors.New(errors.NewCode(Domain, errors.Conflict, 7), "携带的版本号已过期").AsRetryable(false)

	// ErrVersionNotFound 目标配置版本不存在或不属于该 Agent。
	//
	// 与 `ErrStaleVersion` 分码：一个是"你手上的太旧"，一个是"你要的那个没有"。
	// 合成一码之后，"我按错的版本号切了一次"与"我按正确的版本号切了一次但被
	// 别人抢先改了"会得到同一个回应，而前者要重读清单、后者只要重试一次
	ErrVersionNotFound = errors.New(errors.NewCode(Domain, errors.Unprocessable, 8), "目标配置版本不存在").AsRetryable(false)

	// ErrJobNotFound 异步任务不存在（`Progress` 的 `job_id` 查无此单）。
	//
	// 与 `ErrNotFound` 分开：任务不是 Agent，混在一码里会让"我查的那个 Agent
	// 不见了"与"我查的那个任务不见了"产生同一个回应，
	// 而前者是真的要报警的事
	ErrJobNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 9), "异步任务不存在").AsRetryable(false)

	// ErrPortUnavailable 依赖端口未装配（`Details["port"]` 点名）。
	//
	// **点名而不是笼统报"依赖不可用"**：装错了端口与漏装了端口，
	// 修法一个是改装配、一个是补装配，而笼统的报错让人只能猜
	ErrPortUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 10), "依赖端口未装配").AsRetryable(true)

	// ErrPurgeFailed 隔离器（C22）未装配或清理拿不到结论。
	//
	// **必须失败，不能退化成"退役了但数据还在"**。4.7 第三条约定「`retired`
	// 才按保留策略清理」；清理没做成而实例已经置为 `retired`，用户以为数据没了，
	// 而它还在盘上——这是本组件最不能接受的一种"看起来成功了"
	ErrPurgeFailed = errors.New(errors.NewCode(Domain, errors.Unavailable, 11), "隔离器未装配或清理结论不可得").AsRetryable(true)

	// ErrCleanupPartial 清理做了一半——实例已退役，但数据没清干净。
	//
	// **不可重试**：重试就是在一个已经清到一半的
	// 库上再清一次。未清掉的清单进 `Result.Pending`，原始失败进 `Cause`。
	// 与 `ErrPurgeFailed` 的分界：那个是"一步都没走成"（可以补装配后重来），
	// 这个是"走了一段之后停住"（必须人工介入）
	ErrCleanupPartial = errors.New(errors.NewCode(Domain, errors.Unavailable, 12), "清理未完成，数据未清干净").AsRetryable(false)
)

// 契约卡冻结的枚举只有一组：生命周期八态。它**不在本包定义**，直接复用
// `cre.AgentState` —— 另立一份之后，`State` 这个字段就会有两个互不认识的类型，
// 而"什么算一个合法状态"也就有了两处答案。

// JobState 异步任务状态（三值，冻结）。
//
// **刻意没有 `cancelled`**：本组件只有两个异步任务，而两者都不可安全中止——
// `Clone` 中止会留下一个已经建好但没登记名字的半成品；`Retire` 中止会留下一个
// 已经清了一半的库。既然没有一条"取消"的路是安全的，就不提供取消入口，
// 枚举里也就不该有一个永远走不到的值——它会让人以为存在一条安全的中止路径。
type JobState string

const (
	// JobRunning 执行中。
	JobRunning JobState = "running"
	// JobSucceeded 成功。
	JobSucceeded JobState = "succeeded"
	// JobFailed 失败（原因进 `Progress.Message`）。
	JobFailed JobState = "failed"
)

// JobStates 是冻结的三值，顺序稳定（界面与日志要能 diff）。
var JobStates = []JobState{JobRunning, JobSucceeded, JobFailed}

// Terminal 报告该任务是否已到终态。
func (s JobState) Terminal() bool { return s == JobSucceeded || s == JobFailed }

// Valid 是否是可识别的任务状态。
func (s JobState) Valid() bool {
	switch s {
	case JobRunning, JobSucceeded, JobFailed:
		return true
	}
	return false
}

// 异步任务的两种操作（`Progress.Op` / `Result.Op` 的取值）。
const (
	// OpRetire 退役。
	OpRetire = "retire"
	// OpUpdate 修改（同步，但同样进 `Result.Op`）。
	OpUpdate = "update"
	// OpVersion 版本切换。
	OpVersion = "version"
	// OpTransit 状态转换。
	OpTransit = "transit"
	// OpStartCreate 发起创建。
	OpStartCreate = "start_create"
	// OpList 列清单。
	OpList = "list"
	// OpListTenant 按租户列清单。
	//
	// 与 `OpList` 分开的理由是**授权对象不同**：`OpList` 判的是
	// `agent:<user_id>`（我能不能看我名下这些），`OpListTenant` 判的是
	// `tenant:<tenant_id>`（我能不能看这个租户里所有人建的）。
	// 合成一个操作名之后，"能看自己的"与"能看整个租户的"就没法分别授权了。
	OpListTenant = "list_tenant"
	// OpGet 取详情。
	OpGet = "get"
)

// ---- 装配类键名：唯一一处「什么算装配描述」的判定 ----

// assemblyKeyNames 是**出现即视为装配描述**的 JSON 键名（归一化后比较）。
//
// 列在这里而不是让各入口自己判：`Patch` 与 `StartCreateRequest` 都靠它，
// 而"漏了一个键"的后果是一条能绕开 5.13 的装配变更通道。
// 归一化（小写、去 `_` `-` `.`）是为了让 `modulesOrder` 与 `modules_order`
// 落进同一个判断——两者的差别只是序列化风格，不构成"这不是装配描述"的理由。
var assemblyKeyNames = map[string]bool{
	"modules":         true,
	"modulesorder":    true,
	"components":      true,
	"assembly":        true,
	"assemblylogref":  true,
	"snapshot":        true,
	"snapshotref":     true,
	"flow":            true,
	"pipeline":        true,
	"configlayers":    true,
	"layers":          true,
	"modulessequence": true,
}

// normalizeKey 归一化键名：小写、去掉 `_` `-` `.` 与首尾空白。
func normalizeKey(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	r := strings.NewReplacer("_", "", "-", "", ".", "", " ", "")
	return r.Replace(k)
}

// IsAssemblyKey 报告某个键名是否属于装配描述。
func IsAssemblyKey(k string) bool { return assemblyKeyNames[normalizeKey(k)] }

// scanAssemblyKeys 从一段 JSON 对象里挑出装配类键名（按字典序返回，便于 diff）。
func scanAssemblyKeys(b []byte) []string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil
	}
	out := make([]string, 0, 2)
	for k := range raw {
		if IsAssemblyKey(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ---- 名称：唯一一处「什么算同名」的判定 ----

// NormalizeName 归一化名称：去首尾空白、把连续空白压成一个。
//
// 压空白而不是只 trim：`"客服 助手"` 与 `"客服  助手"` 在界面上看起来是同一个，
// 若判重时不归一，用户会得到两个只差一个空格、永远分不清的 Agent。
//
// **不做截断**。截断看上去很容易成全，实际上是两件事情一起发生：
// 用户输入的一串字符被静默改成另一串（他以为存下的是自己输入的），
// 而判重又恰好落在这串被改过的字上——两个前 64 字相同、后面不同的名字
// 会碰在一起，而用户看到的是“这个名字已经被占了”却找不到那个占位的人。
// 超长就该报错，让用户自己改短——他知道自己想叫什么。
func NormalizeName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	prevSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\u3000' {
			if !prevSpace {
				b.WriteByte(' ')
			}
			prevSpace = true
			continue
		}
		prevSpace = false
		b.WriteRune(r)
	}
	return b.String()
}

// NameKey 给出名称的判重键（同一主体下比较）。
//
// **大小写不敏感、空白归一**：`"Ops Bot"` 与 `"ops bot"` 是同一个名字——
// 界面上并排显示时用户分不出来，而"我有两个名字一样的 Agent"是一个
// 无法自证的困惑（他看到的两个名字确实一模一样）。
func NameKey(userID, name string) string {
	return strings.ToLower(strings.TrimSpace(userID)) + "\x00" + strings.ToLower(NormalizeName(name))
}

// ---- 归属：唯一一处「这个 Agent 属于谁」的判定 ----

// AgentResource 给出 Agent 在授权判定里的资源标识。
//
// 前缀集中在契约层，是因为 C26 的策略按字符串前缀匹配：三个入口各写一个前缀
// （`agent:` / `agent/` / 裸 id）的结果是"有一条策略只对其中一个生效"——
// 而策略没匹配上时的默认动作是**拒绝**，于是表现为"某个入口怎么点都没权限"，
// 排障时几乎不可能想到是前缀不一致
func AgentResource(agentID string) string { return "agent:" + agentID }

// TenantResource 给出租户在授权判定里的资源标识。
//
// 与 `AgentResource` 同一个理由：前缀只在契约层写一次。管理台按租户列
// Agent 判的是"我能不能看这个租户"，而 C32 的成员/授权动作的 `target`
// 也是 `tenant:<id>`——两处用同一个前缀，策略才写得出来。
func TenantResource(tenantID string) string { return "tenant:" + tenantID }

// ResourceFor 由实例自身派生隔离判定用的资源。
//
// **归属只从实例上取，不从请求里取**。请求里的 `tenant_id` 是"声称"，
// 实例上的 `TenantID` 是"事实"——用声称去填 `OwnerTenant`，等于让调用方
// 自己声明"这个 Agent 属于 t-1"，而 C22 会照这个声明放行。
// 这一个字段就是 C22 那条"资源缺失归属一律按无人认领拒绝"的入口，
// 填错了（或者留空）不是"判得松一点"，而是这条判定彻底失效
func ResourceFor(inst cre.AgentInstance) iso.Resource {
	return iso.Resource{
		Type:        iso.ResourceAgent,
		ID:          inst.AgentID,
		OwnerTenant: inst.TenantID,
		OwnerAgent:  inst.AgentID,
	}
}

// ---- 视图 ----

// AgentSummary 清单里的一行。
//
// 字段来源必须分清（见包注释第二条边界）：`State / Version / CreatedAt /
// UpdatedAt / Fingerprint / TenantID / OwnerID` 来自 C14 的实例，
// `Name / Named` 来自本组件的 `Profile`。实现层不得把它们混存。
type AgentSummary struct {
	// AgentID 实例标识（来自 C14）。
	AgentID string `json:"agent_id"`
	// Name 用户给它起的名字（来自本组件的 `Profile`；可能为空）。
	Name string `json:"name"`
	// Named 是否已经有人给它起过名字。
	//
	// **必须有这一位**：`Name` 为空时无法区分"还没起名"与"起了一个空名字"，
	// 而界面层要根据它决定"显示占位提示"还是"显示名字"。
	// 用一个空串去表达"未命名"，界面就只能显示一个空白的标题
	Named bool `json:"named"`
	// State 生命周期状态（八态之一，来自 C14）。
	State cre.AgentState `json:"state"`
	// Version 装配版本号（来自 C14，**从 1 起，每次装配变更递增**）。
	//
	// 它与 `UseVersionRequest.ConfigVersion` 不是同一个东西：那个是 旧C38 发布的
	// 配置版本**标识**（字符串），这个是 C14 的装配版本**计数**（整数）。
	// 两者都叫 version，字段名上不做区别的话，"我用配置版本号去切装配版本"
	// 这种错误会一路走到 C14 才被发现
	Version int `json:"version"`
	// CreatedAt 创建时刻（来自 C14）。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次变更时刻（来自 C14）。
	UpdatedAt time.Time `json:"updated_at"`
	// Fingerprint 装配内容指纹（来自 C14）。
	Fingerprint string `json:"fingerprint"`
	// TenantID 归属租户（来自 C14）。
	TenantID string `json:"tenant_id,omitempty"`
	// OwnerID 归属主体（来自 C14）。
	OwnerID string `json:"owner_id,omitempty"`
}

// ComponentRef 详情里的一个组件条目（`components[]{ code, version }`）。
//
// 名字带 Ref 后缀而不是叫 `Component`：本包已有一个 `Component = "C31"` 的常量，
// 同包内不能同名。而那个常量是每个组件契约包的固定形状（架构门禁按它核对编号），
// 不能为了给一个视图结构让位而改名。
type ComponentRef struct {
	// Code 组件编号（`C14` 一类）。
	Code string `json:"code"`
	// Version 组件版本。
	Version string `json:"version,omitempty"`
}

// AgentDetail 详情（在摘要之上补装配视图）。
type AgentDetail struct {
	// AgentSummary 摘要部分（JSON 里平铺）。
	AgentSummary
	// Description 描述（来自本组件的 `Profile`）。
	Description string `json:"description,omitempty"`
	// Modules 启用的模块（来自 C14）。
	Modules []cre.Module `json:"modules,omitempty"`
	// ModulesOrder 模块顺序（来自 C14，**冻结字段**）。
	ModulesOrder []cre.Module `json:"modules_order,omitempty"`
	// Components 组件清单（来自 C14）。
	Components []ComponentRef `json:"components,omitempty"`
	// SnapshotRef 当前装配版本快照引用（来自 C14）。
	SnapshotRef string `json:"snapshot_ref,omitempty"`
	// AssemblyLogRef 装配记录引用（来自 C14，**必填**：每一步可回溯）。
	AssemblyLogRef string `json:"assembly_log_ref,omitempty"`

	// 没有 `ConfigVersion` / `ConfigFingerprint`。
	//
	// 这两位看上去很自然，但 旧C38 没有“某个 Agent 当前生效哪个配置版本”的查询：
	// `Active()` 给的是**整个部署当前生效的那一份**，不是某个 Agent 的。
	// 拿它去填这两位，给出的就是一个看起来很确切、实际上不属于这个 Agent 的结论。
	// 要看配置版本，直接向 旧C38 要——它才知道自己管的是什么范围
}

// SessionRef 创建会话的引用（`StartCreate` 的唯一产出）。
//
// **它只描述一次对话**：没有 `agent_id`、没有模块、没有装配。会话走完之后，
// 实例由 `C14.Commit` 产出，而那时它的标识只能从 C14 拿到——
// 在这里预先给一个"将来会是这个 id"，等于本组件也开始"知道"实例标识了
type SessionRef struct {
	// SessionID 会话标识。
	SessionID string `json:"session_id"`
	// UserID 发起主体。
	UserID string `json:"user_id"`
	// Locale 语言。
	Locale string `json:"locale,omitempty"`
	// Seq 当前轮次（从 0 起）。
	Seq int `json:"seq"`
	// Question 第一问（C14 已经把问题给出来了，不再要调用方多问一次）。
	Question *cre.Question `json:"question,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// Result 变更类入口的结果。
type Result struct {
	// OK 是否成功。**恒等于 `err == nil`**。
	OK bool `json:"ok"`
	// Op 本次操作（`clone` / `retire` / `update` / `version` / `transit`）。
	Op string `json:"op"`
	// AgentID 目标实例。
	AgentID string `json:"agent_id,omitempty"`
	// Version 装配版本号（变更后的值）。
	Version int `json:"version,omitempty"`
	// State 变更后的状态。
	State cre.AgentState `json:"state,omitempty"`
	// JobID 任务标识（异步时用）。
	JobID string `json:"job_id,omitempty"`
	// Cleaned 清理掉的资源类别（来自 `iso.PurgeResult.DeletedCounts` 的键）。
	Cleaned []string `json:"cleaned,omitempty"`
	// Pending 清理中断时未清掉的清单（`iso.PurgeResult.Pending`）。
	Pending []string `json:"pending,omitempty"`
	// Reason 变更原因（回带，便于与审计对齐）。
	Reason string `json:"reason,omitempty"`
}

// Progress 异步任务的进度。
type Progress struct {
	// JobID 任务标识。
	JobID string `json:"job_id"`
	// Op 操作（`clone` / `retire`）。
	Op string `json:"op"`
	// State 任务状态（三值）。
	State JobState `json:"state"`
	// Step 当前步骤（人可读）。
	Step string `json:"step,omitempty"`
	// AgentID 目标实例（`clone` 时是源实例）。
	AgentID string `json:"agent_id,omitempty"`
	// NewAgentID 新建出来的实例（`clone` 成功后才填）。
	NewAgentID string `json:"new_agent_id,omitempty"`
	// Message 失败原因或进度说明。
	Message string `json:"message,omitempty"`
	// TenantID 任务归属租户。
	//
	// 任务记录自身此前不带租户、持久化台账列写死平台租户；列按业务租户落后（C27 硬删按列删的前提），
	// 归属就从这里来——内存版无处落，字段可空
	TenantID string `json:"tenant_id,omitempty"`
	// UpdatedAt 最近更新时刻。
	UpdatedAt time.Time `json:"updated_at"`
}

// ---- 本组件自有的元数据 ----

// Profile 是 C31 对某个 Agent 的**补充元数据**。
//
// **它不含任何装配内容**（见包注释第二条边界）：只有名字、描述与归属绑定。
// 一份"顺带把模块也存下来"的 Profile 会让插拔之后的两份记录必然不一致，
// 而这份恰好是会被读出来显示给用户的那一份。
type Profile struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// UserID 归属主体（**与 C14 实例上的 `OwnerID` 同源**，此处只做索引）。
	UserID string `json:"user_id"`
	// TenantID 归属租户。
	TenantID string `json:"tenant_id,omitempty"`
	// Name 名称（已归一化，见 `NormalizeName`）。
	Name string `json:"name"`
	// NameKey 判重键（见 `NameKey`，**必须用它判重**）。
	NameKey string `json:"name_key"`
	// Description 描述。
	Description string `json:"description,omitempty"`
	// CreatedAt 首次登记时刻。
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt 最近一次修改时刻。
	UpdatedAt time.Time `json:"updated_at"`
}

// ---- 请求 ----

// StartCreateRequest 发起一次对话式创建（`StartCreate{ user_id*, locale?, intent? }`）。
//
// **五个字段，一个装配字段都没有**（见包注释第三条边界）。`Intent` 是一句
// 自然语言，不是装配描述——C14 要拿它去理解意图，而不是拿它去填模块清单。
type StartCreateRequest struct {
	// UserID 发起主体（**必填**：没有主体的会话不知道归谁）。
	UserID string `json:"user_id"`
	// Locale 语言（可空）。
	Locale string `json:"locale,omitempty"`
	// Intent 最初的一句话意图（可空）。
	Intent string `json:"intent,omitempty"`
	// TenantID 租户（隔离维度）。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`

	// assemblyKeys 反序列化时抓到的装配类键名（见 `AssemblyKeys`）。
	assemblyKeys []string
}

// AssemblyKeys 返回请求里出现过的装配类键名。
func (r StartCreateRequest) AssemblyKeys() []string { return r.assemblyKeys }

// UnmarshalJSON 抓出装配类键名。
//
// 为什么要自己实现：`encoding/json` 默认**静默丢弃**未知字段。于是
// `{"user_id":"u1","modules":["llm"]}` 会被解析成一个完全合法的请求，
// 而那个 `modules` 悄悄消失——调用方以为它传了装配描述（于是以为自己在
// "用 API 建 Agent"），系统却按"一次正常的对话"处理了。
// 两边都觉得自己是对的，直到某个 Agent 装出来的东西与预期不符。
func (r *StartCreateRequest) UnmarshalJSON(b []byte) error {
	type plain struct {
		UserID   string `json:"user_id"`
		Locale   string `json:"locale,omitempty"`
		Intent   string `json:"intent,omitempty"`
		TenantID string `json:"tenant_id,omitempty"`
		TraceID  string `json:"trace_id,omitempty"`
	}
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	r.UserID, r.Locale, r.Intent, r.TenantID, r.TraceID = p.UserID, p.Locale, p.Intent, p.TenantID, p.TraceID
	r.assemblyKeys = scanAssemblyKeys(b)
	return nil
}

// Validate 校验创建请求。
//
// 装配键必须先于「主体非空」判：一个带装配描述的请求无论主体填得对不对，
// 都不该被当成一次对话——先报"主体为空"会让调用方去补主体，然后拿到
// 同一个拒绝，只是这次理由变成了装配描述
func (r StartCreateRequest) Validate() error {
	if len(r.assemblyKeys) > 0 {
		return ErrBadRequest.Clone().
			WithDetail("field", "assembly").
			WithDetail("keys", strings.Join(r.assemblyKeys, ",")).
			WithDetail("why", "创建入口只接受一句自然语言意图；装配由 C14 的对话过程完成")
	}
	if strings.TrimSpace(r.UserID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "user_id")
	}
	if len([]rune(r.Intent)) > 2000 {
		return ErrBadRequest.Clone().WithDetail("field", "intent").
			WithDetail("why", "意图描述超过 2000 字，请概括成一句话")
	}
	return nil
}

// Filter 清单过滤条件（`List(filter)`）。
type Filter struct {
	// UserID 主体（**必填**：清单按主体隔离，没有主体就不知道该列谁）。
	UserID string `json:"user_id"`
	// TenantID 租户（可空；给了就只列该租户）。
	TenantID string `json:"tenant_id,omitempty"`
	// States 只列这些状态（空 = 不限）。含非法状态即 `AGM-400-005`。
	States []cre.AgentState `json:"states,omitempty"`
	// Keyword 名称或描述里的关键词（大小写不敏感）。
	Keyword string `json:"keyword,omitempty"`
	// ExcludeTerminal 是否排除终态（`retired` / `discarded`）。
	//
	// **零值为 false，即默认全列**。这是故意的：默认隐藏终态会让
	// "我有一个 Agent 怎么不见了"变成一个问题——而它其实还在，只是被过滤了。
	// 需要干净的列表时，调用方明确说要排除
	ExcludeTerminal bool `json:"exclude_terminal,omitempty"`
	// Limit 条数（0 = 默认 50；超过 200 按 200 截断）。
	Limit int `json:"limit,omitempty"`
	// Actor 操作者（审计用；空则取 `UserID`）。
	Actor string `json:"actor,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 校验过滤条件。
func (f Filter) Validate() error {
	if strings.TrimSpace(f.UserID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "user_id")
	}
	return validateFilterFields(f.States, f.Limit)
}

// validateFilterFields 校验两组过滤条件**共有**的字段。
//
// 抽出来的理由与 `Matches` 同一个：`States` 的合法集与 `Limit` 的下界一旦
// 有了两份实现，"管理员视图能筛、用户视图筛不动"这类现象就只能靠比对两份
// 代码才看得出来——而两边报的还是同一个 `AGM-400-00x`。
func validateFilterFields(states []cre.AgentState, limit int) error {
	for _, s := range states {
		if !s.Valid() {
			return ErrBadRequest.Clone().WithDetail("field", "states").
				WithDetail("value", string(s)).
				WithDetail("why", "只接受生命周期八态之一")
		}
	}
	if limit < 0 {
		return ErrBadRequest.Clone().WithDetail("field", "limit").WithDetail("why", "不能为负")
	}
	return nil
}

// EffectiveLimit 给出实际条数。
func (f Filter) EffectiveLimit() int {
	switch {
	case f.Limit <= 0:
		return DefaultListLimit
	case f.Limit > MaxListLimit:
		return MaxListLimit
	}
	return f.Limit
}

// Matches 报告摘要是否满足过滤条件（**实现层不得自己再写一份**）。
//
// 放在契约层的原因：清单过滤有三个容易写岔的地方（关键词大小写、
// 终态排除与显式 `States` 的优先级、`TenantID` 空表示不限），
// 各入口各写一遍之后，"用 `List` 查不到但用 `Get` 查得到"这类不一致
// 只能靠比对两份代码才发现。
//
// 优先级：**显式 `States` 优先于 `ExcludeTerminal`**。给了 `States` 就是
// "我只要这几个"，此时再排除终态等于把调用方明确要的那个状态也筛掉了
func (f Filter) Matches(s AgentSummary) bool {
	if f.TenantID != "" && s.TenantID != f.TenantID {
		return false
	}
	if len(f.States) > 0 {
		hit := false
		for _, want := range f.States {
			if want == s.State {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	} else if f.ExcludeTerminal && s.State.Terminal() {
		return false
	}
	if kw := strings.ToLower(strings.TrimSpace(f.Keyword)); kw != "" {
		if !strings.Contains(strings.ToLower(s.Name), kw) && !strings.Contains(strings.ToLower(s.AgentID), kw) {
			return false
		}
	}
	return true
}

// TenantFilter 租户视角的清单过滤条件。
//
// 为什么不是"把 `Filter.UserID` 改成可空"：`Filter.UserID` 必填是**隔离语义**
// 本身（清单按主体隔离，没有主体就不知道该列谁）。放成可空之后，用户站点
// 那条路径上只要忘了传 `user_id`，就会静默变成"列出全租户"——一个空字符串
// 不该有这个含义。因此管理员视角单独一种请求形状，`TenantID` 反过来是必填。
//
// 过滤字段（`States` / `Keyword` / `ExcludeTerminal` / `Limit`）与 `Filter`
// **同一套语义**：匹配走 `Filter` 交给 `Matches`，校验走同一个
// `validateFilterFields`。两处各写一份的结果是"同一个关键词，两个页面筛出
// 不同的东西"，而用户只会认为其中一个坏了。
type TenantFilter struct {
	// TenantID 租户（**必填**：管理员视角按租户划界，缺了就等于全库）。
	TenantID string `json:"tenant_id"`
	// States 只列这些状态（空 = 不限）。
	States []cre.AgentState `json:"states,omitempty"`
	// Keyword 名称或标识里的关键词（大小写不敏感；与 `Filter` 同一份匹配规则）。
	Keyword string `json:"keyword,omitempty"`
	// ExcludeTerminal 是否排除终态（`retired` / `discarded`）。
	ExcludeTerminal bool `json:"exclude_terminal,omitempty"`
	// Limit 条数（0 = 默认 50；超过 200 按 200 截断）。
	Limit int `json:"limit,omitempty"`
	// Actor 操作者（审计与授权的主体；必填）。
	Actor string `json:"actor,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Filter 把租户视角翻译成同一套匹配语义。
//
// 产物**只用于匹配**，不能拿去调 `List`：那个入口要求 `UserID`，
// 而这里恰好没有主体。留这个转换而不是让调用方自己拼一个 `Filter`，
// 是为了让"匹配规则只有一份"这件事在类型上就成立。
func (f TenantFilter) Filter() Filter {
	return Filter{
		TenantID: f.TenantID, States: f.States, Keyword: f.Keyword,
		ExcludeTerminal: f.ExcludeTerminal, Limit: f.Limit, TraceID: f.TraceID,
	}
}

// Validate 校验租户视角的过滤条件。
func (f TenantFilter) Validate() error {
	if strings.TrimSpace(f.TenantID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "tenant_id").
			WithDetail("why", "管理员视图必须指明租户：缺了它等于列全库")
	}
	if strings.TrimSpace(f.Actor) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "actor").
			WithDetail("why", "管理员视图必须说明是谁在看（授权与审计都要它）")
	}
	return validateFilterFields(f.States, f.Limit)
}

// EffectiveLimit 给出实际条数（与 `Filter` 同一套边界）。
func (f TenantFilter) EffectiveLimit() int { return f.Filter().EffectiveLimit() }

// Matches 报告摘要是否满足条件（与 `Filter.Matches` **同一份实现**）。
func (f TenantFilter) Matches(s AgentSummary) bool { return f.Filter().Matches(s) }

// GetRequest 取详情（`Get(id)`）。
type GetRequest struct {
	// AgentID 实例标识（**必填**）。
	AgentID string `json:"agent_id"`
	// Actor 操作者（审计用）。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 校验取详情请求。
//
// `Actor` 必填：授权判定需要一个**主体**。没有主体的读请求，
// 只能以组件自身的身份去问 C26——而那等于给了本组件一个全能身份。
func (r GetRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if strings.TrimSpace(r.Actor) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "actor")
	}
	return nil
}

// Patch 修改内容（`Update{ patch{ name?, description?, config?{} } }`）。
//
// **三个字段，没有装配位**。装配变更走 5.13 的插拔（唯一落点是 C14），
// 这里改的只是"它叫什么、怎么描述、业务配置是什么"。
// 结构上没有装配字段还不够——`encoding/json` 会静默丢弃未知键，
// 所以 `UnmarshalJSON` 把装配类键名单独抓出来（见 `AssemblyKeys`）。
type Patch struct {
	// Name 新名称（`nil` = 不改）。
	Name *string `json:"name,omitempty"`
	// Description 新描述（`nil` = 不改）。
	Description *string `json:"description,omitempty"`

	// assemblyKeys 反序列化时抓到的装配类键名。
	assemblyKeys []string
}

// AssemblyKeys 返回补丁里出现过的装配类键名。
func (p Patch) AssemblyKeys() []string { return p.assemblyKeys }

// UnmarshalJSON 抓出装配类键名（理由见 `StartCreateRequest.UnmarshalJSON`）。
func (p *Patch) UnmarshalJSON(b []byte) error {
	type plain struct {
		Name        *string `json:"name,omitempty"`
		Description *string `json:"description,omitempty"`
	}
	var q plain
	if err := json.Unmarshal(b, &q); err != nil {
		return err
	}
	p.Name, p.Description = q.Name, q.Description
	p.assemblyKeys = scanAssemblyKeys(b)
	return nil
}

// Empty 报告补丁是否什么都没改。
func (p Patch) Empty() bool {
	return p.Name == nil && p.Description == nil && len(p.assemblyKeys) == 0
}

// Validate 校验补丁。
func (p Patch) Validate() error {
	if len(p.assemblyKeys) > 0 {
		return ErrInvalidChange.Clone().
			WithDetail("field", "patch").
			WithDetail("keys", strings.Join(p.assemblyKeys, ",")).
			WithDetail("why", "装配变更须走 C14 的插拔入口（5.13），本入口只改名称、描述与业务配置")
	}
	if p.Empty() {
		return ErrBadRequest.Clone().WithDetail("field", "patch").
			WithDetail("why", "没有任何要改的字段")
	}
	if p.Name != nil {
		n := NormalizeName(*p.Name)
		if n == "" {
			return ErrBadRequest.Clone().WithDetail("field", "patch.name").
				WithDetail("why", "名称不能为空（要清空请用描述，名称是清单里的唯一可读标识）")
		}
		if len([]rune(n)) > MaxNameLength {
			return ErrBadRequest.Clone().WithDetail("field", "patch.name").
				WithDetail("why", "名称超过长度上限")
		}
	}
	if p.Description != nil {
		if len([]rune(*p.Description)) > MaxDescriptionLength {
			return ErrBadRequest.Clone().WithDetail("field", "patch.description").
				WithDetail("why", "描述超过长度上限")
		}
	}
	return nil
}

// UpdateRequest 修改（`Update{ agent_id*, patch*, reason* }`）。
type UpdateRequest struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// Patch 修改内容。
	Patch Patch `json:"patch"`
	// Reason 变更原因（**必填**：4.7 要求变更留痕含原因）。
	Reason string `json:"reason"`
	// ExpectVersion 期望的装配版本号（乐观锁；0 = 不校验）。
	//
	// 给这一位而不是让实现"读-改-写"一把：两次并发修改里，
	// 后到的那一次会把先到的悄悄覆盖掉，而界面上两个人都收到了"保存成功"。
	// 0 表示不校验，是因为很多场景（补一个描述）确实不关心版本——
	// 但**它必须是显式选择**，不能由实现替他决定
	ExpectVersion int `json:"expect_version,omitempty"`
	// Operator 操作主体（**必填**）。
	Operator string `json:"operator"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 校验修改请求。
func (r UpdateRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if strings.TrimSpace(r.Operator) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "operator")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrInvalidChange.Clone().WithDetail("field", "reason").
			WithDetail("why", "变更必须给出原因（4.7：留痕含操作人、时间与原因）")
	}
	return r.Patch.Validate()
}

// TransitRequest 状态转换（`Transit{ agent_id*, to*, reason*, idempotency_key* }`）。
//
// **它不是第二套状态机**（见包注释第一条边界）：`To` 只被原样交给
// `C14.Transit`，本组件只额外判一件事——目标是不是终态。
type TransitRequest struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// To 目标状态（**不含 `draft`**：`draft` 由创建会话进入，不是转换目标）。
	To cre.AgentState `json:"to"`
	// Reason 原因（**必填**）。
	Reason string `json:"reason"`
	// IdempotencyKey 幂等键（**必填**：状态转换不重试，但投递可能重放）。
	IdempotencyKey string `json:"idempotency_key"`
	// DryRunPassed 试跑结论（**`to == ready` 时 C14 要求**）。
	//
	// 用指针而不判值：本组件**不看它**，原样交给 C14。
	// 自己判一次就等于把「ready 的准入条件」复制了一份，
	// 而那份副本迟早会与 C14 的门禁不一致——不一致的方向一定是更松
	DryRunPassed *bool `json:"dry_run_passed,omitempty"`
	// Operator 操作主体（**必填**）。
	Operator string `json:"operator"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 校验状态转换请求。
func (r TransitRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if !r.To.Valid() {
		return ErrBadTransit.Clone().WithDetail("field", "to").
			WithDetail("value", string(r.To)).
			WithDetail("why", "只接受生命周期八态之一")
	}
	if r.To == cre.StateDraft {
		return ErrBadTransit.Clone().WithDetail("field", "to").
			WithDetail("why", "draft 由创建会话进入，不是转换目标")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrInvalidChange.Clone().WithDetail("field", "reason")
	}
	if strings.TrimSpace(r.Operator) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "operator")
	}
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "idempotency_key")
	}
	return nil
}

// RetireRequest 退役（`Retire{ agent_id*, confirm_token*, purge_data*(bool) }`；异步）。
type RetireRequest struct {
	// AgentID 实例标识。
	AgentID string `json:"agent_id"`
	// ConfirmToken 二次确认令牌（**必填**；由 `ConfirmToken` 派生）。
	//
	// 退役是**终态**：不可再启用。因此它需要的不是"我点了确定"，
	// 而是"我知道我在退役哪一个、它现在是哪一版、清不清数据"
	ConfirmToken string `json:"confirm_token"`
	// PurgeData 是否连带清理数据（`true` 才调 C22 的 `Purge`）。
	//
	// **`false` 也合法**：4.7 第三条"停用不等于删除"，退役同样可能只是
	// "不再用了"——数据按保留策略留到期限。把它做成必选 `true`，
	// 等于让每一次退役都是一次不可逆的删除
	PurgeData bool `json:"purge_data"`
	// Reason 退役原因（**必填**）。
	Reason string `json:"reason"`
	// IdempotencyKey 幂等键（**必填**）。
	IdempotencyKey string `json:"idempotency_key"`
	// Operator 操作主体（**必填**）。
	Operator string `json:"operator"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 校验退役请求。
func (r RetireRequest) Validate() error {
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if strings.TrimSpace(r.ConfirmToken) == "" {
		return ErrConfirmRequired.Clone().WithDetail("field", "confirm_token").
			WithDetail("why", "退役是终态，须先用当前版本换一个确认令牌")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrInvalidChange.Clone().WithDetail("field", "reason")
	}
	if strings.TrimSpace(r.Operator) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "operator")
	}
	if strings.TrimSpace(r.IdempotencyKey) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "idempotency_key")
	}
	return nil
}

// ConfirmToken 生成退役确认令牌。
//
// 由**实例标识 + 当前装配版本 + 是否清数据**共同派生：
//
//   - 绑实例标识，防"拿 A 的令牌退 B"
//   - 绑版本号，防"用昨天详情页上的令牌退役一个今天刚升过版的实例"——
//     而退役之后不可恢复，这一位就是"你看的那一版就是你要退的那一版"的凭据
//   - 绑 `purge_data`，防"我确认的是停用，执行的是清库"：这两个布尔值的差别
//     是不可逆的数据丢失，用一个不区分它们的令牌去确认，等于没有确认
func ConfirmToken(agentID string, version int, purgeData bool) string {
	purge := "keep"
	if purgeData {
		purge = "purge"
	}
	h := sha256.Sum256([]byte("aei-retire\x00" + agentID + "\x00" + itoa(version) + "\x00" + purge))
	return hex.EncodeToString(h[:])[:32]
}

// JobRequest 查异步任务进度（`Progress(job_id)`）。
type JobRequest struct {
	// JobID 任务标识。
	JobID string `json:"job_id"`
	// Actor 操作者（审计用）。
	Actor string `json:"actor,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// Validate 校验进度查询请求。
func (r JobRequest) Validate() error {
	if strings.TrimSpace(r.JobID) == "" {
		return ErrJobNotFound.Clone().WithDetail("field", "job_id")
	}
	return nil
}

// itoa 十进制整数转字符串（**不引 strconv**：契约层的依赖越少越好，
// 而这里只需要非负整数）。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// ActionFor 给出入口对应的授权动作（C26 的六值之一）。
//
// 集中在契约层，理由与 `AgentResource` 同源：三个入口各挑一个动作，
// 而"这个入口该判 read 还是 write"一旦有两处答案，就会出现
// "列表能看、详情看不了"这种谁也说不清的现象。
//
// **`retire` 用 `write` 而不是 `delete`**：C26 的六值里刻意没有 `delete`——
// 删除类动作由 C22 的隔离器判（`iso.ActionDelete`）。所以退役的授权判两次：
// C26 判"能不能改这个 Agent"，C22 判"能不能清它的数据"（仅在 `PurgeData`
// 为真时）。合成一次之后，"有权停用、无权清库"这种最常见的权限划分
// 就表达不出来了
func ActionFor(op string) (iam.Action, bool) {
	switch op {
	case OpStartCreate:
		return iam.ActionCreate, true
	case OpList, OpGet, OpListTenant:
		return iam.ActionRead, true
	case OpUpdate, OpRetire:
		return iam.ActionWrite, true
	case OpTransit, OpVersion:
		return iam.ActionConfigure, true
	}
	return "", false
}

// IsolationAction 给出隔离判定用的动作（C22 的四值之一）。
//
// **只有清理数据这一件事需要问它**：本组件的其余入口动的都是"这个 Agent 的
// 状态与元数据"，而那些已经在 C26 那一侧判过了。C22 管的是数据边界，
// 它唯一能回答的问题是"能不能把这些数据删掉"——那就是 `delete`
func IsolationAction(purgeData bool) (iso.Action, bool) {
	if purgeData {
		return iso.ActionDelete, true
	}
	return "", false
}

// ---- 端口 ----

// Creators 创建与转换（C14 侧投影）。
//
// **只借它的会话、转换与快照，不自己建一份实例**：另写一份之后，
// "什么算一个 Agent"就有了两处判定，而插拔（5.13）恰好会同时改动这两处。
//
// 没有 `Commit` / `Answer`：5.19 的 C31 卡面写明「C31 不设 `Answer` / `Commit`
// 入口」——多一个入口，「只有对话式创建一种方式」就多一处需要各自守住的判据。
// 本组件只把会话**交出去**（`Start`），之后由调用方直接与 C14 对话，
// 走完再回到 `Get` 看结果。
// **`Apply` 而不是 `Restore`**：`Restore` 是"把这个实例回到某个快照"，
// `agent_id` 不变；复制要的是一个**新的** `agent_id`。`Apply` 的 `create` 模式
// 恰好是"按一份已有的装配另起一个实例"，而它仍不是编程式创建入口——
// 它的输入是一份别处已由对话产出、带 `agent_id` 与指纹的快照。
//
// 没有 `Commit` / `Answer`（5.19 卡面）：多一个入口，
// 「只有对话式创建一种方式」就多一处需要各自守住的判据。
type Creators interface {
	Start(ctx context.Context, req cre.StartRequest) (cre.Session, cre.Question, error)
	Transit(ctx context.Context, req cre.TransitRequest) (cre.AgentInstance, error)
	Snapshot(ctx context.Context, agentID string) (cre.Snapshot, error)
}

// Instances 实例读取（C14.Store 侧投影）。
//
// **与 `Creators` 分成两个端口**：一个来自 C14 的 `Service`（有副作用），
// 一个来自 `Store`（只读）。合成一个之后，"只读形态"（管理控制台 C32
// 只做查询时）就没法只装配一半——而它恰好不该有写能力。
type Instances interface {
	GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, bool, error)
	ListAgents(ctx context.Context, userID string, limit int) ([]cre.AgentInstance, error)
	// ListAgentsByTenant 列出某租户的全部 Agent 实例。
	//
	// 与 `ListAgents` 分开而不是"传空 `userID` 就是全租户"：那个空字符串
	// 在现有实现里的含义是**没有过滤**（跨租户全列），拿它当"按租户列"
	// 用，等于把一个已有的宽松语义悄悄升级成另一个用途——而调用方看不出
	// 差别，直到某天多了一个租户。
	ListAgentsByTenant(ctx context.Context, tenantID string, limit int) ([]cre.AgentInstance, error)
}

// Store 本组件自有的持久化（Profile 与异步任务）。
//
// **它只存 C14 没有的东西**（见包注释第二条边界）：名字、描述、归属绑定、
// 以及异步任务的进度。任何装配内容都不进这里。
type Store interface {
	GetProfile(ctx context.Context, agentID string) (Profile, bool, error)
	PutProfile(ctx context.Context, p Profile) error
	DeleteProfile(ctx context.Context, agentID string) error
	FindByName(ctx context.Context, userID, nameKey string) (Profile, bool, error)
	PutJob(ctx context.Context, p Progress) error
	GetJob(ctx context.Context, jobID string) (Progress, bool, error)
}

// Isolator 实例与租户隔离器（C22）。
//
// **必需端口，且判定失败即拒绝**。`Purge` 只在 `RetireRequest.PurgeData`
// 为真时调用——但"必需"指的是：明知要清而拿不到它时，必须失败，
// 不能退化成"退役了但数据还在"（见 `ErrPurgeFailed`）。
//
// **没有 `Scope`**：它返回的是业务层的数据边界与配额，而本组件不消耗这两个结论，
// 也不因它们改变任何判断。在端口里声明一个从不调用的方法，
// 下一个接手的人会去猜"为什么它在这里"——而答案是"不为什么"。
// 宁可不装，不装空转端口。
type Isolator interface {
	Enforce(ctx context.Context, c iso.Context, r iso.Resource, a iso.Action) (iso.Decision, error)
	Purge(ctx context.Context, instanceID string) (iso.PurgeResult, error)
}

// Authorizer 授权（C26）。**必需端口**，判定失败即拒绝。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// Auditor 审计（C21）。方法名必须是 `Emit`。
type Auditor interface {
	Emit(ctx context.Context, e auditcontract.Event) error
}

// Localizer 取词（C29）。**软端口**——缺失时回退到内置文案，不阻断。
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
}

// Service 是 C31 的对外契约：八个契约入口 + 两个工程入口。
//
// **刻意没有 `Cancel`**：本组件只有两个异步任务，而两者都不可安全中止
// （`Clone` 中止会留下半成品，`Retire` 中止会留下清了一半的库）。
// 提供一个"取消"按钮而它其实只能在前 100ms 生效，比不提供更糟
type Service interface {
	// StartCreate 发起一次对话式创建，**只产出一个会话标识**。
	//
	// 判定顺序：**请求校验（装配键 → 参数）→ 授权（create）→ 委派 `C14.Start`
	// → 留痕**。本组件不落任何实例：会话走完之后实例由 `C14.Commit` 产出。
	StartCreate(ctx context.Context, req StartCreateRequest) (SessionRef, error)

	// List 列出主体持有的 Agent（名字来自本组件，状态与版本来自 C14）。
	//
	// 判定顺序：**过滤条件校验 → 授权（read）→ 读 C14 清单 → 合并 Profile
	// → 过滤 → 截断**。合并时 **Profile 缺失不算错误**：Agent 可能由调用方
	// 直接经 C14 创建（对话入口不经过本组件），此时它以未命名状态出现在清单里。
	List(ctx context.Context, f Filter) ([]AgentSummary, error)

	// ListTenant 列出某租户里的全部 Agent。
	//
	// 判定顺序：**条件校验（租户与操作者必填）→ 授权（read，资源
	// `tenant:<id>`）→ 读 C14 的租户清单 → 合并 Profile → 过滤 → 截断**。
	//
	// 与 `List` 的两处差别都是刻意的：授权对象是租户而不是主体命名空间；
	// 清单来源是 C14 的租户查询而不是主体查询。**其余完全同一套**——
	// 摘要形状、Profile 缺失不算错误、过滤与截断顺序、`MaxListLimit` 的取法。
	// 两条清单给出不同形状的摘要，是"同一个 Agent 在两个页面上不一样"的来源。
	ListTenant(ctx context.Context, f TenantFilter) ([]AgentSummary, error)

	// Get 取详情。
	//
	// 判定顺序：**请求校验 → 授权（read）→ 存在性与归属（404）→ 读 Profile
	// → 可选读 旧C38 配置版本**。
	Get(ctx context.Context, req GetRequest) (AgentDetail, error)

	// Update 修改名称、描述或业务配置（装配变更走 C14 的插拔，不在此处）。
	//
	// 判定顺序：**请求校验（装配键 → 原因）→ 授权（write）→ 存在性与归属
	// → 终态检查（`retired` / `discarded` 不可改）→ 乐观锁 → 名称唯一
	// → 有 `config` 则 `旧C38.Publish` → 落 Profile → 留痕**。
	Update(ctx context.Context, req UpdateRequest) (Result, error)

	// Clone 复制出一个新实例（异步）。
	//
	// 判定顺序：**请求校验 → 授权（create）→ 存在性与归属 → 名称唯一
	// → 落任务（`running`）→ 异步：读源装配快照 → `C14.Restore` 落地
	// → 落 Profile → 落任务（`succeeded`）**。
	//
	// 用 `Restore` 而不是新建一次对话：复制的是**装配**，而装配的唯一权威
	// 表示就是 C14 的快照。走一遍对话去"复现"它，等于让模型重新猜一遍用户要什么

	// Transit 状态转换（**委派 C14，本组件只判终态**）。
	//
	// 判定顺序：**请求校验 → 授权（configure）→ 存在性与归属 → 终态检查
	// → 委派 `C14.Transit`（它的 `CRE` 错误按域换码后透传详情）→ 留痕**。
	//
	// **不重试**（契约卡原文）：状态转换失败要由人重新发起——
	// 自动重试会让一次"我改主意了"被系统自己推翻
	Transit(ctx context.Context, req TransitRequest) (Result, error)

	// Retire 退役（异步；**终态，不可恢复**）。
	//
	// 判定顺序：**请求校验 → 授权（write）→ 存在性与归属 → 令牌核对
	// （实例 + 版本 + 是否清数据）→ 落任务（`running`）→ 异步：委派
	// `C14.Transit(retired)` → 若 `purge_data` 则 `C22.Purge`
	// （`iso.ActionDelete` 授权）→ 删 Profile → 留痕**。
	//
	// 清理做了一半报 `AGM-503-012`（不可重试），一步都没走成报
	// `AGM-503-011`（补装配后可重来）——两者的修法不同，不能合成一码
	Retire(ctx context.Context, req RetireRequest) (Result, error)

	// Progress 查异步任务进度。
	Progress(ctx context.Context, req JobRequest) (Progress, error)

	// Health 健康报告。
	Health() health.Report
}
