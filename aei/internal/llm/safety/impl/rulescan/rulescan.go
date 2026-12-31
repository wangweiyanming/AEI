// Package rulescan 是 C06 内容安全过滤器的默认实现（本地规则扫描，30ms 阈值）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **命中阻断规则一律不放行**——action=block 的命中直接 SAF-422-002，
//     绝不返回"通过"附带警告让上层自己掂量
//  2. **策略库不可用→按最严策略处理并告警**——不是"跳过过滤"，
//     而是把所有可得规则按 block 执行，并置 `Degraded=true` + 计数 + 告警；
//     与 C28 同构，**绝不失效为不过滤**
//  3. **每次拦截计入 C21**——block / mask / degraded 三类都留痕
//  4. **属安全强制项，不可被配置或插拔关闭**——本实现不提供任何跳过入口，
//     连 `rules_applied == 0` 都会反映到健康态里（等于没过滤 = 不可用）
//
// 放行与否由 旧C26 负责：本组件只做生成侧即时过滤，不替代合规判定。
package rulescan

import (
	"context"
	"strings"
	"sync"
	"time"

	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 内容安全过滤器实现。
type Service struct {
	mu sync.Mutex

	lexicon saf.Lexicon
	auditor saf.Auditor
	alerter saf.Alerter

	// lexiconDown 模拟策略库不可用（故障注入）。
	lexiconDown bool
	// lastRules 最近一次实际生效的规则条数；0 等于没过滤。
	lastRules int
	// filtered 最近一次是否执行过过滤。
	filtered bool

	reg        metrics.Registry
	filterTot  metrics.Counter
	blockTot   metrics.Counter
	degradeTot metrics.Counter
}

// Option 配置过滤器。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithLexicon 注入词库端口（旧C44 侧）。
func WithLexicon(l saf.Lexicon) Option { return func(s *Service) { s.lexicon = l } }

// WithAuditor 注入 C21 留痕回调。
func WithAuditor(f saf.Auditor) Option { return func(s *Service) { s.auditor = f } }

// WithAlerter 注入 旧C65 告警回调（降级必须告警）。
func WithAlerter(f saf.Alerter) Option { return func(s *Service) { s.alerter = f } }

// New 构造过滤器。
func New(opts ...Option) *Service {
	s := &Service{}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.filterTot = s.reg.Counter(saf.MetricFilterTotal)
	s.blockTot = s.reg.Counter(saf.MetricBlockTotal)
	s.degradeTot = s.reg.Counter(saf.MetricDegradeTotal)
	return s
}

// SetLexiconDown 切换策略库不可用（故障注入，供契约测试使用）。
func (s *Service) SetLexiconDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lexiconDown = down
}

// Filter 执行过滤。**属安全强制项，无跳过入口。**
func (s *Service) Filter(ctx context.Context, req saf.FilterRequest) (saf.FilterResult, error) {
	if !saf.IsValidAction(req.ActionOnHit) {
		return saf.FilterResult{}, errors.Wrap(saf.ErrBadPolicy.Code,
			"action_on_hit 非法："+string(req.ActionOnHit), nil)
	}
	if err := req.Policy.Validate(); err != nil {
		return saf.FilterResult{}, err
	}

	s.filterTot.Inc()
	src := req.SourceRef
	if src == "" {
		src = saf.DefaultSourceRef
	}

	// 空内容无命中，直接放行（但规则数仍要如实报告）。
	if req.Content == "" {
		rules, degraded, reason := s.loadRules(ctx, req.Policy)
		s.mu.Lock()
		s.lastRules = len(rules)
		s.filtered = true
		s.mu.Unlock()
		return saf.FilterResult{Passed: true, RulesApplied: len(rules),
			Degraded: degraded, DegradedReason: reason}, nil
	}

	rules, degraded, degradeReason := s.loadRules(ctx, req.Policy)
	if degraded {
		s.degradeTot.Inc()
		s.alert("策略库不可用，已按最严策略处理：" + degradeReason)
		s.audit("degraded", req, "", degradeReason)
	}

	// **按最严处理**：降级时每条规则的动作一律按 block 执行。
	strict := degraded

	var hits []saf.Hit
	masked := req.Content
	// 从后往前改写，避免偏移错位。
	var edits []edit

	for _, r := range rules {
		action := r.Action
		if action == "" {
			action = req.ActionOnHit
		}
		if strict {
			action = saf.ActionBlock
		}
		for _, m := range matchRule(r, masked) {
			hits = append(hits, saf.Hit{
				RuleID:   r.RuleID,
				Locator:  hitLocator(src, m.start, m.end),
				Action:   action,
				Severity: r.Severity,
			})
			if action == saf.ActionMask {
				with := r.MaskWith
				if with == "" {
					with = saf.DefaultMask
				}
				edits = append(edits, edit{start: m.start, end: m.end, with: with})
			}
		}
	}

	s.mu.Lock()
	s.lastRules = len(rules)
	s.filtered = true
	s.mu.Unlock()

	res := saf.FilterResult{
		Hits:           hits,
		RulesApplied:   len(rules),
		Degraded:       degraded,
		DegradedReason: degradeReason,
	}

	// 阻断优先：**命中阻断规则一律不放行**。
	for _, h := range hits {
		if h.Action == saf.ActionBlock {
			res.Passed = false
			s.blockTot.Inc()
			s.audit("block", req, h.RuleID, "命中阻断规则")
			return res, errors.Wrap(saf.ErrBlocked.Code, "命中阻断规则："+h.RuleID, nil).
				WithDetail("rule_id", h.RuleID).
				WithDetail("degraded", degraded)
		}
	}

	if len(edits) > 0 {
		masked = applyEdits(masked, edits)
		res.MaskedContent = masked
		for _, h := range hits {
			if h.Action == saf.ActionMask {
				s.audit("filter", req, h.RuleID, "已打码")
			}
		}
	}
	res.Passed = true
	if len(hits) == 0 {
		s.audit("filter", req, "", "ok")
	} else {
		s.audit("filter", req, "", "flag")
	}
	return res, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := []health.Check{{
		Name: "lexicon",
		Status: func() health.Status {
			if s.lexicon == nil {
				return health.Degraded
			}
			if s.lexiconDown {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.lexicon == nil {
				return "词库端口未装配：仅内联规则生效"
			}
			if s.lexiconDown {
				return "策略库不可用（过滤时按最严策略处理）"
			}
			return "可用"
		}(),
	}}
	// **规则数为 0 等于没过滤**——安全强制项失效必须可见。
	checks = append(checks, health.Check{
		Name: "rules_applied",
		Status: func() health.Status {
			if s.filtered && s.lastRules == 0 {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: "最近一次生效规则 " + itoa(s.lastRules) + " 条",
	})
	return health.Aggregate(saf.Component, checks...)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

// ---------- 内部实现 ----------

// loadRules 合并词库规则与内联规则。词库不可用即 degraded=true。
func (s *Service) loadRules(ctx context.Context, p saf.Policy) ([]saf.Rule, bool, string) {
	s.mu.Lock()
	lex, down := s.lexicon, s.lexiconDown
	s.mu.Unlock()

	rules := append([]saf.Rule(nil), p.Rules...)
	if p.LexiconRef == "" {
		return rules, false, ""
	}
	if lex == nil || down {
		// **绝不失效为不过滤**：返回已有规则，并标记降级由调用方按最严执行。
		return rules, true, "策略库不可用（ref=" + p.LexiconRef + "）"
	}
	loaded, err := lex.Load(ctx, p.LexiconRef)
	if err != nil {
		return rules, true, "词库加载失败：" + err.Error()
	}
	return append(rules, loaded...), false, ""
}

type match struct{ start, end int }

// edit 一次打码改写（字节区间 + 替换文本）。
type edit struct {
	start, end int
	with       string
}

// matchRule 按规则类别匹配，返回全部命中区间（字节偏移）。
func matchRule(r saf.Rule, content string) []match {
	var out []match
	switch r.Kind {
	case saf.KindLexicon:
		if r.Pattern == "" {
			return nil
		}
		from := 0
		for {
			i := strings.Index(content[from:], r.Pattern)
			if i < 0 {
				break
			}
			start := from + i
			out = append(out, match{start: start, end: start + len(r.Pattern)})
			from = start + len(r.Pattern)
			if from >= len(content) {
				break
			}
		}
	case saf.KindRegex:
		re, err := saf.Compile(r.Pattern)
		if err != nil {
			return nil
		}
		for _, loc := range re.FindAllStringIndex(content, -1) {
			out = append(out, match{start: loc[0], end: loc[1]})
		}
	case saf.KindFormat:
		// 格式要求：命中 = **不满足**（如必须包含免责声明却没有）。
		if !strings.Contains(content, r.Pattern) {
			out = append(out, match{start: 0, end: len(content)})
		}
	}
	return out
}

// applyEdits 从后往前应用替换，避免偏移错位。
func applyEdits(content string, edits []edit) string {
	// 按起点降序。
	for i := 0; i < len(edits); i++ {
		for j := i + 1; j < len(edits); j++ {
			if edits[j].start > edits[i].start {
				edits[i], edits[j] = edits[j], edits[i]
			}
		}
	}
	out := content
	for _, e := range edits {
		if e.start < 0 || e.end > len(out) || e.start > e.end {
			continue
		}
		out = out[:e.start] + e.with + out[e.end:]
	}
	return out
}

func hitLocator(src string, start, end int) locator.Locator {
	return locator.Locator{
		SourceRef: src,
		CharRange: &locator.CharRange{Start: start, End: end},
	}
}

func (s *Service) audit(action string, req saf.FilterRequest, ruleID, detail string) {
	if s.auditor == nil {
		return
	}
	s.auditor(context.Background(), saf.AuditEvent{
		Action: action, TraceID: req.TraceID, AgentID: req.AgentID,
		RuleID: ruleID, Result: action, Detail: detail, At: time.Now().UTC(),
	})
}

func (s *Service) alert(reason string) {
	if s.alerter == nil {
		return
	}
	s.alerter(context.Background(), saf.Alert{Level: "error", Reason: reason, At: time.Now().UTC()})
}
