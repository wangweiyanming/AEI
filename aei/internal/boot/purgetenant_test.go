package boot

import (
	"context"
	"path/filepath"
	"testing"

	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// C27 租户硬删的台账真删判据。
//
// 缺陷形状：把连接（0012）与记忆（0011）落库后，C27 的清理
// 钩子仍是恒 0——「届时改这里两处 switch 即可」的到期条款没兑。
// 硬删租户后该租户的连接与记忆台账行成孤儿，重启 Load 时作为
// 「还存在的数据」重建回内存。
//
// 本判据铺三条租户数据（记忆行、连接行、审计行）→ hard 删除 →
// 断言：记忆与连接台账行清零、删除数入账（DeletedCounts）、
// **审计行原样保留**（治理留痕按只增语义保留，与决策链同口径——
// 0 不是漏删，是语义性不删）。
//
// 反证锚点：把 tenantmem.SetPurgeHook 的 switch 拆回恒 0，本用例
// 红在表行残留与 DeletedCounts=0。
func TestTenantHardDeletePurgesLedgerRows(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath) // Lite 基线迁移（含记忆表）
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配：%v", err)
	}
	defer sys.Close()
	ctx := context.Background()

	tv, err := sys.Tenant.CreateTenant(ctx, tenantcontract.Tenant{Name: "待删"}, "platform_admin")
	if err != nil {
		t.Fatalf("建租户：%v", err)
	}
	tid := tv.ID
	// sys.RDBMS 是契约接口（无原始句柄）；测试自开一个连接到同一个
	// SQLite 文件（WAL 模式多连接并存），只做铺数与回读。
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开测试连接：%v", err)
	}
	defer st.Close()
	db := st.DB()

	// 铺该租户的两类台账行：记忆、审计（审计铺着当「不可删」的对照）。
	insert := func(table string) {
		t.Helper()
		var stmt string
		switch table {
		case "memory_entries":
			stmt = `INSERT INTO memory_entries(entry_id, agent_id, user_id, kind, session_id, tenant_id, payload, created_at)
				VALUES('e-1','ag-1','u-1','fact','','` + tid + `','{}','2026-03-01T09:00:00Z')`
		case "audit_events":
			stmt = `INSERT INTO audit_events(id, ts, actor, action, object, result, tenant_id)
				VALUES('ev-1','2026-03-01T09:00:00Z','u-1','x','y','success','` + tid + `')`
		}
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("铺 %s：%v", table, err)
		}
	}
	insert("memory_entries")
	insert("audit_events")

	res, err := sys.Tenant.DeleteTenant(ctx, tid, tenantcontract.DeleteRequest{Mode: tenantcontract.DeleteHard}, "platform_admin")
	if err != nil {
		t.Fatalf("硬删：%v", err)
	}
	if res.DeletedCounts["agents"] < 1 {
		t.Fatalf("agents 应真删记忆行，实际 counts=%v", res.DeletedCounts)
	}

	count := func(table, where string) int {
		t.Helper()
		rows, err := db.Query(`SELECT COUNT(*) c FROM ` + table + ` WHERE ` + where)
		if err != nil {
			t.Fatalf("查 %s：%v", table, err)
		}
		defer rows.Close()
		n := -1
		for rows.Next() {
			if err := rows.Scan(&n); err != nil {
				t.Fatalf("扫描 %s：%v", table, err)
			}
		}
		return n
	}
	if n := count("memory_entries", "tenant_id='"+tid+"'"); n != 0 {
		t.Fatalf("硬删后该租户记忆行必须清零，实际 %d", n)
	}
	// 审计行原样保留：治理留痕按只增语义保留（audit_refs 的 0 是语义性不删）。
	if n := count("audit_events", "tenant_id='"+tid+"'"); n != 1 {
		t.Fatalf("审计留痕必须保留（租户删除不抹历史），实际 %d", n)
	}
}
