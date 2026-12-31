package manager

import (
	"context"
	"strings"
	"testing"

	"github.com/aei/aei/internal/expertise/manager/contract"
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	audit "github.com/aei/aei/internal/governance/audit/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

type fakeStore struct {
	pkgs  map[string]pkgrepo.Package
	err   error
	calls int
}

func (f *fakeStore) Load(ctx context.Context, ref string) (pkgrepo.Package, error) {
	f.calls++
	if f.err != nil {
		return pkgrepo.Package{}, f.err
	}
	p, ok := f.pkgs[ref]
	if !ok {
		return pkgrepo.Package{}, errors.Wrap(pkgrepo.ErrNotFound.Code, "包不存在："+ref, nil)
	}
	return p, nil
}

type fakeTrigger struct {
	hits []contract.TriggerHit
	err  error
}

func (f *fakeTrigger) Evaluate(ctx context.Context, c contract.TriggerContext) ([]contract.TriggerHit, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.hits, nil
}

type fakeChain struct{ events []dc.DecisionEvent }

func (f *fakeChain) Record(ctx context.Context, ev dc.DecisionEvent) (string, error) {
	f.events = append(f.events, ev)
	return "evt", nil
}

type fakeAudit struct {
	err     error
	emitted []audit.Event
}

func (f *fakeAudit) Emit(ctx context.Context, ev audit.Event) error {
	if f.err != nil {
		return f.err
	}
	f.emitted = append(f.emitted, ev)
	return nil
}

func pkgV(version string, rule string, prompt string) pkgrepo.Package {
	return pkgrepo.Package{
		Domain:   "industrial",
		Name:     "vibration",
		Version:  version,
		Triggers: []pkgrepo.Trigger{{Keyword: "振动异常"}},
		Rules: []pkgrepo.Rule{
			{Condition: rule, Conclusion: "检查主轴轴承", Confidence: 0.8},
			{Condition: "温度过高", Conclusion: "检查冷却回路", Confidence: 0.6},
		},
		Prompts: map[string]string{"diagnosis": prompt},
		Tools:   []pkgrepo.Tool{{Name: "spectrum_fft"}},
	}
}

func newSvc(t *testing.T, st *fakeStore, trg contract.Trigger, ch *fakeChain, au *fakeAudit) *Service {
	t.Helper()
	svc, err := New(st, trg, ch, au, metrics.NewMem())
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	return svc
}

// ---------- 构造 ----------

func TestNewRejectsNilStore(t *testing.T) {
	if _, err := New(nil, nil, nil, nil, metrics.NewMem()); err == nil {
		t.Fatal("包仓库为 nil 时必须拒绝：那是空转组件")
	}
}

// ---------- Load ----------

func TestLoadBuildsEntries(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Version != "2.1" || res.Degraded {
		t.Fatalf("got %+v", res)
	}
	// triggers 1 + rules 2 + prompts 1 + tools 1
	if len(res.Package.Entries) != 5 {
		t.Fatalf("条目数 %d，应为 5", len(res.Package.Entries))
	}
	v, err := svc.GetVersion(context.Background(), "industrial/vibration")
	if err != nil || v.Version != "2.1" {
		t.Fatalf("版本应可查：%+v %v", v, err)
	}
}

// TestLoadHotReloadKeepsInFlightSnapshot 契约卡硬要求：
// 热加载新版本不影响在途推理。已发出去的 Package 值不得被改写。
func TestLoadHotReloadKeepsInFlightSnapshot(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
		"industrial/vibration@2.2": pkgV("2.2", "振动频率 > 3kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	old, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err != nil {
		t.Fatal(err)
	}
	oldVer := old.Package.Version
	oldRule := old.Package.Rules[0].Condition

	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.2"}); err != nil {
		t.Fatal(err)
	}
	if old.Package.Version != oldVer || old.Package.Rules[0].Condition != oldRule {
		t.Fatalf("在途快照被改写：%s / %s", old.Package.Version, old.Package.Rules[0].Condition)
	}
	cur, _ := svc.GetVersion(context.Background(), "industrial/vibration")
	if cur.Version != "2.2" {
		t.Fatalf("当前生效应为 2.2，实际 %s", cur.Version)
	}
}

// TestLoadInvalidKeepsPrevious 绝不加载非法包：校验不过时旧版本原封不动。
func TestLoadInvalidKeepsPrevious(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
		"industrial/vibration@2.2": pkgV("2.2", "", "给出结论"), // 规则缺条件
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.2"})
	if err == nil {
		t.Fatal("非法包必须报错")
	}
	if !res.Degraded || res.Version != "2.1" {
		t.Fatalf("应沿用 2.1 并标降级：%+v", res)
	}
	if !strings.Contains(err.Error(), "rules[0].condition") {
		t.Fatalf("错误应指向具体字段：%v", err)
	}
}

// TestLoadUnavailableWithoutPreviousReturnsZero 没有旧版本时绝不返回空包。
func TestLoadUnavailableWithoutPreviousReturnsZero(t *testing.T) {
	st := &fakeStore{err: errors.New(pkgrepo.ErrNotFound.Code, "包不存在")}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err == nil {
		t.Fatal("取不到包必须报错")
	}
	if res.Package.Version != "" || len(res.Package.Entries) != 0 {
		t.Fatalf("不得返回空包冒充成功：%+v", res.Package)
	}
	if st.calls != 1 {
		t.Fatalf("404 不重试，实际调用 %d 次", st.calls)
	}
}

// TestLoadRetriesOnlyUnavailable 只重试"取不到"，不重试"没有这个包"。
func TestLoadRetriesOnlyUnavailable(t *testing.T) {
	st := &fakeStore{err: errors.New(errors.NewCode("PKG", errors.Unavailable, 9), "暂时读不到")}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err == nil {
		t.Fatal("应报错")
	}
	if st.calls != contract.MaxLoadRetries+1 {
		t.Fatalf("应重试 %d 次（共 %d 次调用），实际 %d",
			contract.MaxLoadRetries, contract.MaxLoadRetries+1, st.calls)
	}
}

func TestLoadDowngradeConflict(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
		"industrial/vibration@2.0": pkgV("2.0", "振动频率 > 1kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.0"})
	if err == nil || res.Version != "2.1" {
		t.Fatalf("降级应被拒且旧版本继续生效：%+v %v", res, err)
	}
	if !strings.Contains(err.Error(), string(contract.ErrVersionConflict.Code)) {
		t.Fatalf("应为 409-003，实际 %v", err)
	}
	// 显式声明允许降级时放行。
	if _, err := svc.Load(context.Background(), contract.LoadRequest{
		Ref: "industrial/vibration@2.0", AllowDowngrade: true,
	}); err != nil {
		t.Fatalf("声明 allow_downgrade 后应放行：%v", err)
	}
}

// TestLoadSameVersionDifferentContent 同一版本号来了两份不同内容 → 冲突。
// 否则"同一个版本号"会有两份真相，版本号从此不再能标识内容。
func TestLoadSameVersionDifferentContent(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	st.pkgs["industrial/vibration@2.1"] = pkgV("2.1", "振动频率 > 9kHz", "给出结论")
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err == nil {
		t.Fatal("同一版本两份内容应冲突")
	}
	if !strings.Contains(err.Error(), "EXP-409-003") {
		t.Fatalf("应为 409-003，实际 %v", err)
	}
	if res.Version != "2.1" {
		t.Fatalf("冲突时应保持旧内容生效：%+v", res)
	}
}

// TestLoadIdempotent 同一版本同一内容重复加载是幂等的，不算冲突。
func TestLoadIdempotent(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err != nil || res.Degraded {
		t.Fatalf("重复加载应幂等：%+v %v", res, err)
	}
}

func TestLoadBadRef(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "vibration"}); err == nil {
		t.Fatal("非法引用必须报错")
	}
}

// TestLoadRecordsChain 版本生效必须落链：决策链需要回答"当时参照的是哪一版经验"。
func TestLoadRecordsChain(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	ch := &fakeChain{}
	svc := newSvc(t, st, nil, ch, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	if len(ch.events) != 1 || ch.events[0].Step != dc.StepLifecycle {
		t.Fatalf("应落一条 lifecycle 事件，实际 %+v", ch.events)
	}
	if ch.events[0].Payload["version"] != "2.1" {
		t.Fatalf("链上应带版本号，实际 %+v", ch.events[0].Payload)
	}
}

// TestLoadFallbackAudits 降级必须留痕（审计绝不丢弃）。
func TestLoadFallbackAudits(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	au := &fakeAudit{}
	svc := newSvc(t, st, nil, &fakeChain{}, au)
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	st.err = errors.New(errors.NewCode("PKG", errors.Unavailable, 9), "读不到")
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.2"}); err == nil {
		t.Fatal("应降级并报错")
	}
	if len(au.emitted) == 0 {
		t.Fatal("降级必须写审计")
	}
	if au.emitted[0].Result != audit.ResultError {
		t.Fatalf("审计结果应为 error，实际 %s", au.emitted[0].Result)
	}
}

// ---------- Match ----------

func TestMatchScoresAndSorts(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "主轴振动频率偏高"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("应命中至少一条")
	}
	for i := 1; i < len(got); i++ {
		if contract.LessEntries(got[i], got[i-1]) {
			t.Fatalf("结果未排序：%s 在 %s 之前", got[i].ID, got[i-1].ID)
		}
	}
	for _, e := range got {
		if e.Locator.Locator.SourceRef == "" {
			t.Fatalf("%s 缺少定位", e.ID)
		}
	}
}

func TestMatchRequiresContext(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Match(context.Background(), contract.MatchRequest{}); err == nil {
		t.Fatal("空上下文必须报错")
	}
}

func TestMatchUnknownPackageIs404(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	// 显式指定却没加载 → 报错，而不是静默跳过。
	_, err := svc.Match(context.Background(), contract.MatchRequest{
		Context:  contract.MatchContext{Text: "振动"},
		Packages: []string{"industrial/none@1.0"},
	})
	if err == nil || !strings.Contains(err.Error(), "EXP-404-002") {
		t.Fatalf("应为 404-002，实际 %v", err)
	}
}

// TestMatchTriggerAnnotatesOnly C12 的结论只标注，不用来过滤，也不进 score。
func TestMatchTriggerAnnotatesOnly(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, &fakeTrigger{hits: []contract.TriggerHit{
		{PackageRef: "industrial/vibration@2.1", Score: 1.0},
	}}, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "主轴振动频率偏高"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("应命中")
	}
	for _, e := range got {
		if !e.Triggered {
			t.Fatalf("%s 应被标为已触发", e.ID)
		}
	}
	// 未触发时仍要返回，只是标注为 false。
	svc2 := newSvc(t, st, &fakeTrigger{}, &fakeChain{}, &fakeAudit{})
	if _, err := svc2.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got2, err := svc2.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "主轴振动频率偏高"},
	})
	if err != nil || len(got2) == 0 {
		t.Fatalf("未触发的包仍应参与检索：%d %v", len(got2), err)
	}
	for _, e := range got2 {
		if e.Triggered {
			t.Fatalf("%s 不应被标为已触发", e.ID)
		}
	}
}

// TestMatchTriggerErrorDoesNotBlock 检索不该被另一个组件的抖动卡住。
func TestMatchTriggerErrorDoesNotBlock(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, &fakeTrigger{
		err: errors.New(errors.NewCode("TRG", errors.Unavailable, 4), "条件没加载"),
	}, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "主轴振动频率偏高"},
	})
	if err != nil {
		t.Fatalf("C12 不可用不应阻断检索：%v", err)
	}
	if len(got) == 0 {
		t.Fatal("应照常命中")
	}
	if svc.Health().Status != health.Degraded {
		t.Fatalf("应暴露降级，实际 %s", svc.Health().Status)
	}
}

func TestMatchMissesRecorded(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "今天天气不错"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(svc.Misses()) == 0 {
		t.Fatal("未命中原因必须留得下：否则'为什么没用上'只能靠猜")
	}
}

func TestMatchLimitAndKinds(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "振动频率 温度过高 diagnosis spectrum_fft"},
		Kinds:   []string{contract.KindRule}, Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != contract.KindRule {
		t.Fatalf("限类型与限条数失效：%+v", got)
	}
}

func TestMatchRecordsChain(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	ch := &fakeChain{}
	svc := newSvc(t, st, nil, ch, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Match(context.Background(), contract.MatchRequest{
		Context: contract.MatchContext{Text: "主轴振动频率偏高"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(ch.events) != 2 || ch.events[1].Step != dc.StepReason {
		t.Fatalf("匹配应落一条 reason 事件，实际 %+v", ch.events)
	}
}

// ---------- 版本查询与健康 ----------

func TestGetVersionNotFound(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	_, err := svc.GetVersion(context.Background(), "industrial/vibration")
	if err == nil || !strings.Contains(err.Error(), "EXP-404-002") {
		t.Fatalf("未加载应报 404-002，实际 %v", err)
	}
	if _, err := svc.GetVersion(context.Background(), "vibration"); err == nil {
		t.Fatal("非法引用应报错")
	}
}

func TestVersionsSorted(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"b/second@1.0": pkgV("1.0", "振动频率 > 2kHz", "给出结论"),
	}}
	st.pkgs["a/first@1.0"] = pkgrepo.Package{
		Domain: "a", Name: "first", Version: "1.0",
		Triggers: []pkgrepo.Trigger{{Keyword: "其它"}},
		Rules:    []pkgrepo.Rule{{Condition: "其它条件", Conclusion: "结论", Confidence: 0.5}},
	}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	for _, r := range []string{"b/second@1.0", "a/first@1.0"} {
		if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: r}); err != nil {
			t.Fatal(err)
		}
	}
	vs := svc.Versions(context.Background())
	if len(vs) != 2 || vs[0].Ref != "a/first@1.0" {
		t.Fatalf("应按引用排序，实际 %+v", vs)
	}
}

func TestHealthDownOnlyWhenNothingLoaded(t *testing.T) {
	st := &fakeStore{err: errors.New(errors.NewCode("PKG", errors.Unavailable, 9), "读不到")}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err == nil {
		t.Fatal("应失败")
	}
	if got := svc.Health().Status; got != health.Down {
		t.Fatalf("一个版本都加载不出来应为 down，实际 %s", got)
	}
}

func TestHealthDegradedWhenStale(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": pkgV("2.1", "振动频率 > 2kHz", "给出结论"),
	}}
	svc := newSvc(t, st, nil, &fakeChain{}, &fakeAudit{})
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	if got := svc.Health().Status; got != health.Healthy {
		t.Fatalf("正常时应为 healthy，实际 %s", got)
	}
	st.err = errors.New(errors.NewCode("PKG", errors.Unavailable, 9), "读不到")
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.2"}); err == nil {
		t.Fatal("应降级")
	}
	if got := svc.Health().Status; got != health.Degraded {
		t.Fatalf("有旧版本在服务时应为 degraded，实际 %s", got)
	}
	v, _ := svc.GetVersion(context.Background(), "industrial/vibration")
	if !v.Degraded {
		t.Fatal("沿用旧版本时 GetVersion 应标 degraded")
	}
}

// TestAuditNeverDropped 审计写不进时压进待补队列并在健康态里暴露。
func TestAuditNeverDropped(t *testing.T) {
	st := &fakeStore{pkgs: map[string]pkgrepo.Package{}}
	au := &fakeAudit{err: errors.New(errors.NewCode("AUD", errors.Unavailable, 1), "写不进")}
	svc := newSvc(t, st, nil, &fakeChain{}, au)
	if _, err := svc.Load(context.Background(), contract.LoadRequest{Ref: "industrial/vibration@2.1"}); err == nil {
		t.Fatal("应失败")
	}
	if len(svc.PendingAudit()) == 0 {
		t.Fatal("审计绝不能丢")
	}
	if svc.Health().Status == health.Healthy {
		t.Fatal("待补审计必须在健康态里暴露")
	}
}
