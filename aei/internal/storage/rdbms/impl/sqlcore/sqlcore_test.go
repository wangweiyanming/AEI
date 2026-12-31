package sqlcore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

// openMem 打开一个共享内存 SQLite，供本包用例使用。
func openMem(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("打开失败：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db, SQLite)
}

func TestSQLValidation(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)

	if _, err := s.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{}}); err == nil {
		t.Fatal("空事务应报错")
	}
	bad := []rdbms.TxRequest{
		{Ops: []rdbms.Op{{Kind: rdbms.OpInsert}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpInsert, Table: "t;drop"}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpInsert, Table: "t"}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpUpdate, Table: "t", Values: map[string]any{"a": 1}}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpDelete, Table: "t"}}},
		{Ops: []rdbms.Op{{Kind: "weird", Table: "t"}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpInsert, Table: "t", Values: map[string]any{"a;": 1}}}},
		{Ops: []rdbms.Op{{Kind: rdbms.OpUpdate, Table: "t", Values: map[string]any{"a": 1}, Where: map[string]any{"b;": 1}}}},
	}
	for i, req := range bad {
		req.SkipTenantCheck = true
		if _, err := s.Tx(ctx, req); err == nil {
			t.Fatalf("第 %d 个非法事务应被拦截", i)
		} else if e, ok := aerrors.As(err); !ok || e.Code != rdbms.ErrBadStatement.Code {
			t.Fatalf("第 %d 个应报 RDS-400-001，实际 %v", i, err)
		}
	}
	if _, err := s.Query(ctx, rdbms.QueryRequest{}); err == nil {
		t.Fatal("空查询应报错")
	}
	if _, err := s.Query(ctx, rdbms.QueryRequest{Statement: "DROP TABLE t"}); err == nil {
		t.Fatal("Query 不应放行写语句")
	}
	// 非法标识符。
	if validIdent("1abc") || validIdent("") || validIdent("a-b") {
		t.Fatal("validIdent 判定错误")
	}
	if !validIdent("a_1") {
		t.Fatal("validIdent 判定错误")
	}
	// 系统表白名单。
	if !isSystemTable("schema_migrations") || isSystemTable("tenants") {
		t.Fatal("isSystemTable 判定错误")
	}
	// 字节切片归一化。
	if v := normalizeValue([]byte("x")); v != "x" {
		t.Fatalf("normalizeValue 异常：%v", v)
	}
	if s.Dialect() != "sqlite" {
		t.Fatal("方言名错误")
	}
}

func TestSQLUpsertAllConflictKeys(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE kv (k TEXT, v TEXT, PRIMARY KEY (k, v))"); err != nil {
		t.Fatal(err)
	}
	// 全部列都是冲突键 → 退化语句必须仍然合法。
	_, err := s.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{{
		Kind: rdbms.OpUpsert, Table: "kv",
		Values: map[string]any{"k": "a", "v": "1"}, ConflictKeys: []string{"k", "v"},
	}}, SkipTenantCheck: true})
	if err != nil {
		t.Fatalf("全冲突键 upsert 失败：%v", err)
	}
	rows, _ := s.Query(ctx, rdbms.QueryRequest{Statement: "SELECT v FROM kv", Limit: 10})
	if len(rows.Rows) != 1 || rows.Rows[0]["v"] != "1" {
		t.Fatalf("结果异常：%#v", rows.Rows)
	}
}

func TestSQLMigrateAndBackup(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "0001_a.up.sql"), []byte("CREATE TABLE a (id TEXT);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0001_a.down.sql"), []byte("DROP TABLE a;"), 0o644); err != nil {
		t.Fatal(err)
	}
	// DryRun 不落库。
	mig, err := s.Migrate(ctx, rdbms.MigrateRequest{DryRun: true})
	// DryRun 只列出将要执行的步骤，不推进版本号。
	if err != nil || len(mig.AppliedSteps) != 1 || mig.To != mig.From {
		t.Fatalf("DryRun 结果异常：%#v err=%v", mig, err)
	}
	if mig.RollbackScriptRef == "" {
		t.Fatal("必须给出回滚脚本引用")
	}
	// 真实执行。
	mig, err = s.Migrate(ctx, rdbms.MigrateRequest{})
	if err != nil || len(mig.AppliedSteps) != 1 {
		t.Fatalf("迁移失败：%#v err=%v", mig, err)
	}
	// 再次迁移应无增量。
	again, err := s.Migrate(ctx, rdbms.MigrateRequest{})
	if err != nil || len(again.AppliedSteps) != 0 {
		t.Fatalf("重复迁移不应有增量：%#v", again)
	}
	// 回滚。
	done, err := s.Rollback(ctx, "")
	if err != nil || len(done) != 1 {
		t.Fatalf("回滚失败：%#v err=%v", done, err)
	}
	// 空迁移目录 + 空库（回滚之后版本号已清零）**必须失败**。
	//
	// 这条以前断言的是「不应失败」，也就是把「迁移脚本一个都没找到」
	// 当成了「已经是最新版本」。两者对使用者的含义完全相反：前者是装坏了，
	// 后者是装好了。一键安装的现实形态是「交付包漏拷 migrations/」，
	// 一旦报成功，买单的是第一次写数据的人。
	empty := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", empty)
	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err == nil {
		t.Fatal("空迁移目录 + 空库必须报错，不能报成功")
	}
	// 已有版本号的库不受影响：问一个迁移过的库「要不要再迁」，无增量是正常结果。
	s2 := openMem(t)
	dir2 := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir2)
	if err := os.WriteFile(filepath.Join(dir2, "0001_b.up.sql"), []byte("CREATE TABLE b (id TEXT);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "0001_b.down.sql"), []byte("DROP TABLE b;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Migrate(ctx, rdbms.MigrateRequest{}); err != nil {
		t.Fatalf("首次迁移失败：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", t.TempDir())
	if _, err := s2.Migrate(ctx, rdbms.MigrateRequest{}); err != nil {
		t.Fatalf("已有版本时无增量不应失败：%v", err)
	}
}

func TestSQLBackupRestoreErrors(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE t (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Backup(ctx)
	if err != nil {
		t.Fatalf("备份失败：%v", err)
	}
	// 非逻辑快照不支持恢复。
	if err := s.Restore(ctx, rdbms.Snapshot{Kind: "physical"}); err == nil {
		t.Fatal("物理快照应拒绝恢复")
	}
	// 非法快照数据。
	if err := s.Restore(ctx, rdbms.Snapshot{Kind: "logical", Data: []byte("{")}); err == nil {
		t.Fatal("非法快照应报错")
	}
	if err := s.Restore(ctx, snap); err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	// 健康检查与最近错误。
	rep := s.Health()
	if rep.Component != "C23" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	// 连接不可用时健康态应为 down。
	_ = s.db.Close()
	if rep := s.Health(); rep.Status != "down" {
		t.Fatalf("连接关闭后应为 down，实际 %s", rep.Status)
	}
	if s.LastError() == "" {
		t.Fatal("应记录最近一次失败原因")
	}
}

var (
	errLocked    = errors.New("database is locked")
	errSerialize = errors.New("could not serialize access due to concurrent update")
)

func TestSQLBuildWriteAndHelpers(t *testing.T) {
	// 参数化语句：值绝不拼接进 SQL 文本。
	stmt, args, err := buildWrite(rdbms.Op{Kind: rdbms.OpUpdate, Table: "t",
		Values: map[string]any{"b": "v"}, Where: map[string]any{"a": "k"}}, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stmt, "$1") || !strings.Contains(stmt, "$2") {
		t.Fatalf("PostgreSQL 占位符错误：%s", stmt)
	}
	if strings.Contains(stmt, "v") && !strings.Contains(stmt, "\"") {
		t.Fatalf("值不应出现在语句中：%s", stmt)
	}
	if len(args) != 2 {
		t.Fatalf("参数数量错误：%v", args)
	}
	// 未知类型。
	if _, _, err := buildWrite(rdbms.Op{Kind: "x", Table: "t"}, SQLite); err == nil {
		t.Fatal("未知操作应报错")
	}
	// 事务冲突识别：SQLite 认 locked/busy，PostgreSQL 认 serialization_failure。
	if !SQLite.SerialFailure(errLocked) || SQLite.SerialFailure(nil) {
		t.Fatal("SQLite 串行失败判定错误")
	}
	if !Postgres.SerialFailure(errSerialize) {
		t.Fatal("PostgreSQL 串行失败判定错误")
	}
	if !strings.Contains(Postgres.Name, "postgres") {
		t.Fatal("方言名错误")
	}
	if _, err := json.Marshal(Step{Version: "0001", Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if after("0002", "0001") != true || after("0001", "0001") != false {
		t.Fatal("版本比较错误")
	}
	if v, n := splitBase("0001_init"); v != "0001" || n != "init" {
		t.Fatal("迁移名解析错误")
	}
	if v, n := splitBase("onlyname"); v != "onlyname" || n != "onlyname" {
		t.Fatal("无下划线迁移名解析错误")
	}
}
