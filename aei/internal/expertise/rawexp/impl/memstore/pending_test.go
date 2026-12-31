package memstore

// 判据：主库写不进去时，**记录读得到、但不算已落库**。
//
// 三条各自钉一件事：读得到（Get / Exists / List）、补写能真补上（同 id 重放）、
// 以及降级窗口里「只增不改」不放行。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/rawexp/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// fakeBacking 是跨进程存储的替身：`fail` 一置，AppendRecord 就失败——
// 这正是降级窗口的入口（真机上它是主库忙 / 库不可用）。
type fakeBacking struct {
	mu   sync.Mutex
	recs []contract.Record
	fail error
}

func (f *fakeBacking) LoadRecords(context.Context) ([]contract.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]contract.Record(nil), f.recs...), nil
}

func (f *fakeBacking) AppendRecord(_ context.Context, r contract.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.recs = append(f.recs, r)
	return nil
}

func (f *fakeBacking) setFail(e error) { f.mu.Lock(); f.fail = e; f.mu.Unlock() }

func (f *fakeBacking) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.recs) }

func pendingRec(id, hash string, at time.Time) contract.Record {
	return contract.Record{
		ID: id, Hash: hash, Author: "u-1", TenantID: "t-1",
		Domain: "maintenance", CreatedAt: at, ContentType: "text/plain",
	}
}

func codeIs(err error, want aerrors.Code) bool {
	e, ok := aerrors.As(err)
	return ok && e.Code == want
}

// TestPendingRecordStaysReadableWhileBackingDown 是这一约束的本体：
// 落库失败之后，Get / Exists / List 三条读路径都还看得见这条记录，且带 Degraded。
func TestPendingRecordStaysReadableWhileBackingDown(t *testing.T) {
	ctx := context.Background()
	b := &fakeBacking{}
	m := New(WithBacking(b))
	t0 := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	b.setFail(errors.New("主库暂不可用（模拟降级窗口）"))
	if err := m.Append(ctx, pendingRec("r-1", "h-1", t0)); err == nil {
		t.Fatal("主库写不进去时 Append 必须报错——不报错 archive 就不会转 WAL")
	}

	got, err := m.Get(ctx, "r-1")
	if err != nil {
		t.Fatalf("落库失败的记录必须读得到（这一约束的本体），实得 %v", err)
	}
	if got.Hash != "h-1" || !got.Degraded {
		t.Fatalf("读回的那条要带原 hash 且标 Degraded：%+v", got)
	}

	hash, ok, err := m.Exists(ctx, "r-1")
	if err != nil || !ok || hash != "h-1" {
		t.Fatalf("判同一性必须看得到它（否则降级窗口里同 id 换内容会被放行）：%q %v %v", hash, ok, err)
	}

	list, err := m.List(ctx, contract.ExportFilter{Author: "u-1"}, "t-1", 10)
	if err != nil || len(list) != 1 || list[0].ID != "r-1" || !list[0].Degraded {
		t.Fatalf("资产清单要看得见这条（门户的 ListAssets 走的就是这里）：%+v err=%v", list, err)
	}
	if b.count() != 0 {
		t.Fatalf("落库失败就不该有东西进主库，实得 %d 条", b.count())
	}
}

// TestPendingRecordGetsFlushedByReplay 钉的是「补写真的补得上去」：
// Flush 重放的是同 id 同内容，必须**再写一次主库**，而不是被「已存在」挡住。
func TestPendingRecordGetsFlushedByReplay(t *testing.T) {
	ctx := context.Background()
	b := &fakeBacking{}
	m := New(WithBacking(b))
	t0 := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	rec := pendingRec("r-1", "h-1", t0)

	b.setFail(errors.New("主库暂不可用"))
	if err := m.Append(ctx, rec); err == nil {
		t.Fatal("前置：这次追加应当失败")
	}
	b.setFail(nil)

	// Flush 的重放：同 id、同 hash、Degraded 已置真
	replay := rec
	replay.Degraded = true
	if err := m.Append(ctx, replay); err != nil {
		t.Fatalf("补写重放必须成功（否则 WAL 永远补不上）：%v", err)
	}
	if b.count() != 1 {
		t.Fatalf("补写要真的落到主库，实得 %d 条", b.count())
	}
	got, err := m.Get(ctx, "r-1")
	if err != nil || !got.Degraded {
		t.Fatalf("补写之后仍读得到，且「曾经降级」这一位留着：%+v err=%v", got, err)
	}
	// 已经落库了：再来一次同 id 同内容，是幂等重放，不许写第二遍。
	if err := m.Append(ctx, replay); err != nil {
		t.Fatalf("幂等重放应当成功：%v", err)
	}
	if b.count() != 1 {
		t.Fatalf("幂等重放不许重复落库，实得 %d 条", b.count())
	}
}

// TestPendingRejectsRewriteOfDifferentContent 守住那条红线：
// 降级窗口里同 id 换内容，必须报「不接受覆盖」——而不是当成一条新记录。
func TestPendingRejectsRewriteOfDifferentContent(t *testing.T) {
	ctx := context.Background()
	b := &fakeBacking{}
	m := New(WithBacking(b))
	t0 := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)

	b.setFail(errors.New("主库暂不可用"))
	if err := m.Append(ctx, pendingRec("r-1", "h-1", t0)); err == nil {
		t.Fatal("前置：这次追加应当失败")
	}
	err := m.Append(ctx, pendingRec("r-1", "h-2", t0))
	if !codeIs(err, contract.ErrImmutable.Code) {
		t.Fatalf("同 id 换内容必须被拒（RAW-403-002），实得 %v", err)
	}
	if hash, ok, _ := m.Exists(ctx, "r-1"); !ok || hash != "h-1" {
		t.Fatalf("被拒之后原文指纹不许变：%q %v", hash, ok)
	}
}

// TestListMergesPendingWithDurableInOrder 钉合并口径：
// 待补写的那条与已落库的走同一套筛选、排序与截断，不是「补在本页后面」。
func TestListMergesPendingWithDurableInOrder(t *testing.T) {
	ctx := context.Background()
	b := &fakeBacking{}
	m := New(WithBacking(b))
	t1 := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)

	if err := m.Append(ctx, pendingRec("r-2", "h-2", t2)); err != nil {
		t.Fatalf("前置：第二条应当落库成功：%v", err)
	}
	b.setFail(errors.New("主库暂不可用"))
	if err := m.Append(ctx, pendingRec("r-1", "h-1", t1)); err == nil {
		t.Fatal("前置：第一条应当落库失败")
	}
	b.setFail(nil)

	list, err := m.List(ctx, contract.ExportFilter{Author: "u-1"}, "t-1", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("两条都要在：%+v err=%v", list, err)
	}
	if list[0].ID != "r-1" || list[1].ID != "r-2" {
		t.Fatalf("合并后仍按 (CreatedAt, ID) 升序：%s %s", list[0].ID, list[1].ID)
	}
	if !list[0].Degraded || list[1].Degraded {
		t.Fatalf("只有待补写的那条是 Degraded：%v / %v", list[0].Degraded, list[1].Degraded)
	}
	// 截断发生在合并之后：limit=1 要给出**最早**的那条，而不是「已落库的前一条」。
	one, err := m.List(ctx, contract.ExportFilter{Author: "u-1"}, "t-1", 1)
	if err != nil || len(one) != 1 || one[0].ID != "r-1" {
		t.Fatalf("截断必须在合并之后：%+v err=%v", one, err)
	}
	// 别人的过滤条件不许把待补写的漏出去。
	other, err := m.List(ctx, contract.ExportFilter{Author: "u-2"}, "t-1", 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("筛选条件对 pending 同样生效：%+v err=%v", other, err)
	}
}
