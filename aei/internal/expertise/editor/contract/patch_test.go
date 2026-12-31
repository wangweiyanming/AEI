package contract

import (
	"fmt"
	"testing"

	aerrors "github.com/aei/aei/internal/platform/errors"
)

func docOf(t *testing.T) map[string]any {
	t.Helper()
	d, err := ToDoc(sample())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParsePointer(t *testing.T) {
	toks, err := ParsePointer("/rules/0/condition")
	if err != nil {
		t.Fatal(err)
	}
	if len(toks) != 3 || toks[0] != "rules" || toks[1] != "0" || toks[2] != "condition" {
		t.Fatalf("得到 %+v", toks)
	}
	if got, _ := ParsePointer(""); len(got) != 0 {
		t.Errorf("空指针应得到空 token，实际 %+v", got)
	}
	// 转义：先 ~1 再 ~0
	esc, err := ParsePointer("/a~1b/c~0d")
	if err != nil {
		t.Fatal(err)
	}
	if esc[0] != "a/b" || esc[1] != "c~d" {
		t.Errorf("转义不符：%+v", esc)
	}
	if _, err := ParsePointer("rules/0"); err == nil {
		t.Error("不以 / 开头应报错")
	}
}

func TestValidatePatch(t *testing.T) {
	bad := [][]PatchOp{
		{},
		{{Op: "move", Path: "/a", Value: "x"}},
		{{Op: "replace", Path: "name", Value: "x"}},
		{{Op: "replace", Path: "/name"}},
		{{Op: "replace", Path: "", Value: map[string]any{}}},
	}
	for i, ops := range bad {
		if err := ValidatePatch(ops); err == nil {
			t.Errorf("用例 %d 应报错", i)
		} else if aerrors.CategoryOf(err) != aerrors.BadRequest {
			t.Errorf("用例 %d 类别应为 400，实际 %v", i, aerrors.CategoryOf(err))
		}
	}
	// remove 不必带 value
	if err := ValidatePatch([]PatchOp{{Op: "remove", Path: "/name"}}); err != nil {
		t.Errorf("remove 不必带 value：%v", err)
	}
	// 整包 test 合法
	if err := ValidatePatch([]PatchOp{{Op: "test", Path: "", Value: map[string]any{}}}); err != nil {
		t.Errorf("整包 test 应合法：%v", err)
	}
	// 条数上限
	ops := make([]PatchOp, MaxPatchOps+1)
	for i := range ops {
		ops[i] = PatchOp{Op: "remove", Path: "/name"}
	}
	if err := ValidatePatch(ops); err == nil {
		t.Error("超上限应报错")
	}
}

func TestApplyPatchMapOps(t *testing.T) {
	d := docOf(t)
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/description", Value: "新说明"}}); err != nil {
		t.Fatal(err)
	}
	if d["description"] != "新说明" {
		t.Errorf("replace 未生效：%v", d["description"])
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/contributor2", Value: "x"}}); err != nil {
		t.Fatal(err)
	}
	if d["contributor2"] != "x" {
		t.Error("add 未生效")
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "remove", Path: "/contributor2"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := d["contributor2"]; ok {
		t.Error("remove 未生效")
	}
	// 目标不存在
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/nope", Value: "x"}}); err == nil {
		t.Error("replace 不存在的键应报错")
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "remove", Path: "/nope"}}); err == nil {
		t.Error("remove 不存在的键应报错")
	}
}

func TestApplyPatchArrayOps(t *testing.T) {
	d := docOf(t)
	// 末尾追加
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/rules/-",
		Value: map[string]any{"condition": "c", "conclusion": "d", "confidence": 0.5}}}); err != nil {
		t.Fatal(err)
	}
	rules := d["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("追加后应为 2 条，实际 %d", len(rules))
	}
	// 中间插入
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/rules/0",
		Value: map[string]any{"condition": "first", "conclusion": "x", "confidence": 0.1}}}); err != nil {
		t.Fatal(err)
	}
	rules = d["rules"].([]any)
	if len(rules) != 3 || rules[0].(map[string]any)["condition"] != "first" {
		t.Fatalf("插入位置不对：%+v", rules)
	}
	// 替换数组元素内的字段（**必须回写**）
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/rules/0/condition", Value: "改过了"}}); err != nil {
		t.Fatal(err)
	}
	rules = d["rules"].([]any)
	if rules[0].(map[string]any)["condition"] != "改过了" {
		t.Fatalf("嵌套替换未回写：%+v", rules[0])
	}
	// 删除首元素后，后续元素前移
	if err := ApplyPatch(d, []PatchOp{{Op: "remove", Path: "/rules/0"}}); err != nil {
		t.Fatal(err)
	}
	rules = d["rules"].([]any)
	if len(rules) != 2 || rules[0].(map[string]any)["condition"] != "振动 2 倍频占主导" {
		t.Fatalf("删除后顺序不对：%+v", rules)
	}
	// 越界
	if err := ApplyPatch(d, []PatchOp{{Op: "remove", Path: "/rules/9"}}); err == nil {
		t.Error("越界应报错")
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/rules/9", Value: "x"}}); err == nil {
		t.Error("越界应报错")
	}
	// `-` 只能用于 add
	if err := ApplyPatch(d, []PatchOp{{Op: "remove", Path: "/rules/-"}}); err == nil {
		t.Error("`-` 只能用于 add")
	}
	// 非法下标
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/rules/01", Value: "x"}}); err == nil {
		t.Error("前导零下标应报错")
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "add", Path: "/rules/x", Value: "x"}}); err == nil {
		t.Error("非数字下标应报错")
	}
}

func TestApplyPatchTestOp(t *testing.T) {
	d := docOf(t)
	if err := ApplyPatch(d, []PatchOp{
		{Op: "test", Path: "/name", Value: "predictive_maintenance"},
		{Op: "replace", Path: "/name", Value: "new_name"},
	}); err != nil {
		t.Fatal(err)
	}
	if d["name"] != "new_name" {
		t.Error("test 通过后应继续应用")
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "test", Path: "/name", Value: "nope"}}); err == nil {
		t.Error("test 不成立应报错")
	}
	// **test 失败时前一条改动也不应留下**：整批 patch 是原子的
	d2 := docOf(t)
	before := fmt.Sprint(d2)
	if err := ApplyPatch(d2, []PatchOp{
		{Op: "replace", Path: "/name", Value: "changed"},
		{Op: "test", Path: "/domain", Value: "wrong"},
	}); err == nil {
		t.Error("第二条 test 应失败")
	}
	if d2["name"] != "predictive_maintenance" {
		t.Errorf("整批原子：失败的批次一个字节都不能动，name 实际 %v", d2["name"])
	}
	if after := fmt.Sprint(d2); after != before {
		t.Errorf("失败的批次必须保持文档原样：\n前 %s\n后 %s", before, after)
	}
}

func TestApplyPatchValueNormalization(t *testing.T) {
	d := docOf(t)
	// 写进 int，内容里是 float64；不归一就会比不上
	if err := ApplyPatch(d, []PatchOp{{Op: "test", Path: "/rules/0/confidence", Value: 0.8}}); err != nil {
		t.Fatalf("数值应能比上：%v", err)
	}
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/rules/0/confidence", Value: 0.9}}); err != nil {
		t.Fatal(err)
	}
	rules := d["rules"].([]any)
	if rules[0].(map[string]any)["confidence"] != 0.9 {
		t.Errorf("替换后应为 0.9，实际 %v", rules[0].(map[string]any)["confidence"])
	}
}

func TestApplyPatchErrors(t *testing.T) {
	d := docOf(t)
	// 路径不可达
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/nope/deep", Value: "x"}}); err == nil {
		t.Error("路径不可达应报错")
	}
	// 父节点不是容器
	if err := ApplyPatch(d, []PatchOp{{Op: "replace", Path: "/name/sub", Value: "x"}}); err == nil {
		t.Error("父节点是标量时应报错")
	}
}

func TestPatchPaths(t *testing.T) {
	got := PatchPaths([]PatchOp{
		{Op: "replace", Path: "/rules/0/condition", Value: "x"},
		{Op: "replace", Path: "/rules/1/conclusion", Value: "x"},
		{Op: "add", Path: "/prompts/new", Value: "x"},
		{Op: "replace", Path: "", Value: "x"},
	})
	want := []string{"rules", "prompts", "(root)"}
	if len(got) != len(want) {
		t.Fatalf("得到 %+v，期望 %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("得到 %+v，期望 %+v", got, want)
		}
	}
}

func TestDeepEqual(t *testing.T) {
	if !deepEqual(map[string]any{"a": 1.0}, map[string]any{"a": 1.0}) {
		t.Error("同构 map 应相等")
	}
	if deepEqual(map[string]any{"a": 1.0}, map[string]any{"a": 2.0}) {
		t.Error("值不同应不等")
	}
	if deepEqual([]any{1.0, 2.0}, []any{2.0, 1.0}) {
		t.Error("顺序不同的数组应不等")
	}
	if deepEqual("a", 1.0) {
		t.Error("类型不同应不等")
	}
	if !deepEqual(nil, nil) {
		t.Error("nil 应相等")
	}
	if !deepEqual(true, true) {
		t.Error("bool 应相等")
	}
	if deepEqual(map[string]any{"a": 1.0}, "x") {
		t.Error("形态不同应不等")
	}
	if deepEqual(1, 1) {
		t.Error("非 JSON 原生形态不应相等（只处理六种形态）")
	}
}

func TestFromDocInvalid(t *testing.T) {
	doc := map[string]any{"name": "n", "version": 1.0}
	var out PackageContent
	if err := FromDoc(doc, &out); err == nil {
		t.Error("类型不匹配应报错")
	}
}

func TestArrayIndex(t *testing.T) {
	if i, ok := arrayIndex("-", 3); !ok || i != 3 {
		t.Errorf("`-` 应得到 3，实际 %d/%v", i, ok)
	}
	if _, ok := arrayIndex("", 3); ok {
		t.Error("空下标应非法")
	}
	if _, ok := arrayIndex("01", 3); ok {
		t.Error("前导零应非法")
	}
	if i, ok := arrayIndex("2", 3); !ok || i != 2 {
		t.Errorf("`2` 应得到 2，实际 %d/%v", i, ok)
	}
}
