package contract

import (
	"strings"
	"testing"
)

// newSuite 每次返回一份**全新的**用例集。
//
// 为什么不用共享的 base 再改字段：slice 的底层数组是共享的，
// 上一个用例改了 `Cases[0]`，下一个用例拿到的就已经是被改过的——
// 这类别名问题会让测试互相污染，而且症状看起来像实现有 bug。
func newSuite() Suite {
	return Suite{Ref: "pkg:demo/vib@1.0.0", Cases: []Case{{ID: "c1", Expected: "Unbalance"}}}
}

func TestSuiteValidate(t *testing.T) {
	base := newSuite()
	if err := base.Validate(); err != nil {
		t.Fatalf("合法用例集应通过：%v", err)
	}

	cases := []struct {
		name string
		mut  func(s *Suite)
		want string
	}{
		{"缺 ref", func(s *Suite) { s.Ref = "  " }, "ref"},
		{"没有用例", func(s *Suite) { s.Cases = nil }, "没有"},
		{"用例超上限", func(s *Suite) {
			s.Cases = make([]Case, MaxCases+1)
			for i := range s.Cases {
				s.Cases[i] = Case{Expected: "x"}
			}
		}, "超过上限"},
		{"缺 expected", func(s *Suite) { s.Cases[0].Expected = "  " }, "expected"},
		{"ID 重复", func(s *Suite) {
			s.Cases = append(s.Cases, Case{ID: "c1", Expected: "x"})
		}, "重复"},
		{"min_accuracy 越界", func(s *Suite) { s.MinAccuracy = 1.5 }, "min_accuracy"},
		{"min_accuracy 为负", func(s *Suite) { s.MinAccuracy = -0.1 }, "min_accuracy"},
	}
	for _, c := range cases {
		s := newSuite()
		c.mut(&s)
		err := s.Validate()
		if err == nil {
			t.Errorf("%s：应被拒绝却通过", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：错误信息应包含 %q，实际 %q", c.name, c.want, err)
		}
	}
}

// TestSuiteNormalizeAssignsIDs 验证空 ID 的用例会被补上可追的标识。
//
// 报告里若出现一片空 ID 的用例，专家拿着"命中率下降"的结论无从下手——
// 指不出是哪一条，就等于没说。
func TestSuiteNormalizeAssignsIDs(t *testing.T) {
	s := Suite{Ref: "r", Cases: []Case{{Expected: "a"}, {ID: "given", Expected: "b"}, {Expected: "c"}}}
	got := s.Normalize()
	if got.Cases[0].ID != "case-1" || got.Cases[1].ID != "given" || got.Cases[2].ID != "case-3" {
		t.Fatalf("ID 补齐不符：%#v", got.Cases)
	}
	if len(s.Cases[0].ID) != 0 {
		t.Error("Normalize 不应改动原值")
	}
}

// TestSuiteChecksumStable 验证指纹稳定且对内容敏感。
//
// 关键在第二条：map 的键顺序在 Go 里是随机的，若指纹随顺序变，
// "这次和上次是不是同一批用例"就判不出来了。
func TestSuiteChecksumStable(t *testing.T) {
	mk := func(expected string, min float64) Suite {
		return Suite{
			Ref: "r", PackageRef: "demo/vib@1.0.0", MinAccuracy: min,
			Cases: []Case{{ID: "c1", Input: map[string]any{"speed": 3000, "vibration_2x": 0.6}, Expected: expected}},
		}
	}
	a := mk("Unbalance", 0)
	// 同一个 map，字面量顺序相反
	b := Suite{
		Ref: "r", PackageRef: "demo/vib@1.0.0",
		Cases: []Case{{ID: "c1", Input: map[string]any{"vibration_2x": 0.6, "speed": 3000}, Expected: "Unbalance"}},
	}
	if a.Checksum() == "" {
		t.Fatal("指纹不应为空")
	}
	if a.Checksum() != b.Checksum() {
		t.Error("同一份用例集（map 键顺序不同）应算出同一指纹")
	}
	if a.Checksum() != a.Checksum() {
		t.Error("同一值两次计算应一致")
	}

	if a.Checksum() == mk("Misalignment", 0).Checksum() {
		t.Error("改了 expected，指纹必须变")
	}
	if a.Checksum() == mk("Unbalance", 0.8).Checksum() {
		t.Error("改了阈值，指纹必须变")
	}
}
