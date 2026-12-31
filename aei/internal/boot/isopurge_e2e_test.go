package boot

import (
	"context"
	"path/filepath"
	"testing"

	mem "github.com/aei/aei/internal/runtime/memory/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// TestIsolationPurgeDrivesRealHooksEndToEnd 驱动真实钩子的端到端
//
// 既有判据的层次：组件层 TestPurgeKeepsPendingList 注入 return 7 替身
// （真钩子语义没被驱动——替身接过的动作等于没测，教训 3）；boot 层
// wirePurgeHooks 已把 memory 类接到真 C18 PurgeAgent，但一直没有一条
// 判据驱动它。本判据补最后一环：真 C22 Purge → 真钩子 → 真 C18
// 先库后内存真删 → 回读为空、对照实例原样——DeletedCounts 不是钩子
// 自说自话，是库里的行真没了。
//
// 五类「诚实 0」与六类盘定口径（wirePurgeHooks 注释）一并钉住：
// connection / credential / document / expertise / decision_chain
// 按维度语义不删（0 是诚实或语义性结论，不是漏删）。
//
// 反证锚点：把 isolationlocal.SetPurgeHook 拆回 nil（默认 fail-loud），
// 本用例红在 Purge 直接报错（ISO-503-005）；把钩子的 memory 分支拆回
// 恒 0，红在计数 0 与库里行残留（真删没发生）。
func TestIsolationPurgeDrivesRealHooksEndToEnd(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath) // 全量迁移（含 0011 记忆台账）
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配：%v", err)
	}
	defer sys.Close()
	ctx := context.Background()

	// 铺真数据：两台实例各写记忆（经真 C18 写入，先库后内存）。
	scopeA := mem.Scope{AgentID: "ag-purge-a", UserID: "u-1", Kind: mem.KindPreference, TenantID: "t-1"}
	scopeB := mem.Scope{AgentID: "ag-purge-b", UserID: "u-1", Kind: mem.KindPreference, TenantID: "t-1"}
	write := func(scope mem.Scope, content string) {
		t.Helper()
		if _, err := sys.L2.Memory.Write(ctx, scope, mem.Entry{Content: content}); err != nil {
			t.Fatalf("写记忆（%s）：%v", scope.AgentID, err)
		}
	}
	write(scopeA, "甲方偏好：夜间批处理")
	write(scopeA, "甲方偏好：失败重跑三次")
	write(scopeB, "对照：乙实例的一条记忆")

	sys.Isolation.RegisterInstance("ag-purge-a", "t-1", "")
	sys.Isolation.RegisterInstance("ag-purge-b", "t-1", "")

	res, err := sys.Isolation.Purge(ctx, "ag-purge-a")
	if err != nil {
		t.Fatalf("真钩子清理应成功（boot 装配已注入真实现）：%v", err)
	}
	if res.DeletedCounts["memory"] != 2 {
		t.Fatalf("memory 计数应为真删的 2 条，实得 %#v", res.DeletedCounts)
	}
	if len(res.DeletedCounts) != 6 {
		t.Fatalf("六类各有真实计数，实得 %#v", res.DeletedCounts)
	}
	for _, kind := range []string{"document", "expertise", "connection", "credential", "decision_chain"} {
		if res.DeletedCounts[kind] != 0 {
			t.Fatalf("%s 按维度语义不删（诚实 0），实得 %#v", kind, res.DeletedCounts)
		}
	}

	// 回读：purged 实例空、对照实例原样（经真 C18 检索面，索引也真清了）。
	got, err := sys.L2.Memory.Retrieve(ctx, scopeA, mem.RetrieveOptions{Query: "偏好", Mode: mem.ModeKeyword})
	if err != nil {
		t.Fatalf("回读 purged 实例：%v", err)
	}
	if len(got) != 0 {
		t.Fatalf("真删后回读必须为空，实得 %d 条", len(got))
	}
	gotB, err := sys.L2.Memory.Retrieve(ctx, scopeB, mem.RetrieveOptions{Query: "对照", Mode: mem.ModeKeyword})
	if err != nil || len(gotB) != 1 {
		t.Fatalf("对照实例必须原样：%d %v", len(gotB), err)
	}

	// 真存储直证：库里的行真没了（检索面可能经过内存，这里直接数行——
	// 与 purgetenant_test 同款：测试自开一个连接到同一个 SQLite 文件）。
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开测试连接：%v", err)
	}
	defer st.Close()
	count := func(agent string) int {
		t.Helper()
		rows, err := st.DB().Query(`SELECT COUNT(*) FROM memory_entries WHERE agent_id = ?`, agent)
		if err != nil {
			t.Fatalf("查行：%v", err)
		}
		defer rows.Close()
		n := -1
		if rows.Next() {
			if err := rows.Scan(&n); err != nil {
				t.Fatalf("扫描：%v", err)
			}
		}
		return n
	}
	if n := count("ag-purge-a"); n != 0 {
		t.Fatalf("真删后库里该实例记忆行必须清零，实际 %d", n)
	}
	if n := count("ag-purge-b"); n != 1 {
		t.Fatalf("对照实例的行必须原样保留，实际 %d", n)
	}
}
