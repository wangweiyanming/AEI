package contract

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/platform/errors"
)

func TestScoreOf(t *testing.T) {
	if ScoreOf(KindEvent) != ScoreEvent || ScoreOf(KindKeyword) != ScoreKeyword {
		t.Fatal("两类分值映射不符")
	}
	if ScoreOf("unknown") != 0 {
		t.Error("未知类型应给 0")
	}
	// 排序关系必须是"事件 > 文本提及"。
	if !(ScoreEvent > ScoreKeyword) {
		t.Fatalf("分值排序不对：%v %v", ScoreEvent, ScoreKeyword)
	}
}

func TestConditionKind(t *testing.T) {
	cases := []struct {
		c    Condition
		want string
	}{
		{Condition{Keyword: "振动"}, KindKeyword},
		{Condition{APIEvent: "alert"}, KindEvent},
		{Condition{}, ""},
	}
	for _, c := range cases {
		if got := c.c.Kind(); got != c.want {
			t.Errorf("%+v: 得到 %q，期望 %q", c.c, got, c.want)
		}
	}
}

func TestConditionValidate(t *testing.T) {
	// 两种都空 → 400
	err := (Condition{}).Validate()
	if err == nil || errors.CategoryOf(err) != errors.BadRequest {
		t.Errorf("空条件应报 400，实际 %v", err)
	}
	// 多种 → 409
	err = (Condition{Keyword: "振动", APIEvent: "alert"}).Validate()
	if err == nil || errors.CategoryOf(err) != errors.Conflict {
		t.Errorf("多类型条件应报 409，实际 %v", err)
	}
	// 空白关键词 → 400
	err = (Condition{Keyword: "   "}).Validate()
	if err == nil || errors.CategoryOf(err) != errors.BadRequest {
		t.Errorf("空白 keyword 应报 400，实际 %v", err)
	}
	// 空白事件名 → 400
	err = (Condition{APIEvent: " "}).Validate()
	if err == nil || errors.CategoryOf(err) != errors.BadRequest {
		t.Errorf("空白 api_event 应报 400，实际 %v", err)
	}
	// 合法
	for _, c := range []Condition{
		{Keyword: "振动异常"},
		{APIEvent: "sensor_alert"},
	} {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v 应当合法：%v", c, err)
		}
	}
}

func TestConditionDescribe(t *testing.T) {
	if got := (Condition{Keyword: "a"}).describe(); got != "keyword=a" {
		t.Errorf("got %q", got)
	}
	if got := (Condition{APIEvent: "e"}).describe(); got != "api_event=e" {
		t.Errorf("got %q", got)
	}
	if got := (Condition{}).describe(); got != "(空)" {
		t.Errorf("got %q", got)
	}
}

func TestTriggerSetValidate(t *testing.T) {
	if err := (TriggerSet{}).Validate(); err == nil {
		t.Error("缺少 package_ref 应报错")
	}
	big := TriggerSet{PackageRef: "d/n@1.0.0"}
	big.Conditions = make([]Condition, MaxTriggers+1)
	if err := big.Validate(); err == nil {
		t.Error("条件条数超限应报错")
	}
	if err := (TriggerSet{PackageRef: "d/n@1.0.0"}).Validate(); err != nil {
		t.Errorf("无条件集合应合法：%v", err)
	}
}

func TestCompileMixed(t *testing.T) {
	set := TriggerSet{
		PackageRef: "industrial_manufacturing/predictive_maintenance@1.0.0",
		Version:    "1.0.0",
		Conditions: []Condition{
			{Keyword: "振动异常"},
			{Keyword: "温度过高"},
			{APIEvent: "sensor_alert"},
			{Keyword: "冲突", APIEvent: "x"}, // 冲突
			{},                             // 两种都空 → 非法
		},
	}
	cs, err := Compile(set)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Rules) != 3 {
		t.Errorf("可用规则应为 3，实际 %d", len(cs.Rules))
	}
	if cs.NConflict != 1 || cs.NInvalid != 1 {
		t.Errorf("剔除计数应为 冲突1/非法1，实际 %d/%d", cs.NConflict, cs.NInvalid)
	}
	if len(cs.Dropped) != 2 {
		t.Errorf("Dropped 应为 2，实际 %d", len(cs.Dropped))
	}
	// ID 按下标补：t0..t2
	ids := map[string]bool{}
	for _, r := range cs.Rules {
		ids[r.ID] = true
		if r.PkgRef != set.PackageRef {
			t.Errorf("规则的 PkgRef 应为包引用，实际 %q", r.PkgRef)
		}
	}
	for _, want := range []string{"t0", "t1", "t2"} {
		if !ids[want] {
			t.Errorf("缺少条件 %s", want)
		}
	}
}

func TestCompileExplicitID(t *testing.T) {
	cs, err := Compile(TriggerSet{
		PackageRef: "d/n@1",
		Conditions: []Condition{{ID: "kw-vib", Keyword: "振动"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Rules) != 1 || cs.Rules[0].ID != "kw-vib" {
		t.Fatalf("显式 ID 未被保留：%+v", cs.Rules)
	}
}

func TestCompileUnknownKind(t *testing.T) {
	// 两个字段都空但 Kind() 走 default：只有显式构造才能命中 default 分支。
	cs, err := Compile(TriggerSet{
		PackageRef: "d/n@1",
		Conditions: []Condition{{Keyword: "x"}, {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.Dropped) != 1 {
		t.Fatalf("应剔除 1 条，实际 %d", len(cs.Dropped))
	}
	if cs.Dropped[0].TriggerID != "t1" {
		t.Errorf("剔除条目 ID 应为 t1，实际 %q", cs.Dropped[0].TriggerID)
	}
}

func TestCompileBadSet(t *testing.T) {
	if _, err := Compile(TriggerSet{}); err == nil {
		t.Error("缺少 package_ref 应报错")
	}
}

func TestRuleMatchKeyword(t *testing.T) {
	r := Rule{ID: "t0", Kind: KindKeyword, Score: ScoreKeyword, PkgRef: "d/n@1",
		Keyword: "振动异常", KeywordLower: "振动异常"}
	hit, m, ok := r.Match(Context{Text: "压缩机振动异常，请处理"})
	if !ok {
		t.Fatalf("应命中，未命中原因：%s", m.Reason)
	}
	if hit.MatchedOn != "keyword:振动异常" || hit.Score != ScoreKeyword {
		t.Errorf("命中内容不符：%+v", hit)
	}
	// ASCII 大小写不敏感
	r2 := Rule{ID: "t1", Kind: KindKeyword, Score: ScoreKeyword, PkgRef: "d/n@1",
		Keyword: "Vibration", KeywordLower: "vibration"}
	if _, _, ok := r2.Match(Context{Text: "VIBRATION high"}); !ok {
		t.Error("ASCII 关键词应大小写不敏感")
	}
	// 未命中
	if _, m, ok := r.Match(Context{Text: "一切正常"}); ok {
		t.Error("不应命中")
	} else if !strings.Contains(m.Reason, "关键词未出现") {
		t.Errorf("未命中原因不符：%s", m.Reason)
	}
	// 文本为空
	if _, m, ok := r.Match(Context{}); ok {
		t.Error("空文本不应命中")
	} else if !strings.Contains(m.Reason, "文本为空") {
		t.Errorf("未命中原因不符：%s", m.Reason)
	}
}

func TestRuleMatchEvent(t *testing.T) {
	r := Rule{ID: "t0", Kind: KindEvent, Score: ScoreEvent, PkgRef: "d/n@1", Event: "sensor_alert"}
	hit, _, ok := r.Match(Context{Events: []string{"heartbeat", "sensor_alert"}})
	if !ok {
		t.Fatal("事件名应命中")
	}
	if hit.MatchedOn != "api_event:sensor_alert" || hit.Score != ScoreEvent {
		t.Errorf("命中内容不符：%+v", hit)
	}
	if _, m, ok := r.Match(Context{Text: "x"}); ok {
		t.Error("未携带事件名不应命中")
	} else if !strings.Contains(m.Reason, "未携带事件名") {
		t.Errorf("未命中原因不符：%s", m.Reason)
	}
	if _, m, ok := r.Match(Context{Events: []string{"other"}}); ok {
		t.Error("事件名不匹配不应命中")
	} else if !strings.Contains(m.Reason, "事件名不匹配") {
		t.Errorf("未命中原因不符：%s", m.Reason)
	}
}

func TestRuleMatchUnknownKind(t *testing.T) {
	r := Rule{ID: "t0", Kind: "nope", PkgRef: "d/n@1"}
	if _, m, ok := r.Match(Context{Text: "x"}); ok {
		t.Error("未知类型不应命中")
	} else if !strings.Contains(m.Reason, "未知触发类型") {
		t.Errorf("未命中原因不符：%s", m.Reason)
	}
}

func TestItoa(t *testing.T) {
	cases := map[int]string{0: "0", 5: "5", 123: "123", -7: "-7"}
	for k, want := range cases {
		if got := itoa(k); got != want {
			t.Errorf("itoa(%d) = %q，期望 %q", k, got, want)
		}
	}
}
