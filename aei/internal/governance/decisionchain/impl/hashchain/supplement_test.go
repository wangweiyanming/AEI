package hashchain

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/locator"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestChainWithRegistry 覆盖装配选项：注入的注册中心必须接管指标。
func TestChainWithRegistry(t *testing.T) {
	reg := metrics.NewMem()
	rec := New(WithRegistry(reg))
	if rec.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	if _, err := rec.Record(context.Background(), event("tr", dc.StepSign)); err != nil {
		t.Fatal(err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("无 WAL 时关闭应为 no-op：%v", err)
	}
}

// TestChainQueryFilterBranches 覆盖 Query 的全部过滤分支与游标边界。
func TestChainQueryFilterBranches(t *testing.T) {
	ctx := context.Background()
	rec := New()
	now := time.Now().UTC()
	must := func(trace string, agent string, step dc.Step, ts time.Time) {
		if _, err := rec.Record(ctx, dc.DecisionEvent{TraceID: trace, AgentID: agent,
			Step: step, Actor: "C01", TenantID: "t1", Ts: ts}); err != nil {
			t.Fatal(err)
		}
	}
	must("tr-a", "ag1", dc.StepSign, now.Add(-time.Hour))
	must("tr-b", "ag2", dc.StepDispatch, now)

	cases := []struct {
		name string
		q    dc.Query
		want int
	}{
		{"按 trace", dc.Query{TraceID: "tr-a"}, 1},
		{"按 agent", dc.Query{AgentID: "ag1"}, 1},
		{"按 step", dc.Query{Step: dc.StepDispatch}, 1},
		{"按租户", dc.Query{TenantID: "t2"}, 0},
		{"时间下界", dc.Query{From: now.Add(-time.Minute)}, 1},
		{"时间上界", dc.Query{To: now.Add(-time.Minute)}, 1},
		{"时间窗外", dc.Query{From: now.Add(time.Hour)}, 0},
		{"游标不存在", dc.Query{Cursor: "nope"}, 2},
		{"无过滤", dc.Query{}, 2},
		{"超上限 Limit 收敛", dc.Query{Limit: 99999}, 2},
	}
	for _, c := range cases {
		res, err := rec.Query(ctx, c.q)
		if err != nil {
			t.Fatalf("%s 检索失败：%v", c.name, err)
		}
		if len(res.Items) != c.want {
			t.Fatalf("%s 应命中 %d 条，实际 %d", c.name, c.want, len(res.Items))
		}
	}
}

// TestChainVerifyBrokenBranches 覆盖 Verify 的三条篡改分支：
// 索引缺失 / prev_hash 不连续 / 摘要重算不符——三种都必须检出并定位断点。
func TestChainVerifyBrokenBranches(t *testing.T) {
	ctx := context.Background()
	rec := New()
	if _, err := rec.Record(ctx, event("tr", dc.StepSign)); err != nil {
		t.Fatal(err)
	}
	id2, err := rec.Record(ctx, event("tr", dc.StepDispatch))
	if err != nil {
		t.Fatal(err)
	}
	// 空链：视为完整。
	if r, err := rec.Verify(ctx, "no-such-trace"); err != nil || !r.Intact {
		t.Fatalf("空链应视为完整：%#v err=%v", r, err)
	}
	// 篡改中间节点的 payload：摘要重算不符，断点定位到该节点。
	origin := rec.events[0].Payload
	rec.events[0].Payload = map[string]any{"tampered": true}
	r, err := rec.Verify(ctx, "tr")
	if err != nil || r.Intact || r.BrokenAt == "" {
		t.Fatalf("摘要篡改应被检出：%#v err=%v", r, err)
	}
	// 断开 prev_hash 连续性（先把 payload 还原，排除摘要干扰）。
	rec.events[0].Payload = origin
	rec.events[1].PrevHash = "wrong-prev"
	r, err = rec.Verify(ctx, "tr")
	if err != nil || r.Intact || r.BrokenAt != id2 {
		t.Fatalf("prev_hash 不连续应定位到第二个节点：%#v err=%v", r, err)
	}
	// 索引缺失：链上有 trace 记录但事件不在索引里。
	rec.byTrace["tr-ghost"] = []string{"ghost-id"}
	r, err = rec.Verify(ctx, "tr-ghost")
	if err != nil || r.Intact || r.BrokenAt != "ghost-id" {
		t.Fatalf("索引缺失应判定为断点：%#v err=%v", r, err)
	}
}

// TestChainFlushBranches 覆盖 Flush 的分支：打开失败 / 不可解析行保留 / 补写后清 WAL。
func TestChainFlushBranches(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// ① WAL 路径是目录 → 打开失败，安全返回 0/0。
	if ok, failed := New(WithWAL(dir)).Flush(ctx); ok != 0 || failed != 0 {
		t.Fatalf("打开失败应返回 0/0：%d/%d", ok, failed)
	}

	// ② 混合内容：可解析的补写，不可解析的继续留在 WAL——绝不丢弃。
	wal := filepath.Join(dir, "d.wal")
	good := dc.DecisionEvent{ID: "g1", TraceID: "tr", AgentID: "a", Step: dc.StepSign,
		Actor: "C01", TenantID: "t1", Ts: time.Now().UTC()}
	line, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wal, []byte(string(line)+"\n{not-json\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := New(WithWAL(wal))
	ok, failed := rec.Flush(ctx)
	if ok != 1 || failed != 1 {
		t.Fatalf("混合 WAL 应补写 1 条、保留 1 条，实际 %d/%d", ok, failed)
	}
	left, err := os.ReadFile(wal)
	if err != nil || !strings.Contains(string(left), "{not-json") {
		t.Fatalf("不可解析行不应被丢弃：%q", string(left))
	}
	if rep := rec.Health(); rep.Status != "degraded" {
		t.Fatalf("仍有待补写应为 degraded，实际 %s", rep.Status)
	}
	// ③ 全部补写完成后回到 healthy。
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if o, f := rec.Flush(ctx); o != 0 || f != 0 {
		t.Fatalf("空 WAL 应返回 0/0：%d/%d", o, f)
	}
	if rep := rec.Health(); rep.Status != "healthy" {
		t.Fatalf("补写完成应恢复 healthy，实际 %s", rep.Status)
	}
}

// TestChainRecordRejections 覆盖 Record 的入参拒绝分支。
func TestChainRecordRejections(t *testing.T) {
	ctx := context.Background()
	rec := New()
	// ① locator 非法 → DC-422-002。
	_, err := rec.Record(ctx, dc.DecisionEvent{TraceID: "tr", AgentID: "a", Step: dc.StepSign,
		Actor: "C01", Ts: time.Now().UTC(),
		Refs: []locator.Ref{{Source: "doc", Locator: locator.Locator{}}}})
	if e, ok := aerrors.As(err); !ok || e.Code != dc.ErrBadPayload.Code {
		t.Fatalf("非法 locator 应报 DC-422-002，实际 %v", err)
	}
	// ② payload 超过 64KB → DC-422-002。
	big := strings.Repeat("x", dc.MaxPayloadKB*1024+16)
	_, err = rec.Record(ctx, dc.DecisionEvent{TraceID: "tr", AgentID: "a", Step: dc.StepSign,
		Actor: "C01", Ts: time.Now().UTC(), Payload: map[string]any{"blob": big}})
	if e, ok := aerrors.As(err); !ok || e.Code != dc.ErrBadPayload.Code {
		t.Fatalf("超大 payload 应报 DC-422-002，实际 %v", err)
	}
	// ③ 缺必填字段 → DC-400-001。
	_, err = rec.Record(ctx, dc.DecisionEvent{})
	if e, ok := aerrors.As(err); !ok || e.Code != dc.ErrMissingField.Code {
		t.Fatalf("缺字段应报 DC-400-001，实际 %v", err)
	}
}
