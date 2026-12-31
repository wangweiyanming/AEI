package contract

import (
	"testing"
)

func TestDiffContentIdentical(t *testing.T) {
	got, err := DiffContent(sample(), sample())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("相同内容应无差异，实际 %+v", got)
	}
}

func TestDiffContentKinds(t *testing.T) {
	before := sample()
	after := sample()
	after.Description = "新说明"
	after.Rules[0].Condition = "改过的条件"
	after.Prompts = map[string]string{"other": "另一个提示词"}
	after.Workflow["extra"] = "新增的流程"

	got, err := DiffContent(before, after)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]string{}
	for _, c := range got {
		ops[c.Path] = c.Op
	}
	if ops["/description"] != OpReplace {
		t.Errorf("标量变化应是 replace，实际 %v（%+v）", ops["/description"], got)
	}
	if ops["/rules/0/condition"] != OpReplace {
		t.Errorf("嵌套变化应是 replace，实际 %v", ops["/rules/0/condition"])
	}
	if ops["/prompts/diagnosis"] != OpRemove {
		t.Errorf("删键应是 remove，实际 %v", ops["/prompts/diagnosis"])
	}
	if ops["/workflow/extra"] != OpAdd {
		t.Errorf("加键应是 add，实际 %v", ops["/workflow/extra"])
	}
}

func TestDiffContentArrayOrder(t *testing.T) {
	before := sample()
	after := sample()
	// 顺序调换：按下标比，会得到两处 replace 而不是"没变化"
	after.Triggers = []Trigger{after.Triggers[1], after.Triggers[0]}
	got, err := DiffContent(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("顺序变化必须被判为差异（顺序在 triggers 里是有含义的）")
	}
}

func TestDiffContentArrayLength(t *testing.T) {
	mk := func(n int) []Rule {
		out := make([]Rule, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, Rule{Condition: "c" + itoa(i), Conclusion: "d", Confidence: 0.5})
		}
		return out
	}
	before := sample()
	before.Rules = mk(1)
	after := sample()
	after.Rules = mk(2)
	got, err := DiffContent(before, after)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range got {
		if c.Path == "/rules/1" && c.Op == OpAdd {
			found = true
		}
	}
	if !found {
		t.Errorf("新增数组元素应是 add，实际 %+v", got)
	}

	// 反向：少一个元素 → remove
	short := sample()
	short.Rules = mk(1)
	long := sample()
	long.Rules = mk(2)
	got, err = DiffContent(long, short)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, c := range got {
		if c.Path == "/rules/1" && c.Op == OpRemove {
			found = true
		}
	}
	if !found {
		t.Errorf("减少数组元素应是 remove，实际 %+v", got)
	}
}

func TestDiffContentTruncated(t *testing.T) {
	// 两侧都要有 prompts（否则整块只算一处 add），
	// 才能造出上千处**逐键**差异。
	before := PackageContent{Name: "n", Version: "1", Domain: "d", Prompts: map[string]string{}}
	after := PackageContent{Name: "n", Version: "1", Domain: "d", Prompts: map[string]string{}}
	for i := 0; i < MaxDiffChanges+50; i++ {
		before.Prompts["k"+itoa(i)] = "before"
		after.Prompts["k"+itoa(i)] = "after"
	}
	got, err := DiffContent(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxDiffChanges+1 {
		t.Fatalf("截断后应为 %d+1 条，实际 %d", MaxDiffChanges, len(got))
	}
	last := got[len(got)-1]
	if last.Op != OpTruncated {
		t.Fatalf("末条应是截断标记，实际 %+v", last)
	}
	if last.After != 50 {
		t.Errorf("截断标记应带上剩余条数 50，实际 %v", last.After)
	}
}

func TestEscapeToken(t *testing.T) {
	if got := escapeToken("a/b"); got != "a~1b" {
		t.Errorf("got %q", got)
	}
	if got := escapeToken("a~b"); got != "a~0b" {
		t.Errorf("got %q", got)
	}
	// 往返：转义后再解析回来应得到原串
	toks, err := ParsePointer("/" + escapeToken("a~1b"))
	if err != nil {
		t.Fatal(err)
	}
	if toks[0] != "a~1b" {
		t.Errorf("往返后应为 a~1b，实际 %q", toks[0])
	}
}

func TestPathOrRoot(t *testing.T) {
	if got := pathOrRoot(""); got != "/" {
		t.Errorf("空路径应表示为 /，实际 %q", got)
	}
	if got := pathOrRoot("/a"); got != "/a" {
		t.Errorf("got %q", got)
	}
}

func TestDiffContentTypeChange(t *testing.T) {
	before := PackageContent{Name: "n", Version: "1", Domain: "d",
		Prompts: map[string]string{"a": "text"}}
	after := PackageContent{Name: "n", Version: "1", Domain: "d",
		Prompts: map[string]string{"a": "other"}}
	got, err := DiffContent(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Op != OpReplace {
		t.Fatalf("标量替换应是一处 replace，实际 %+v", got)
	}
}
