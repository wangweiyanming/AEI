package boot

// C08 原始经验库跨装配实例判据。
//
// 缺陷形状：C08 的记录库与预写队列此前只有进程内实现（`memstore.New` 与
// boot 层的 `devRawWAL`）。serve 重启后专家录入的文字 / 语音
// 原始经验连「列表」都查不回来——复测实测 raw_records = 0。
//
// 本版把两处装配位换成 0027 两张表的 C23 适配器，语义（只增不改、稳定排序、
// limit 截断、Drain 交出责任即清空）仍全部在 Go 侧重放，SQL 只负责存取。
//
// 反证锚点（拆一半必红）：
//   - 拆掉 l2.go 的 WithBacking / WithWALBacking 注入 ⇒ 跨实例判据红在
//     「实例二 Get 404 / WAL Pending 0」，表行数判据同时红在 0 行
//   - 拆掉 Restore 调用 ⇒ 实例二看得到表行却读不到记录（红在 Get 404）
//   - 把 AppendRecord 的「先读后拒」换成 upsert ⇒ 只增不改判据红
//     （同 id 换内容被静默覆盖）
//   - 摘掉 purgeTenantRawexpLedgers 的任一表删除 op ⇒ 租户硬删判据红在残留

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/memstore"
	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// rawDB 造一个已全量迁移到 0027 的库（含 rawexp 两表）。
func rawDB(t *testing.T) (dir, dbPath string) {
	t.Helper()
	dir = t.TempDir()
	dbPath = filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath)
	return dir, dbPath
}

// rawAppend 经整机入口存档一条文字经验，返回记录标识。
func rawAppend(t *testing.T, sys *System, tenant, author, ref string) string {
	t.Helper()
	id, err := sys.RecordRawExperience(context.Background(), raw.AppendRequest{
		Domain:     "fire",
		Source:     raw.SourceText,
		ContentRef: ref,
		Author:     author,
		CreatedAt:  time.Date(2026, 11, 21, 1, 0, 0, 0, time.UTC),
		TenantID:   tenant,
	})
	if err != nil {
		t.Fatalf("存档原始经验失败：%v", err)
	}
	if id == "" {
		t.Fatal("存档返回空记录标识")
	}
	return id
}

// rawCounts 直接按真实列名数两张表的行（tenantID 为空表示全表）。
func rawCounts(t *testing.T, dbPath, tenantID string) map[string]int {
	t.Helper()
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开测试连接：%v", err)
	}
	defer st.Close()
	out := map[string]int{}
	for _, table := range []string{tblRawexpRecords, tblRawexpWAL} {
		var n int
		q := "SELECT COUNT(*) FROM " + table
		var err error
		if tenantID != "" {
			err = st.DB().QueryRow(q+" WHERE tenant_id = ?", tenantID).Scan(&n)
		} else {
			err = st.DB().QueryRow(q).Scan(&n)
		}
		if err != nil {
			t.Fatalf("查 %s：%v", table, err)
		}
		out[table] = n
	}
	return out
}

// TestRawExperienceSurvivesAcrossInstances 是这条缺陷的正向判据：
// 实例一写入的记录与未补写的 WAL，实例二必须都读得回来。
func TestRawExperienceSurvivesAcrossInstances(t *testing.T) {
	dir, dbPath := rawDB(t)
	ctx := context.Background()

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配：%v", err)
	}
	if !sys1.L2.RawStore.Persisted() {
		t.Fatal("落库形态下 C08 记录库没有接上 C23（Persisted=false）")
	}
	id := rawAppend(t, sys1, "t-raw", "expert-a", "obj://raw/fire-1")

	// WAL 那一跳：主库写不进去时唯一保证「不丢」的地方，同样要跨进程。
	walRec := raw.Record{
		ID:        "wal-1",
		Domain:    "fire",
		Source:    raw.SourceText,
		Author:    "expert-b",
		CreatedAt: time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC),
		SourceRef: "obj://raw/fire-2",
		Hash:      "hash-wal-1",
		TenantID:  "t-raw",
	}
	if err := sys1.L2.RawWAL.Enqueue(ctx, walRec); err != nil {
		t.Fatalf("WAL 入队失败：%v", err)
	}
	rows1 := rawCounts(t, dbPath, "t-raw")
	if rows1[tblRawexpRecords] < 1 || rows1[tblRawexpWAL] < 1 {
		t.Fatalf("写入后表行数不对：%v", rows1)
	}
	sys1.Close()

	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配：%v", err)
	}
	defer sys2.Close()

	rec, err := sys2.L2.RawArchive.Get(ctx, raw.GetRequest{ID: id})
	if err != nil {
		t.Fatalf("实例二读不回实例一的原始经验：%v", err)
	}
	if rec.Domain != "fire" || rec.Author != "expert-a" || rec.SourceRef != "obj://raw/fire-1" {
		t.Fatalf("读回的记录与写入不一致：%+v", rec)
	}
	list, err := sys2.L2.RawStore.List(ctx, raw.ExportFilter{}, "t-raw", 10)
	if err != nil {
		t.Fatalf("实例二列表失败：%v", err)
	}
	if len(list) != 1 {
		t.Fatalf("实例二该租户记录数 = %d，期望 1", len(list))
	}
	if n := sys2.L2.RawWAL.Pending(); n != 1 {
		t.Fatalf("实例二待补写条数 = %d，期望 1（WAL 没跨进程）", n)
	}
	drained, err := sys2.L2.RawWAL.Drain(ctx)
	if err != nil || len(drained) != 1 || drained[0].ID != "wal-1" {
		t.Fatalf("Drain 取回 = %v / %v，期望 wal-1", drained, err)
	}
	if n := rawCounts(t, dbPath, "t-raw")[tblRawexpWAL]; n != 0 {
		t.Fatalf("Drain 交出责任后库里残留 %d 行待补写", n)
	}
}

// TestRawExperienceStillAppendOnlyAcrossRestart 把「只增不改」钉在库路径上：
// 走 SQL 之后同 id 换内容仍必须拒（RAW-403-002），同内容重放才算幂等。
func TestRawExperienceStillAppendOnlyAcrossRestart(t *testing.T) {
	dir, dbPath := rawDB(t)
	ctx := context.Background()

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配：%v", err)
	}
	id := rawAppend(t, sys1, "t-raw", "expert-a", "obj://raw/fire-1")
	sys1.Close()

	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配：%v", err)
	}
	defer sys2.Close()

	// 同 id 换内容：必须拒。
	_, err = sys2.L2.RawArchive.Append(ctx, raw.AppendRequest{
		RecordID:   id,
		Domain:     "fire",
		Source:     raw.SourceText,
		ContentRef: "obj://raw/fire-CHANGED",
		Author:     "expert-a",
		CreatedAt:  time.Date(2026, 11, 21, 1, 0, 0, 0, time.UTC),
		TenantID:   "t-raw",
	})
	if err == nil {
		t.Fatal("同 id 换内容被放行了，只增不改在库路径上失效")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != raw.ErrImmutable.Code {
		t.Fatalf("期望 %v，实际 %v", raw.ErrImmutable.Code, err)
	}
	// 读回仍是原内容：拒绝必须是「什么都没改」，不是「改了再报错」。
	rec, err := sys2.L2.RawArchive.Get(ctx, raw.GetRequest{ID: id})
	if err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	if rec.SourceRef != "obj://raw/fire-1" {
		t.Fatalf("拒绝覆盖后内容被改了：%s", rec.SourceRef)
	}

	// **库路径自己也要拒**：上面的 Exists 挡在内存里，只有「另一个进程的
	// 内存不知道这个 id、库知道」才轮得到 0027 的写口。这里就造那个形态——
	// 一个**不 Restore** 的 memstore 直接接同一个库，它的内存是空的。
	// 写口只有 INSERT + 先读后拒，没有 upsert；拆掉这道就红。
	orphan := memstore.New(memstore.WithBacking(wireRawexpStore(sys2.storage, sys2.RDBMS)))
	dup := rec
	dup.Hash = "hash-CHANGED"
	dup.SourceRef = "obj://raw/fire-CHANGED"
	err = orphan.Append(ctx, dup)
	if err == nil {
		t.Fatal("存储层同 id 换内容被放行（写口有覆盖路径）")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != raw.ErrImmutable.Code {
		t.Fatalf("存储层期望 %v，实际 %v", raw.ErrImmutable.Code, err)
	}
}

// TestRawExperienceTenantPurgeRemovesRows 钉 C27 租户硬删：C08 两表进
// `expertise` 维度后必须按列真删，且不误删别的租户。
func TestRawExperienceTenantPurgeRemovesRows(t *testing.T) {
	dir, dbPath := rawDB(t)
	ctx := context.Background()

	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配：%v", err)
	}
	defer sys.Close()

	rawAppend(t, sys, "t-raw", "expert-a", "obj://raw/fire-1")
	rawAppend(t, sys, "t-keep", "expert-c", "obj://raw/fire-3")
	before := rawCounts(t, dbPath, "")
	if before[tblRawexpRecords] < 2 {
		t.Fatalf("铺数据失败：%v", before)
	}

	n, err := sys.purgeTenantRawexpLedgers(ctx, "t-raw")
	if err != nil {
		t.Fatalf("租户硬删失败：%v", err)
	}
	if n < 1 {
		t.Fatalf("硬删影响行数 = %d，期望 ≥1", n)
	}
	gone := rawCounts(t, dbPath, "t-raw")
	if gone[tblRawexpRecords] != 0 || gone[tblRawexpWAL] != 0 {
		t.Fatalf("目标租户仍残留行：%v", gone)
	}
	keep := rawCounts(t, dbPath, "t-keep")
	if keep[tblRawexpRecords] != 1 {
		t.Fatalf("误删了别的租户：%v", keep)
	}
}
