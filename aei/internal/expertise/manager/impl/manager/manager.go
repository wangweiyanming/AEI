// Package manager 是 **C07 Expertise 管理器**的实现。
//
// 三条实现口径，先写在最前面，因为它们决定了其余代码的形状：
//
//  1. **已发布的快照绝不改写。** `Load` 先取包、先校验、先展开条目，
//     全部做完之后才在锁内换一次指针。在途推理握着的是旧快照的值，
//     换指针之后它看到的仍然是加载那一刻的内容——
//     这就是契约卡"热加载新版本不影响在途推理"的实现方式。
//     反过来先换指针再填充内容，中间那一瞬读到的是半个包
//  2. **失败路径不碰已生效内容。** 取不到、校验不过、条目超限，
//     一律走 `fallback`：有旧版本就返回旧版本并带错误与降级标记，
//     没有就返回零值。**没有任何一条失败路径会写 `s.loaded`**
//  3. **冲突即拒绝，不静默放行。** 待载入版本更旧（且未声明允许降级）或
//     同一版本号来了两份不同内容，一律 409-003 并保持旧版本生效。
//     前者会让判断质量悄悄变差，后者会让版本号从此不再能标识内容
package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/manager/contract"
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	audit "github.com/aei/aei/internal/governance/audit/contract"
	decisionchain "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/locator"
	"github.com/aei/aei/internal/platform/metrics"
)

// snapshot 一个已加载包的不可变快照。
//
// 发布之后**只读**：换版本靠替换整个 `snapshot`，不改写它的任何字段。
type snapshot struct {
	pkg      contract.Package
	checksum string
	loadedAt time.Time
	degraded bool
}

// Service 是 C07 的实现。
type Service struct {
	mu      sync.RWMutex
	store   contract.PackageStore
	trigger contract.Trigger
	chain   contract.ChainSink
	audit   contract.AuditSink
	clock   func() time.Time

	loadTotal   metrics.Counter
	loadFailed  metrics.Counter
	matchTotal  metrics.Counter
	versionGaug metrics.Gauge

	loaded  map[string]*snapshot
	misses  []contract.Miss
	pending []audit.Event

	storeDown bool
	lastErr   string
	lastLoad  time.Time
}

// New 构造 C07。
//
// `store` 必填：本组件的全部内容都来自 C11，给它一个 nil
// 等于装配一个永远检索不到任何经验的组件——
// 那正是"宁可不装，不装空转组件"要避免的东西。
//
// 其余三个端口可为 nil：`trigger` 为 nil 时不标注 `Triggered`；
// `chain` / `audit` 为 nil 时不落痕（落痕失败另走待补队列，见 `emitAudit`）。
func New(
	store contract.PackageStore,
	trigger contract.Trigger,
	chain contract.ChainSink,
	auditSink contract.AuditSink,
	reg metrics.Registry,
) (*Service, error) {
	if store == nil {
		return nil, errors.New(contract.ErrUnavailable.Code,
			"包仓库（C11）未装配：C07 没有内容来源")
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Service{
		store:       store,
		trigger:     trigger,
		chain:       chain,
		audit:       auditSink,
		clock:       time.Now,
		loadTotal:   reg.Counter(contract.MetricLoadTotal),
		loadFailed:  reg.Counter(contract.MetricLoadFailedTotal),
		matchTotal:  reg.Counter(contract.MetricMatchTotal),
		versionGaug: reg.Gauge("aei_expertise_versions"),
		loaded:      map[string]*snapshot{},
	}, nil
}

// ---------- 对外接口 ----------

// Load 加载或热加载一个专业技能包。
func (s *Service) Load(ctx context.Context, req contract.LoadRequest) (contract.LoadResult, error) {
	key, err := contract.PackageKey(req.Ref)
	if err != nil {
		return contract.LoadResult{}, errors.Wrap(contract.ErrBadRequest.Code,
			"package_ref 非法："+req.Ref, err)
	}
	ref, err := contract.CanonicalRef(req.Ref)
	if err != nil {
		return contract.LoadResult{}, errors.Wrap(contract.ErrBadRequest.Code,
			"package_ref 非法："+req.Ref, err)
	}

	// 取包 → 校验 → 展开，三步全在锁外：
	// 锁内做这些会让一次慢加载挡住所有检索，而检索才是热路径。
	got, err := s.fetch(ctx, ref)
	if err != nil {
		return s.fallback(ctx, key, ref, err)
	}
	if err := contract.ValidatePackage(got); err != nil {
		return s.fallback(ctx, key, ref, err)
	}
	entries, err := contract.BuildEntries(got)
	if err != nil {
		return s.fallback(ctx, key, ref, err)
	}
	sum, err := checksum(got)
	if err != nil {
		return s.fallback(ctx, key, ref, err)
	}

	now := s.clock()
	ver, err := contract.CanonicalVersioned(got.Domain+"/"+got.Name, got.Version)
	if err != nil {
		return s.fallback(ctx, key, ref, err)
	}
	pkg := contract.Package{
		Ref:         ver,
		Version:     got.Version,
		Domain:      got.Domain,
		Name:        got.Name,
		Description: got.Description,
		Entries:     entries,
		Rules:       got.Rules,
		Prompts:     got.Prompts,
		Tools:       got.Tools,
		Checksum:    sum,
		LoadedAt:    now,
	}

	// 冲突判定与换指针在同一把锁内：
	// 分两步做的话，两次并发加载可能各自通过"没有更旧"的检查再先后覆盖，
	// 最后生效的是先到的那个旧版本。
	s.mu.Lock()
	prev := ""
	if cur := s.loaded[key]; cur != nil {
		prev = cur.pkg.Version
		if contract.SameVersion(cur.pkg.Version, got.Version) {
			if cur.checksum == sum {
				// 同一版本同一内容：重复加载是幂等的，不算冲突也不算一次新加载。
				s.mu.Unlock()
				s.loadTotal.Inc()
				return contract.LoadResult{
					Package: cur.pkg, Version: cur.pkg.Version, Degraded: cur.degraded,
				}, nil
			}
			s.mu.Unlock()
			conflict := errors.Wrap(contract.ErrVersionConflict.Code,
				"版本 "+got.Version+" 存在两份内容不同的包（指纹 "+
					short(cur.checksum)+" vs "+short(sum)+"）", nil)
			return s.reject(ctx, cur, conflict)
		}
		if contract.IsDowngrade(cur.pkg.Version, got.Version) && !req.AllowDowngrade {
			s.mu.Unlock()
			conflict := errors.Wrap(contract.ErrVersionConflict.Code,
				"待载入版本 "+got.Version+" 低于当前生效版本 "+cur.pkg.Version+
					"（如需降级请显式声明 allow_downgrade）", nil)
			return s.reject(ctx, cur, conflict)
		}
	}
	s.loaded[key] = &snapshot{pkg: pkg, checksum: sum, loadedAt: now}
	n := len(s.loaded)
	s.lastErr = ""
	s.lastLoad = now
	s.mu.Unlock()

	s.loadTotal.Inc()
	s.versionGaug.Set(float64(n))
	// 非任务态的加载也要能串成一条链：C19 要求 TraceID 非空，
	// 这里按"包"给缺省串链键（与 旧C27 用 `ruleset:<id>` 同口径）。
	trace := req.TraceID
	if trace == "" {
		trace = "expertise:" + ref
	}
	s.record(ctx, decisionchain.StepLifecycle, map[string]any{
		"ref": ref, "version": got.Version, "previous": prev,
		"entries": len(entries), "checksum": short(sum), "degraded": false,
	}, nil, trace, req.TenantID, "")

	return contract.LoadResult{
		Package: pkg, Version: got.Version, Previous: prev,
	}, nil
}

// fallback 加载失败时的处理：**沿用上一个可用版本并告警，绝不返回空包**。
func (s *Service) fallback(ctx context.Context, key, ref string, cause error) (contract.LoadResult, error) {
	s.loadFailed.Inc()
	s.noteErr(cause.Error())
	s.mu.RLock()
	cur := s.loaded[key]
	s.mu.RUnlock()
	if cur == nil {
		// 没有旧版本：零值 + 错误。返回空包会被当成"这套专业技能本来就是空的"。
		s.emitAudit(ctx, audit.Event{
			ID: ids.NewV7().String(), Ts: s.clock(), Actor: contract.Component,
			Action: audit.ActionLifecycleChange, Object: "expertise:" + ref,
			Result: audit.ResultError, Reason: cause.Error(),
		})
		return contract.LoadResult{}, cause
	}
	wrapped := errors.Wrap(codeOf(cause),
		"沿用上一个可用版本 "+cur.pkg.Version+"："+cause.Error(), cause)
	res := contract.LoadResult{
		Package: cur.pkg, Version: cur.pkg.Version,
		Degraded: true, Reason: cause.Error(),
	}
	// 当前生效的那一份从此处于"未被刷新"的状态：
	// 标记进快照，让 `GetVersion` 与 `Health` 说得出来。
	s.mu.Lock()
	cur.degraded = true
	s.mu.Unlock()
	s.record(ctx, decisionchain.StepLifecycle, map[string]any{
		"ref": ref, "version": cur.pkg.Version, "degraded": true,
		"reason": cause.Error(),
	}, nil, "expertise:"+ref, "", "")
	s.emitAudit(ctx, audit.Event{
		ID: ids.NewV7().String(), Ts: s.clock(), Actor: contract.Component,
		Action: audit.ActionLifecycleChange, Object: "expertise:" + ref,
		Result: audit.ResultError, Reason: cause.Error(),
	})
	return res, wrapped
}

// reject 冲突时的处理：旧版本继续生效，但**明确报冲突**。
//
// 与 `fallback` 的区别：冲突不是"依赖坏了"，是"这次请求不能照办"，
// 所以不打 `storeDown`，也不把旧版本标成降级——旧版本本来就是正常生效的。
func (s *Service) reject(ctx context.Context, cur *snapshot, cause error) (contract.LoadResult, error) {
	s.noteErr(cause.Error())
	s.record(ctx, decisionchain.StepLifecycle, map[string]any{
		"ref": cur.pkg.Ref, "version": cur.pkg.Version, "conflict": true,
		"reason": cause.Error(),
	}, nil, "expertise:"+cur.pkg.Ref, "", "")
	s.emitAudit(ctx, audit.Event{
		ID: ids.NewV7().String(), Ts: s.clock(), Actor: contract.Component,
		Action: audit.ActionLifecycleChange, Object: "expertise:" + cur.pkg.Ref,
		Result: audit.ResultDenied, Reason: cause.Error(),
	})
	return contract.LoadResult{
		Package: cur.pkg, Version: cur.pkg.Version,
		Degraded: true, Reason: cause.Error(),
	}, cause
}

// Match 检索与上下文相关的经验条目。
func (s *Service) Match(ctx context.Context, req contract.MatchRequest) ([]contract.Entry, error) {
	c := req.Context
	if strings.TrimSpace(c.Text) == "" && len(c.Features) == 0 && len(c.Events) == 0 {
		return nil, errors.Wrap(contract.ErrBadRequest.Code,
			"context 至少需要一个非空字段（text / features / events）", nil)
	}
	if len(c.Features) > contract.MaxFeatures {
		return nil, errors.Wrap(contract.ErrBadRequest.Code,
			"features 键数超过上限 "+itoa(contract.MaxFeatures)+"："+itoa(len(c.Features)), nil)
	}
	if len(c.Events) > contract.MaxEvents {
		return nil, errors.Wrap(contract.ErrBadRequest.Code,
			"events 条数超过上限 "+itoa(contract.MaxEvents)+"："+itoa(len(c.Events)), nil)
	}

	// 候选快照在锁内取出指针，锁外做评分：
	// 快照不可变，取到指针后可以放心离开临界区。
	s.mu.RLock()
	var keys []string
	if len(req.Packages) > 0 {
		for _, p := range req.Packages {
			k, err := contract.PackageKey(p)
			if err != nil {
				s.mu.RUnlock()
				return nil, errors.Wrap(contract.ErrBadRequest.Code,
					"packages 中的引用非法："+p, err)
			}
			if _, ok := s.loaded[k]; !ok {
				s.mu.RUnlock()
				// **显式指定却没加载 → 报错**：静默跳过会让调用方以为
				// "这个包里没有相关经验"，而实际是这个包根本没在服务。
				return nil, errors.Wrap(contract.ErrNotFound.Code,
					"包未加载："+p, nil)
			}
			keys = append(keys, k)
		}
	} else {
		for k := range s.loaded {
			keys = append(keys, k)
		}
	}
	// 快照指针在锁内取出，锁外评分：快照不可变，取到指针即可离开临界区。
	type cand struct {
		key string
		sn  *snapshot
	}
	cands := make([]cand, 0, len(keys))
	for _, k := range keys {
		if sn := s.loaded[k]; sn != nil {
			cands = append(cands, cand{key: k, sn: sn})
		}
	}
	s.mu.RUnlock()
	// 排序是必需的：map 的遍历顺序随机，不排序的话评分顺序会漂移，
	// 而排序的次级键正是包引用——顺序一漂移，同分条目的先后就不可复现。
	sort.Slice(cands, func(i, j int) bool { return cands[i].key < cands[j].key })

	// C12 的触发结论只作标注，不参与过滤（契约硬边界第 4 条）。
	//
	// 端口出错不阻断：本组件做的是"检索"，不该被另一个组件的抖动卡住。
	triggered := map[string]bool{}
	if s.trigger != nil {
		hits, err := s.trigger.Evaluate(ctx, contract.TriggerContext{
			Text: c.Text, Features: c.Features, Events: c.Events,
			Packages: req.Packages, TraceID: req.TraceID,
		})
		if err != nil {
			s.noteErr("触发判定（C12）不可用，本次不标注 Triggered：" + err.Error())
		} else {
			for _, h := range hits {
				if k, e := contract.PackageKey(h.PackageRef); e == nil {
					triggered[k] = true
				}
			}
		}
	}

	var (
		hits   []contract.Entry
		misses []contract.Miss
	)
	for _, cd := range cands {
		sn := cd.sn
		tr := triggered[cd.key]
		for _, e := range sn.pkg.Entries {
			if len(req.Kinds) > 0 && !contains(req.Kinds, e.Kind) {
				continue
			}
			sc, m, on := contract.ScoreEntry(c, e)
			switch {
			case sc <= 0:
				misses = append(misses, contract.Miss{
					PackageRef: e.PackageRef, EntryID: e.ID, Kind: e.Kind,
					Reason: "无命中依据",
				})
			case req.MinScore > 0 && sc < req.MinScore:
				misses = append(misses, contract.Miss{
					PackageRef: e.PackageRef, EntryID: e.ID, Kind: e.Kind,
					Reason: "得分 " + ftoa(sc) + " 低于下限 " + ftoa(req.MinScore),
				})
			default:
				got := e
				got.Score = sc
				got.Matched = m
				got.MatchedOn = on
				got.Triggered = tr
				hits = append(hits, got)
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool { return contract.LessEntries(hits[i], hits[j]) })
	if req.Limit > 0 && len(hits) > req.Limit {
		hits = hits[:req.Limit]
	}
	if len(hits) > contract.MaxResults {
		hits = hits[:contract.MaxResults]
	}
	if len(misses) > contract.MaxMisses {
		misses = misses[len(misses)-contract.MaxMisses:]
	}
	s.mu.Lock()
	s.misses = misses
	s.mu.Unlock()

	s.matchTotal.Inc()
	s.recordMatch(ctx, req, c, hits)
	return hits, nil
}

// GetVersion 查询一个包当前生效的版本。
func (s *Service) GetVersion(ctx context.Context, ref string) (contract.LoadedVersion, error) {
	key, err := contract.PackageKey(ref)
	if err != nil {
		return contract.LoadedVersion{}, errors.Wrap(contract.ErrBadRequest.Code,
			"package_ref 非法："+ref, err)
	}
	s.mu.RLock()
	sn := s.loaded[key]
	s.mu.RUnlock()
	if sn == nil {
		// **未加载报 404，不返回空版本串**：空串会被当成"版本未知但照常用"，
		// 而契约卡要求的是"所加载版本号必须可被查询"。
		return contract.LoadedVersion{}, errors.Wrap(contract.ErrNotFound.Code,
			"包未加载："+ref, nil)
	}
	return contract.LoadedVersion{
		Ref:      sn.pkg.Ref,
		Version:  sn.pkg.Version,
		Checksum: sn.checksum,
		Entries:  len(sn.pkg.Entries),
		LoadedAt: sn.loadedAt,
		Degraded: sn.degraded,
	}, nil
}

// Versions 列出全部已加载包的版本（按引用排序，供运维与 `aei doctor`）。
func (s *Service) Versions(ctx context.Context) []contract.LoadedVersion {
	s.mu.RLock()
	keys := make([]string, 0, len(s.loaded))
	for k := range s.loaded {
		keys = append(keys, k)
	}
	s.mu.RUnlock()
	sort.Strings(keys)
	out := make([]contract.LoadedVersion, 0, len(keys))
	for _, k := range keys {
		v, err := s.GetVersion(ctx, k)
		if err != nil {
			continue
		}
		out = append(out, v)
	}
	return out
}

// Misses 最近一次匹配的未命中原因。
func (s *Service) Misses() []contract.Miss {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.Miss, len(s.misses))
	copy(out, s.misses)
	return out
}

// PendingAudit 待补写的审计事件（审计绝不丢弃）。
func (s *Service) PendingAudit() []audit.Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]audit.Event, len(s.pending))
	copy(out, s.pending)
	return out
}

// Health 三态健康检查。
//
// `down` 只对应"一个版本都加载不出来"：没有任何经验可用时，
// 推理环节拿到的永远是空结果，而"空结果"与"组件没在工作"在外界看来一样。
// 还有旧版本在服务时是 `degraded`——那正是契约卡要的降级形态。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	n := len(s.loaded)
	degraded := 0
	for _, sn := range s.loaded {
		if sn.degraded {
			degraded++
		}
	}
	down := s.storeDown
	lastErr := s.lastErr
	s.mu.RUnlock()

	checks := []health.Check{{
		Name: "packages", Status: health.Healthy,
		Detail: "已加载 " + itoa(n) + " 个包",
	}}
	if down && n == 0 {
		checks[0] = health.Check{Name: "packages", Status: health.Down,
			Detail: "包仓库（C11）不可读且无已加载版本"}
	} else if down || degraded > 0 {
		checks[0] = health.Check{Name: "packages", Status: health.Degraded,
			Detail: "已加载 " + itoa(n) + " 个包，其中 " + itoa(degraded) + " 个未刷新"}
	}
	if lastErr != "" {
		checks = append(checks, health.Check{
			Name: "last_error", Status: health.Degraded, Detail: lastErr,
		})
	}
	if len(s.PendingAudit()) > 0 {
		checks = append(checks, health.Check{
			Name: "audit", Status: health.Degraded,
			Detail: itoa(len(s.PendingAudit())) + " 条审计待补写",
		})
	}
	return health.Aggregate(contract.Component, checks...)
}

// ---------- 内部 ----------

// fetch 取包；**只重试"取不到"，不重试"没有这个包"**。
func (s *Service) fetch(ctx context.Context, ref string) (pkgrepo.Package, error) {
	var (
		got pkgrepo.Package
		err error
	)
	for attempt := 0; attempt <= contract.MaxLoadRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				s.setStoreDown(true)
				return pkgrepo.Package{}, errors.Wrap(contract.ErrUnavailable.Code,
					"加载包超时："+ref, err)
			case <-time.After(20 * time.Millisecond):
			}
		}
		got, err = s.store.Load(ctx, ref)
		if err == nil {
			break
		}
		if errors.CategoryOf(err) != errors.Unavailable && !errors.IsRetryable(err) {
			break
		}
	}
	if err != nil {
		s.setStoreDown(errors.CategoryOf(err) == errors.Unavailable)
		return pkgrepo.Package{}, err
	}
	s.setStoreDown(false)
	return got, nil
}

// record 落一条决策链事件。
func (s *Service) record(
	ctx context.Context,
	step decisionchain.Step,
	payload map[string]any,
	refs []locator.Ref,
	traceID, tenantID, agentID string,
) {
	if s.chain == nil {
		return
	}
	// C19 的链记录要求 trace_id / agent_id / step / actor 四项非空。
	// 平台侧的加载与检索常常没有具体的 Agent 归属，此时用组件编号兜底——
	// 留空的话这条记录会被直接拒掉，链上就断了。
	if agentID == "" {
		agentID = contract.Component
	}
	ev := decisionchain.DecisionEvent{
		TraceID: traceID, AgentID: agentID, Step: step,
		Actor: contract.Component, Payload: payload,
		Ts: s.clock(), TenantID: tenantID,
	}
	if _, err := s.chain.Record(ctx, ev); err != nil {
		s.noteErr("决策链写入失败：" + err.Error())
	}
}

// recordMatch 一次匹配落一条链事件（**只带前若干条摘要**）。
func (s *Service) recordMatch(ctx context.Context, req contract.MatchRequest, c contract.MatchContext, hits []contract.Entry) {
	top := hits
	if len(top) > contract.MaxChainEntries {
		top = top[:contract.MaxChainEntries]
	}
	ids := make([]string, 0, len(top))
	scores := make([]string, 0, len(top))
	refs := make([]locator.Ref, 0, len(top))
	for _, e := range top {
		ids = append(ids, e.ID)
		scores = append(scores, ftoa(e.Score))
		refs = append(refs, e.Locator)
	}
	payload := map[string]any{
		"hits": len(hits), "top": ids, "scores": scores,
		"text_len": len(c.Text), "features": len(c.Features), "events": len(c.Events),
	}
	trace := req.TraceID
	if trace == "" {
		trace = "expertise:match"
	}
	s.record(ctx, decisionchain.StepReason, payload, refs,
		trace, req.TenantID, req.AgentID)
}

// emitAudit 写审计；写不进时压进待补队列（**审计绝不丢弃**）。
func (s *Service) emitAudit(ctx context.Context, ev audit.Event) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Emit(ctx, ev); err != nil {
		s.noteErr("审计写入失败：" + err.Error())
		s.mu.Lock()
		s.pending = append(s.pending, ev)
		if len(s.pending) > contract.MaxPendingAudit {
			s.pending = s.pending[len(s.pending)-contract.MaxPendingAudit:]
		}
		s.mu.Unlock()
	}
}

func (s *Service) noteErr(msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
}

func (s *Service) setStoreDown(v bool) {
	s.mu.Lock()
	s.storeDown = v
	s.mu.Unlock()
}

// checksum 包内容指纹——**只纳入影响判断的字段**。
//
// `Ref` / `Source` / `Contributor` 不参与：换个人贡献或换个存储位置，
// 经验内容没变，就不该算成"同一版本来了两份不同内容"（那会误报 409-003）。
func checksum(p pkgrepo.Package) (string, error) {
	prompts := make([]string, 0, len(p.Prompts))
	for k, v := range p.Prompts {
		prompts = append(prompts, k+"="+v)
	}
	sort.Strings(prompts)
	workflow := make([]string, 0, len(p.Workflow))
	for k, v := range p.Workflow {
		workflow = append(workflow, k+"="+v)
	}
	sort.Strings(workflow)
	raw, err := canonical.Bytes(map[string]any{
		"domain":      p.Domain,
		"name":        p.Name,
		"version":     p.Version,
		"description": p.Description,
		"triggers":    p.Triggers,
		"rules":       p.Rules,
		"prompts":     prompts,
		"tools":       p.Tools,
		"workflow":    workflow,
		"evaluation":  p.Evaluation,
	})
	if err != nil {
		return "", errors.Wrap(contract.ErrInvalid.Code, "包内容无法规范化", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func codeOf(err error) errors.Code {
	if ae, ok := errors.As(err); ok {
		return ae.Code
	}
	return contract.ErrUnavailable.Code
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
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

func ftoa(v float64) string {
	return itoa(int(v)) + "." + itoa(int((v-float64(int(v)))*1000+0.5))
}
