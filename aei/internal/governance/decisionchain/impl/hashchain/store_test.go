package hashchain

// C19 Store 端口的内存层判据。
//
// 四件事必须被钉住：
//  1. 注入后 Record **经端口**且携带完整定链记录（prev/hash 正确成链）；
//  2. 库写不进去转 WAL（事件进不可丢通道，调用仍算成功），Flush 补写
//     进库并按当前链尾重新定链；库与 WAL 双双不可用则如实报错；
//  3. Query 注入后走库、库错原样上抛，绝不静默回落内存；
//  4. Load 按链序重建后 Verify 照样逐条走、一字不差。

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/health"
)

// recStore 记录型 Store 替身：记录追加、可选失败。
type recStore struct {
	appended []dc.DecisionEvent
	fail     bool
	err      error
}

func (r *recStore) Append(ctx context.Context, ev dc.DecisionEvent) error {
	if r.fail {
		return errors.New("库不可用")
	}
	r.appended = append(r.appended, ev)
	return nil
}

func (r *recStore) Load(ctx context.Context) ([]dc.DecisionEvent, error) {
	if r.err != nil {
		return nil, r.err
	}
	return append([]dc.DecisionEvent(nil), r.appended...), nil
}

func (r *recStore) Query(ctx context.Context, q dc.Query) (dc.QueryResult, error) {
	if r.err != nil {
		return dc.QueryResult{}, r.err
	}
	return dc.QueryResult{}, nil
}

// 编译期断言：替身符合端口形状。
var _ dc.Store = (*recStore)(nil)

func ev(trace, agent string, step dc.Step) dc.DecisionEvent {
	return dc.DecisionEvent{
		TraceID: trace, AgentID: agent, Step: step, Actor: "C26",
		Ts: time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC),
	}
}

// TestRecordGoesThroughStorePortChained 注入后 Record 经端口且成链：
// 第二条的 prev_hash 必须是第一条的 hash（内存链与库链同一条链）。
func TestRecordGoesThroughStorePortChained(t *testing.T) {
	ctx := context.Background()
	st := &recStore{}
	x := New(WithStore(st))

	if _, err := x.Record(ctx, ev("t1", "a1", dc.StepIngest)); err != nil {
		t.Fatalf("第一条记录失败：%v", err)
	}
	if _, err := x.Record(ctx, ev("t1", "a1", dc.StepReason)); err != nil {
		t.Fatalf("第二条记录失败：%v", err)
	}
	if len(st.appended) != 2 {
		t.Fatalf("两条都必须经端口，实得 %d", len(st.appended))
	}
	if st.appended[0].PrevHash != "" {
		t.Fatalf("链头 prev_hash 必须为空，实得 %q", st.appended[0].PrevHash)
	}
	if st.appended[1].PrevHash != st.appended[0].Hash {
		t.Fatalf("第二条必须接在第一条之后（prev=首条 hash），实得 prev=%q want=%q",
			st.appended[1].PrevHash, st.appended[0].Hash)
	}
	if st.appended[0].ID == "" || st.appended[1].ID == "" {
		t.Fatal("落库记录必须带 ID")
	}
	// 内存副本与库保持同一条链：Verify 过。
	if r, err := x.Verify(ctx, "t1"); err != nil || !r.Intact {
		t.Fatalf("内存链必须完整：%v %+v", err, r)
	}
}

// TestRecordFallsBackToWALWhenStoreDown 库失败转 WAL：Record 仍算成功
// （事件已进不可丢通道）、健康面 degraded；Flush 补写进库并按当前
// 链尾重新定链，Verify 照样完整。
func TestRecordFallsBackToWALWhenStoreDown(t *testing.T) {
	ctx := context.Background()
	wal := filepath.Join(t.TempDir(), "decision.wal")
	st := &recStore{fail: true}
	x := New(WithStore(st), WithWAL(wal))
	defer x.Close() // WAL 句柄不关会锁住 t.TempDir 的清理

	if _, err := x.Record(ctx, ev("t1", "a1", dc.StepIngest)); err != nil {
		t.Fatalf("库失败时 Record 必须转 WAL 成功：%v", err)
	}
	if len(st.appended) != 0 {
		t.Fatal("库写不进去，台账不该有记录")
	}
	if x.Health().Status != health.Degraded {
		t.Fatal("降级后健康面必须点名 degraded")
	}

	// 库恢复，Flush 补写：事件必须真的进库（不是只补内存）。
	st.fail = false
	ok, failed := x.Flush(ctx)
	if ok != 1 || failed != 0 {
		t.Fatalf("Flush 应补写 1 条，实得 ok=%d failed=%d", ok, failed)
	}
	if len(st.appended) != 1 {
		t.Fatal("补写目标必须是库：事件必须真的进台账")
	}
	if r, err := x.Verify(ctx, "t1"); err != nil || !r.Intact {
		t.Fatalf("补写后链必须完整：%v %+v", err, r)
	}
	// 降级态清零（补写完成后 WAL 空）。
	if x.Health().Status == health.Degraded {
		t.Fatal("补写完成后不应再 degraded")
	}
}

// TestRecordErrorsWhenStoreAndWALBothDown 库与 WAL 双双不可用：如实报错。
func TestRecordErrorsWhenStoreAndWALBothDown(t *testing.T) {
	ctx := context.Background()
	x := New(WithStore(&recStore{fail: true})) // 无 WAL 路径
	if _, err := x.Record(ctx, ev("t1", "a1", dc.StepIngest)); err == nil {
		t.Fatal("库与 WAL 双双不可用必须如实报错，绝不静默当写成了")
	}
}

// TestQueryGoesToStoreAndNeverFallsBack Query 注入后走库：
// 内存里有、库里没有的记录必须查不到（真相只在库）；库错原样上抛。
func TestQueryGoesToStoreAndNeverFallsBack(t *testing.T) {
	ctx := context.Background()
	st := &recStore{} // 库是空的
	x := New(WithStore(st))
	// 这条只进了内存（recStore 不参与——直接写内存索引模拟内存/库分歧）。
	x.mu.Lock()
	x.events = append(x.events, ev("ghost", "a1", dc.StepIngest))
	x.index["ghost-1"] = 0
	x.byTrace["ghost"] = []string{"ghost-1"}
	x.mu.Unlock()

	res, err := x.Query(ctx, dc.Query{TraceID: "ghost"})
	if err != nil {
		t.Fatalf("Query 不应报错：%v", err)
	}
	if len(res.Items) != 0 {
		t.Fatalf("库里没有的记录必须查不到（绝不静默回落内存），实得 %d", len(res.Items))
	}

	st.err = errors.New("库连接断了")
	if _, err := x.Query(ctx, dc.Query{TraceID: "any"}); err == nil {
		t.Fatal("库错必须原样上抛，不许吞掉")
	}
}

// TestLoadRebuildsChainAndVerify 冷内存 + Load：链按序重建、Verify
// 逐条重算一字不差（含 payload 数字字面量——json.Number 承载）。
func TestLoadRebuildsChainAndVerify(t *testing.T) {
	ctx := context.Background()
	st := &recStore{}
	src := New(WithStore(st))
	// 大整数 payload：json.Number 字面量承载是 hash 复算的前提。
	if _, err := src.Record(ctx, dc.DecisionEvent{
		TraceID: "t1", AgentID: "a1", Step: dc.StepIngest, Actor: "C26",
		Ts:      time.Date(2026, 11, 15, 8, 0, 0, 0, time.UTC),
		Payload: map[string]any{"big": int64(9007199254740993)},
	}); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	if _, err := src.Record(ctx, ev("t1", "a1", dc.StepReason)); err != nil {
		t.Fatalf("记录失败：%v", err)
	}
	tail, err := src.Verify(ctx, "t1")
	if err != nil || !tail.Intact {
		t.Fatalf("源链必须完整：%v %+v", err, tail)
	}

	// 冷内存重建。
	dst := New(WithStore(st))
	if err := dst.Load(ctx); err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	got, err := dst.Verify(ctx, "t1")
	if err != nil {
		t.Fatalf("重建后 Verify 失败：%v", err)
	}
	if !got.Intact {
		t.Fatalf("重建后链必须完整（hash 复算一字不差）：BrokenAt=%s", got.BrokenAt)
	}
	if got.Hash != tail.Hash {
		t.Fatalf("尾 hash 必须一致：%s vs %s", got.Hash, tail.Hash)
	}
}

// TestHealthMarksPersisted 健康行必须说出持久化状态。
func TestHealthMarksPersisted(t *testing.T) {
	x1 := New()
	for _, c := range x1.Health().Checks {
		if c.Name == "store" && strings.Contains(c.Detail, "persisted") {
			t.Fatalf("未注入 store 的健康行不应标 persisted：%q", c.Detail)
		}
	}
	x2 := New(WithStore(&recStore{}))
	found := false
	for _, c := range x2.Health().Checks {
		if c.Name == "store" && strings.Contains(c.Detail, ",persisted") {
			found = true
		}
	}
	if !found {
		t.Fatal("注入 store 后健康行必须标 ,persisted")
	}
}
