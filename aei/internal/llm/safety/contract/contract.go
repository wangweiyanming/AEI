// Package contract 定义 **C06 内容安全过滤器**（Content Filter）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：对生成结果施加生成侧即时过滤（敏感词、格式要求与合规约束）；
//     **放行与否由旧C26 负责**
//   - 接口：Filter(content, policy) -> FilterResult。同步调用，无副作用
//   - 输入：`{ content*, policy{ lexicon_ref*, rules*[] }, action_on_hit*: block|mask|flag }`
//   - 输出：`FilterResult{ passed*(bool), hits?[]{ rule_id*, locator*, action* }, masked_content? }`
//   - 错误码：SAF-400-001 策略或词库非法；SAF-422-002 命中阻断规则；
//     SAF-503-003 策略库不可用（已按最严处理）
//   - 超时：本地判定，阈值 30ms，不重试
//   - 降级：策略库不可用→**按最严策略处理并告警**（与 C28 脱敏同构，
//     绝不失效为不过滤）；命中阻断规则一律不放行；每次拦截计入 C21
//   - 依赖：旧C44 标准规范库、C28 脱敏服务、C21 审计服务
//   - 健康与指标：aei_safety_filter_total／aei_safety_block_total／
//     aei_safety_degrade_total
//   - 版本：契约 v1。**属安全强制项，不可被配置或插拔关闭**
package contract

import (
	"context"
	"regexp"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
)

// Component 组件编号。
const Component = "C06"

// Domain 错误码域。
const Domain = "SAF"

// 契约卡定义的错误码。
var (
	// ErrBadPolicy 策略或词库非法。
	ErrBadPolicy = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "策略或词库非法")
	// ErrBlocked 命中阻断规则——**一律不放行**。
	ErrBlocked = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "命中阻断规则")
	// ErrDegraded 策略库不可用；**已按最严策略处理并告警**，不是"没过滤"。
	ErrDegraded = errors.New(errors.NewCode(Domain, errors.Unavailable, 3), "策略库不可用（已按最严处理）")
)

// 契约卡声明的阈值。
const (
	// Timeout 本地判定阈值。
	Timeout = 30 * time.Millisecond
)

// 指标名。
const (
	MetricFilterTotal  = "aei_safety_filter_total"
	MetricBlockTotal   = "aei_safety_block_total"
	MetricDegradeTotal = "aei_safety_degrade_total"
)

// Action 命中后的动作——三态与契约一致。
type Action string

const (
	// ActionBlock 阻断：不放行。
	ActionBlock Action = "block"
	// ActionMask 打码：改写后放行。
	ActionMask Action = "mask"
	// ActionFlag 标记：放行但记录。
	ActionFlag Action = "flag"
)

// IsValidAction 动作枚举校验；未知一律按最严（block）处理。
func IsValidAction(a Action) bool {
	switch a {
	case ActionBlock, ActionMask, ActionFlag:
		return true
	}
	return false
}

// RuleKind 规则类别。
type RuleKind string

const (
	// KindLexicon 词库条目（字面量匹配）。
	KindLexicon RuleKind = "lexicon"
	// KindRegex 正则规则。
	KindRegex RuleKind = "regex"
	// KindFormat 格式要求（如必须包含免责声明）。
	KindFormat RuleKind = "format"
)

// IsValidRuleKind 规则类别校验。
func IsValidRuleKind(k RuleKind) bool {
	switch k {
	case KindLexicon, KindRegex, KindFormat:
		return true
	}
	return false
}

// Rule 一条过滤规则。
type Rule struct {
	// RuleID 规则标识，必填。
	RuleID string `json:"rule_id"`
	// Kind 规则类别，必填。
	Kind RuleKind `json:"kind"`
	// Pattern 匹配模式：词库条目为字面量，正则类为表达式。
	Pattern string `json:"pattern"`
	// Action 命中动作；为空时回落到 FilterRequest.ActionOnHit。
	Action Action `json:"action,omitempty"`
	// MaskWith 打码替换文本；为空时用 DefaultMask。
	MaskWith string `json:"mask_with,omitempty"`
	// Severity 严重程度。
	Severity string `json:"severity,omitempty"`
}

// DefaultMask 默认打码文本。
const DefaultMask = "***"

// Policy 过滤策略。
type Policy struct {
	// LexiconRef 词库引用（旧C44 侧），必填。
	LexiconRef string `json:"lexicon_ref"`
	// Rules 内联规则；可为空（全部来自词库）。
	Rules []Rule `json:"rules,omitempty"`
}

// Validate 策略校验：至少要有规则来源（词库引用或内联规则）。
func (p Policy) Validate() error {
	if p.LexiconRef == "" && len(p.Rules) == 0 {
		return errors.Wrap(ErrBadPolicy.Code, "policy 至少要有 lexicon_ref 或 rules 之一", nil)
	}
	for _, r := range p.Rules {
		if r.RuleID == "" {
			return errors.Wrap(ErrBadPolicy.Code, "rule_id 必填", nil)
		}
		if !IsValidRuleKind(r.Kind) {
			return errors.Wrap(ErrBadPolicy.Code, "rule.kind 非法："+string(r.Kind), nil)
		}
		if r.Pattern == "" {
			return errors.Wrap(ErrBadPolicy.Code, "rule.pattern 必填："+r.RuleID, nil)
		}
		if r.Action != "" && !IsValidAction(r.Action) {
			return errors.Wrap(ErrBadPolicy.Code, "rule.action 非法："+string(r.Action), nil)
		}
		if r.Kind == KindRegex {
			if _, err := compileRegex(r.Pattern); err != nil {
				return errors.Wrap(ErrBadPolicy.Code, "rule 正则非法："+r.RuleID, err)
			}
		}
	}
	return nil
}

// FilterRequest 过滤请求。
type FilterRequest struct {
	// Content 待过滤内容，必填（空串视为无内容，直接通过）。
	Content string `json:"content"`
	// Policy 过滤策略，必填。
	Policy Policy `json:"policy"`
	// ActionOnHit 规则未指定动作时的默认动作，必填。
	ActionOnHit Action `json:"action_on_hit"`
	// SourceRef 来源定位（写入 hit 的 locator.source_ref）；
	// 为空时回落到 DefaultSourceRef。
	SourceRef string `json:"source_ref,omitempty"`
	// TraceID 追踪标识，留痕用。
	TraceID string `json:"trace_id,omitempty"`
	// AgentID 归属智能体，留痕用。
	AgentID string `json:"agent_id,omitempty"`
}

// DefaultSourceRef 未给出来源时的回落值（生成侧内容的统一前缀）。
const DefaultSourceRef = "gen://content"

// BaselineLexiconRef 平台基线词库引用——生成侧即时过滤的默认策略来源。
//
// 放在契约层而不是实现层：调用方（C17 的 llm 收口）只许依赖契约，
// 「默认过滤用哪份基线」得有一个不 import impl 就拿得到的答案。
// 词库实现（impl/lexicon）按这个 ref 装载内置基线；接入平台词库后用
// `Register` 覆盖同名 ref 即替换，调用方一行不动。
const BaselineLexiconRef = "builtin/safety-default"

// Hit 一次命中——**必须带 locator，可回溯到内容中的具体位置**。
type Hit struct {
	// RuleID 命中的规则。
	RuleID string `json:"rule_id"`
	// Locator 5.14 全局定位结构（char_range 为字节区间）。
	Locator locator.Locator `json:"locator"`
	// Action 实际采取的动作。
	Action Action `json:"action"`
	// Severity 严重程度。
	Severity string `json:"severity,omitempty"`
}

// FilterResult 过滤结果。
type FilterResult struct {
	// Passed 是否放行。
	Passed bool `json:"passed"`
	// Hits 命中清单。
	Hits []Hit `json:"hits,omitempty"`
	// MaskedContent 打码后的内容；仅当存在 mask 动作时非空。
	MaskedContent string `json:"masked_content,omitempty"`
	// Degraded 为 true 表示策略库不可用、已按最严策略处理。
	Degraded bool `json:"degraded,omitempty"`
	// DegradedReason 降级原因。
	DegradedReason string `json:"degraded_reason,omitempty"`
	// RulesApplied 实际生效的规则条数（可观测：0 条即等于没过滤）。
	RulesApplied int `json:"rules_applied"`
}

// compileRegex 编译正则——策略校验与实现共用同一份口径。
func compileRegex(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile(pattern)
}

// Compile 暴露给实现层使用：策略已校验过，实现层仍按失败即跳过处理。
func Compile(pattern string) (*regexp.Regexp, error) { return regexp.Compile(pattern) }

// Lexicon 词库端口（旧C44 标准规范库侧）。
//
// 契约要求：词库不可用→按最严策略处理并告警，**绝不失效为不过滤**。
type Lexicon interface {
	Load(ctx context.Context, ref string) ([]Rule, error)
}

// AuditEvent 交给 C21 留痕的事件（**每次拦截都要计入**）。
type AuditEvent struct {
	Action  string    `json:"action"` // filter | block | degraded
	TraceID string    `json:"trace_id,omitempty"`
	AgentID string    `json:"agent_id,omitempty"`
	RuleID  string    `json:"rule_id,omitempty"`
	Result  string    `json:"result"`
	Detail  string    `json:"detail,omitempty"`
	At      time.Time `json:"at"`
}

// Auditor C21 留痕端口。
type Auditor func(ctx context.Context, ev AuditEvent)

// Alert 交给 旧C65 告警的事件（降级必须告警）。
type Alert struct {
	Level  string    `json:"level"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Alerter 旧C65 告警端口。
type Alerter func(ctx context.Context, a Alert)

// Filter 是 C06 的对外契约。
//
// **属安全强制项，不可被配置或插拔关闭**——本接口不提供任何
// "跳过过滤"的入口，实现也不得提供。
type Filter interface {
	Filter(ctx context.Context, req FilterRequest) (FilterResult, error)
	Health() health.Report
}
