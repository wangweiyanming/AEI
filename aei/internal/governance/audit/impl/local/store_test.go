package local

// C21 台账端口注入的单元判据。
//
// 钉三件事：①注入后 Emit 走库（真进端口，不是只改健康面）；
// ②库失败转 WAL 不丢事件（Emit 仍成功，Recover 补写进库）；
// ③注入后 Search 走库且**不回落内存**——内存里有、库里没有的事件
// 必须查不到，库读不出来必须原样报错。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
)

// fakeStore 台账端口替身：记录 Append 的条目，可注入失败。
type fakeStore struct {
	appended []audit.Event
	failAll  bool
	queries  int
	qryErr   error
}

func (f *fakeStore) Append(ctx context.Context, ev audit.Event) error {
	if f.failAll {
		return errors.New("store down")
	}
	f.appended = append(f.appended, ev)
	return nil
}

func (f *fakeStore) Query(ctx context.Context, q audit.SearchQuery) (audit.SearchResult, error) {
	f.queries++
	if f.qryErr != nil {
		return audit.SearchResult{}, f.qryErr
	}
	return audit.SearchResult{Items: append([]audit.Event(nil), f.appended...)}, nil
}

func sampleEvent(action, object string) audit.Event {
	return audit.Event{
		Ts:       time.Date(2026, 11, 15, 1, 2, 3, 4, time.UTC),
		Actor:    "ops-1",
		Action:   audit.Action(action),
		Object:   object,
		Result:   audit.ResultSuccess,
		TenantID: "t-1",
	}
}

// TestEmitGoesToStoreWhenInjected 注入后 Emit 必须经端口 Append——
// 只改内存与健康面的「假注入」在这里当场红。
func TestEmitGoesToStoreWhenInjected(t *testing.T) {
	st := &fakeStore{}
	svc := New(WithStore(st))
	defer svc.Close()

	if err := svc.Emit(context.Background(), sampleEvent("config.publish", "cfg:1")); err != nil {
		t.Fatalf("Emit 失败：%v", err)
	}
	if len(st.appended) != 1 || st.appended[0].Object != "cfg:1" {
		t.Fatalf("事件必须经台账端口 Append，实得 %d 条：%+v", len(st.appended), st.appended)
	}
	// 健康面点名 persisted——「配了没生效」要能在健康上看出来。
	found := false
	for _, c := range svc.Health().Checks {
		if c.Name == "store" && c.Detail == "persisted" {
			found = true
		}
	}
	if !found {
		t.Fatal("注入后健康面必须点名 store=persisted")
	}
}

// TestEmitFallsBackToWALWhenStoreDown 库失败：事件转 WAL（不可丢通道），
// Emit 成功（至少一次语义）；库恢复后 Recover 把 WAL 补写进库、清空 WAL。
func TestEmitFallsBackToWALWhenStoreDown(t *testing.T) {
	st := &fakeStore{failAll: true}
	walPath := filepath.Join(t.TempDir(), "audit.wal")
	svc := New(WithStore(st), WithWAL(walPath))
	defer svc.Close()

	ev := sampleEvent("config.rollback", "cfg:1")
	if err := svc.Emit(context.Background(), ev); err != nil {
		t.Fatalf("库失败但 WAL 可用时 Emit 必须成功（事件已进不可丢通道）：%v", err)
	}
	// 事件此刻在 WAL：文件非空。
	if fi, err := os.Stat(walPath); err != nil || fi.Size() == 0 {
		t.Fatalf("事件必须落进 WAL，stat=%v err=%v", fi, err)
	}

	// 库恢复后 Recover 补写：事件真的进库（不是只从 WAL 里消失）。
	st.failAll = false
	ok, failed := svc.Recover(context.Background())
	if ok != 1 || failed != 0 {
		t.Fatalf("Recover 应补写 1 条进库，实得 ok=%d failed=%d", ok, failed)
	}
	if len(st.appended) != 1 {
		t.Fatalf("补写必须经台账端口，实得 %d 条", len(st.appended))
	}
	// 补写完成后 WAL 清空（下次 Recover 不会重复补）。
	if fi, err := os.Stat(walPath); err != nil || fi.Size() != 0 {
		t.Fatalf("补写成功后 WAL 必须清空，stat=%v err=%v", fi, err)
	}
}

// TestSearchGoesToStoreAndNeverFallsBack 注入后 Search 走库：
// 内存里有、库里没有的事件查不到（库是真相）；库报错原样上抛。
func TestSearchGoesToStoreAndNeverFallsBack(t *testing.T) {
	st := &fakeStore{}
	svc := New(WithStore(st))
	defer svc.Close()

	// 事件只进内存、不进库（绕过 Emit 直接塞内存——模拟「库里没有」）。
	svc.mu.Lock()
	svc.events = append(svc.events, sampleEvent("config.publish", "memory-only:1"))
	svc.mu.Unlock()

	res, err := svc.Search(context.Background(), audit.SearchQuery{TenantID: "t-1"})
	if err != nil {
		t.Fatalf("Search 失败：%v", err)
	}
	if len(res.Items) != 0 {
		t.Fatalf("内存里有、库里没有的事件必须查不到（库是真相），实得 %d 条", len(res.Items))
	}
	if st.queries == 0 {
		t.Fatal("Search 必须经台账端口 Query")
	}

	// 库报错：原样上抛，绝不静默回落内存。
	st.qryErr = errors.New("db down")
	if _, err := svc.Search(context.Background(), audit.SearchQuery{}); err == nil {
		t.Fatal("库读不出来必须原样上抛——静默回落内存就是「报告对、结论错」")
	}
}

// TestSearchStillWorksInMemoryWithoutStore 未注入端口：行为一字不变
// （内存检索原路径），Store 判据不至于误伤单机演练态。
func TestSearchStillWorksInMemoryWithoutStore(t *testing.T) {
	svc := New()
	defer svc.Close()

	if err := svc.Emit(context.Background(), sampleEvent("config.publish", "cfg:2")); err != nil {
		t.Fatalf("Emit 失败：%v", err)
	}
	res, err := svc.Search(context.Background(), audit.SearchQuery{TenantID: "t-1"})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("纯内存形态检索必须照旧：%v %d", err, len(res.Items))
	}
}
