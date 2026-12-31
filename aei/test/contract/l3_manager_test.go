package contract

import (
	"context"
	"strings"
	"testing"

	mgrc "github.com/aei/aei/internal/expertise/manager/contract"
	"github.com/aei/aei/internal/expertise/manager/impl/manager"
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 契约卡字段对账 ----------

func TestC12ContractCardFields(t *testing.T) {
	if mgrc.Component != "C07" {
		t.Fatalf("组件编号应为 C07，实际 %s", mgrc.Component)
	}
	if mgrc.Domain != "EXP" {
		t.Fatalf("错误码域应为 EXP，实际 %s", mgrc.Domain)
	}
	codes := map[string]string{
		"EXP-400-001": string(mgrc.ErrInvalid.Code),
		"EXP-404-002": string(mgrc.ErrNotFound.Code),
		"EXP-409-003": string(mgrc.ErrVersionConflict.Code),
	}
	for want, got := range codes {
		if got != want {
			t.Fatalf("错误码应为 %s，实际 %s", want, got)
		}
	}
	for _, n := range []string{
		mgrc.MetricLoadTotal, mgrc.MetricLoadFailedTotal, mgrc.MetricMatchTotal,
	} {
		if n == "" {
			t.Fatal("指标名不得为空")
		}
	}
	if mgrc.MetricLoadTotal != "aei_expertise_load_total" ||
		mgrc.MetricLoadFailedTotal != "aei_expertise_load_failed_total" ||
		mgrc.MetricMatchTotal != "aei_expertise_match_total" {
		t.Fatal("指标名与契约卡不一致")
	}
	if mgrc.LoadTimeout.String() != "1s" {
		t.Fatalf("加载阈值应为 1s，实际 %s", mgrc.LoadTimeout)
	}
	if mgrc.MaxLoadRetries != 1 {
		t.Fatalf("加载重试应为 1 次，实际 %d", mgrc.MaxLoadRetries)
	}
}

// TestC12ErrorCategoriesInAllowedSet 错误类别只能在契约允许的十种之内。
func TestC12ErrorCategoriesInAllowedSet(t *testing.T) {
	for _, c := range []errors.Code{
		mgrc.ErrInvalid.Code, mgrc.ErrNotFound.Code, mgrc.ErrVersionConflict.Code,
		mgrc.ErrUnavailable.Code, mgrc.ErrBadRequest.Code,
	} {
		if !c.Category().Valid() {
			t.Fatalf("%s 类别非法", c)
		}
	}
}

func TestC12SignalScoresFrozen(t *testing.T) {
	// 与 C12 同源：同一件事的两面不该有两套分值。
	if mgrc.ScoreEvent != 1.0 || mgrc.ScoreFeature != 0.9 || mgrc.ScoreKeyword != 0.6 {
		t.Fatalf("信号分值被改动：%v/%v/%v",
			mgrc.ScoreEvent, mgrc.ScoreFeature, mgrc.ScoreKeyword)
	}
	if mgrc.ConfidenceUnknown != -1 {
		t.Fatal("未知置信度必须是 -1（与给了 0 区分）")
	}
}

func TestC12PackageOutputShape(t *testing.T) {
	p := c12Pkg("2.1", "振动频率 > 2kHz")
	entries, err := mgrc.BuildEntries(p)
	if err != nil {
		t.Fatal(err)
	}
	out := mgrc.Package{
		Ref: "industrial/vibration@2.1", Version: "2.1", Entries: entries,
		Rules: p.Rules, Prompts: p.Prompts, Tools: p.Tools,
	}
	// 契约卡输出 `Package{ version*, entries[], rules[], prompts[], tools[] }`。
	if out.Version == "" || len(out.Entries) == 0 ||
		len(out.Rules) == 0 || len(out.Prompts) == 0 || len(out.Tools) == 0 {
		t.Fatalf("输出缺字段：%+v", out)
	}
}

// TestC12MatchOutputRequiresIdScoreLocator 契约卡输出 `[]Entry{ id*, score*, locator* }`。
func TestC12MatchOutputRequiresIdScoreLocator(t *testing.T) {
	entries, err := mgrc.BuildEntries(c12Pkg("2.1", "振动频率 > 2kHz"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ID == "" {
			t.Fatal("条目必须有 id")
		}
		if err := e.Locator.Validate(); err != nil {
			t.Fatalf("条目必须有合法 locator：%v", err)
		}
	}
	var rule mgrc.Entry
	for _, e := range entries {
		if e.Kind == mgrc.KindRule {
			rule = e
		}
	}
	sc, _, _ := mgrc.ScoreEntry(mgrc.MatchContext{Text: "振动频率偏高"}, rule)
	if sc <= 0 {
		t.Fatal("命中的条目必须有 score")
	}
}

// ---------- 契约卡语义 ----------

type c12Store struct {
	pkgs map[string]pkgrepo.Package
	err  error
}

func (s *c12Store) Load(ctx context.Context, ref string) (pkgrepo.Package, error) {
	if s.err != nil {
		return pkgrepo.Package{}, s.err
	}
	p, ok := s.pkgs[ref]
	if !ok {
		return pkgrepo.Package{}, errors.Wrap(pkgrepo.ErrNotFound.Code, "包不存在："+ref, nil)
	}
	return p, nil
}

func c12Pkg(version, rule string) pkgrepo.Package {
	return pkgrepo.Package{
		Domain:   "industrial",
		Name:     "vibration",
		Version:  version,
		Triggers: []pkgrepo.Trigger{{Keyword: "振动异常"}, {APIEvent: "sensor_alert"}},
		Rules: []pkgrepo.Rule{
			{Condition: rule, Conclusion: "检查主轴轴承", Confidence: 0.8},
		},
		Prompts: map[string]string{"diagnosis": "请给出结论"},
		Tools:   []pkgrepo.Tool{{Name: "spectrum_fft"}},
	}
}

func c12Svc(t *testing.T, st *c12Store) *manager.Service {
	t.Helper()
	svc, err := manager.New(st, nil, nil, nil, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// TestC12InvalidPointsAtField 契约卡：`EXP-400-001` YAML 非法，**报错指向具体字段**。
func TestC12InvalidPointsAtField(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
		"industrial/vibration@2.2": c12Pkg("2.2", ""),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.2"})
	if err == nil {
		t.Fatal("非法包必须报错")
	}
	if !strings.Contains(err.Error(), "EXP-400-001") {
		t.Fatalf("应为 EXP-400-001，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "rules[0].condition") {
		t.Fatalf("错误必须指向具体字段，实际 %v", err)
	}
	// 绝不加载非法包：旧版本原封不动。
	if res.Version != "2.1" {
		t.Fatalf("非法包加载失败后应仍是 2.1，实际 %s", res.Version)
	}
}

// TestC12NotFound 契约卡：`EXP-404-002` 包或条目不存在。
func TestC12NotFound(t *testing.T) {
	svc := c12Svc(t, &c12Store{pkgs: map[string]pkgrepo.Package{}})
	if _, err := svc.Load(context.Background(),
		mgrc.LoadRequest{Ref: "industrial/vibration@9.9"}); err == nil {
		t.Fatal("包不存在必须报错")
	}
	if _, err := svc.GetVersion(context.Background(), "industrial/vibration"); err == nil ||
		!strings.Contains(err.Error(), "EXP-404-002") {
		t.Fatalf("未加载的包查询版本应报 404-002，实际 %v", err)
	}
}

// TestC12Conflict 契约卡：`EXP-409-003` 版本冲突。
func TestC12Conflict(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
		"industrial/vibration@2.0": c12Pkg("2.0", "振动频率 > 1kHz"),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.0"})
	if err == nil || !strings.Contains(err.Error(), "EXP-409-003") {
		t.Fatalf("降级应报 409-003，实际 %v", err)
	}
	// 同一版本号两份不同内容同样冲突。
	st.pkgs["industrial/vibration@2.1"] = c12Pkg("2.1", "振动频率 > 9kHz")
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err == nil ||
		!strings.Contains(err.Error(), "EXP-409-003") {
		t.Fatalf("同版本两份内容应报 409-003，实际 %v", err)
	}
}

// TestC12HotReloadDoesNotAffectInFlight 契约卡：热加载新版本不影响在途推理。
func TestC12HotReloadDoesNotAffectInFlight(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
		"industrial/vibration@2.2": c12Pkg("2.2", "振动频率 > 3kHz"),
	}}
	svc := c12Svc(t, st)
	old, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"})
	if err != nil {
		t.Fatal(err)
	}
	ver, cond := old.Package.Version, old.Package.Rules[0].Condition
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.2"}); err != nil {
		t.Fatal(err)
	}
	if old.Package.Version != ver || old.Package.Rules[0].Condition != cond {
		t.Fatal("在途快照被热加载改写")
	}
}

// TestC12FallbackKeepsPreviousAndWarns 契约卡：加载失败→沿用上一个可用版本并告警。
func TestC12FallbackKeepsPreviousAndWarns(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	st.err = errors.New(errors.NewCode("PKG", errors.Unavailable, 9), "读不到")
	res, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.2"})
	if err == nil {
		t.Fatal("加载失败必须报错（不冒充成功）")
	}
	if res.Version != "2.1" || !res.Degraded || res.Reason == "" {
		t.Fatalf("应沿用 2.1 并带降级标记与原因：%+v", res)
	}
}

// TestC12VersionQueryable 契约卡：所加载版本号必须可被查询（决策链需要）。
func TestC12VersionQueryable(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	v, err := svc.GetVersion(context.Background(), "industrial/vibration")
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != "2.1" || v.Checksum == "" || v.LoadedAt.IsZero() {
		t.Fatalf("版本查询应给出版本、指纹与生效时间：%+v", v)
	}
}

// TestC12MatchGivesCandidatesNotDecisions 契约卡：把命中的经验条目提供给推理环节。
func TestC12MatchGivesCandidatesNotDecisions(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), mgrc.MatchRequest{
		Context: mgrc.MatchContext{Text: "主轴振动频率偏高"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("应给出候选条目")
	}
	for i := 1; i < len(got); i++ {
		if mgrc.LessEntries(got[i], got[i-1]) {
			t.Fatalf("结果未排序：%s 在 %s 之前", got[i].ID, got[i-1].ID)
		}
	}
	for _, e := range got {
		if e.ID == "" || e.Score <= 0 || e.Locator.Locator.SourceRef == "" {
			t.Fatalf("条目缺 id/score/locator：%+v", e)
		}
	}
}

// TestC12MatchEventSignal api_event 是完整标识符，不能按分隔符切碎。
func TestC12MatchEventSignal(t *testing.T) {
	st := &c12Store{pkgs: map[string]pkgrepo.Package{
		"industrial/vibration@2.1": c12Pkg("2.1", "振动频率 > 2kHz"),
	}}
	svc := c12Svc(t, st)
	if _, err := svc.Load(context.Background(), mgrc.LoadRequest{Ref: "industrial/vibration@2.1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Match(context.Background(), mgrc.MatchRequest{
		Context: mgrc.MatchContext{Events: []string{"sensor_alert"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range got {
		if e.Kind == mgrc.KindTrigger && e.Path == "triggers/1" && e.Score == mgrc.ScoreEvent {
			found = true
		}
	}
	if !found {
		t.Fatalf("事件名应命中 triggers/1 且得分为 %v，实际 %+v", mgrc.ScoreEvent, got)
	}
}
