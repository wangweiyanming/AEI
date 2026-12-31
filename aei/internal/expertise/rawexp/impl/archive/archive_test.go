package archive_test

// C08「只增不改」的两半：**拒绝要真的拒**、**原文要真的没动**。
//
// 这一组用的是「这个进程不知道那条已存在」的桩存储（Exists 恒 false）——
// 它对应两种真实情形，都不是造出来的：
//   - 多进程：另一个进程刚写过，本进程的内存视图还是旧的；
//   - 降级后重启：首写进了 WAL 没进主库，内存里根本没有它。
//
// 判据不看「有没有报错」这一层就收工：红线的意思是**原文件一个字节都没被换**。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/archive"
	"github.com/aei/aei/internal/expertise/rawexp/impl/memstore"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// blindStore 是「看不到已存在记录」的记录库桩：Exists 恒报不存在，
// 真正判重的是 Append（主库的真实裁决点）。
type blindStore struct{ recs map[string]contract.Record }

func newBlindStore() *blindStore { return &blindStore{recs: map[string]contract.Record{}} }

func (s *blindStore) Append(_ context.Context, r contract.Record) error {
	if _, ok := s.recs[r.ID]; ok {
		return aerrors.Wrap(contract.ErrImmutable.Code, "记录 "+r.ID+" 已存在", nil)
	}
	s.recs[r.ID] = r
	return nil
}

func (s *blindStore) Get(_ context.Context, id string) (contract.Record, error) {
	r, ok := s.recs[id]
	if !ok {
		return contract.Record{}, aerrors.Wrap(contract.ErrNotFound.Code, "记录不存在："+id, nil)
	}
	return r, nil
}

func (s *blindStore) List(context.Context, contract.ExportFilter, string, int) ([]contract.Record, error) {
	return nil, nil
}

// Exists 恒报「没有」——本判据要验的正是：视图陈旧时红线靠谁守住。
func (s *blindStore) Exists(context.Context, string) (string, bool, error) { return "", false, nil }

// overwritingContent 是 C25 文件实现的同款语义：**写入即改名，不查重**。
//
// 用它而不是 memstore.Content，是因为后者会替调用方挡住覆盖——那会让本判据
// 看起来是绿的，而线上那份（`os.Rename` 覆盖同名文件）其实是会换掉原文的。
type overwritingContent struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func newOverwritingContent() *overwritingContent {
	return &overwritingContent{blobs: map[string][]byte{}}
}

func (c *overwritingContent) Put(_ context.Context, key string, body []byte, _ string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ref := "obj://" + key
	c.blobs[ref] = append([]byte(nil), body...)
	return ref, nil
}

func (c *overwritingContent) Get(_ context.Context, ref string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.blobs[ref]
	if !ok {
		return nil, aerrors.Wrap(contract.ErrNotFound.Code, "原始内容不存在："+ref, nil)
	}
	return append([]byte(nil), b...), nil
}

func TestRejectedRewriteNeverTouchesOriginalContent(t *testing.T) {
	ctx := context.Background()
	store := newBlindStore()
	content := newOverwritingContent()
	svc := archive.New(
		archive.WithStore(store),
		archive.WithContentStore(content),
		archive.WithWAL(memstore.NewWAL()),
	)
	base := contract.AppendRequest{
		Domain: "legal", Source: contract.SourceText,
		CreatedAt: time.Date(2026, 10, 20, 9, 30, 0, 0, time.UTC),
		Author:    "expert-1",
		RecordID:  "rec-1",
	}
	first := base
	first.Content = []byte("原始说法")
	if _, err := svc.Append(ctx, first); err != nil {
		t.Fatalf("首次存档失败：%v", err)
	}

	second := base
	second.Content = []byte("被改过的说法")
	_, err := svc.Append(ctx, second)
	if err == nil {
		t.Fatalf("同 id 换内容被放行：拒绝被当成了「主库写不进去」转进 WAL，" +
			"调用方收到的是成功——这条记录的原文已被改写，却没人知道")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrImmutable.Code {
		t.Fatalf("错误码 = %v，期望 %s（只增不改）", err, contract.ErrImmutable.Code)
	}

	// 关键的一跳：库里那条指着哪份字节，那份字节就还是不是第一遍的原文。
	rec, err := store.Get(ctx, "rec-1")
	if err != nil {
		t.Fatalf("取记录失败：%v", err)
	}
	b, err := content.Get(ctx, rec.SourceRef)
	if err != nil {
		t.Fatalf("读回原文失败（%s）：%v", rec.SourceRef, err)
	}
	if string(b) != "原始说法" {
		t.Fatalf("原文被改写：%q（记录指向 %s），期望「原始说法」——"+
			"第二次写入把同一个对象键的内容换掉了", string(b), rec.SourceRef)
	}
}

// ---------- 预算被「落内容」吃掉之后，那条已经回了成功的记录还读得到吗 ----------
//
// 失败面是「`Append` 已经返回成功，同进程内随即 `Get` 却查不到」。
// 3.14 把范围收到「同一进程内、主库写与读之间」之后一直没定位，因为它只在
// 机器有负载时按 3.5% 命中；3.15 复现时加了现场记录仪，抓到一对关键事实：
//
//	wal.pending=1 ← 记录确实被 C08 收下了（进了 WAL）
//	store.exists=false ← 记录库里连一眼都看不见
//
// 两者同时成立只有一个解释：`appendWithRetry` **在任何一次主库写之前**
// 就判了预算（`if err := ctx.Err; err != nil { return err }`），于是
// `store.Append` 一次都没被调用；而 WAL 那一段不看 ctx（`Enqueue` 只记账），
// 所以 `Append` 照样回了成功。读路径只看记录库（`recs` + `pending`），
// 而 `pending` 恰恰是 `store.Append` 自己写进去的——跳过写，就没有 pending，
// 读路径于是没有任何东西可读。
//
// 触发条件是负载相关的，但**逻辑漏洞是确定的**：只要「落内容」这一段吃掉
// 整个 `AppendTimeout`（2s），主库写就必然被跳过。判据因此不靠撞——
// 把「写得慢但写成功」的材料存储放进链路，让上面那条路径**必现**。

// ctxBacking 是「按 ctx 行事」的记录库后端：ctx 已经过期就如实报错。
//
// 用真的 `memstore` + 这个后端，而不是 `FailAppend` 那个通用开关：
// 后者会让「主库写不进去」变成一个与时间无关的布尔量，测不出本缺陷
// （`FailAppend` 走的那条路 `store.Append` 是被调用过的，pending 照旧留下了）。
type ctxBacking struct {
	mu   sync.Mutex
	recs map[string]contract.Record
}

func newCtxBacking() *ctxBacking { return &ctxBacking{recs: map[string]contract.Record{}} }

func (b *ctxBacking) LoadRecords(context.Context) ([]contract.Record, error) { return nil, nil }

func (b *ctxBacking) AppendRecord(ctx context.Context, r contract.Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recs[r.ID] = r
	return nil
}

// slowContent 模拟「写成了、但回来晚了」的 C25：先睡过预算，再如实落盘。
//
// 它不对着「写没写成」做手脚（那样测的是别的东西），只把**返回时刻**推后——
// 真实对象存储就是这样：客户端那头超时了，服务端这头对象其实已经写进去了。
type slowContent struct {
	delay time.Duration
	base  *memstore.Content
}

func newSlowContent(d time.Duration) *slowContent {
	return &slowContent{delay: d, base: memstore.NewContent()}
}

func (c *slowContent) Put(ctx context.Context, key string, body []byte, contentType string) (string, error) {
	time.Sleep(c.delay)
	return c.base.Put(ctx, key, body, contentType)
}

func (c *slowContent) Get(ctx context.Context, ref string) ([]byte, error) {
	return c.base.Get(ctx, ref)
}

// TestAppendPastBudgetIsStillReadable 是本版的唯一判据。
//
// 判三件事，一件都不能少：
//  1. `Append` **返回成功**——记录已经进了 WAL，这时候报失败等于让用户重录，
//     而重录会撞「同 id 不同内容」；
//  2. 紧接着 `Get` **读得到**——这是台账口径的原话（「写后读不到」）；
//  3. 读回来的那条**标着 `Degraded`**——它确实没进主库，差一位就会让门户
//     把「待补写」说成「已归档」。
func TestAppendPastBudgetIsStillReadable(t *testing.T) {
	ctx := context.Background()
	store := memstore.New(memstore.WithBacking(newCtxBacking()))
	wal := memstore.NewWAL()
	svc := archive.New(
		archive.WithStore(store),
		archive.WithContentStore(newSlowContent(contract.AppendTimeout+300*time.Millisecond)),
		archive.WithWAL(wal),
	)

	id, err := svc.Append(ctx, contract.AppendRequest{
		Domain: "maintenance", Source: contract.SourceText, Author: "field-expert",
		TenantID: "t-1", CreatedAt: time.Now().UTC(),
		Content: []byte("压缩机异响，最后查出来是联轴器对中偏了 0.3mm"),
	})
	if err != nil {
		t.Fatalf("预算被「落内容」吃掉时归档仍应成功（记录已进 WAL），实得 %v", err)
	}

	rec, gerr := svc.Get(ctx, contract.GetRequest{ID: id, TenantID: "t-1"})
	if gerr != nil {
		t.Fatalf("Append 回了成功，紧接着 Get 却失败：%v —— "+
			"主库写被预算判死、pending 也没留，读路径两手空空（写后读不到）", gerr)
	}
	if rec.ID != id {
		t.Fatalf("读回来的不是那条记录：%q，期望 %q", rec.ID, id)
	}
	if !rec.Degraded {
		t.Fatalf("这条没进主库（只在 WAL），必须标 Degraded；读回来的却是 %+v", rec)
	}
	if wal.Pending() != 1 {
		t.Fatalf("WAL 里应恰好挂着 1 条待补写，实得 %d", wal.Pending())
	}
}
