package boot

// C21 审计台账跨装配实例持久化的端到端判据。
//
// 缺陷形状：审计事件只存进程内——serve 重启后台账清零，
// 「可审计、可追责」从未跨进程成立。与 configstore_test 同一条纪律：
// 同一个库文件装配两个 System 实例替代「两个进程」；库由真迁移脚本建出。
// 另有一条的分界判据：带 SQL 注入样串的值必须原样存取
// （写入零拼接，语句里永远没有用户值）。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
	"github.com/aei/aei/internal/platform/health"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedAuditDB 建一个已迁移的库文件（对应 aei init 的那次迁移）。
func openMigratedAuditDB(t *testing.T, dbPath string) {
	t.Helper()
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

// TestAuditSurvivesAcrossInstances 写侧（实例一）Emit 事件，读侧（实例二，
// 冷内存）Search 必须查到——台账活过进程是本修复的全部意义。
// 带注入样串：值里出现引号、分号、DROP 语句也必须原样存取。
func TestAuditSurvivesAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedAuditDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	// 健康面必须把持久化状态说出来（memory-only 是「配了没生效」的形状）。
	detail := ""
	for _, c := range sys1.Audit.Health().Checks {
		if c.Name == "store" {
			detail = c.Detail
		}
	}
	if detail != "persisted" {
		t.Fatalf("C21 store 健康行应标 persisted，实际 %q", detail)
	}

	injObj := "cfg:1'; DROP TABLE audit_events; --"
	if err := sys1.Audit.Emit(ctx, audit.Event{
		Ts:       time.Date(2026, 11, 15, 1, 2, 3, 0, time.UTC),
		Actor:    "ops-9",
		Action:   "config.publish",
		Object:   injObj,
		Result:   audit.ResultSuccess,
		TenantID: "t-audit",
		Reason:   "跨实例判据",
		Details:  map[string]any{"k": "v'; --"},
	}); err != nil {
		t.Fatalf("Emit 失败：%v", err)
	}

	// 实例二：冷内存，Search 的真相只在库里。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	res, err := sys2.Audit.Search(ctx, audit.SearchQuery{TenantID: "t-audit"})
	if err != nil {
		t.Fatalf("跨实例 Search 失败：%v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("台账必须活过进程：应查到 1 条，实得 %d", len(res.Items))
	}
	got := res.Items[0]
	if got.Object != injObj {
		t.Fatalf("注入样串必须原样存取，实得 %q", got.Object)
	}
	if got.Details["k"] != "v'; --" {
		t.Fatalf("details 必须原样存取，实得 %v", got.Details)
	}
	if got.Actor != "ops-9" || got.Action != "config.publish" || got.Result != audit.ResultSuccess {
		t.Fatalf("字段往返失真：%+v", got)
	}
	if !got.Ts.Equal(time.Date(2026, 11, 15, 1, 2, 3, 0, time.UTC)) {
		t.Fatalf("时间戳往返失真：%s", got.Ts)
	}

	// 表还在（注入串没有被执行过）：再发一条照常入库。
	if err := sys2.Audit.Emit(ctx, audit.Event{
		Ts: time.Now().UTC(), Actor: "ops-10", Action: "config.rollback",
		Object: "cfg:2", Result: audit.ResultSuccess, TenantID: "t-audit",
	}); err != nil {
		t.Fatalf("注入样串之后台账必须还能写：%v", err)
	}
}

// TestAuditQueryFiltersCursorAndLimits 过滤、limit 收敛、cursor 翻页、
// 时间倒序——库侧 Query 的检索语义与内存版必须一致。
func TestAuditQueryFiltersCursorAndLimits(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedAuditDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer sys1.Close()

	base := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		if err := sys1.Audit.Emit(ctx, audit.Event{
			Ts:       base.Add(time.Duration(i) * time.Second),
			Actor:    "ops-1",
			Action:   audit.Action("config.publish"),
			Object:   strings.Join([]string{"cfg:", itoaAudit(i)}, ""),
			Result:   audit.ResultSuccess,
			TenantID: "t-page",
		}); err != nil {
			t.Fatalf("Emit#%d 失败：%v", i, err)
		}
		// 另一租户的事件：tenant 过滤必须拦得住。
		if err := sys1.Audit.Emit(ctx, audit.Event{
			Ts: base.Add(time.Duration(i) * time.Second), Actor: "ops-2",
			Action: audit.Action("agent.retire"), Object: "agent-x", Result: audit.ResultDenied, TenantID: "t-other",
		}); err != nil {
			t.Fatalf("Emit other#%d 失败：%v", i, err)
		}
	}

	// 租户过滤 + limit 收敛：只回本租户、只回 limit 条。
	p1, err := sys1.Audit.Search(ctx, audit.SearchQuery{TenantID: "t-page", Limit: 2})
	if err != nil || len(p1.Items) != 2 {
		t.Fatalf("过滤+limit 应回 2 条：%v %d", err, len(p1.Items))
	}
	if p1.Items[0].Ts.Before(p1.Items[1].Ts) {
		t.Fatal("检索必须时间倒序")
	}
	for _, e := range p1.Items {
		if e.TenantID != "t-page" {
			t.Fatalf("租户过滤泄漏：%+v", e)
		}
	}
	if p1.NextCursor == "" {
		t.Fatal("满页必须给下一页 cursor")
	}

	// cursor 翻页：第二页接第一页末尾、不重不漏。
	p2, err := sys1.Audit.Search(ctx, audit.SearchQuery{TenantID: "t-page", Limit: 2, Cursor: p1.NextCursor})
	if err != nil || len(p2.Items) != 2 {
		t.Fatalf("第二页应回 2 条：%v %d", err, len(p2.Items))
	}
	for _, e := range p1.Items {
		for _, f := range p2.Items {
			if e.ID == f.ID {
				t.Fatal("翻页不得重复")
			}
		}
	}
	// 第三页只剩 1 条且不再给 cursor（不满页不给）。
	p3, err := sys1.Audit.Search(ctx, audit.SearchQuery{TenantID: "t-page", Limit: 2, Cursor: p2.NextCursor})
	if err != nil || len(p3.Items) != 1 {
		t.Fatalf("第三页应回 1 条：%v %d", err, len(p3.Items))
	}
	if p3.NextCursor != "" {
		t.Fatal("不满页不得给下一页 cursor")
	}
}

// TestAuditWALReplayedIntoLedgerOnBoot 启动侧补写：上个进程库故障时
// 落进 WAL 的事件，本进程装配时必须被 Recover 补写进台账（查得到）。
func TestAuditWALReplayedIntoLedgerOnBoot(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedAuditDB(t, dbPath)

	// 预置上个进程留下的 WAL：两条合法事件 + 一条解析不了的行。
	pending := []audit.Event{
		{ID: "wal-1", Ts: time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC),
			Actor: "ops-7", Action: "config.publish", Object: "cfg:wal-1",
			Result: audit.ResultSuccess, TenantID: "t-recover"},
		{ID: "wal-2", Ts: time.Date(2026, 11, 14, 9, 0, 1, 0, time.UTC),
			Actor: "ops-7", Action: "config.rollback", Object: "cfg:wal-2",
			Result: audit.ResultSuccess, TenantID: "t-recover"},
	}
	var b strings.Builder
	for _, ev := range pending {
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	b.WriteString("not-json{{\n")
	walPath := filepath.Join(dir, "audit.wal")
	if err := os.WriteFile(walPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer sys.Close()

	ctx := context.Background()
	res, err := sys.Audit.Search(ctx, audit.SearchQuery{TenantID: "t-recover"})
	if err != nil {
		t.Fatalf("Search 失败：%v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("WAL 里两条事件必须补写进台账，实得 %d", len(res.Items))
	}
	// 解析不了的行必须留在 WAL 等人工介入（绝不丢弃）。
	rest, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rest), "not-json{{") {
		t.Fatalf("解析不了的行必须留在 WAL：%q", string(rest))
	}
	if strings.Contains(string(rest), "wal-1") {
		t.Fatalf("补写成功的行不得残留在 WAL：%q", string(rest))
	}
	// 库降级必须点名（还有一行没补进去）。
	found := false
	for _, c := range sys.Audit.Health().Checks {
		if c.Name == "buffer" && c.Status == health.Degraded {
			found = strings.Contains(c.Detail, "WAL")
		}
	}
	if !found {
		t.Fatal("WAL 仍有待补写内容时健康态必须点名降级")
	}
}

func itoaAudit(i int) string {
	return strconv.Itoa(i)
}
