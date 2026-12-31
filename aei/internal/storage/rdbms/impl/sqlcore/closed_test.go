package sqlcore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aei/aei/internal/platform/errors"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

// TestSQLBackendDownPaths 覆盖后端不可用时的各条错误分支。
//
// 契约语义：存储不可用时一律报 RDS-503-004 并记录最近错误，
// 绝不返回"看起来成功"的空结果——每条路径都必须显式失败。
func TestSQLBackendDownPaths(t *testing.T) {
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
	// 关闭底层连接池，模拟后端不可用。
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}

	// ① 事务：开启事务即失败。
	if _, err := s.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{{
		Kind: rdbms.OpInsert, Table: "a", Values: map[string]any{"id": "1"}}}, SkipTenantCheck: true}); err == nil {
		t.Fatal("后端不可用时事务应失败")
	} else if ae, ok := errors.As(err); !ok || ae.Code != rdbms.ErrUnavailable.Code {
		t.Fatalf("应报 RDS-503-004，实际 %v", err)
	}
	// ② 查询：后端不可用。
	if _, err := s.Query(ctx, rdbms.QueryRequest{Statement: "SELECT 1"}); err == nil {
		t.Fatal("后端不可用时查询应失败")
	}
	// ③ 迁移：建迁移表即失败。
	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err == nil {
		t.Fatal("后端不可用时迁移应失败")
	}
	// ④ 回滚：读当前版本即失败。
	if _, err := s.Rollback(ctx, "0000"); err == nil {
		t.Fatal("后端不可用时回滚应失败")
	}
	// ⑤ 备份：列举表即失败。
	if _, err := s.Backup(ctx); err == nil {
		t.Fatal("后端不可用时备份应失败")
	}
	// ⑥ 恢复：快照合法但写不进去。
	if err := s.Restore(ctx, rdbms.Snapshot{Kind: "logical", Data: []byte(`{"a":[]}`)}); err == nil {
		t.Fatal("后端不可用时恢复应失败")
	}
	if s.LastError() == "" {
		t.Fatal("应记录最近一次失败原因")
	}
}

// TestSQLMigratePartialTarget 覆盖迁移/回滚的"只推进到目标版本"与"只回退到目标版本"分支。
func TestSQLMigratePartialTarget(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0001_a.up.sql", "CREATE TABLE a (id TEXT);")
	write("0001_a.down.sql", "DROP TABLE a;")
	write("0002_b.up.sql", "CREATE TABLE b (id TEXT);")
	write("0002_b.down.sql", "DROP TABLE b;")
	write("0003_c.up.sql", "CREATE TABLE c (id TEXT);")
	write("0003_c.down.sql", "DROP TABLE c;")

	// ① 只推进到 0002：0003 不得被应用。
	mig, err := s.Migrate(ctx, rdbms.MigrateRequest{TargetVersion: "0002"})
	if err != nil || len(mig.AppliedSteps) != 2 {
		t.Fatalf("部分迁移异常：%#v err=%v", mig, err)
	}
	if v, err := s.currentVersion(ctx); err != nil || v != "0002" {
		t.Fatalf("当前版本应为 0002，实际 %q err=%v", v, err)
	}
	// ② 只回退到 0001：只回滚 0002，0001 保留。
	done, err := s.Rollback(ctx, "0001")
	if err != nil || len(done) != 1 || done[0] != "0002 b" {
		t.Fatalf("部分回滚异常：%#v err=%v", done, err)
	}
	if v, err := s.currentVersion(ctx); err != nil || v != "0001" {
		t.Fatalf("回滚后当前版本应为 0001，实际 %q err=%v", v, err)
	}
	// ③ 目标版本等于当前版本：无动作。
	done, err = s.Rollback(ctx, "0001")
	if err != nil || len(done) != 0 {
		t.Fatalf("目标等于当前不应有动作：%#v err=%v", done, err)
	}
	// ④ 回滚到 0000：清空全部。
	done, err = s.Rollback(ctx, "0000")
	if err != nil || len(done) != 1 {
		t.Fatalf("全量回滚异常：%#v err=%v", done, err)
	}
	if v, err := s.currentVersion(ctx); err != nil || v != "" {
		t.Fatalf("全量回滚后应无版本，实际 %q err=%v", v, err)
	}
	// ⑤ 回滚脚本引用必须指向 .down.sql。
	mig, err = s.Migrate(ctx, rdbms.MigrateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if mig.RollbackScriptRef == "" || !strings.HasSuffix(mig.RollbackScriptRef, ".down.sql") {
		t.Fatalf("回滚脚本引用异常：%q", mig.RollbackScriptRef)
	}
}

// TestSQLMigrateTableFailure 覆盖 ensureMigrationTable 失败路径。
func TestSQLMigrateTableFailure(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	// 先建一个同名但结构不兼容的表，使 CREATE TABLE IF NOT EXISTS 之后的写入走异常路径。
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE schema_migrations (version TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "0001_a.up.sql"), []byte("CREATE TABLE a (id TEXT);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0001_a.down.sql"), []byte("DROP TABLE a;"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 缺列的迁移表会让 applyStep 的 INSERT 失败——必须报错而非静默跳过。
	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err == nil {
		t.Fatal("迁移表结构不兼容应报错")
	}
}

// TestSQLRollbackDeleteFailure 覆盖 Rollback 删除迁移记录失败：已完成的步骤要返回。
func TestSQLRollbackDeleteFailure(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0001_a.up.sql", "CREATE TABLE a (id TEXT);")
	write("0001_a.down.sql", "DROP TABLE a;")
	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	// 删掉记录表再回滚：DELETE 会失败，必须报错而不是假装成功。
	if _, err := s.db.ExecContext(ctx, "DROP TABLE schema_migrations"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rollback(ctx, "0000"); err == nil {
		t.Fatal("删除迁移记录失败应报错")
	}
}
