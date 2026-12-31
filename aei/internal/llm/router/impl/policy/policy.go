// Package policy 是 C02 智能路由器的默认实现（本地策略计算，无副作用）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **不得硬依赖 旧C7**——能力表端口为 nil 或 旧C7 不可用时，回落平台预置静态能力表；
//     两者都不可用才 RTR-503-003
//  2. **不静默降级到低精度模型**——降级链里的每个候选都必须满足全部硬约束
//     （能力 / 敏感度 / 延迟 / 成本）；只有在策略显式开启 AllowLowerCapability
//     时才允许复杂度降档，且必须 `Degraded=true` 并留痕
//  3. **判定不重试**——纯本地计算，50ms 阈值内完成，失败即明确报错
//  4. **每次路由决策记录进 C19**——Route 与 Fallback 都留痕
//
// 排序策略固定且可解释：先按"复杂度刚好够用"（避免过度配置），
// 再按成本低、延迟低排序；理由字符串随结果一起返回。
package policy

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	rtr "github.com/aei/aei/internal/llm/router/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 智能路由器实现。
type Service struct {
	mu sync.Mutex

	table  rtr.CapabilityTable
	static []rtr.Capability

	chain   rtr.DecisionChain
	auditor rtr.Auditor

	// AllowLowerCapability 为 true 时在候选不足的情况下允许复杂度降档；
	// 即便如此也必须标记 Degraded 并留痕——**绝不静默**。
	AllowLowerCapability bool
	// MaxFallback 降级链最大长度。
	MaxFallback int
	// staticSet 是否显式指定过静态表（区分"未指定"与"显式为空"）。
	staticSet bool

	// lastTask 记住最近一次决策的约束，供 Fallback 沿用。
	lastTask rtr.Task
	// lastDecision 记住最近一次决策，供 Fallback 取降级链。
	lastDecision rtr.RouteDecision

	// tableDown 模拟能力表不可用（故障注入）。
	tableDown bool

	reg     metrics.Registry
	decTot  metrics.Counter
	fallTot metrics.Counter
	lat     metrics.Histogram
}

// Option 配置路由器。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithCapabilityTable 注入 旧C7 能力表端口（**可选**，未注入即走静态表）。
func WithCapabilityTable(t rtr.CapabilityTable) Option { return func(s *Service) { s.table = t } }

// WithStaticCapabilities 覆盖平台预置静态能力表。
//
// nil 表示"未指定"（沿用默认表）；显式传入空切片表示"确实没有静态表"，
// 用于验证 RTR-503-003（能力表与静态表均不可用）。
func WithStaticCapabilities(cs []rtr.Capability) Option {
	return func(s *Service) {
		if cs == nil {
			return
		}
		s.static = append([]rtr.Capability{}, cs...)
		s.staticSet = true
	}
}

// WithDecisionChain 注入 C19 决策链端口。
func WithDecisionChain(c rtr.DecisionChain) Option { return func(s *Service) { s.chain = c } }

// WithAuditor 注入 C21 留痕回调。
func WithAuditor(a rtr.Auditor) Option { return func(s *Service) { s.auditor = a } }

// WithAllowLowerCapability 允许复杂度降档（仍会标记 Degraded 并留痕）。
func WithAllowLowerCapability(on bool) Option {
	return func(s *Service) { s.AllowLowerCapability = on }
}

// WithMaxFallback 设置降级链最大长度。
func WithMaxFallback(n int) Option { return func(s *Service) { s.MaxFallback = n } }

// New 构造路由器。
func New(opts ...Option) *Service {
	s := &Service{
		static:      DefaultStaticCapabilities(),
		MaxFallback: 3,
	}
	for _, o := range opts {
		o(s)
	}
	if !s.staticSet {
		s.static = DefaultStaticCapabilities()
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.decTot = s.reg.Counter(rtr.MetricDecisionTotal)
	s.fallTot = s.reg.Counter(rtr.MetricFallbackTotal)
	s.lat = s.reg.Histogram(rtr.MetricLatencyMS)
	return s
}

// SetTableDown 切换能力表不可用（故障注入，供契约测试使用）。
func (s *Service) SetTableDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tableDown = down
}

// DefaultStaticCapabilities 平台预置静态能力表。
//
// 这张表存在的意义就是"旧C7 未装配时也能工作"——数值是量级参考，部署时可用
// WithStaticCapabilities 覆盖。
func DefaultStaticCapabilities() []rtr.Capability {
	return []rtr.Capability{
		{ModelID: "local-small", Provider: "local", Capabilities: []string{"chat", "embed"},
			MaxComplexity: rtr.ComplexityLow, LatencyMS: 300, CostPerKToken: 0.0,
			MaxSensitivity: rtr.SensitivityConfidential, Enabled: true, LocalOnly: true},
		{ModelID: "local-medium", Provider: "local", Capabilities: []string{"chat", "embed", "tools"},
			MaxComplexity: rtr.ComplexityMedium, LatencyMS: 900, CostPerKToken: 0.0,
			MaxSensitivity: rtr.SensitivityConfidential, Enabled: true, LocalOnly: true},
		{ModelID: "cloud-fast", Provider: "openai-compatible", Capabilities: []string{"chat", "tools"},
			MaxComplexity: rtr.ComplexityMedium, LatencyMS: 700, CostPerKToken: 0.0015,
			MaxSensitivity: rtr.SensitivityInternal, Enabled: true},
		{ModelID: "cloud-strong", Provider: "openai-compatible", Capabilities: []string{"chat", "tools", "vision", "reasoning"},
			MaxComplexity: rtr.ComplexityHigh, LatencyMS: 2600, CostPerKToken: 0.012,
			MaxSensitivity: rtr.SensitivityInternal, Enabled: true},
		{ModelID: "cloud-cheap", Provider: "openai-compatible", Capabilities: []string{"chat"},
			MaxComplexity: rtr.ComplexityLow, LatencyMS: 500, CostPerKToken: 0.0004,
			MaxSensitivity: rtr.SensitivityPublic, Enabled: true},
	}
}

// Route 按任务约束选模型并给出降级链。
func (s *Service) Route(ctx context.Context, task rtr.Task) (rtr.RouteDecision, error) {
	start := time.Now()
	if err := validateTask(task); err != nil {
		return rtr.RouteDecision{}, err
	}

	caps, source, err := s.capabilities(ctx)
	if err != nil {
		s.audit("", task.AgentID, "rejected", err.Error())
		return rtr.RouteDecision{}, err
	}

	cands, relaxed := filter(task, caps, s.AllowLowerCapability)
	if len(cands) == 0 {
		s.audit(task.TraceID, task.AgentID, "rejected", "无满足约束的模型")
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		return rtr.RouteDecision{}, errors.Wrap(rtr.ErrNoModel.Code, "无满足约束的模型", nil).
			WithDetail("complexity", string(task.Complexity)).
			WithDetail("sensitivity", string(task.Sensitivity)).
			WithDetail("required_capabilities", strings.Join(task.RequiredCapabilities, ","))
	}
	sortCandidates(cands, task)

	best := cands[0]
	chain := make([]string, 0, s.MaxFallback)
	for _, c := range cands[1:] {
		if len(chain) >= s.MaxFallback {
			break
		}
		chain = append(chain, c.ModelID)
	}

	dec := rtr.RouteDecision{
		ModelID:           best.ModelID,
		Provider:          best.Provider,
		Reason:            reason(best, task, source, relaxed),
		EstimatedCost:     best.CostPerKToken,
		FallbackChain:     chain,
		CapabilityMatched: best.MaxComplexity,
		Source:            source,
		Degraded:          relaxed && best.MaxComplexity.Rank() < task.Complexity.Rank(),
		DecidedAt:         time.Now().UTC(),
	}

	s.mu.Lock()
	s.lastTask = task
	s.lastDecision = dec
	s.mu.Unlock()

	s.decTot.Inc()
	s.lat.Observe(float64(time.Since(start).Milliseconds()))
	s.record(ctx, "route", task, dec)
	s.audit(task.TraceID, task.AgentID, "route", dec.ModelID+"（"+dec.Source+"）")
	return dec, nil
}

// Fallback 求当前模型的下一个降级目标——**绝不静默降精度**。
func (s *Service) Fallback(ctx context.Context, cur rtr.Current) (rtr.RouteDecision, error) {
	start := time.Now()
	if cur.ModelID == "" {
		return rtr.RouteDecision{}, errors.Wrap(rtr.ErrBadTask.Code, "current.model_id 必填", nil)
	}

	s.mu.Lock()
	task := s.lastTask
	prev := s.lastDecision
	s.mu.Unlock()
	if cur.Task.Complexity != "" || cur.Task.Sensitivity != "" || len(cur.Task.RequiredCapabilities) > 0 {
		task = cur.Task
	}
	if err := validateTask(task); err != nil {
		return rtr.RouteDecision{}, err
	}

	// 从上次决策的降级链里取"当前模型之后"的第一个。
	next := ""
	for i, m := range prev.FallbackChain {
		if prev.ModelID == cur.ModelID {
			if i < len(prev.FallbackChain) {
				next = prev.FallbackChain[i]
			}
			break
		}
		if m == cur.ModelID && i+1 < len(prev.FallbackChain) {
			next = prev.FallbackChain[i+1]
			break
		}
	}
	if next == "" {
		// 降级链耗尽：重新按约束路由一次，但排除已用过的模型。
		caps, source, err := s.capabilities(ctx)
		if err != nil {
			return rtr.RouteDecision{}, err
		}
		cands, _ := filter(task, caps, s.AllowLowerCapability)
		sortCandidates(cands, task)
		for _, c := range cands {
			if c.ModelID != cur.ModelID {
				next = c.ModelID
				best := c
				dec := rtr.RouteDecision{
					ModelID: best.ModelID, Provider: best.Provider,
					Reason:            "降级链耗尽，按约束重新选择（原 " + cur.ModelID + "：" + cur.Reason + "）",
					EstimatedCost:     best.CostPerKToken,
					CapabilityMatched: best.MaxComplexity, Source: source,
					DecidedAt: time.Now().UTC(),
				}
				s.mu.Lock()
				s.lastDecision = dec
				s.mu.Unlock()
				s.fallTot.Inc()
				s.lat.Observe(float64(time.Since(start).Milliseconds()))
				s.record(ctx, "fallback", task, dec)
				return dec, nil
			}
		}
		s.fallTot.Inc()
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		s.audit(task.TraceID, task.AgentID, "rejected", "降级链已耗尽")
		return rtr.RouteDecision{}, errors.Wrap(rtr.ErrNoModel.Code, "降级链已耗尽，无可用模型", nil).
			WithDetail("current", cur.ModelID)
	}

	caps, source, err := s.capabilities(ctx)
	if err != nil {
		return rtr.RouteDecision{}, err
	}
	cands, relaxed := filter(task, caps, s.AllowLowerCapability)
	var picked rtr.Capability
	found := false
	for _, c := range cands {
		if c.ModelID == next {
			picked, found = c, true
			break
		}
	}
	if !found {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		return rtr.RouteDecision{}, errors.Wrap(rtr.ErrNoModel.Code, "降级目标不再满足约束："+next, nil)
	}

	rest := make([]string, 0, s.MaxFallback)
	for _, c := range cands {
		if c.ModelID == picked.ModelID {
			continue
		}
		if len(rest) >= s.MaxFallback {
			break
		}
		rest = append(rest, c.ModelID)
	}

	dec := rtr.RouteDecision{
		ModelID:           picked.ModelID,
		Provider:          picked.Provider,
		Reason:            "自 " + cur.ModelID + " 降级（" + cur.Reason + "）：" + reason(picked, task, source, relaxed),
		EstimatedCost:     picked.CostPerKToken,
		FallbackChain:     rest,
		CapabilityMatched: picked.MaxComplexity,
		Source:            source,
		Degraded:          relaxed && picked.MaxComplexity.Rank() < task.Complexity.Rank(),
		DecidedAt:         time.Now().UTC(),
	}
	s.mu.Lock()
	s.lastDecision = dec
	s.mu.Unlock()
	s.fallTot.Inc()
	s.lat.Observe(float64(time.Since(start).Milliseconds()))
	s.record(ctx, "fallback", task, dec)
	s.audit(task.TraceID, task.AgentID, "fallback", dec.ModelID)
	return dec, nil
}

// capabilities 取能力表：优先 旧C7，回落静态表——**不得硬依赖 旧C7**。
func (s *Service) capabilities(ctx context.Context) ([]rtr.Capability, string, error) {
	s.mu.Lock()
	table := s.table
	down := s.tableDown
	static := append([]rtr.Capability(nil), s.static...)
	s.mu.Unlock()

	if table != nil && !down {
		cs, err := table.List(ctx)
		if err == nil && len(cs) > 0 {
			return cs, "registry", nil
		}
		// 旧C7 不可用：不报错，回落静态表（契约明确要求）。
	}
	if len(static) == 0 {
		return nil, "", errors.Wrap(rtr.ErrUnavailable.Code, "能力表与静态表均不可用", nil)
	}
	return static, "static", nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := []health.Check{{
		Name: "capability_table",
		Status: func() health.Status {
			if len(s.static) == 0 && (s.table == nil || s.tableDown) {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if len(s.static) == 0 {
				return "静态能力表为空，且能力表端口不可用"
			}
			if s.table == nil {
				return "能力表端口未装配，使用平台预置静态能力表"
			}
			if s.tableDown {
				return "能力表端口不可用，已回落静态能力表"
			}
			return "能力表端口已装配"
		}(),
	}}
	checks = append(checks, health.Check{
		Name: "static_table",
		Status: func() health.Status {
			if len(s.static) == 0 {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: fmt.Sprintf("静态表 %d 条", len(s.static)),
	})
	return health.Aggregate(rtr.Component, checks...)
}

func (s *Service) record(ctx context.Context, action string, task rtr.Task, dec rtr.RouteDecision) {
	if s.chain == nil {
		return
	}
	_ = s.chain.Record(ctx, rtr.DecisionRecord{
		Action: action, TraceID: task.TraceID, AgentID: task.AgentID,
		Task: task, Decision: dec, CreatedAt: time.Now().UTC(),
	})
}

func (s *Service) audit(traceID, agentID, result, detail string) {
	if s.auditor == nil {
		return
	}
	s.auditor(context.Background(), rtr.AuditEvent{
		Action: "route", TraceID: traceID, AgentID: agentID,
		Result: result, Detail: detail, At: time.Now().UTC(),
	})
}

// validateTask 任务描述校验——缺字段即 RTR-400-001。
func validateTask(t rtr.Task) error {
	if t.Complexity != "" && !rtr.IsValidComplexity(t.Complexity) {
		return errors.Wrap(rtr.ErrBadTask.Code, "complexity 非法："+string(t.Complexity), nil)
	}
	if t.Sensitivity != "" && !rtr.IsValidSensitivity(t.Sensitivity) {
		return errors.Wrap(rtr.ErrBadTask.Code, "sensitivity 非法："+string(t.Sensitivity), nil)
	}
	if t.LatencyBudgetMS < 0 {
		return errors.Wrap(rtr.ErrBadTask.Code, "latency_budget_ms 不得为负", nil)
	}
	if t.CostBudget < 0 {
		return errors.Wrap(rtr.ErrBadTask.Code, "cost_budget 不得为负", nil)
	}
	if t.Complexity == "" && t.Sensitivity == "" && len(t.RequiredCapabilities) == 0 &&
		t.LatencyBudgetMS == 0 && t.CostBudget == 0 {
		return errors.Wrap(rtr.ErrBadTask.Code, "任务描述缺字段：无法判定路由", nil)
	}
	return nil
}

// filter 按硬约束筛选候选。relaxed=true 表示本次允许了复杂度降档。
func filter(t rtr.Task, caps []rtr.Capability, allowLower bool) ([]rtr.Capability, bool) {
	strict := make([]rtr.Capability, 0, len(caps))
	loose := make([]rtr.Capability, 0, len(caps))
	want := t.Complexity
	if want == "" {
		want = rtr.ComplexityLow
	}
	sens := t.Sensitivity
	if sens == "" {
		sens = rtr.SensitivityPublic
	}
	for _, c := range caps {
		if !c.Enabled {
			continue
		}
		// 灰度按请求指纹放量：GrayPercent 以前
		// 在注册中心写了却没人读，灰度=全量生效。0 与 100 都是全量；
		// 其余值只放行这个百分比。滚点用指纹哈希而不用随机数——
		// 同一条请求（trace_id 稳定）必须始终落在灰度的同一边，
		// 否则重试一次就从「灰度外」翻进「灰度内」，放量比例失真。
		if c.GrayPercent > 0 && c.GrayPercent < 100 {
			if grayRoll(t, c.ModelID) >= c.GrayPercent {
				continue // 本次请求不在灰度放量范围内
			}
		}
		if !hasAll(c.Capabilities, t.RequiredCapabilities) {
			continue
		}
		if c.MaxSensitivity.Rank() < sens.Rank() {
			continue
		}
		if t.LatencyBudgetMS > 0 && c.LatencyMS > t.LatencyBudgetMS {
			continue
		}
		if t.CostBudget > 0 && c.CostPerKToken > t.CostBudget {
			continue
		}
		if c.MaxComplexity.Rank() >= want.Rank() {
			strict = append(strict, c)
		} else if allowLower {
			loose = append(loose, c)
		}
	}
	// **不静默降级**：只有严格满足的候选为空、且策略显式允许时才用降档候选。
	if len(strict) == 0 && allowLower {
		return loose, true
	}
	return strict, false
}

// sortCandidates 排序：复杂度"刚好够用"优先，其次成本低、延迟低。
func sortCandidates(cs []rtr.Capability, t rtr.Task) {
	want := t.Complexity
	if want == "" {
		want = rtr.ComplexityLow
	}
	sort.SliceStable(cs, func(i, j int) bool {
		gi := cs[i].MaxComplexity.Rank() - want.Rank()
		gj := cs[j].MaxComplexity.Rank() - want.Rank()
		if gi != gj {
			return gi < gj
		}
		if cs[i].CostPerKToken != cs[j].CostPerKToken {
			return cs[i].CostPerKToken < cs[j].CostPerKToken
		}
		if cs[i].LatencyMS != cs[j].LatencyMS {
			return cs[i].LatencyMS < cs[j].LatencyMS
		}
		return cs[i].ModelID < cs[j].ModelID
	})
}

// grayRoll 灰度滚点：请求指纹 + 模型标识 → [0,100) 的稳定落点。
//
// trace_id 优先；没有 trace_id 用 agent_id；两者都没有用固定种子——
// 匿名流量也要有稳定的灰度边界，不能因为没带指纹就全量放行。
func grayRoll(t rtr.Task, modelID string) int {
	seed := t.TraceID
	if strings.TrimSpace(seed) == "" {
		seed = t.AgentID
	}
	if strings.TrimSpace(seed) == "" {
		seed = "unattributed"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed + "\x00" + modelID))
	return int(h.Sum32() % 100)
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		ok := false
		for _, h := range have {
			if h == w {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func reason(c rtr.Capability, t rtr.Task, source string, relaxed bool) string {
	var b strings.Builder
	b.WriteString("复杂度 ")
	if t.Complexity == "" {
		b.WriteString("未指定→按 low")
	} else {
		b.WriteString(string(t.Complexity))
	}
	b.WriteString("，模型上限 " + string(c.MaxComplexity))
	if t.Sensitivity != "" {
		b.WriteString("；敏感度 " + string(t.Sensitivity) + "，模型可处理至 " + string(c.MaxSensitivity))
	}
	if len(t.RequiredCapabilities) > 0 {
		b.WriteString("；能力 " + strings.Join(t.RequiredCapabilities, ",") + " 全部覆盖")
	}
	if t.LatencyBudgetMS > 0 {
		b.WriteString(fmt.Sprintf("；延迟 %dms ≤ 预算 %dms", c.LatencyMS, t.LatencyBudgetMS))
	}
	if t.CostBudget > 0 {
		b.WriteString(fmt.Sprintf("；成本 %.4f ≤ 预算 %.4f", c.CostPerKToken, t.CostBudget))
	}
	b.WriteString("；能力表来源 " + source)
	if relaxed {
		b.WriteString("；**已降档**，需按策略留痕")
	}
	return b.String()
}
