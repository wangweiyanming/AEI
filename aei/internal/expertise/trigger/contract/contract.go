// Package contract 定义 **C12 Expertise 触发器**（Expertise Trigger）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：依据 `triggers` 定义（keyword / api_event）
//     判定何时启用本专业技能包的经验参与推理
//   - 接口：`Evaluate(context) -> []TriggerHit`；`Reload`。同步调用，高频路径
//   - 输入：`context{ text?, events? }`；`triggers` 定义来自 C11 包内容
//   - 输出：成功 `[]TriggerHit{ package_ref, trigger_id, matched_on, score }`（可为空数组）
//   - 错误码：`TRG-400-001` triggers 定义非法；`TRG-404-002` 目标包不存在；
//     `TRG-409-003` 条件冲突
//   - 超时与重试：判定阈值 50ms，**不重试**；条件变更即时生效无需重启
//   - 降级：不可用→**不触发**（保守策略），并记录未命中原因供排查；
//     **宁可漏触发，不可误触发不相关场景**
//   - 依赖：C11 专业技能包仓库、C07 Expertise 管理器、旧C52 触发器服务
//   - 指标：`aei_exptrigger_eval_total`、`aei_exptrigger_hit_total`、
//     `aei_exptrigger_latency_ms`
//   - 契约 v1。**两类触发条件的判定语义冻结**（Lite 已删除 sensor_pattern）；新增触发类型需同步 C11 包 Schema
//
// 四条本组件自己的硬边界：
//
//  1. **判定只在内存里发生。** 触发条件在 `Reload` 时一次性编译成判定规则，
//     `Evaluate` 只读编译产物、不做任何 I/O。这不是为了快而快——
//     `Evaluate` 挂在推理热路径上（阈值 50ms），一旦它在里面调依赖，
//     一次依赖抖动就会让"这个包该不该启用"随网络状况漂移，
//     而触发判定必须是**确定性的**：同样的上下文永远得到同样的结论
//  2. **不可用时什么都不触发。** 条件没加载、依赖不可用、去抖服务报错，
//     一律返回空结果而不是"猜一个最像的包"。误启用一个不相关的专业技能包，
//     代价是模型被一堆无关经验带偏；漏启用只是这一轮没用上，下一轮还有机会
//  3. **未命中必须留得下原因。** 判定结果只有"命中"和"没命中"两种，
//     而"没命中"里藏着绝大多数问题：条件写错了、字段名对不上、
//     事件名没带。不留原因，排查就只能靠猜
//  4. **score 表达的是该类信号的可信等级，不是信号强度。**
//     随工况漂移的分数既没法设阈值，也没法在包之间比较（详见 `ScoreOf`）
//
// **本组件不 import C11 / C07 / 旧C52 的包**：契约自带端口投影，由装配层适配
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C12"

// Domain 错误码域。
const Domain = "TRG"

// EvalBudget 契约卡给出的判定阈值。
//
// 实现**不在内部起定时器**：截断扫描会让"哪些包被跳过了"变成不确定的，
// 那正好毁掉第 3 条硬边界（未命中要能查）。50ms 由调用方设进 ctx，
// 实现只负责把实际耗时记进直方图与健康态。
const EvalBudget = 50 * time.Millisecond

// 规模上限（工程补充：契约卡未给，但热路径上的入参必须有界）。
const (
	// MaxPackages 单次判定可显式指定的候选包上限。
	MaxPackages = 512
	// MaxTextLen 参与关键词匹配的文本上限（字节）。
	//
	// 超长文本（整篇文档）参与子串扫描会很慢，而"是不是提到了某个关键词"
	// 这件事在 64KB 以内已经有答案了。
	MaxTextLen = 64 * 1024
	// MaxTriggers 单个包的条件条数上限。
	MaxTriggers = 256
	// MaxMisses 保留的未命中原因条数（超出丢弃最旧的）。
	MaxMisses = 64
)

// 两类触发条件——**冻结**，新增类型需同步 C11 包 Schema。
const (
	// KindKeyword 文本关键词命中。
	KindKeyword = "keyword"
	// KindEvent 外部系统上报的事件名命中。
	KindEvent = "api_event"
)

// 两类信号的命中分值——**冻结**。
//
// score 表达的是"这一类信号本身有多可信"，不是"这个信号有多强"：
//   - `api_event` 1.0：事件名是外部系统**显式声明**的，不是从文本里猜出来的
//   - `keyword` 0.6：文本里**提到**"振动异常"，不等于真的需要这套专业技能，
//     可能只是复述别人的话
//
// 为什么不按"超阈值多少"给分：那样分数会随工况漂移，既设不了阈值，
// 也没法在两个包之间比较——而这个 score 的唯一用途恰恰是排序与过滤。
const (
	ScoreEvent   = 1.0
	ScoreKeyword = 0.6
)

// ScoreOf 按类型取命中分值；未知类型给 0（即不参与命中）。
//
// 未知类型给 0 而不是报错：新类型的条件在编译期就会被拒（见 `Condition.Validate`），
// 走到这里的只可能是实现自己的疏漏，让它"不命中"比让它崩掉安全。
func ScoreOf(kind string) float64 {
	switch kind {
	case KindEvent:
		return ScoreEvent
	case KindKeyword:
		return ScoreKeyword
	}
	return 0
}

// 契约卡定义的指标名。
const (
	MetricEvalTotal = "aei_exptrigger_eval_total"
	MetricHitTotal  = "aei_exptrigger_hit_total"
	MetricLatencyMs = "aei_exptrigger_latency_ms"
)

// 契约卡定义的错误码。
var (
	// ErrTriggerInvalid triggers 定义非法。
	ErrTriggerInvalid = errors.New(errors.NewCode(Domain, errors.BadRequest, 1),
		"triggers 定义非法")
	// ErrPackageNotFound 目标包不存在。
	ErrPackageNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 2),
		"目标包不存在")
	// ErrConflict 条件冲突。
	//
	// 具体判据见 `Condition.Validate`：一条条件里同时给出两种以上触发方式，
	// 是"且"还是"或"无从判断。**这种歧义不能靠猜来消解**——
	// 猜成"或"会误触发，猜成"且"会漏触发，而两者都会让包作者的意图失真。
	ErrConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3),
		"触发条件冲突")
	// ErrBadRequest 请求入参非法（工程补充）。
	//
	// 与 400-001 分开：400-001 说的是"包里的 triggers 这份**数据**有问题"
	// （改包），400-004 说的是"这次**请求**有问题"（改调用方）。
	// 合成一个码时，运维看到"定义非法"会先去翻 yaml，白跑一趟。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 4),
		"触发判定请求非法")
	// ErrUnavailable 触发条件不可用（工程补充）。
	//
	// 契约卡没列这个码，但"不可用→不触发"这条降级要求必须有个载体：
	// 条件没加载时若返回 `(空数组, nil)`，调用方根本分不清
	// "确实没有包该启用"和"判定根本没工作"——而后者的正确反应是告警，不是继续。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4),
		"触发条件不可用")
)

// Condition 一条触发条件——C11 `Trigger` 在本组件侧的投影。
//
// 两个字段**互斥**；同时给出两个即 409 冲突。
type Condition struct {
	// ID 条件标识；为空时由编译期按包内下标补（`t0`、`t1` …）。
	//
	// 用下标是因为 C11 的 `Trigger` 没有 id 字段，而 `TriggerHit.trigger_id`
	// 必须能让人回指到包里那一条——下标在**同一版本内**是稳定的，
	// 版本的差异由 `PackageRef` 承担。
	ID string `json:"id,omitempty"`
	// Keyword 文本关键词。
	Keyword string `json:"keyword,omitempty"`
	// APIEvent 外部系统上报的事件名，如 `sensor_alert`。
	APIEvent string `json:"api_event,omitempty"`
}

// Kind 本条件的类型；两种都为空时返回空串。
func (c Condition) Kind() string {
	switch {
	case c.Keyword != "":
		return KindKeyword
	case c.APIEvent != "":
		return KindEvent
	}
	return ""
}

// Validate 校验单条条件。
//
// 两种触发方式均未给出 → `TRG-400-001`（定义非法）；
// 同时给出两种 → `TRG-409-003`（条件冲突）。
func (c Condition) Validate() error {
	n := 0
	if c.Keyword != "" {
		n++
	}
	if c.APIEvent != "" {
		n++
	}
	if n == 0 {
		return errors.New(ErrTriggerInvalid.Code, "两种触发方式均未给出")
	}
	if n > 1 {
		return errors.New(ErrConflict.Code,
			"一条条件同时给出 "+itoa(n)+" 种触发方式，语义不明："+c.describe())
	}
	switch c.Kind() {
	case KindKeyword:
		if strings.TrimSpace(c.Keyword) == "" {
			return errors.New(ErrTriggerInvalid.Code, "keyword 不能是空白")
		}
	case KindEvent:
		if strings.TrimSpace(c.APIEvent) == "" {
			return errors.New(ErrTriggerInvalid.Code, "api_event 不能是空白")
		}
	}
	return nil
}

// describe 条件摘要（错误文案用）。
func (c Condition) describe() string {
	switch {
	case c.Keyword != "":
		return "keyword=" + c.Keyword
	case c.APIEvent != "":
		return "api_event=" + c.APIEvent
	}
	return "(空)"
}

// TriggerSet 一个包的触发条件集合（C11 `Package.Triggers` 的投影）。
type TriggerSet struct {
	// PackageRef 包引用（`domain/name@version`），必填。
	PackageRef string `json:"package_ref"`
	// Version 版本号，用于"只重编译变化了的包"。
	Version string `json:"version,omitempty"`
	// Conditions 条件列表；**为空表示该包不自动触发**，不是错误。
	Conditions []Condition `json:"conditions,omitempty"`
}

// Validate 集合级校验：只有引用为空才是硬性非法。
func (t TriggerSet) Validate() error {
	if strings.TrimSpace(t.PackageRef) == "" {
		return errors.New(ErrTriggerInvalid.Code, "缺少 package_ref")
	}
	if len(t.Conditions) > MaxTriggers {
		return errors.New(ErrTriggerInvalid.Code,
			"条件条数超过上限 "+itoa(MaxTriggers)+"："+itoa(len(t.Conditions)))
	}
	return nil
}

// Context 一次判定的上下文。
//
// 契约卡给的是 `context{ text?, events? }`；`Events` 与后面几个
//
//	steering 字段是**工程补充**，理由逐条写在字段注释里——
//	它们不改变两类条件的判定语义（那才是契约冻结的部分）。
type Context struct {
	// Text 参与关键词匹配的文本。
	Text string `json:"text,omitempty"`
	// Events 本次携带的事件名（工程补充）。
	//
	// 契约卡的 context 里没有事件名的位置，而 `api_event` 的比对对象
	// 恰恰是事件名。把它塞进 `text` 意味着"这个包靠什么触发"要取决于
	// 包作者挑了文本里哪个词——那是个要靠猜才能接上的约定。
	// 给一个具名字段，判定语义不变，只是取值位置明确了。
	Events []string `json:"events,omitempty"`
	// Packages 限定候选包（工程补充，可空）。
	//
	// 可空表示"全部已加载的包"。显式指定时用于分域判定
	// （例如只让"工业制造"域的包参与），也用于 404-002 的判定。
	Packages []string `json:"packages,omitempty"`
	// MinScore 命中分值下限（工程补充，0 表示不过滤）。
	MinScore float64 `json:"min_score,omitempty"`
	// Limit 最多返回几条（工程补充，0 表示不限）。
	Limit int `json:"limit,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// TriggerHit 一条命中。
type TriggerHit struct {
	// PackageRef 命中的包。
	PackageRef string `json:"package_ref"`
	// TriggerID 命中的条件标识。
	TriggerID string `json:"trigger_id"`
	// MatchedOn 命中依据（人读 + 可回指到条件原文）。
	MatchedOn string `json:"matched_on"`
	// Score 命中分值（见 `ScoreOf`）。
	Score float64 `json:"score"`
	// Kind 触发类型（工程补充：输出 Schema 的四个字段不变，加一个可选字段
	// 让调用方不必去 `matched_on` 里做字符串切分）。
	Kind string `json:"kind,omitempty"`
}

// Miss 一条未命中原因。
//
// 契约卡要求"记录未命中原因供排查"，但 `Evaluate` 的返回值只有命中列表；
// 未命中原因另开一路返回（`Trigger.Misses`），
// 免得为了可观测性把热路径的返回结构撑大。
type Miss struct {
	// PackageRef 被判定的包。
	PackageRef string `json:"package_ref"`
	// TriggerID 被判定的条件（包级原因时为空）。
	TriggerID string `json:"trigger_id,omitempty"`
	// Kind 条件类型（包级原因时为空）。
	Kind string `json:"kind,omitempty"`
	// Reason 未命中原因。
	Reason string `json:"reason"`
}

// Source 触发条件来源（C11 侧投影）。
type Source interface {
	// List 列出全部候选包的触发条件。
	//
	// 一次列全部而不是按包 Fetch：`Reload` 是低频操作（条件变更时），
	// 一次遍历换来的是"实现不必维护包清单"——
	// 包被删了、新包发布了，都只反映在 List 的返回值里。
	List(ctx context.Context) ([]TriggerSet, error)
}

// Throttle 去抖与去重端口（旧C52 触发器服务侧投影）。
//
// **可为 nil**：旧C52 未落地前不去抖。去抖是抑制，不是判定，
// 缺了它只会多触发，不会误触发——方向是安全的。
type Throttle interface {
	// Allow 判断本次命中是否应当上报；返回 false 表示抑制。
	//
	// **出错按 false 处理**（不触发）：去抖服务不可用时，
	// 放行会让同一个包在每一轮推理上重复触发，
	// 而抑制只是这一轮没触发。
	Allow(ctx context.Context, key string, at time.Time) (bool, error)
}

// Trigger 是 C12 的对外契约。
type Trigger interface {
	// Evaluate 判定哪些专业技能包应当参与本次推理。
	//
	// 返回**空数组**表示"没有包该启用"，这是合法且常见的结果；
	// 返回错误表示"判定没工作"——调用方必须区分这两者。
	Evaluate(ctx context.Context, c Context) ([]TriggerHit, error)
	// Reload 重新加载并编译触发条件（**条件变更即时生效，无需重启**）。
	//
	// 条件被剔除时仍然返回错误码告知，但**新集合已经生效**——
	// 见 `Compile` 的注释：一条坏条件不该让同批次的其它更新一起卡住。
	Reload(ctx context.Context) error
	// Misses 最近一次判定的未命中原因（工程补充，供排查）。
	Misses() []Miss
	// Health 三态健康检查。
	Health() health.Report
}

// ---------- 内部小工具 ----------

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
