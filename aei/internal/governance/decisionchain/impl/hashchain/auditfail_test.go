package hashchain

import (
	"context"
	"errors"
	"strings"
	"testing"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestAuditFailureIsCountedAndAlerted 审计留痕写失败必须可观测。
//
// 现场：`_ = x.Auditor(...)` 把失败整个
// 吞掉——链照常写、C21 审计里什么都没有，而「审计口坏了」这件事
// 没有任何计数、没有一条告警。这比报错更难查：报错至少会有人来看。
//
// 本用例钉两件事，缺一不可：
//  1. 失败**不回滚**：Record 仍返回成功、事件仍在链上（语义不变）；
//  2. 失败**可观测**：计数 +1、告警一条且带得上 kind 与 trace。
func TestAuditFailureIsCountedAndAlerted(t *testing.T) {
	ctx := context.Background()
	reg := metrics.NewMem()
	rec := New(WithRegistry(reg))
	var alerts []string
	rec.Alerter = func(level, message string) { alerts = append(alerts, level+"："+message) }
	rec.Auditor = func(context.Context, string, dc.DecisionEvent) error {
		return errors.New("C21 落点不可用")
	}

	id, err := rec.Record(ctx, event("tr-audit", dc.StepIngest))
	if err != nil {
		t.Fatalf("审计失败不得回滚写入：%v", err)
	}
	if id == "" {
		t.Fatal("事件应已写入并返回 ID")
	}
	q, err := rec.Query(ctx, dc.Query{TraceID: "tr-audit"})
	if err != nil || len(q.Items) != 1 {
		t.Fatalf("链上应有 1 条事件，实得 %d（%v）", len(q.Items), err)
	}

	if got := reg.Counter(dc.MetricAuditFailTotal).Value(); got != 1 {
		t.Fatalf("%s = %v，期望 1", dc.MetricAuditFailTotal, got)
	}
	if len(alerts) != 1 {
		t.Fatalf("应有一条告警，实得 %v", alerts)
	}
	for _, w := range []string{"审计留痕失败", "tr-audit", "C21 落点不可用"} {
		if !strings.Contains(alerts[0], w) {
			t.Errorf("告警应含 %q，实得 %q", w, alerts[0])
		}
	}
}

// TestAuditSuccessDoesNotCount 是上一条的反面：审计成功时计数必须保持 0。
//
// 没有这条，上面那条也可能是「每次都计数」换来的假绿。
func TestAuditSuccessDoesNotCount(t *testing.T) {
	ctx := context.Background()
	reg := metrics.NewMem()
	rec := New(WithRegistry(reg))
	called := 0
	rec.Auditor = func(context.Context, string, dc.DecisionEvent) error {
		called++
		return nil
	}
	var alerts []string
	rec.Alerter = func(level, message string) { alerts = append(alerts, level+"："+message) }

	if _, err := rec.Record(ctx, event("tr-ok", dc.StepIngest)); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if called != 1 {
		t.Fatalf("审计应被调用一次，实得 %d", called)
	}
	if got := reg.Counter(dc.MetricAuditFailTotal).Value(); got != 0 {
		t.Fatalf("成功时计数应为 0，实得 %v", got)
	}
	if len(alerts) != 0 {
		t.Fatalf("成功时不该告警，实得 %v", alerts)
	}
}
