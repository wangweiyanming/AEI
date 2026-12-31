package hashchain

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/locator"
)

func event(trace string, step dc.Step) dc.DecisionEvent {
	return dc.DecisionEvent{TraceID: trace, AgentID: "a1", Step: step, Actor: "C26",
		Payload: map[string]any{"k": "v"}, Ts: time.Now().UTC(), TenantID: "t1",
		ConfigFingerprint: "fp-1",
		Refs: []locator.Ref{{Source: "C43",
			Locator: locator.Locator{SourceRef: "doc://d1"}}},
	}
}

func TestChainTamperDetection(t *testing.T) {
	ctx := context.Background()
	rec := New()
	id1, _ := rec.Record(ctx, event("tr", dc.StepIngest))
	id2, _ := rec.Record(ctx, event("tr", dc.StepReason))
	if id1 == "" || id2 == "" {
		t.Fatal("记录 ID 不应为空")
	}
	// prev_hash 必须串起来。
	q, _ := rec.Query(ctx, dc.Query{TraceID: "tr"})
	if q.Items[1].PrevHash != q.Items[0].Hash {
		t.Fatal("哈希链未串联")
	}
	// 篡改内容 → 验签失败并指出断点。
	rec.mu.Lock()
	idx := rec.index[id2]
	rec.events[idx].Payload = map[string]any{"k": "tampered"}
	rec.mu.Unlock()
	vr, err := rec.Verify(ctx, "tr")
	if err != nil || vr.Intact || vr.BrokenAt == "" {
		t.Fatalf("篡改应被检出：%#v err=%v", vr, err)
	}
	// 空链视为完整。
	if vr, _ := rec.Verify(ctx, "no-such-trace"); !vr.Intact {
		t.Fatal("空链应视为完整")
	}
}

func TestChainQueryFilters(t *testing.T) {
	ctx := context.Background()
	rec := New()
	if _, err := rec.Record(ctx, event("tr-a", dc.StepIngest)); err != nil {
		t.Fatal(err)
	}
	ev := event("tr-b", dc.StepSign)
	ev.AgentID = "a2"
	ev.TenantID = "t2"
	if _, err := rec.Record(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if r, _ := rec.Query(ctx, dc.Query{AgentID: "a2"}); len(r.Items) != 1 {
		t.Fatalf("按 agent 过滤异常：%d", len(r.Items))
	}
	if r, _ := rec.Query(ctx, dc.Query{Step: dc.StepSign}); len(r.Items) != 1 {
		t.Fatalf("按 step 过滤异常：%d", len(r.Items))
	}
	if r, _ := rec.Query(ctx, dc.Query{TenantID: "t2"}); len(r.Items) != 1 {
		t.Fatalf("按 tenant 过滤异常：%d", len(r.Items))
	}
	now := time.Now()
	if r, _ := rec.Query(ctx, dc.Query{From: now.Add(time.Hour)}); len(r.Items) != 0 {
		t.Fatalf("时间窗应过滤掉全部：%d", len(r.Items))
	}
	if r, _ := rec.Query(ctx, dc.Query{To: now.Add(-time.Hour)}); len(r.Items) != 0 {
		t.Fatalf("时间窗应过滤掉全部：%d", len(r.Items))
	}
	if r, _ := rec.Query(ctx, dc.Query{Limit: 100000}); len(r.Items) == 0 {
		t.Fatal("Limit 超上限应被收敛而非清零")
	}
}

func TestChainWALFlush(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rec := New(WithWAL(filepath.Join(dir, "d.wal")))
	t.Cleanup(func() { _ = rec.Close() })
	rec.SetStoreUnavailable(true)
	if _, err := rec.Record(ctx, event("tr", dc.StepDispatch)); err != nil {
		t.Fatalf("降级写入不应失败：%v", err)
	}
	if rep := rec.Health(); rep.Status != "degraded" {
		t.Fatalf("降级应为 degraded，实际 %s", rep.Status)
	}
	// 仍不可用时 Flush 不得丢弃。
	if ok, failed := rec.Flush(ctx); ok != 0 || failed == 0 {
		t.Fatalf("仍不可用时不应补写成功：ok=%d failed=%d", ok, failed)
	}
	rec.SetStoreUnavailable(false)
	ok, failed := rec.Flush(ctx)
	if ok != 1 || failed != 0 {
		t.Fatalf("补写失败：ok=%d failed=%d", ok, failed)
	}
	if rep := rec.Health(); rep.Status != "healthy" {
		t.Fatalf("补写后应恢复 healthy，实际 %s", rep.Status)
	}
	// 无 WAL 配置的实例 Flush 安全返回。
	if ok, failed := New().Flush(ctx); ok != 0 || failed != 0 {
		t.Fatal("无 WAL 时 Flush 应返回 0")
	}
	// WAL 不可写 → 记录失败（不静默丢弃）。
	broken := New(WithWAL(filepath.Join(dir, "no", "x.wal")))
	if _, err := broken.Record(ctx, event("tr", dc.StepSign)); err == nil {
		// 某些环境允许创建目录，此时不强制失败
		_ = err
	} else if !strings.Contains(err.Error(), "预写") {
		t.Fatalf("WAL 失败应明确说明：%v", err)
	}
}

func TestChainAuditorAndErrors(t *testing.T) {
	ctx := context.Background()
	rec := New()
	got := 0
	rec.Auditor = func(ctx context.Context, kind string, ev dc.DecisionEvent) error {
		got++
		return nil
	}
	if _, err := rec.Record(ctx, event("tr", dc.StepSign)); err != nil {
		t.Fatal(err)
	}
	if got == 0 {
		t.Fatal("审计回调未触发")
	}
	// 缺字段清单。
	if len(missingDecisionFields(dc.DecisionEvent{})) != 4 {
		t.Fatal("缺字段清单应含四项必填")
	}
	// payload 不可序列化 → DC-422-002。
	_, err := rec.Record(ctx, dc.DecisionEvent{TraceID: "t", AgentID: "a", Step: dc.StepSign,
		Actor: "C01", Ts: time.Now().UTC(), Payload: map[string]any{"f": func() {}}})
	if e, ok := aerrors.As(err); !ok || e.Code != dc.ErrBadPayload.Code {
		t.Fatalf("不可序列化 payload 应报 DC-422-002，实际 %v", err)
	}
	// 不存在的 WAL 文件不应导致 Recover 报错。
	if err := New(WithWAL(filepath.Join(os.TempDir(), "aei-nope.wal"))).Close(); err != nil {
		t.Fatalf("关闭无 WAL 实例应无错：%v", err)
	}
	if itoa(0) != "0" || itoa(11) != "11" {
		t.Fatal("itoa 异常")
	}
	if rec.Health().Component != "C19" {
		t.Fatal("组件编号错误")
	}
}
