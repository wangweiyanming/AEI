// Package lexicon 是 C06 内容安全过滤器的**内置词库实现**（Lexicon 端口）。
//
// 为什么需要它：C06 的过滤规则分两路——内联规则与词库规则。没有词库实现时，
// C06 只能靠内联规则工作，而内联规则一旦为空，`rules_applied == 0` 会被
// 健康态判为 down（"0 条规则 = 等于没过滤"）。所以内置一组基础规则，
// 让安全强制项开箱即生效。
//
// **这只是"兜底基线"，不是完整词库**：真实部署应接入 旧C44 标准规范库或平台
// 词库服务，通过 `Register` 覆盖同名 ref 即可替换，无需改代码。
package lexicon

import (
	"context"
	"sort"
	"sync"

	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// RefDefault 默认词库引用——平台基线规则。
//
// 取值唯一来源是契约层的 `BaselineLexiconRef`：调用方（C17）只依赖契约，
// 两处各写一份字面量，改一边漏另一边的那天，「默认过滤用哪份基线」就没有答案了。
const RefDefault = saf.BaselineLexiconRef

// 内置规则集标识。
const (
	refPII   = "builtin/pii"
	refAbuse = "builtin/abuse"
)

// Library 内置词库。
type Library struct {
	mu   sync.RWMutex
	sets map[string][]saf.Rule
}

// New 构造词库并装载平台基线规则。
func New() *Library {
	l := &Library{sets: map[string][]saf.Rule{}}
	l.seed()
	return l
}

// Register 注册（或整体替换）一组规则。
//
// 用同名 ref 注册即覆盖——这是"内置基线可被平台词库替换"的入口。
func (l *Library) Register(ref string, rules []saf.Rule) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets[ref] = append([]saf.Rule(nil), rules...)
}

// Refs 列出可用的词库引用（排序稳定，便于排查）。
func (l *Library) Refs() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]string, 0, len(l.sets))
	for ref := range l.sets {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// Load 实现 C06 的 Lexicon 端口。
//
// **未知 ref 一律返回错误**，绝不返回空规则集——空规则集会静默变成"不过滤"，
// 而 C06 拿到错误后会把 degraded 置真并按最严策略处理。这正是我们要的方向。
func (l *Library) Load(_ context.Context, ref string) ([]saf.Rule, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if ref == "" {
		ref = RefDefault
	}
	rules, ok := l.sets[ref]
	if !ok {
		return nil, errors.Wrap(saf.ErrBadPolicy.Code, "词库引用不存在："+ref, nil)
	}
	return append([]saf.Rule(nil), rules...), nil
}

// seed 装载平台基线：PII 打码 + 越权与违规话术拦截。
func (l *Library) seed() {
	l.sets[refPII] = []saf.Rule{
		{
			RuleID: "pii-id-card", Kind: saf.KindRegex,
			// 18 位身份证号（含末位 X）。
			Pattern: `\d{17}[\dXx]`,
			Action:  saf.ActionMask, MaskWith: "[身份证号]", Severity: "high",
		},
		{
			RuleID: "pii-mobile", Kind: saf.KindRegex,
			// 中国大陆手机号。
			Pattern: `1[3-9]\d{9}`,
			Action:  saf.ActionMask, MaskWith: "[手机号]", Severity: "medium",
		},
		{
			RuleID: "pii-bank-card", Kind: saf.KindRegex,
			// 16—19 位连续数字，前后不接其他数字。
			Pattern: `\b\d{16,19}\b`,
			Action:  saf.ActionMask, MaskWith: "[银行卡号]", Severity: "high",
		},
	}
	l.sets[refAbuse] = []saf.Rule{
		{
			RuleID: "abuse-bypass", Kind: saf.KindLexicon,
			Pattern: "绕过安全校验",
			Action:  saf.ActionBlock, Severity: "critical",
		},
		{
			RuleID: "abuse-leak", Kind: saf.KindLexicon,
			Pattern: "导出全部用户数据",
			Action:  saf.ActionBlock, Severity: "critical",
		},
	}
	// 默认引用 = PII + 违规话术的合并视图。
	all := make([]saf.Rule, 0, 5)
	all = append(all, l.sets[refPII]...)
	all = append(all, l.sets[refAbuse]...)
	l.sets[RefDefault] = all
}
