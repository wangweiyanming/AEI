package contract

import (
	"strings"
	"testing"

	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
)

func samplePackage() pkgrepo.Package {
	return pkgrepo.Package{
		Domain:  "industrial",
		Name:    "vibration",
		Version: "2.1",
		Triggers: []pkgrepo.Trigger{
			{Keyword: "振动异常"},
			{APIEvent: "sensor_alert"},
		},
		Rules: []pkgrepo.Rule{
			{Condition: "振动频率 > 2kHz", Conclusion: "检查主轴轴承", Confidence: 0.8},
		},
		Prompts: map[string]string{"diagnosis": "请依据振动频谱给出结论"},
		Tools:   []pkgrepo.Tool{{Name: "spectrum_fft", Handler: "fft"}},
		Workflow: map[string]string{
			"triage": "先分级再处置",
		},
		Evaluation: pkgrepo.Evaluation{
			SuccessCriteria: "命中率提升",
			TestCases: []pkgrepo.TestCase{
				{Input: map[string]any{"frequency": 2100}, Expected: "轴承磨损"},
			},
		},
	}
}

// TestValidatePackagePointsAtField 契约卡要求"报错指向具体字段"：
// 只说"包不合法"等于让包作者逐字段去试。
func TestValidatePackagePointsAtField(t *testing.T) {
	cases := []struct {
		name string
		mut  func(p *pkgrepo.Package)
		want string
	}{
		{"缺 name", func(p *pkgrepo.Package) { p.Name = "" }, "name"},
		{"缺 domain", func(p *pkgrepo.Package) { p.Domain = "" }, "domain"},
		{"版本 latest", func(p *pkgrepo.Package) { p.Version = "latest" }, "version"},
		{"版本非法", func(p *pkgrepo.Package) { p.Version = "2.x" }, "version"},
		{"触发两类全空", func(p *pkgrepo.Package) {
			p.Triggers = []pkgrepo.Trigger{{}}
		}, "triggers[0]"},
		{"触发两种并存", func(p *pkgrepo.Package) {
			p.Triggers = []pkgrepo.Trigger{{Keyword: "a", APIEvent: "b"}}
		}, "triggers[0]"},
		{"规则缺条件", func(p *pkgrepo.Package) {
			p.Rules = []pkgrepo.Rule{{Conclusion: "x", Confidence: 0.5}}
		}, "rules[0].condition"},
		{"规则缺结论", func(p *pkgrepo.Package) {
			p.Rules = []pkgrepo.Rule{{Condition: "x", Confidence: 0.5}}
		}, "rules[0].conclusion"},
		{"置信度越界", func(p *pkgrepo.Package) {
			p.Rules = []pkgrepo.Rule{{Condition: "x", Conclusion: "y", Confidence: 1.5}}
		}, "rules[0].confidence"},
		{"工具缺名", func(p *pkgrepo.Package) {
			p.Tools = []pkgrepo.Tool{{Handler: "h"}}
		}, "tools[0].name"},
		{"提示词空正文", func(p *pkgrepo.Package) {
			p.Prompts = map[string]string{"diagnosis": "  "}
		}, "prompts[diagnosis]"},
		{"工作流空名", func(p *pkgrepo.Package) {
			p.Workflow = map[string]string{"": "x"}
		}, "workflow"},
	}
	for _, c := range cases {
		p := samplePackage()
		c.mut(&p)
		err := ValidatePackage(p)
		if err == nil {
			t.Fatalf("%s：应报错", c.name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s：错误应指向 %s，实际 %q", c.name, c.want, err.Error())
		}
	}
	if err := ValidatePackage(samplePackage()); err != nil {
		t.Fatalf("样例包应合法：%v", err)
	}
}

func TestBuildEntriesOrderStable(t *testing.T) {
	want := []string{
		"industrial/vibration@2.1#triggers/0",
		"industrial/vibration@2.1#triggers/1",
		"industrial/vibration@2.1#rules/0",
		"industrial/vibration@2.1#prompts/diagnosis",
		"industrial/vibration@2.1#tools/0",
		"industrial/vibration@2.1#workflow/triage",
		"industrial/vibration@2.1#evaluation/test_cases/0",
	}
	// 跑多次：map 遍历顺序随机，顺序若依赖遍历就会抖动。
	for i := 0; i < 20; i++ {
		got, err := BuildEntries(samplePackage())
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("条目数 %d，应为 %d", len(got), len(want))
		}
		for j := range want {
			if got[j].ID != want[j] {
				t.Fatalf("第 %d 条：got %s want %s", j, got[j].ID, want[j])
			}
		}
	}
}

func TestBuildEntriesLocatorAndConfidence(t *testing.T) {
	got, err := BuildEntries(samplePackage())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got {
		if e.Locator.Locator.SourceRef == "" {
			t.Fatalf("%s 缺少定位", e.ID)
		}
		if err := e.Locator.Validate(); err != nil {
			t.Fatalf("%s 定位非法：%v", e.ID, err)
		}
	}
	rule := got[2]
	if rule.Kind != KindRule || rule.Confidence != 0.8 || rule.Estimated {
		t.Fatalf("规则条目应带声明的置信度且非估计：%+v", rule)
	}
	if got[0].Kind != KindTrigger || got[0].Confidence != ConfidenceUnknown || !got[0].Estimated {
		t.Fatalf("非规则条目应标未知置信度且为估计：%+v", got[0])
	}
}

// TestBuildEntriesNeedsVersion 条目定位必须带确定版本，否则无法回指。
func TestBuildEntriesNeedsVersion(t *testing.T) {
	p := samplePackage()
	p.Version = "latest"
	if _, err := BuildEntries(p); err == nil {
		t.Fatal("latest 版本不得展开条目")
	}
}

func TestExtractTerms(t *testing.T) {
	got := ExtractTerms("振动频率 > 2kHz")
	if len(got) != 2 || got[0] != "振动频率" || got[1] != "2kHz" {
		t.Fatalf("got %v", got)
	}
	got = ExtractTerms("diagnosis_plan")
	if len(got) != 2 || got[0] != "diagnosis" || got[1] != "plan" {
		t.Fatalf("got %v", got)
	}
	// 单字词丢弃：中文的"的/了"与单个字母会命中一切。
	if len(ExtractTerms("的 了 a b")) != 0 {
		t.Fatalf("单字词应丢弃：%v", ExtractTerms("的 了 a b"))
	}
	// 去重按 EqualFold。
	if got := ExtractTerms("Frequency frequency"); len(got) != 1 {
		t.Fatalf("应去重：%v", got)
	}
}

func TestScoreEntrySignals(t *testing.T) {
	entries, err := BuildEntries(samplePackage())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Entry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	// 事件名命中：外部系统显式声明，1.0。
	sc, n, _ := ScoreEntry(MatchContext{Events: []string{"sensor_alert"}},
		byID["industrial/vibration@2.1#triggers/1"])
	if sc != ScoreEvent || n != 1 {
		t.Fatalf("事件命中应为 %v/1，实际 %v/%d", ScoreEvent, sc, n)
	}
	// 特征键命中：0.9。
	sc, _, on := ScoreEntry(MatchContext{Features: map[string]any{"sensor_alert": true}},
		byID["industrial/vibration@2.1#triggers/1"])
	if sc != ScoreFeature {
		t.Fatalf("特征命中应为 %v，实际 %v（%v）", ScoreFeature, sc, on)
	}
	// 关键词命中：0.6。
	sc, _, _ = ScoreEntry(MatchContext{Text: "主轴振动频率偏高"},
		byID["industrial/vibration@2.1#rules/0"])
	if sc != ScoreKeyword {
		t.Fatalf("关键词命中应为 %v，实际 %v", ScoreKeyword, sc)
	}
	// 无命中依据 → 0，不进结果。
	sc, _, _ = ScoreEntry(MatchContext{Text: "今天天气不错"},
		byID["industrial/vibration@2.1#rules/0"])
	if sc != 0 {
		t.Fatalf("无依据应为 0，实际 %v", sc)
	}
}

// TestScoreEntryNotAccumulated 重复出现同一个词不表示更相关，
// 分数取最高信号值而不是累加——累加会让分数无法在包之间比较。
func TestScoreEntryNotAccumulated(t *testing.T) {
	e := Entry{Terms: []string{"振动"}}
	sc, _, _ := ScoreEntry(MatchContext{Text: "振动 振动 振动"}, e)
	if sc != ScoreKeyword {
		t.Fatalf("重复命中不应抬高分数，实际 %v", sc)
	}
}

func TestLessEntriesTotalOrder(t *testing.T) {
	a := Entry{PackageRef: "d/n@1", Path: "rules/0", Score: 0.6, Matched: 1}
	b := Entry{PackageRef: "d/n@1", Path: "rules/1", Score: 0.6, Matched: 2}
	if !LessEntries(b, a) {
		t.Fatal("同分时命中多的应靠前")
	}
	c := Entry{PackageRef: "d/n@1", Path: "rules/0", Score: 0.6, Matched: 1, Triggered: true}
	if !LessEntries(c, a) {
		t.Fatal("同分时被触发的应靠前")
	}
	d := Entry{PackageRef: "d/n@1", Path: "rules/0", Score: 0.9, Matched: 1}
	if !LessEntries(d, a) {
		t.Fatal("高分应靠前")
	}
	e := Entry{PackageRef: "d/m@1", Path: "rules/0", Score: 0.6, Matched: 1}
	if !LessEntries(e, a) {
		t.Fatal("同分时包引用小的应靠前")
	}
	if LessEntries(a, a) || LessEntries(a, a) {
		t.Fatal("自身不应小于自身（全序要求反自反）")
	}
}
