// Package trigger 是 **C12 Expertise 触发器**的默认实现。
//
// 它做的事可以压缩成一句话：**把包里写的触发条件预先编译成判定规则，
// 然后在热路径上纯内存地回答"这一轮该启用哪些专业技能包"。**
//
// 三条贯穿实现的口径：
//  1. **判定不做 I/O**：条件在 `Reload` 时编译完，`Evaluate` 只读内存。
//     同样的上下文永远得到同样的结论，这是可排查性的前提
//  2. **做不了就什么都不触发**：条件没加载、依赖不可用、去抖报错，
//     一律空结果（并留未命中原因），绝不猜一个"最像的"包
//  3. **未命中要留得下原因**：命中只是一种结果，绝大多数问题藏在未命中里
package trigger

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/trigger/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 是 C12 的实现。
type Service struct {
	mu       sync.RWMutex
	src      contract.Source
	throttle contract.Throttle

	reg       metrics.Registry
	evalTotal metrics.Counter
	hitTotal  metrics.Counter
	latency   metrics.Histogram

	// sets 编译后的条件集；index 是 ref / base → 下标的索引。
	//
	// 索引同时收录**带版本**与**不带版本**两种写法：
	// 调用方手里的引用常常只有 `domain/name`，要求它补齐版本号才能判定的话，
	// 每次条件一发版调用方就得跟着改。
	sets      []contract.CompiledSet
	index     map[string][]int
	loaded    bool
	dropped   []contract.Miss
	reloadErr string

	// 最近一次判定的未命中原因（环形上限 contract.MaxMisses）。
	lastMisses []contract.Miss
	evals      int64
	hits       int64
	lastErr    string
	overBudget bool
}

// New 构造触发器。
//
// `src` 必需——没有条件来源，判定只能给出"我不知道"，
// 那就该在装配阶段暴露，而不是等推理路径上才被发现。
// `throttle` 可为 nil：去抖是抑制不是判定，缺了它只会多触发（安全方向）。
func New(src contract.Source, throttle contract.Throttle, reg metrics.Registry) (*Service, error) {
	if src == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少触发条件来源（C11 投影）")
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Service{
		src:       src,
		throttle:  throttle,
		reg:       reg,
		evalTotal: reg.Counter(contract.MetricEvalTotal),
		hitTotal:  reg.Counter(contract.MetricHitTotal),
		latency:   reg.Histogram(contract.MetricLatencyMs),
		index:     map[string][]int{},
	}, nil
}

// Reload 重新加载并编译触发条件——**条件变更即时生效，无需重启**。
//
// 失败语义（**刻意分三层**）：
//   - 拉取失败 → 返回 503，**保留上一次的集合**。已有的旧条件仍是专家写的、
//     只是可能过期；换成"什么都不触发"等于让整条专业技能链停摆，
//     而漏掉新版本里新增的那几条触发条件，代价小得多
//   - 有冲突（409）或有非法（400）→ **新集合照样生效**，只把出问题的那几条剔除，
//     并返回对应错误码告知。一条坏条件不该让同批次其它包的更新一起卡住
//   - 全部正常 → nil
func (s *Service) Reload(ctx context.Context) error {
	sets, err := s.src.List(ctx)
	if err != nil {
		s.mu.Lock()
		s.reloadErr = "拉取触发条件失败"
		s.mu.Unlock()
		return errors.Wrap(contract.ErrUnavailable.Code, "拉取触发条件失败", err)
	}

	compiled := make([]contract.CompiledSet, 0, len(sets))
	var dropped []contract.Miss
	var nConflict, nInvalid int
	for _, set := range sets {
		cs, cerr := contract.Compile(set)
		if cerr != nil {
			// 集合级非法（缺 package_ref、条数超限）：整包剔除。
			nInvalid++
			dropped = append(dropped, contract.Miss{PackageRef: set.PackageRef, Reason: cerr.Error()})
			continue
		}
		nConflict += cs.NConflict
		nInvalid += cs.NInvalid
		dropped = append(dropped, cs.Dropped...)
		compiled = append(compiled, cs)
	}

	index := map[string][]int{}
	for i, cs := range compiled {
		index[cs.PackageRef] = append(index[cs.PackageRef], i)
		if base := baseOf(cs.PackageRef); base != cs.PackageRef {
			index[base] = append(index[base], i)
		}
	}

	s.mu.Lock()
	s.sets = compiled
	s.index = index
	s.dropped = dropped
	s.loaded = true
	s.reloadErr = ""
	s.mu.Unlock()

	switch {
	case nConflict > 0:
		return errors.New(contract.ErrConflict.Code,
			"有 "+itoa(nConflict)+" 条触发条件冲突，已剔除（其余条件已生效）")
	case nInvalid > 0:
		return errors.New(contract.ErrTriggerInvalid.Code,
			"有 "+itoa(nInvalid)+" 条触发条件非法，已剔除（其余条件已生效）")
	}
	return nil
}

// Evaluate 判定哪些专业技能包应当参与本次推理。
//
// 返回**空数组**是合法且常见的结果（没有包该启用）；
// 返回错误表示判定没工作——调用方必须区分这两者，
// 因为前者的正确反应是继续，后者是告警并降级为不启用任何专业技能。
func (s *Service) Evaluate(ctx context.Context, c contract.Context) ([]contract.TriggerHit, error) {
	s.evalTotal.Inc()
	started := time.Now()

	if len(c.Text) > contract.MaxTextLen {
		return nil, errors.New(contract.ErrBadRequest.Code,
			"text 超过上限 "+itoa(contract.MaxTextLen)+" 字节："+itoa(len(c.Text)))
	}
	if len(c.Packages) > contract.MaxPackages {
		return nil, errors.New(contract.ErrBadRequest.Code,
			"packages 个数超过上限 "+itoa(contract.MaxPackages)+"："+itoa(len(c.Packages)))
	}
	if c.MinScore < 0 || c.MinScore > 1 {
		return nil, errors.New(contract.ErrBadRequest.Code, "min_score 必须落在 [0,1]："+f64(c.MinScore))
	}
	if c.Limit < 0 {
		return nil, errors.New(contract.ErrBadRequest.Code, "limit 不能为负："+itoa(c.Limit))
	}

	s.mu.RLock()
	loaded := s.loaded
	sets := s.sets
	index := s.index
	s.mu.RUnlock()
	if !loaded {
		return nil, errors.New(contract.ErrUnavailable.Code, "触发条件尚未加载")
	}

	cand, err := candidates(sets, index, c.Packages)
	if err != nil {
		return nil, err
	}

	// 同一包取**最高分**的那一条，不累加：
	// 累加会让"关键词写得多的包"天然排前面，那是包作者的手速，不是相关度。
	best := map[string]contract.TriggerHit{}
	var misses []contract.Miss
	for _, i := range cand {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(contract.ErrUnavailable.Code, "触发判定被中断", err)
		}
		cs := sets[i]
		if len(cs.Rules) == 0 {
			misses = append(misses, contract.Miss{
				PackageRef: cs.PackageRef, Reason: "该包没有配置触发条件，永不自动触发",
			})
			continue
		}
		for _, r := range cs.Rules {
			hit, m, ok := r.Match(c)
			if !ok {
				misses = append(misses, m)
				continue
			}
			if cur, exists := best[cs.PackageRef]; !exists || hit.Score > cur.Score {
				best[cs.PackageRef] = hit
			}
		}
	}

	hits := make([]contract.TriggerHit, 0, len(best))
	for _, h := range best {
		if c.MinScore > 0 && h.Score < c.MinScore {
			misses = append(misses, contract.Miss{
				PackageRef: h.PackageRef, TriggerID: h.TriggerID, Kind: h.Kind,
				Reason: "命中分值低于下限（" + f64(h.Score) + " < " + f64(c.MinScore) + "）",
			})
			continue
		}
		hits = append(hits, h)
	}
	hits = s.suppress(ctx, hits, &misses)

	// 排序键：分值降序 → 包引用升序。
	//
	// 第二键不是装饰：分值相同的两个包若顺序随 map 遍历漂移，
	// 下游按 top-N 取用时就会在不同轮次启用不同的包，
	// 而触发判定必须是确定性的。
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].PackageRef < hits[j].PackageRef
	})
	if c.Limit > 0 && len(hits) > c.Limit {
		hits = hits[:c.Limit]
	}

	elapsed := time.Since(started)
	s.latency.Observe(float64(elapsed.Milliseconds()))
	if len(hits) > 0 {
		s.hitTotal.Add(float64(len(hits)))
	}

	s.mu.Lock()
	s.evals++
	s.hits += int64(len(hits))
	s.lastErr = ""
	s.overBudget = elapsed > contract.EvalBudget
	if len(misses) > contract.MaxMisses {
		misses = misses[:contract.MaxMisses]
	}
	s.lastMisses = misses
	s.mu.Unlock()

	return hits, nil
}

// suppress 过一遍去抖；被抑制的转成未命中原因。
func (s *Service) suppress(ctx context.Context, hits []contract.TriggerHit,
	misses *[]contract.Miss) []contract.TriggerHit {
	if s.throttle == nil || len(hits) == 0 {
		return hits
	}
	now := time.Now().UTC()
	out := make([]contract.TriggerHit, 0, len(hits))
	for _, h := range hits {
		key := h.PackageRef + "|" + h.TriggerID
		allow, err := s.throttle.Allow(ctx, key, now)
		switch {
		case err != nil:
			*misses = append(*misses, contract.Miss{
				PackageRef: h.PackageRef, TriggerID: h.TriggerID, Kind: h.Kind,
				Reason: "去抖服务不可用，按不触发处理",
			})
		case !allow:
			*misses = append(*misses, contract.Miss{
				PackageRef: h.PackageRef, TriggerID: h.TriggerID, Kind: h.Kind,
				Reason: "被去抖抑制（同一条件在窗口内已触发）",
			})
		default:
			out = append(out, h)
		}
	}
	return out
}

// Misses 最近一次判定的未命中原因。
func (s *Service) Misses() []contract.Miss {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.Miss, len(s.lastMisses))
	copy(out, s.lastMisses)
	return out
}

// Dropped 最近一次 Reload 被剔除的条件（供运维排查"为什么这个包不触发"）。
func (s *Service) Dropped() []contract.Miss {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.Miss, len(s.dropped))
	copy(out, s.dropped)
	return out
}

// Health 三态健康检查。
//
// 判据（**本组件没有 down 态**，理由同 C10：它只是推理路径上的一个判定器，
// 判 down 会让整机体检无谓地红）：
//   - 条件未加载 → degraded：此刻所有判定都会返回"不可用"，必须让人看见
//   - 最近一次 Reload 失败 / 有剔除 → degraded
//   - 最近一次判定超 50ms 预算 → degraded：判定挂在热路径上，慢了会拖垮整轮推理
//   - 最近一次判定报错 → degraded
func (s *Service) Health() health.Report {
	s.mu.RLock()
	defer s.mu.RUnlock()

	checks := []health.Check{
		{Name: "ports", Status: health.Healthy, Detail: "条件来源已装配"},
	}
	switch {
	case !s.loaded:
		checks = append(checks, health.Check{
			Name: "conditions", Status: health.Degraded, Detail: "触发条件尚未加载，判定不可用",
		})
	case s.reloadErr != "":
		checks = append(checks, health.Check{
			Name: "reload", Status: health.Degraded, Detail: "最近一次加载失败：" + s.reloadErr,
		})
	default:
		checks = append(checks, health.Check{
			Name: "conditions", Status: health.Healthy,
			Detail: "已加载 " + itoa(len(s.sets)) + " 个包，剔除 " + itoa(len(s.dropped)) + " 条条件",
		})
	}
	if len(s.dropped) > 0 {
		checks = append(checks, health.Check{
			Name: "dropped", Status: health.Degraded,
			Detail: "最近一次加载剔除了 " + itoa(len(s.dropped)) + " 条条件（详见 Dropped）",
		})
	}
	switch {
	case s.lastErr != "":
		checks = append(checks, health.Check{
			Name: "last_eval", Status: health.Degraded, Detail: "最近一次判定失败：" + s.lastErr,
		})
	case s.overBudget:
		checks = append(checks, health.Check{
			Name: "last_eval", Status: health.Degraded,
			Detail: "最近一次判定超过 " + contract.EvalBudget.String() + " 预算",
		})
	case s.evals == 0:
		checks = append(checks, health.Check{
			Name: "last_eval", Status: health.Healthy, Detail: "尚未运行过判定",
		})
	default:
		checks = append(checks, health.Check{
			Name: "last_eval", Status: health.Healthy, Detail: "最近一次判定正常",
		})
	}
	checks = append(checks, health.Check{
		Name: "runs", Status: health.Healthy,
		Detail: "累计 " + itoa(int(s.evals)) + " 次判定，命中 " + itoa(int(s.hits)) + " 次",
	})
	return health.Aggregate(contract.Component, checks...)
}

// ---------- 内部 ----------

// candidates 选出参与判定的包下标；显式指定时找不到即 404-002。
func candidates(sets []contract.CompiledSet, index map[string][]int,
	want []string) ([]int, error) {
	if len(want) == 0 {
		out := make([]int, len(sets))
		for i := range sets {
			out[i] = i
		}
		return out, nil
	}
	seen := map[int]bool{}
	out := make([]int, 0, len(want))
	for _, p := range want {
		key := strings.TrimSpace(p)
		if key == "" {
			return nil, errors.New(contract.ErrBadRequest.Code, "packages 含空项")
		}
		got, ok := index[key]
		if !ok {
			got, ok = index[baseOf(key)]
		}
		if !ok {
			return nil, errors.New(contract.ErrPackageNotFound.Code,
				"目标包不存在："+key).WithDetail("package", key)
		}
		for _, i := range got {
			if !seen[i] {
				seen[i] = true
				out = append(out, i)
			}
		}
	}
	sort.Ints(out)
	return out, nil
}

// baseOf 取 `domain/name@version` 的 `domain/name` 部分。
func baseOf(ref string) string {
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		return ref[:at]
	}
	return ref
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

func f64(v float64) string {
	s := itoa(int(v))
	frac := int((v-float64(int(v)))*1000 + 0.5)
	return s + "." + itoa(frac)
}
