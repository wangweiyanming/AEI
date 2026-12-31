package trigger

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/trigger/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

type fakeSrc struct {
	sets []contract.TriggerSet
	err  error
}

func (f *fakeSrc) List(ctx context.Context) ([]contract.TriggerSet, error) {
	return f.sets, f.err
}

type fakeThrottle struct {
	allow bool
	err   error
	keys  []string
}

func (f *fakeThrottle) Allow(ctx context.Context, key string, at time.Time) (bool, error) {
	f.keys = append(f.keys, key)
	if f.err != nil {
		return false, f.err
	}
	return f.allow, nil
}

func newSvc(t *testing.T, src contract.Source, th contract.Throttle) *Service {
	t.Helper()
	s, err := New(src, th, metrics.NewMem())
	if err != nil {
		t.Fatalf("New 失败：%v", err)
	}
	return s
}

func seed(t *testing.T, s *Service, sets ...contract.TriggerSet) {
	t.Helper()
	src, ok := s.src.(*fakeSrc)
	if !ok {
		t.Fatal("src 不是 fakeSrc")
	}
	src.sets = sets
	if err := s.Reload(context.Background()); err != nil {
		t.Fatalf("Reload 失败：%v", err)
	}
}

func pkg(ref string, conds ...contract.Condition) contract.TriggerSet {
	return contract.TriggerSet{PackageRef: ref, Version: "1.0.0", Conditions: conds}
}

// ---------- 构造 ----------

func TestNewRequiresSource(t *testing.T) {
	if _, err := New(nil, nil, metrics.NewMem()); err == nil {
		t.Fatal("缺少条件来源应报错")
	} else if aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Errorf("错误类别应为 503，实际 %v", aerrors.CategoryOf(err))
	}
}

func TestNewDefaultsRegistry(t *testing.T) {
	s, err := New(&fakeSrc{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.reg == nil {
		t.Fatal("未给注册表时应自建")
	}
}

// ---------- 加载 ----------

func TestEvaluateBeforeReload(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"}); err == nil {
		t.Fatal("未加载时应报错")
	} else if aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Errorf("错误类别应为 503，实际 %v", aerrors.CategoryOf(err))
	}
}

func TestReloadListError(t *testing.T) {
	src := &fakeSrc{sets: []contract.TriggerSet{pkg("d/n@1", contract.Condition{Keyword: "振动"})}}
	s := newSvc(t, src, nil)
	if err := s.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	src.err = errors.New("存储挂了")
	err := s.Reload(context.Background())
	if err == nil || aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Fatalf("拉取失败应报 503，实际 %v", err)
	}
	// 旧集合必须还在：换用"什么都不触发"等于让整条链停摆。
	if got := len(s.sets); got != 1 {
		t.Fatalf("旧集合应保留，实际 %d", got)
	}
	src.err = nil
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"}); err != nil {
		t.Fatalf("旧条件应继续可用：%v", err)
	}
}

func TestReloadConflictKeepsRest(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	src := s.src.(*fakeSrc)
	src.sets = []contract.TriggerSet{
		pkg("d/ok@1", contract.Condition{Keyword: "振动"}),
		pkg("d/bad@1", contract.Condition{Keyword: "a", APIEvent: "b"}),
	}
	err := s.Reload(context.Background())
	if err == nil || aerrors.CategoryOf(err) != aerrors.Conflict {
		t.Fatalf("条件冲突应报 409，实际 %v", err)
	}
	// 其余条件照样生效
	hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].PackageRef != "d/ok@1" {
		t.Fatalf("好包应照常命中：%+v", hits)
	}
	if d := s.Dropped(); len(d) != 1 {
		t.Fatalf("Dropped 应为 1，实际 %d", len(d))
	}
}

func TestReloadInvalidSet(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	s.src.(*fakeSrc).sets = []contract.TriggerSet{{}} // 缺 package_ref
	err := s.Reload(context.Background())
	if err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Fatalf("集合非法应报 400，实际 %v", err)
	}
	if len(s.sets) != 0 {
		t.Error("整包非法应被剔除")
	}
	if d := s.Dropped(); len(d) != 1 {
		t.Errorf("Dropped 应为 1，实际 %d", len(d))
	}
}

func TestReloadInvalidCondition(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	s.src.(*fakeSrc).sets = []contract.TriggerSet{pkg("d/n@1", contract.Condition{})}
	err := s.Reload(context.Background())
	if err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Fatalf("条件非法应报 400，实际 %v", err)
	}
}

func TestReloadClean(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/n@1", contract.Condition{Keyword: "振动"}))
	if err := s.Reload(context.Background()); err != nil {
		t.Fatalf("全部正常应返回 nil，实际 %v", err)
	}
}

// ---------- 判定 ----------

func TestEvaluateTwoKinds(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s,
		pkg("d/kw@1", contract.Condition{Keyword: "振动异常"}),
		pkg("d/event@1", contract.Condition{APIEvent: "sensor_alert"}),
	)
	hits, err := s.Evaluate(context.Background(), contract.Context{
		Text:   "压缩机振动异常",
		Events: []string{"sensor_alert"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("应命中 2 个包，实际 %d：%+v", len(hits), hits)
	}
	// 排序：事件（1.0）→ 关键词（0.6）
	want := []string{"d/event@1", "d/kw@1"}
	for i, w := range want {
		if hits[i].PackageRef != w {
			t.Fatalf("第 %d 位应为 %s，实际 %s", i, w, hits[i].PackageRef)
		}
	}
}

func TestEvaluateNoHit(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/n@1", contract.Condition{Keyword: "振动异常"}))
	hits, err := s.Evaluate(context.Background(), contract.Context{Text: "一切正常"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("不应命中：%+v", hits)
	}
	if m := s.Misses(); len(m) != 1 {
		t.Fatalf("应留下 1 条未命中原因，实际 %d", len(m))
	}
}

func TestEvaluatePackageWithoutTriggers(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/none@1"))
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	m := s.Misses()
	if len(m) != 1 || !strings.Contains(m[0].Reason, "没有配置触发条件") {
		t.Fatalf("未命中原因不符：%+v", m)
	}
}

func TestEvaluateDedupePerPackage(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	// 同一个包两条条件都命中：只出一条（取最高分 = event 1.0）
	seed(t, s, pkg("d/n@1",
		contract.Condition{Keyword: "振动"},
		contract.Condition{APIEvent: "sensor_alert"},
	))
	hits, err := s.Evaluate(context.Background(), contract.Context{
		Text: "振动", Events: []string{"sensor_alert"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("同一包应只出一条，实际 %d：%+v", len(hits), hits)
	}
	if hits[0].Score != contract.ScoreEvent {
		t.Errorf("应取最高分 %v，实际 %v", contract.ScoreEvent, hits[0].Score)
	}
}

func TestEvaluateMinScoreAndLimit(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s,
		pkg("d/a@1", contract.Condition{Keyword: "振动"}),
		pkg("d/b@1", contract.Condition{APIEvent: "sensor_alert"}),
	)
	// min_score 0.9 只留 event
	hits, err := s.Evaluate(context.Background(), contract.Context{
		Text: "振动", Events: []string{"sensor_alert"}, MinScore: 0.9})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].PackageRef != "d/b@1" {
		t.Fatalf("min_score 过滤不符：%+v", hits)
	}
	if !hasMiss(s, "低于下限") {
		t.Error("被下限过滤掉的应留下未命中原因")
	}
	// limit 1
	hits, err = s.Evaluate(context.Background(), contract.Context{
		Text: "振动", Events: []string{"sensor_alert"}, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].PackageRef != "d/b@1" {
		t.Fatalf("limit 不符：%+v", hits)
	}
}

func TestEvaluatePackagesScope(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s,
		pkg("d/a@1", contract.Condition{Keyword: "振动"}),
		pkg("d/b@1", contract.Condition{Keyword: "振动"}),
	)
	// 不带版本的引用也要能命中
	hits, err := s.Evaluate(context.Background(), contract.Context{
		Text: "振动", Packages: []string{"d/b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].PackageRef != "d/b@1" {
		t.Fatalf("分域判定不符：%+v", hits)
	}
	// 不存在的包 → 404
	_, err = s.Evaluate(context.Background(), contract.Context{
		Text: "振动", Packages: []string{"d/zzz"}})
	if err == nil || aerrors.CategoryOf(err) != aerrors.NotFound {
		t.Fatalf("不存在的包应报 404，实际 %v", err)
	}
	// 空项
	if _, err := s.Evaluate(context.Background(), contract.Context{
		Packages: []string{"  "}}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Fatalf("空项应报 400，实际 %v", err)
	}
}

func TestEvaluateBadInput(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	cases := []contract.Context{
		{Text: strings.Repeat("a", contract.MaxTextLen+1)},
		{Packages: make([]string, contract.MaxPackages+1)},
		{MinScore: 1.5},
		{MinScore: -0.1},
		{Limit: -1},
	}
	for i, c := range cases {
		if _, err := s.Evaluate(context.Background(), c); err == nil {
			t.Errorf("用例 %d 应报错", i)
		} else if aerrors.CategoryOf(err) != aerrors.BadRequest {
			t.Errorf("用例 %d 类别应为 400，实际 %v", i, aerrors.CategoryOf(err))
		}
	}
}

func TestEvaluateCanceled(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Evaluate(ctx, contract.Context{Text: "振动"}); err == nil {
		t.Fatal("ctx 已取消应报错")
	} else if aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Errorf("类别应为 503，实际 %v", aerrors.CategoryOf(err))
	}
}

func TestMissesCapped(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	conds := make([]contract.Condition, contract.MaxMisses+10)
	for i := range conds {
		conds[i] = contract.Condition{Keyword: "k" + string(rune('a'+i%26)) + string(rune('a'+i/26))}
	}
	seed(t, s, pkg("d/a@1", conds...))
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "没有"}); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Misses()); got > contract.MaxMisses {
		t.Fatalf("未命中原因应截断到 %d，实际 %d", contract.MaxMisses, got)
	}
}

// ---------- 去抖 ----------

func TestThrottleSuppress(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, &fakeThrottle{allow: false})
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("被抑制应无命中：%+v", hits)
	}
	if !hasMiss(s, "被去抖抑制") {
		t.Error("抑制应留下未命中原因")
	}
}

func TestThrottleErrorIsFailClosed(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, &fakeThrottle{err: errors.New("去抖服务挂了")})
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatal("去抖不可用应按不触发处理")
	}
	if !hasMiss(s, "去抖服务不可用") {
		t.Error("应留下未命中原因")
	}
}

func TestThrottleAllow(t *testing.T) {
	th := &fakeThrottle{allow: true}
	s := newSvc(t, &fakeSrc{}, th)
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("放行时应有 1 条命中，实际 %d", len(hits))
	}
	if len(th.keys) != 1 || th.keys[0] != "d/a@1|t0" {
		t.Errorf("去抖键不符：%+v", th.keys)
	}
}

// ---------- 健康态 ----------

func TestHealthTransitions(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	if r := s.Health(); r.Status != health.Degraded {
		t.Errorf("未加载应 degraded，实际 %s", r.Status)
	}
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	if r := s.Health(); r.Status != health.Healthy {
		t.Errorf("加载正常应 healthy，实际 %s（%+v）", r.Status, r.Checks)
	}
	// 有剔除 → degraded
	s.src.(*fakeSrc).sets = []contract.TriggerSet{pkg("d/a@1", contract.Condition{})}
	_ = s.Reload(context.Background())
	if r := s.Health(); r.Status != health.Degraded {
		t.Errorf("有剔除应 degraded，实际 %s", r.Status)
	}
	// 判定失败 → degraded
	if _, err := s.Evaluate(context.Background(), contract.Context{MinScore: 3}); err == nil {
		t.Fatal("预期报错")
	}
	s.mu.Lock()
	s.lastErr = "模拟失败"
	s.mu.Unlock()
	if r := s.Health(); r.Status != health.Degraded {
		t.Errorf("最近一次判定失败应 degraded，实际 %s", r.Status)
	}
}

func TestHealthOverBudget(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.overBudget = true
	s.mu.Unlock()
	if r := s.Health(); r.Status != health.Degraded {
		t.Errorf("超预算应 degraded，实际 %s", r.Status)
	}
}

func TestHealthReloadError(t *testing.T) {
	src := &fakeSrc{sets: []contract.TriggerSet{pkg("d/a@1", contract.Condition{Keyword: "x"})}}
	s := newSvc(t, src, nil)
	if err := s.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	src.err = errors.New("挂了")
	_ = s.Reload(context.Background())
	if r := s.Health(); r.Status != health.Degraded {
		t.Errorf("加载失败应 degraded，实际 %s", r.Status)
	}
}

// ---------- 指标 ----------

func TestMetrics(t *testing.T) {
	reg := metrics.NewMem()
	s, err := New(&fakeSrc{}, nil, reg)
	if err != nil {
		t.Fatal(err)
	}
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"}); err != nil {
		t.Fatal(err)
	}
	snap := reg.Snapshot()
	if snap[contract.MetricEvalTotal] != 1 {
		t.Errorf("eval_total 应为 1，实际 %v", snap[contract.MetricEvalTotal])
	}
	if snap[contract.MetricHitTotal] != 1 {
		t.Errorf("hit_total 应为 1，实际 %v", snap[contract.MetricHitTotal])
	}
}

// ---------- 契约一致性 ----------

func TestImplementsContract(t *testing.T) {
	var _ contract.Trigger = (*Service)(nil)
}

func TestBaseOf(t *testing.T) {
	if got := baseOf("d/n@1.0.0"); got != "d/n" {
		t.Errorf("got %q", got)
	}
	if got := baseOf("d/n"); got != "d/n" {
		t.Errorf("got %q", got)
	}
}

func TestItoaAndF64(t *testing.T) {
	if got := itoa(-12); got != "-12" {
		t.Errorf("itoa(-12) = %q", got)
	}
	if got := f64(0.6); got != "0.600" {
		t.Errorf("f64(0.6) = %q", got)
	}
}

// ---------- 小工具 ----------

func hasMiss(s *Service, substr string) bool {
	for _, m := range s.Misses() {
		if strings.Contains(m.Reason, substr) {
			return true
		}
	}
	return false
}

func TestHealthNeverDown(t *testing.T) {
	s := newSvc(t, &fakeSrc{}, nil)
	seed(t, s, pkg("d/a@1", contract.Condition{Keyword: "振动"}))
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"}); err != nil {
		t.Fatal(err)
	}
	if r := s.Health(); r.Status == health.Down {
		t.Errorf("本组件不应有 down 态，实际 %s", r.Status)
	}
}
