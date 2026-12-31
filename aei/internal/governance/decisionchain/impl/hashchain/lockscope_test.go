package hashchain

// 持锁区间判据：Record 的库往返不得挡住读者。
//
// 此前 Record 在持 mu 期间做 store.Append——一次慢库往返会让
// Query / Verify / Health 全部排队（库 IO 谁也不是 50ms 内的事）。
// 收窄后 mu 只盖链位预留与内存插入两小段，库往返在 mu 外；
// 写者之间仍由 appendMu 串行——**落库次序就是链序**，这条不变式
// 由第二条判据钉住。
//
// 反证锚点：把 store.Append 挪回 mu 区间内（旧形态），第一条判据
// 红在「库 IO 挡住了读者」；拆掉 appendMu（写者并行落库），第二条
// 判据红在行序对不上 prev。

import (
	"context"
	"sync"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
)

// gatedStore 门控库替身：每次 Append 进门发信号、等放行才返回——
// 把「一次慢库往返」做成可观测、可控制的形状。
type gatedStore struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	rows    []dc.DecisionEvent
}

func newGatedStore() *gatedStore {
	return &gatedStore{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *gatedStore) Append(_ context.Context, ev dc.DecisionEvent) error {
	s.mu.Lock()
	entered, release := s.entered, s.release
	s.mu.Unlock()
	entered <- struct{}{}
	<-release
	s.mu.Lock()
	s.rows = append(s.rows, ev)
	s.mu.Unlock()
	return nil
}

func (s *gatedStore) Load(context.Context) ([]dc.DecisionEvent, error) { return nil, nil }
func (s *gatedStore) Query(context.Context, dc.Query) (dc.QueryResult, error) {
	return dc.QueryResult{}, nil
}

// TestRecordStoreIODoesNotBlockReaders 库往返挂在半路时，Verify 与 Health
// 必须照常答——持锁区间只盖链位预留与内存插入，库 IO 在 mu 外。
func TestRecordStoreIODoesNotBlockReaders(t *testing.T) {
	ctx := context.Background()
	store := newGatedStore()
	rec := New(WithStore(store))
	t.Cleanup(func() { _ = rec.Close() })

	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := rec.Record(ctx, event("tr", dc.StepIngest))
		done <- result{id, err}
	}()
	// Record 已挂在库 IO 上（替身进门后等放行）
	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Record 没有进入库 Append——夹具失真，判据没打到目标路径")
	}
	// 读者必须在库往返未返回时就能答完
	readDone := make(chan struct{})
	go func() {
		if _, err := rec.Verify(ctx, "tr"); err != nil {
			t.Errorf("Verify 报错：%v", err)
		}
		if rep := rec.Health(); rep.Status == "" {
			t.Error("Health 无状态")
		}
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("库 IO 挡住了读者——持锁区间没收窄（复核 #9 的缺陷形态）")
	}
	// 放行：Record 正常完成，链完整
	store.release <- struct{}{}
	select {
	case r := <-done:
		if r.err != nil || r.id == "" {
			t.Fatalf("Record 应成功：%+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("放行后 Record 未返回")
	}
	if vr, _ := rec.Verify(ctx, "tr"); !vr.Intact {
		t.Fatalf("链应完整：%+v", vr)
	}
}

// TestRecordKeepsAppendOrderUnderConcurrentWriters 链序=落库序：
// 并发写者同时记同一 trace，库行必须按链位次序落——首行的 prev 为空、
// 次行的 prev 接首行 hash。写者被 appendMu 串行，行的先后没有悬念；
// 这条判据防的是有人把 appendMu 拆掉（并行落库）——颠倒的行序
// 会在重启 Load 按行序重建链时把链撞断，而那条断链在重启前一切正常。
func TestRecordKeepsAppendOrderUnderConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	store := newGatedStore()
	// 放行不设门：进来就过，但留出并发窗口
	go func() {
		for range store.entered {
			store.release <- struct{}{}
		}
	}()
	rec := New(WithStore(store))
	t.Cleanup(func() { _ = rec.Close() })

	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := rec.Record(ctx, event("tr", dc.StepReason)); err != nil {
				t.Errorf("并发记录失败：%v", err)
			}
		}()
	}
	wg.Wait()
	store.mu.Lock()
	rows := append([]dc.DecisionEvent(nil), store.rows...)
	store.mu.Unlock()
	if len(rows) != n {
		t.Fatalf("库应有 %d 行，实得 %d", n, len(rows))
	}
	if rows[0].PrevHash != "" {
		t.Fatalf("首行 prev 应为空，实得 %q", rows[0].PrevHash)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i].PrevHash != rows[i-1].Hash {
			t.Fatalf("第 %d 行 prev 未接上一行 hash——行序不等于链序", i+1)
		}
	}
	if vr, _ := rec.Verify(ctx, "tr"); !vr.Intact {
		t.Fatalf("并发写后链应完整：%+v", vr)
	}
}
