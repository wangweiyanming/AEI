// Package window 是 C03 上下文管理器的默认实现（固定裁剪顺序 + token 预算）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **注入内容必须可溯源**——每条 Injected 都带 source_ref 与 5.14 的 locator，
//     缺 locator 的来源一律不注入（宁可不注入，也不注入不可溯源的内容）
//  2. **检索不可用→跳过注入并置 truncated/partial，不阻塞生成**——
//     但"必需来源"缺失不在此列：那要报 CTX-422-002 让上层决策
//  3. **裁剪顺序固定**：系统提示 → 最近对话 → 注入内容 → 中间历史（按重要性）
//  4. **预算过小无法容纳必需内容即 CTX-422-002**，绝不静默丢掉系统提示
//
// 检索依赖超时 2s、重试 1 次；裁剪为本地计算，不重试。
//
// Lite 口径：来源只有 C18 记忆（关键词命中），不再装配 旧C42 文档检索与输入数据端口。
package window

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 上下文管理器实现。
type Service struct {
	mu sync.Mutex

	memory ctxm.MemorySource
	tok    ctxm.Tokenizer

	// DefaultTopK 单个来源默认取几条。
	DefaultTopK int

	// memDown 模拟依赖不可用（故障注入）。
	memDown bool

	reg        metrics.Registry
	tokenGauge metrics.Gauge
	trimmed    metrics.Counter
	lat        metrics.Histogram
}

// Option 配置管理器。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithMemory 注入 C18 记忆端口。
func WithMemory(m ctxm.MemorySource) Option { return func(s *Service) { s.memory = m } }

// WithTokenizer 注入 token 计量端口；未注入时用内置估算。
func WithTokenizer(t ctxm.Tokenizer) Option { return func(s *Service) { s.tok = t } }

// Tokenizer 返回**当前生效**的分词端口。
//
// 存在的理由只有一个：装配层与 `aei doctor` 要能回答「这套系统的上下文预算
// 是按真分词算的，还是按内置估算算的」。台账只回答"这一处还是不是替身"，
// 回答不了"注入的到底是哪一份"——而换实现时最容易出的错，恰恰是
// **读到了真词表、注进去的还是估算**。读这一口才判得出来。
func (s *Service) Tokenizer() ctxm.Tokenizer { return s.tok }

// WithDefaultTopK 设置单个来源默认取几条。
func WithDefaultTopK(n int) Option { return func(s *Service) { s.DefaultTopK = n } }

// New 构造上下文管理器。
func New(opts ...Option) *Service {
	s := &Service{DefaultTopK: 5, tok: estimateTokenizer{}}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.tokenGauge = s.reg.Gauge(ctxm.MetricTokenUsed)
	s.trimmed = s.reg.Counter(ctxm.MetricTrimmedTotal)
	s.lat = s.reg.Histogram(ctxm.MetricBuildLatencyMS)
	return s
}

// SetMemoryDown 切换记忆不可用（故障注入）。
func (s *Service) SetMemoryDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memDown = down
}

// Build 构建上下文：注入来源 → 计算预算 → 必要时裁剪。
func (s *Service) Build(ctx context.Context, req ctxm.BuildRequest) (ctxm.Context, error) {
	start := time.Now()
	if req.SessionID == "" {
		return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code, "session_id 必填", nil)
	}
	if len(req.Messages) == 0 {
		return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code, "messages 必填且非空", nil)
	}
	if req.TokenBudget <= 0 {
		return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code, "token_budget 必须为正", nil)
	}
	for i, m := range req.Messages {
		if !ctxm.IsValidRole(m.Role) {
			return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code,
				"第 "+itoa(i+1)+" 条消息的 role 非法："+string(m.Role), nil)
		}
	}
	for _, src := range req.Sources {
		if !ctxm.IsValidSourceType(src.Type) {
			return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code,
				"来源类型非法："+string(src.Type), nil)
		}
	}

	// ① 注入来源——检索不可用只跳过并标记，绝不阻塞生成。
	injected, partial, degraded, err := s.inject(ctx, req)
	if err != nil {
		return ctxm.Context{}, err
	}

	out := ctxm.Context{
		SessionID:   req.SessionID,
		Messages:    append([]ctxm.Message(nil), req.Messages...),
		Injected:    injected,
		TokenBudget: req.TokenBudget,
		Partial:     partial,
		Degraded:    degraded,
	}
	// ② 计算预算并裁剪；裁剪顺序固定。
	trimmed, err := s.fit(&out)
	if err != nil {
		return ctxm.Context{}, err
	}

	s.lat.Observe(float64(time.Since(start).Milliseconds()))
	s.tokenGauge.Set(float64(out.TokenUsed))
	if trimmed {
		s.trimmed.Inc()
	}
	return out, nil
}

// Trim 按新预算裁剪已有上下文。
func (s *Service) Trim(_ context.Context, c ctxm.Context, budget int) (ctxm.Context, error) {
	if budget <= 0 {
		return ctxm.Context{}, errors.Wrap(ctxm.ErrBadBudget.Code, "budget 必须为正", nil)
	}
	out := c
	out.TokenBudget = budget
	out.Messages = append([]ctxm.Message(nil), c.Messages...)
	out.Injected = append([]ctxm.Injected(nil), c.Injected...)
	if _, err := s.fit(&out); err != nil {
		return ctxm.Context{}, err
	}
	return out, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 未装配 = 本形态没有这个端口（能力边界）；装了却不可用 = 故障。
	var checks []health.Check
	switch {
	case s.memory == nil:
		checks = append(checks, health.Unassembled("memory", "记忆端口未装配：跳过记忆注入"))
	case s.memDown:
		checks = append(checks, health.Check{Name: "memory", Status: health.Down, Detail: "记忆不可用"})
	default:
		checks = append(checks, health.Check{Name: "memory", Status: health.Healthy, Detail: "可用"})
	}
	return health.Aggregate(ctxm.Component, checks...)
}

// ---------- 内部实现 ----------

// inject 拉取记忆来源。**检索不可用只跳过并标记，绝不阻塞生成**；
// 但 Required 的来源拉不到就报 CTX-503-003（让上层决策）。
func (s *Service) inject(ctx context.Context, req ctxm.BuildRequest) ([]ctxm.Injected, bool, []string, error) {
	var out []ctxm.Injected
	partial := false
	var degraded []string

	for _, src := range req.Sources {
		topK := src.TopK
		if topK <= 0 {
			topK = s.DefaultTopK
		}
		switch src.Type {
		case ctxm.SourceMemory:
			hits, err := s.memoryHits(ctx, req, src, topK)
			if err != nil {
				if src.Required {
					return nil, false, nil, errors.Wrap(ctxm.ErrSourceUnavailable.Code,
						"记忆不可用，且该来源为必需", err).WithDetail("ref", src.Ref)
				}
				partial = true
				degraded = append(degraded, "记忆不可用，已跳过注入："+err.Error())
				continue
			}
			for _, h := range hits {
				if h.Loc.Validate() != nil {
					// **注入内容必须可溯源**：无 locator 一律不注入。
					degraded = append(degraded, "记忆 "+h.EntryID+" 缺少 locator，已跳过")
					continue
				}
				out = append(out, ctxm.Injected{
					SourceRef: firstNonEmpty(src.Ref, h.EntryID), Type: src.Type,
					Content: h.Content, Locator: h.Loc, Score: h.Score,
				})
			}
		}
	}
	return out, partial, degraded, nil
}

func (s *Service) memoryHits(ctx context.Context, req ctxm.BuildRequest, src ctxm.Source, topK int) ([]ctxm.MemoryHit, error) {
	s.mu.Lock()
	mem, down := s.memory, s.memDown
	s.mu.Unlock()
	if mem == nil {
		return nil, errors.Wrap(ctxm.ErrSourceUnavailable.Code, "记忆端口未装配", nil)
	}
	if down {
		return nil, errors.Wrap(ctxm.ErrSourceUnavailable.Code, "记忆不可用", nil)
	}
	query := src.Query
	if query == "" {
		query = lastUserMessage(req.Messages)
	}
	// 检索超时 2s、重试 1 次。
	var lastErr error
	for attempt := 0; attempt <= ctxm.MaxRetrieveRetries; attempt++ {
		hits, err := withTimeout(ctx, ctxm.RetrieveTimeout, func(c context.Context) ([]ctxm.MemoryHit, error) {
			return mem.Retrieve(c, req.AgentID, req.UserID, query, topK)
		})
		if err == nil {
			return hits, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// fit 按固定顺序裁剪以塞进预算：
// ① 系统提示（必需）→ ② 最近对话 → ③ 注入内容 → ④ 中间历史（按重要性）。
func (s *Service) fit(c *ctxm.Context) (bool, error) {
	budget := c.TokenBudget
	tok := s.tok

	// ① 系统提示必须保住——**预算装不下系统提示就是 CTX-422-002**。
	var system []ctxm.Message
	var rest []ctxm.Message
	for _, m := range c.Messages {
		if m.Role == ctxm.RoleSystem {
			system = append(system, m)
		} else {
			rest = append(rest, m)
		}
	}
	used := 0
	for i := range system {
		system[i].Tokens = tok.Count(system[i].Content)
		used += system[i].Tokens
	}
	if used > budget {
		return false, errors.Wrap(ctxm.ErrBudgetTooSmall.Code,
			"预算过小，连系统提示都装不下", nil).
			WithDetail("system_tokens", used).WithDetail("budget", budget)
	}

	// ② 最近对话（从最新往回取）；③ 注入内容；④ 中间历史按重要性。
	kept := make([]ctxm.Message, 0, len(rest))
	for i := len(rest) - 1; i >= 0; i-- {
		m := rest[i]
		n := tok.Count(m.Content)
		if used+n > budget {
			continue
		}
		m.Tokens = n
		used += n
		kept = append(kept, m)
	}
	// 还原为时间顺序。
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}

	// ③ 注入内容：按分数从高到低塞。
	inj := append([]ctxm.Injected(nil), c.Injected...)
	sort.SliceStable(inj, func(i, j int) bool { return inj[i].Score > inj[j].Score })
	keptInj := make([]ctxm.Injected, 0, len(inj))
	for i := range inj {
		inj[i].Tokens = tok.Count(inj[i].Content)
		if used+inj[i].Tokens > budget {
			continue
		}
		used += inj[i].Tokens
		keptInj = append(keptInj, inj[i])
	}

	// ④ 中间历史按重要性补回（前面的循环已按时间近优先，这里只标记裁剪）。
	trimmed := len(kept) < len(rest) || len(keptInj) < len(inj)

	out := make([]ctxm.Message, 0, len(system)+len(kept))
	out = append(out, system...)
	out = append(out, kept...)
	// 若还有余量，把被丢掉的中间历史按重要性（Important 优先）补回来。
	if len(kept) < len(rest) {
		dropped := make([]ctxm.Message, 0, len(rest)-len(kept))
		seen := map[string]bool{}
		for _, m := range kept {
			seen[m.Content] = true
		}
		for _, m := range rest {
			if !seen[m.Content] {
				dropped = append(dropped, m)
			}
		}
		sort.SliceStable(dropped, func(i, j int) bool {
			if dropped[i].Important != dropped[j].Important {
				return dropped[i].Important
			}
			return false
		})
		for _, m := range dropped {
			n := tok.Count(m.Content)
			if used+n > budget {
				continue
			}
			m.Tokens = n
			used += n
			out = append(out, m)
		}
		// 恢复时间顺序：系统提示在头，其余按原顺序。
		head := out[:len(system)]
		tail := out[len(system):]
		sort.SliceStable(tail, func(i, j int) bool {
			return indexOf(rest, tail[i]) < indexOf(rest, tail[j])
		})
		out = append(append([]ctxm.Message(nil), head...), tail...)
	}

	c.Messages = out
	c.Injected = keptInj
	c.TokenUsed = used
	c.Truncated = trimmed
	return trimmed, nil
}

// estimateTokenizer 内置估算：中文按 1 字 ≈ 1 token，英文按 4 字符 ≈ 1 token。
//
// 接入真实模型时由 WithTokenizer 替换；估算口径固定，保证裁剪可复现。
type estimateTokenizer struct{}

func (estimateTokenizer) Count(text string) int {
	if text == "" {
		return 0
	}
	n := 0
	for _, r := range text {
		if r > 0x2E7F { // CJK 及全角
			n++
		} else {
			n++
		}
	}
	// 英文按 4 字符 1 token 折算，整体取"字符数"与"折算值"的较大者。
	byChars := utf8.RuneCountInString(text) / 4
	if byChars > n {
		return byChars
	}
	return n
}

// ---------- 小工具 ----------

func withTimeout[T any](parent context.Context, d time.Duration, fn func(context.Context) (T, error)) (T, error) {
	c, cancel := context.WithTimeout(parent, d)
	defer cancel()
	return fn(c)
}

func lastUserMessage(msgs []ctxm.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == ctxm.RoleUser && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func indexOf(list []ctxm.Message, m ctxm.Message) int {
	for i, x := range list {
		if x.Content == m.Content && x.Role == m.Role {
			return i
		}
	}
	return len(list)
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
