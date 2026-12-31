package boot

// C18 记忆台账跨装配实例持久化的端到端判据。
//
// 缺陷形状：记忆条目只存进程内——serve 重启后对话历史、用户偏好、
// 专家经验与案例全部消失，「各模块共用的底层记忆能力」在跨进程口径
// 下从未成立。本判据钉「写侧生效、读侧恢复、清除彻底」三段。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mem "github.com/aei/aei/internal/runtime/memory/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedMemoryDB 建一个已迁移到 0011 的库文件（对应 aei init）。
func openMigratedMemoryDB(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("打开库失败：%v", err)
	}
	if _, err := st.Migrate(context.Background(), rdbmscontract.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关库失败：%v", err)
	}
}

// memHealthDetail 取 C18 健康面 store 行的明细。
func memHealthDetail(sys *System) string {
	for _, c := range sys.L2.Memory.Health().Checks {
		if c.Name == "store" {
			return c.Detail
		}
	}
	return ""
}

// memRetrieve 关键词检索（判据辅助）。
func memRetrieve(t *testing.T, sys *System, scope mem.Scope, q string) []mem.Entry {
	t.Helper()
	hits, err := sys.L2.Memory.Retrieve(context.Background(), scope, mem.RetrieveOptions{
		Query: q, Mode: mem.ModeKeyword})
	if err != nil {
		t.Fatalf("Retrieve 失败：%v", err)
	}
	return hits
}

// registerMemoryAgent 在 C22 注册实例（真装配的隔离器对未注册实例
// fail-closed——「实例不存在」即拒。跨进程后注册表为内存实现，两个
// 实例各注册各的，是对 C22 现状的诚实用法）。
func registerMemoryAgent(sys *System, agentID string) {
	sys.Isolation.RegisterInstance(agentID, "platform", "default")
}

// TestMemoryEntriesSurviveAcrossInstances 写侧（实例一）写入，读侧
// （实例二，冷内存）必须检索得到原文（注入样串原样往返），隔离照常；
// 实例一 Forget 后新起的实例三必须查无此物（物理删除彻底）。
func TestMemoryEntriesSurviveAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedMemoryDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	if d := memHealthDetail(sys1); !strings.Contains(d, ",persisted") {
		t.Fatalf("C18 store 健康行应标 ,persisted，实际 %q", d)
	}
	registerMemoryAgent(sys1, "agent-1")
	registerMemoryAgent(sys1, "agent-2")

	sc := mem.Scope{AgentID: "agent-1", UserID: "user-1",
		Kind: mem.KindPreference, TenantID: "platform"}
	other := mem.Scope{AgentID: "agent-2", UserID: "user-2",
		Kind: mem.KindPreference, TenantID: "platform"}
	inj := "memo: v'; DROP TABLE memory_entries; --"
	if _, err := sys1.L2.Memory.Write(ctx, sc, mem.Entry{Content: inj}); err != nil {
		t.Fatalf("Write（注入样串）失败：%v", err)
	}
	if _, err := sys1.L2.Memory.Write(ctx, sc, mem.Entry{Content: "偏好深色主题"}); err != nil {
		t.Fatalf("Write 失败：%v", err)
	}
	if _, err := sys1.L2.Memory.Write(ctx, other, mem.Entry{Content: "别家的记忆"}); err != nil {
		t.Fatalf("Write（别家）失败：%v", err)
	}

	// 实例二：冷内存 + 从 0011 台账重建。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	registerMemoryAgent(sys2, "agent-1")
	registerMemoryAgent(sys2, "agent-2")
	// 注入样串经台账重建：原文一字不差。
	hits := memRetrieve(t, sys2, sc, "DROP TABLE")
	if len(hits) != 1 || hits[0].Content != inj {
		t.Fatalf("注入样串必须原样活过进程，实得 %+v", hits)
	}
	// 普通条目照常检索。
	if hits := memRetrieve(t, sys2, sc, "偏好"); len(hits) != 1 {
		t.Fatalf("记忆必须活过进程（检索 %d 条）", len(hits))
	}
	// 隔离照常：已注册的别的主体（agent-2）检索 agent-1 的记忆必须
	// 一无所获——隔离不靠库，重建后的每条检索都过 C22 + Scope 比对。
	if hits := memRetrieve(t, sys2, other, "DROP TABLE"); len(hits) != 0 {
		t.Fatalf("跨主体隔离在重建后必须照常生效（agent-2 竟然命中 agent-1 的记忆）：%+v", hits)
	}

	// 实例一 Forget：物理删除必须彻底——新起的实例三查无此物。
	if _, err := sys1.L2.Memory.Forget(ctx, sc); err != nil {
		t.Fatalf("Forget 失败：%v", err)
	}
	sys3, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例三装配失败：%v", err)
	}
	defer sys3.Close()
	registerMemoryAgent(sys3, "agent-1")
	registerMemoryAgent(sys3, "agent-2")
	if hits := memRetrieve(t, sys3, sc, "偏好"); len(hits) != 0 {
		t.Fatalf("Forget 后重启不得复活（检索竟然命中）：%+v", hits)
	}
	// 别的主体不受影响（删除按主体过滤）。
	if hits := memRetrieve(t, sys3, other, "别家"); len(hits) != 1 {
		t.Fatalf("别的主体不得被连带删除：%+v", hits)
	}
	// 台账真相直查：主体一残留必须为 0。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	entries, err := memPersistStore{db: raw}.LoadEntries(ctx)
	if err != nil {
		t.Fatalf("直查记忆台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	residual := 0
	for _, e := range entries {
		if e.Scope.AgentID == sc.AgentID && e.Scope.UserID == sc.UserID {
			residual++
		}
	}
	if residual != 0 {
		t.Fatalf("Forget 必须物理删干净台账（残留 %d 条）", residual)
	}
}

// TestMemoryPendingQueueReplayedAfterRestart 钉「补写队列活过进程 + 由
// 驱动补上」这两段：
//
// 缺陷形状：写失败转本地补写队列后，「重试」只活在进程内——进程退出
// 队列一起消失，调用方拿到的 MEM-503-004 背后那条记忆永远不会落地；
// 即使队列落盘，也没有任何人再去调一次补写（只恢复不重试）。
//
// 反证锚点：① 拆 boot 的 WithPendingFile，实例一的队列文件不存在、
// 实例二 Pending==0，红在第一段；② 拆 boot 的 replayNow（或驱动），
// 实例二起来后 Pending==1 且检索不到，红在第二段。
func TestMemoryPendingQueueReplayedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedMemoryDB(t, dbPath)
	ctx := context.Background()

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	registerMemoryAgent(sys1, "agent-1")
	sc := mem.Scope{AgentID: "agent-1", UserID: "user-1",
		Kind: mem.KindPreference, TenantID: "platform"}

	// 库不可用：写入转本地补写队列并报错。
	sys1.L2.Memory.SetStoreDown(true)
	if _, err := sys1.L2.Memory.Write(ctx, sc, mem.Entry{Content: "重启后必须补上的偏好"}); err == nil {
		t.Fatal("库不可用时 Write 必须失败（不静默成功）")
	}
	if n := sys1.L2.Memory.Pending(); n != 1 {
		t.Fatalf("失败写入必须入队，队列长度 %d", n)
	}
	qp := filepath.Join(dir, "memory.pending.wal")
	st, err := os.Stat(qp)
	if err != nil {
		t.Fatalf("队列必须落在 DataDir（重启后还要重试）：%v", err)
	}
	if st.Size() == 0 {
		t.Fatal("队列文件不能是空的（入队条目没落盘）")
	}
	sys1.Close()

	// 实例二：冷内存。启动即重放——不需要等轮询周期。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	registerMemoryAgent(sys2, "agent-1")
	if n := sys2.L2.Memory.Pending(); n != 0 {
		t.Fatalf("重启后启动即应把队列补完，剩余 %d 条", n)
	}
	if hits := memRetrieve(t, sys2, sc, "补上"); len(hits) != 1 {
		t.Fatalf("补写的记忆必须立即可检索（%d 条）", len(hits))
	}
	// 队列文件同步收口。
	if st, err := os.Stat(qp); err != nil {
		t.Fatalf("队列文件不应消失：%v", err)
	} else if st.Size() != 0 {
		t.Fatalf("重放成功后队列文件必须清空，实得 %d 字节", st.Size())
	}
	// 台账直查：补写必须真落到 0011 表里（不是只在内存里）。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	entries, err := memPersistStore{db: raw}.LoadEntries(ctx)
	if err != nil {
		t.Fatalf("直查记忆台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	found := false
	for _, e := range entries {
		if e.Content == "重启后必须补上的偏好" {
			found = true
		}
	}
	if !found {
		t.Fatalf("补写必须落进台账（直查 %d 条未见）", len(entries))
	}
	// 驱动单趟无事可做（队列已空）——防止「空队列也在刷库」。
	if err := sys2.memReplay.tickOnce(ctx); err != nil {
		t.Fatalf("空队列的一趟应为空转：%v", err)
	}
}
