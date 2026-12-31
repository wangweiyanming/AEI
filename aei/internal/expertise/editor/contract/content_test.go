package contract

import (
	"testing"
)

func sample() PackageContent {
	return PackageContent{
		Name:        "predictive_maintenance",
		Version:     "1.0.0",
		Domain:      "industrial_manufacturing",
		Contributor: "zhang_engineer",
		Description: "压缩机振动故障诊断",
		Triggers: []Trigger{
			{Keyword: "振动异常"},
			{APIEvent: "sensor_alert"},
		},
		Prompts: map[string]string{"diagnosis": "你是旋转机械故障诊断专家。\n请分析频谱。"},
		Rules: []Rule{
			{Condition: "振动 2 倍频占主导", Conclusion: "不平衡", Confidence: 0.8},
		},
		Tools:    []Tool{{Name: "spectrum"}},
		Workflow: map[string]string{"plan": "先停机再检查"},
		Evaluation: Evaluation{
			SuccessCriteria: "故障类型判断正确",
			TestCases:       []TestCase{{Input: map[string]any{"v": 1}, Expected: "Unbalance"}},
		},
	}
}

func TestPackageContentValidate(t *testing.T) {
	if err := sample().Validate(); err != nil {
		t.Fatalf("样例应当合法：%v", err)
	}
	cases := map[string]func(c *PackageContent){
		"缺 name":         func(c *PackageContent) { c.Name = "  " },
		"缺 domain":       func(c *PackageContent) { c.Domain = "" },
		"version 空":      func(c *PackageContent) { c.Version = "" },
		"version latest": func(c *PackageContent) { c.Version = "latest" },
		"version 空段":     func(c *PackageContent) { c.Version = "1..0" },
		"version 非数字":    func(c *PackageContent) { c.Version = "1.0.x" },
		"trigger 全空":     func(c *PackageContent) { c.Triggers = []Trigger{{}} },
		"rule 缺条件":       func(c *PackageContent) { c.Rules[0].Condition = "" },
		"rule 缺结论":       func(c *PackageContent) { c.Rules[0].Conclusion = "" },
		"confidence 越界":  func(c *PackageContent) { c.Rules[0].Confidence = 1.5 },
		"tool 缺名":        func(c *PackageContent) { c.Tools[0].Name = " " },
		"prompt 空名":      func(c *PackageContent) { c.Prompts["  "] = "x" },
	}
	for name, mut := range cases {
		c := sample()
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s 应当非法", name)
		}
	}
}

func TestPackageContentChecksumStable(t *testing.T) {
	a := sample().Checksum()
	b := sample().Checksum()
	if a == "" {
		t.Fatal("指纹不应为空")
	}
	if a != b {
		t.Error("同一内容两次指纹应相同")
	}
	// 改一处必须换指纹
	c := sample()
	c.Description = "别的说明"
	if c.Checksum() == a {
		t.Error("内容变了指纹必须变")
	}
	// map 键序不得影响指纹
	x := sample()
	y := sample()
	x.Prompts = map[string]string{"a": "1", "b": "2"}
	y.Prompts = map[string]string{"b": "2", "a": "1"}
	if x.Checksum() != y.Checksum() {
		t.Error("map 键序不得影响指纹")
	}
}

func TestPackageContentEntries(t *testing.T) {
	c := sample()
	es := c.Entries([]string{"triggers", "rules"})
	kinds := map[string]int{}
	paths := map[string]bool{}
	for _, e := range es {
		kinds[e.Kind]++
		paths[e.Path] = true
	}
	if kinds[EntryTrigger] != 2 || kinds[EntryRule] != 1 || kinds[EntryPrompt] != 1 ||
		kinds[EntryTool] != 1 || kinds[EntryWorkflow] != 1 || kinds[EntryEvaluation] != 1 {
		t.Errorf("条目类型计数不符：%+v", kinds)
	}
	for _, want := range []string{"triggers/0", "rules/0", "prompts/diagnosis",
		"tools/0", "workflow/plan", "evaluation"} {
		if !paths[want] {
			t.Errorf("缺少条目 %s", want)
		}
	}
	for _, e := range es {
		want := e.Kind == EntryTrigger || e.Kind == EntryRule
		if e.Governed != want {
			t.Errorf("%s 的 Governed 应为 %v", e.Path, want)
		}
	}
	// 摘要取首行
	for _, e := range es {
		if e.Path == "prompts/diagnosis" && e.Label != "你是旋转机械故障诊断专家。" {
			t.Errorf("摘要应取首行，实际 %q", e.Label)
		}
	}
	// 顺序必须稳定（map 来源的条目也要排序）
	first := c.Entries(nil)
	second := c.Entries(nil)
	for i := range first {
		if first[i].Path != second[i].Path {
			t.Fatalf("条目顺序不稳定：%s != %s", first[i].Path, second[i].Path)
		}
	}
}

func TestPackageContentHasEntry(t *testing.T) {
	c := sample()
	if !c.HasEntry("") {
		t.Error("空路径表示包级，应恒为 true")
	}
	if !c.HasEntry("/rules/0/") {
		t.Error("应容忍前后斜杠")
	}
	if !c.HasEntry("prompts/diagnosis") {
		t.Error("提示词条目应存在")
	}
	if c.HasEntry("rules/9") {
		t.Error("不存在的条目应判 false")
	}
}

func TestTriggerLabel(t *testing.T) {
	cases := map[Trigger]string{
		{Keyword: "a"}:  "keyword:a",
		{APIEvent: "e"}: "event:e",
		{}:              "(空)",
	}
	for in, want := range cases {
		if got := triggerLabel(in); got != want {
			t.Errorf("%+v: 得到 %q，期望 %q", in, got, want)
		}
	}
}

func TestFirstLineTruncate(t *testing.T) {
	long := ""
	for i := 0; i < 80; i++ {
		long += "字"
	}
	got := firstLine(long)
	if len([]rune(got)) != 61 {
		t.Errorf("超长摘要应截断到 60 + 省略号，实际 %d", len([]rune(got)))
	}
	if firstLine("  a\nb  ") != "a" {
		t.Error("应去空白并取首行")
	}
}

func TestTopSegment(t *testing.T) {
	cases := map[string]string{
		"/rules/0/condition": "rules",
		"/name":              "name",
		"/":                  "",
		"":                   "",
		"name":               "name",
	}
	for in, want := range cases {
		if got := TopSegment(in); got != want {
			t.Errorf("TopSegment(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestItoa(t *testing.T) {
	if got := itoa(0); got != "0" {
		t.Errorf("itoa(0) = %q", got)
	}
	if got := itoa(-3); got != "-3" {
		t.Errorf("itoa(-3) = %q", got)
	}
}
