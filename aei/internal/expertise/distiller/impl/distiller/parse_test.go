package distiller

// 冲突形状的容错判据。
//
// 报的现象：某领域已有固化条目时，再对同领域发起萃取，整路报
// `EXT-422-006 entries[0].conflicts[0] 不是对象`，草稿出不来。
// 真因不在替身（`dev-distill` 产出的就是对象，boot 侧
// `TestDistillConflictBlocksConfirm` 一直是绿的），而在**真实模型**：
// 它把 `conflicts` 写成字符串数组是常见形状，而解析器一个元素不是对象就
// 让整份草稿作废——一个 JSON 形状偏差把「同领域继续积累经验」堵死。
//
// 这一版把出口改成三条同时成立，五条判据分别钉住它们：
//   1. 形状不对**不再整批失败**，原文留给人看（判据 1、2、5）；
//   2. 条目本身不合格**仍然整批失败**——容错不许蔓延（判据 3）；
//   3. 留着原文就必须**照样拦确认**，否则就是静默覆盖（判据 4）。

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/expertise/distiller/contract"
)

func req1() contract.DistillRequest {
	return contract.DistillRequest{
		RawIDs:        []string{"raw-1"},
		TargetPackage: "industrial_manufacturing/compressor",
		Options:       contract.DistillOptions{ConflictCheck: true},
	}
}

func oneEntry(conflicts any) map[string]any {
	e := map[string]any{
		"type":        "pitfall",
		"content":     "只看总量不看频谱，会把轴承故障当成负载波动",
		"source_refs": []string{"raw-1"},
	}
	if conflicts != nil {
		e["conflicts"] = conflicts
	}
	return map[string]any{"entries": []any{e}}
}

// 判据 1：字符串形式的冲突**不失败**，原文留在条目上。
func TestCollectKeepsStringConflictsInsteadOfFailing(t *testing.T) {
	existing := []contract.ExistingEntry{{ID: "prompt:entry:abc", Content: "只看总量不看频谱"}}
	got, err := collect(oneEntry([]any{"与条目 prompt:entry:abc 重复"}), req1(), existing)
	if err != nil {
		t.Fatalf("字符串冲突不该让整批失败（同事 #4 报的就是这个），实得：%v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应留下 1 条，实得 %d", len(got))
	}
	if len(got[0].Conflicts) != 0 {
		t.Fatalf("字符串冲突不该被当成结构化冲突采信：%+v", got[0].Conflicts)
	}
	if len(got[0].UnparsedConflicts) != 1 {
		t.Fatalf("原文必须留在条目上，实得 %+v", got[0].UnparsedConflicts)
	}
	if !strings.Contains(got[0].UnparsedConflicts[0], "与条目 prompt:entry:abc 重复") {
		t.Fatalf("原文摘要里要能看见模型说了什么，实得 %q", got[0].UnparsedConflicts[0])
	}
	if !got[0].HasConflict() {
		t.Fatal("留着原文就必须算「有冲突」——否则确认时会被原样采纳，等于静默覆盖")
	}
}

// 判据 2：`conflicts` **不是数组**（单对象 / 一句话）也不许被静默吃掉。
//
// 这是同一处代码的另一个洞：早先 `v.([]any)` 失败就 `return nil, nil`，
// 模型给一个对象时冲突直接消失——屏幕上连「冲突」两个字都不会出现，
// 比整批失败更难查。
func TestCollectConflictsNotArrayIsNotSilentlyDropped(t *testing.T) {
	existing := []contract.ExistingEntry{{ID: "prompt:entry:abc"}}
	got, err := collect(oneEntry(map[string]any{
		"existing_entry_id": "prompt:entry:abc",
		"reason":            "重复",
	}), req1(), existing)
	if err != nil {
		t.Fatalf("单对象冲突不该让整批失败，实得：%v", err)
	}
	if len(got) != 1 || len(got[0].UnparsedConflicts) != 1 {
		t.Fatalf("非数组的 conflicts 必须留下原文，实得 %+v", got)
	}
	if !strings.Contains(got[0].UnparsedConflicts[0], "不是数组") {
		t.Fatalf("摘要要说明是形状问题，实得 %q", got[0].UnparsedConflicts[0])
	}
}

// 判据 3：容错**只开在冲突上**——条目本身不合格照样整批失败。
//
// 这一条是给下一个人看的：没有它，「容错」会在下一次修改里蔓延成
// 「什么都收下」，而那时候没人会想起 `collect` 的注释里写着"半成品不许返回"。
func TestCollectStillRejectsBadEntryShape(t *testing.T) {
	bad := map[string]any{"entries": []any{"这不是对象"}}
	if _, err := collect(bad, req1(), nil); err == nil {
		t.Fatal("条目本身不是对象时必须整批失败（容错不许蔓延到条目）")
	}
	noType := map[string]any{"entries": []any{map[string]any{
		"content": "没有 type", "source_refs": []string{"raw-1"},
	}}}
	if _, err := collect(noType, req1(), nil); err == nil {
		t.Fatal("type 非法时必须整批失败")
	}
	// 冲突里的**语义**错误也不容忍：形状错是写法问题，指到一个不存在的条目
	// 是模型对包内容判断错了。这条线与 test/contract 的
	// 「冲突引用不存在的条目报 EXT-422-006」是同一条，两处都得钉。
	ghost := map[string]any{"entries": []any{map[string]any{
		"type": "pitfall", "content": "正文", "source_refs": []string{"raw-1"},
		"conflicts": []any{map[string]any{"existing_entry_id": "ghost", "reason": "重复"}},
	}}}
	if _, err := collect(ghost, req1(), []contract.ExistingEntry{{ID: "prompt:entry:abc"}}); err == nil {
		t.Fatal("引用了不存在的条目必须整批失败（形状可容忍，判断错不容忍）")
	}
}

// 判据 4：改写即作废（含读不成结构的那一种）；原样采纳仍被拦。
//
// 两个方向都钉：只钉「改写能过」会漏掉「原来那条还能被直接拿下」，
// 只钉「采纳被拦」会漏掉「改写完还拦着」——后者是专家按提示改完了、
// 系统还说有冲突，比原来那个 bug 更难解释。
func TestApplyDecisionModifyClearsUnparsedConflicts(t *testing.T) {
	entry := contract.Entry{
		ID:                "e-1",
		Type:              contract.TypePitfall,
		Content:           "原表述",
		Condition:         "原条件",
		Conclusion:        "原结论",
		Conflicts:         []contract.Conflict{{ExistingEntryID: "prompt:entry:abc", Reason: "重复"}},
		UnparsedConflicts: []string{"entries[0].conflicts[0] 不是对象：\"重复\""},
	}
	if !entry.HasConflict() {
		t.Fatal("前置：这条本来必须算有冲突")
	}
	kept := applyDecision(entry, contract.Decision{EntryID: "e-1", Action: contract.ActionAccept})
	if !kept.HasConflict() {
		t.Fatal("原样采纳必须继续算有冲突——这一条被改松就是静默覆盖")
	}
	if kept.Content != "原表述" {
		t.Fatalf("accept 不该改正文，实得 %q", kept.Content)
	}
	mod := applyDecision(entry, contract.Decision{
		EntryID: "e-1", Action: contract.ActionModify, Content: "改过的表述",
	})
	if mod.HasConflict() {
		t.Fatalf("改写之后冲突（含读不成结构的）必须作废，实得 %+v / %+v",
			mod.Conflicts, mod.UnparsedConflicts)
	}
	if mod.Content != "改过的表述" || mod.Condition != "" || mod.Conclusion != "" {
		t.Fatalf("改写后的形态不对：%+v", mod)
	}

	// 只有「读不成结构的冲突」的那种条目单独走一遍：上面那条同时带着结构化
	// 冲突，所以它红了也说不清是哪个字段没清。同事遇到的正是这一种——
	// 真模型把 conflicts 写成字符串，条目上一条结构化冲突都没有。
	only := contract.Entry{
		ID: "e-2", Type: contract.TypePitfall, Content: "原表述",
		UnparsedConflicts: []string{"entries[0].conflicts[0] 不是对象：\"重复\""},
	}
	if !only.HasConflict() {
		t.Fatal("只有读不成结构的冲突也算有冲突——否则这条会被原样采纳")
	}
	if !applyDecision(only, contract.Decision{EntryID: "e-2", Action: contract.ActionAccept}).HasConflict() {
		t.Fatal("原样采纳这条必须继续被拦")
	}
	if applyDecision(only, contract.Decision{
		EntryID: "e-2", Action: contract.ActionModify, Content: "改过的表述",
	}).HasConflict() {
		t.Fatal("改写之后读不成结构的冲突也必须作废，否则专家按提示改完了系统还说有冲突")
	}
}

// 判据 5：拒绝报文本身也要说清「为什么、改哪里」。
//
// 专家在屏幕上只看到 Message 与 `details.why`（ErrorView 只渲染 why / problems）。
// 只说「仍有未解决冲突」，而冲突列在他看来是空的，就成了「系统拦了我但不说为什么」——
// 那正是 6.60 那一批修过的形状（报错指向界面上不存在的位置）。
func TestConflictBlockedExplainsUnparsedConflicts(t *testing.T) {
	entry := contract.Entry{
		ID: "e-3", Type: contract.TypePitfall, Content: "原表述",
		UnparsedConflicts: []string{"entries[0].conflicts[0] 不是对象：\"与条目 abc 重复\""},
	}
	err := conflictBlocked(entry, "e-3")
	if err == nil || !strings.Contains(err.Error(), "未解决的冲突") {
		t.Fatalf("报文要说明是冲突未解决，实得 %v", err)
	}
	if err.Details["why"] == nil || err.Details["why"] == "" {
		t.Fatal("必须给 details.why —— 界面只渲染这一处，缺了就是「拦了不说为什么」")
	}
	if s, _ := err.Details["unparsed_conflicts"].(string); !strings.Contains(s, "与条目 abc 重复") {
		t.Fatalf("原文要进 details 供调用方与判据读，实得 %q", s)
	}

	// 结构化冲突那一路不许带 why：两种冲突的处置不同，报文合成一句
	// 会让人以为「改写」也能解决「与包内某条重复」之外的别的事。
	plain := conflictBlocked(contract.Entry{
		ID: "e-4", Conflicts: []contract.Conflict{{ExistingEntryID: "abc", Reason: "重复"}},
	}, "e-4")
	if plain.Details["why"] != nil {
		t.Fatalf("结构化冲突不该带 why（它不是形状问题），实得 %v", plain.Details["why"])
	}
}

// 判据 6：条数上限只压展示，不改性质——并成一句计数，不是静默截断。
func TestCapUnparsedKeepsCount(t *testing.T) {
	in := make([]string, 0, 9)
	for i := 0; i < 9; i++ {
		in = append(in, "第 "+string(rune('1'+i))+" 条")
	}
	got := capUnparsed(in)
	if len(got) != contract.MaxUnparsedConflicts+1 {
		t.Fatalf("应留 %d 条原文 + 1 句计数，实得 %d", contract.MaxUnparsedConflicts, len(got))
	}
	last := got[len(got)-1]
	if !strings.Contains(last, "另有 4 条") {
		t.Fatalf("超限的条数本身是信息，必须写出来，实得 %q", last)
	}
	if out := capUnparsed(nil); out != nil {
		t.Fatalf("没有未解析冲突时应为空，实得 %+v", out)
	}
}
