package health

// 三态模型的判据。
//
// 缺陷原话：「态势页『降级组件』只列编号不给原因：全新安装列 18 个，
// 含正常工作的 C15/C16/C33」。修法有两半，这里钉的是第二半：
// **「降级」这个词此前同时指两件事**——「本该能用却坏了」和「本形态就没有」。
// 压成一张清单之后，读者只能得出「这系统坏了很多处」。

import (
	"testing"
	"time"
)

// TestUnassembledIsCapabilityNotFault 未装配是能力边界。
func TestUnassembledIsCapabilityNotFault(t *testing.T) {
	c := Unassembled("docs", "文档存储（C43）未装配")
	if c.Status != Degraded {
		t.Fatalf("未装配仍是降级：%+v", c)
	}
	if c.Kind != KindCapability {
		t.Fatalf("未装配必须标成能力边界，实得 %q", c.Kind)
	}
	if c.Detail != "文档存储（C43）未装配" {
		t.Fatalf("原因要原样带上：%+v", c)
	}
}

// TestAggregateFaultWinsOverCapability 混着一条故障时，整份报告按故障呈现。
//
// 反向的错（把故障说成能力边界）会让人不去处置；反向的误报只是多看一眼。
func TestAggregateFaultWinsOverCapability(t *testing.T) {
	rep := Aggregate("C-X",
		Check{Name: "a", Status: Degraded, Detail: "dev 替身", Kind: KindCapability},
		Check{Name: "b", Status: Degraded, Detail: "最近一次解析失败：超时"},
	)
	if rep.Kind != KindFault {
		t.Fatalf("有一条真故障时报告性质必须是故障，实得 %q", rep.Kind)
	}
	if rep.CapabilityOnly() {
		t.Fatal("混着真故障的报告不许自称能力边界")
	}
	// Reason 取排序后首个非健康项（a 在前），Kind 与它无关——两个字段各说一件事。
	if rep.Reason != "a: dev 替身" {
		t.Fatalf("Reason 口径变了：%q", rep.Reason)
	}
}

// TestAggregateAllUnassembledIsCapability 全部是未装配时才是能力边界。
func TestAggregateAllUnassembledIsCapability(t *testing.T) {
	rep := Aggregate("C-Y",
		Unassembled("store", "对象存储未装配"),
		Unassembled("lineage", "血缘记录器未装配"),
		Check{Name: "ok", Status: Healthy},
	)
	if rep.Kind != KindCapability || !rep.CapabilityOnly() {
		t.Fatalf("全是未装配时应为能力边界：%+v", rep)
	}
}

// TestNormalizedFillsKindForHandBuiltReports 手工拼的报告靠 Normalized 补齐。
//
// 手工拼的 Report 不经过 Aggregate，Kind 会一直是零值（故障）——
// 这条判据守的是「两套拼法同一套规则」。
func TestNormalizedFillsKindForHandBuiltReports(t *testing.T) {
	rep := Report{
		Component: "C-Z", Status: Degraded, Reason: "台账真源未装配",
		CheckedAt: time.Now().UTC(),
		Checks:    []Check{Unassembled("config_store", "台账真源未装配")},
	}
	if rep.Kind != KindFault {
		t.Fatal("补齐之前零值就是故障——这正是要补的理由")
	}
	if got := rep.Normalized(); got.Kind != KindCapability {
		t.Fatalf("Normalized 必须按检查清单补齐性质，实得 %q", got.Kind)
	}
	// 健康报告不该被补成非零性质。
	ok := Report{Component: "C-Z", Status: Healthy, Checks: []Check{{Name: "x", Status: Healthy}}}
	if ok.Normalized().Kind != KindFault {
		t.Fatal("健康报告不该被标成能力边界")
	}
}

// TestCapabilityReportCarriesReason 手工构造的能力边界报告：原因必填。
func TestCapabilityReportCarriesReason(t *testing.T) {
	rep := Capability("C-Q", "对象存储未装配，无法判定材料形态")
	if rep.Status != Degraded || rep.Kind != KindCapability || rep.Reason == "" {
		t.Fatalf("能力边界报告要同时给出三态、性质与原因：%+v", rep)
	}
}
