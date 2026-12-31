package sqlcore

import (
	"context"
	"database/sql"
	stderrors "errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

// TestStoreOptionAndAccessors 覆盖装配选项与访问器：WithRegistry / DB / Step.String / MigrationsDir。
func TestStoreOptionAndAccessors(t *testing.T) {
	s := openMem(t)
	reg := metrics.NewMem()
	s2 := New(s.DB(), SQLite, WithRegistry(reg))
	if s2.DB() == nil {
		t.Fatal("DB() 应暴露底层句柄")
	}
	if s2.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	if got := metrics.Name("rdbms", "query_total"); got != "aei_rdbms_query_total" {
		t.Fatalf("指标命名错误：%s", got)
	}
	if st := (Step{Version: "0001", Name: "init"}); st.String() != "0001_init" {
		t.Fatalf("Step.String 异常：%s", st.String())
	}
	// 未设置环境变量、且可执行文件与当前目录都没有迁移脚本时，退回开发态默认值。
	// 注意这条断言成立的前提是进程旁边确实没有 migrations/——打包后的布局
	// 会命中可执行文件相邻的候选（见 TestMigrationCandidates）。
	t.Setenv("AEI_MIGRATIONS_DIR", "")
	if MigrationsDir() != filepath.Join("migrations", "sqlite") {
		t.Fatalf("默认迁移目录错误：%s", MigrationsDir())
	}
	t.Setenv("AEI_MIGRATIONS_DIR", "/tmp/x")
	if MigrationsDir() != "/tmp/x" {
		t.Fatalf("环境变量未生效：%s", MigrationsDir())
	}
}

// TestMigrationCandidates 覆盖迁移目录的解析链。
//
// 为什么要测这个：安装器是「一键装」的入口，用户会在任意目录下敲
// `aei init`。迁移目录若只按当前目录找，找错地方时 `LoadMigrations`
// 只返回空列表且不报错——安装报成功、库里没有业务表。
func TestMigrationCandidates(t *testing.T) {
	cands := migrationCandidates("sqlite")
	// 末位必须是开发态的当前目录相对路径：三条可执行文件相邻候选之后才轮到它。
	if len(cands) < 1 {
		t.Fatal("候选列表不能为空")
	}
	last := cands[len(cands)-1]
	if last != filepath.Join("migrations", "sqlite") {
		t.Fatalf("末位候选应为开发态相对路径，实际：%s", last)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if len(cands) != 4 {
			t.Fatalf("可执行文件可得时应有 4 个候选，实际 %d：%v", len(cands), cands)
		}
		want := []string{
			filepath.Join(dir, "migrations", "sqlite"),
			filepath.Join(dir, "..", "migrations", "sqlite"),
			filepath.Join(dir, "..", "share", "aei", "migrations", "sqlite"),
		}
		for i, w := range want {
			if cands[i] != w {
				t.Fatalf("候选 %d 应为 %s，实际 %s", i, w, cands[i])
			}
		}
	}

	// hasMigrations：有 *.up.sql 才算，空目录与不存在的目录都不算。
	if hasMigrations(t.TempDir()) {
		t.Fatal("空目录不应被判为有迁移脚本")
	}
	if hasMigrations(filepath.Join(t.TempDir(), "not-exist")) {
		t.Fatal("不存在的目录不应被判为有迁移脚本")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_x.down.sql"), []byte("DROP TABLE x;"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hasMigrations(dir) {
		t.Fatal("只有回滚脚本不应被判为有迁移脚本")
	}
	if err := os.WriteFile(filepath.Join(dir, "0001_x.up.sql"), []byte("CREATE TABLE x (id TEXT);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasMigrations(dir) {
		t.Fatal("有成对脚本时应判为有迁移脚本")
	}
}

// TestWrapErrorClassification 覆盖 wrap 的五条分支：无记录 / 表不存在 /
// 串行冲突 / 超时 / 兜底。
func TestWrapErrorClassification(t *testing.T) {
	s := openMem(t)

	e := s.wrap(sql.ErrNoRows)
	if ae, ok := errors.As(e); !ok || ae.Code != rdbms.ErrNotFound.Code {
		t.Fatalf("sql.ErrNoRows 应映射为 RDS-404-003，实际 %v", e)
	}
	// 表不存在（42P01 / no such table）不再落 503 兜底——那是「库坏了」
	// 的码，调用方拿它区分「全新库」与「库坏了」，分错就是吞错。
	e = s.wrap(stderrors.New("no such table: schema_migrations"))
	if ae, ok := errors.As(e); !ok || ae.Code != rdbms.ErrNotFound.Code {
		t.Fatalf("表不存在应映射为 RDS-404-003，实际 %v", e)
	}
	// 串行冲突按方言识别：SQLite 认 locked/busy，PostgreSQL 认 serialization_failure。
	e = s.wrap(errLocked)
	if ae, ok := errors.As(e); !ok || ae.Code != rdbms.ErrConflict.Code {
		t.Fatalf("串行冲突应映射为 RDS-409-002，实际 %v", e)
	}
	e = s.wrap(context.DeadlineExceeded)
	if ae, ok := errors.As(e); !ok || ae.Code != rdbms.ErrUnavailable.Code {
		t.Fatalf("超时应映射为 RDS-503-004，实际 %v", e)
	}
	e = s.wrap(stderrors.New("boom"))
	if ae, ok := errors.As(e); !ok || ae.Code != rdbms.ErrUnavailable.Code {
		t.Fatalf("兜底应映射为 RDS-503-004，实际 %v", e)
	}
	if s.LastError() == "" {
		t.Fatal("wrap 应记录最近一次失败原因")
	}
	// 串行冲突必须打点，供限流与告警观察。
	if s.txConfl == nil {
		t.Fatal("冲突计数器未初始化")
	}
}

// fakeSQLState 携带 SQLSTATE 的驱动级错误替身（lib/pq 的 *Error 同形）。
type fakeSQLState struct {
	msg   string
	state string
}

func (f fakeSQLState) Error() string    { return f.msg }
func (f fakeSQLState) SQLState() string { return f.state }

// TestMissingTableClassification 只测 missingTable 的判定口径，
// 与 wrap 解耦：42P01 命中，42703（列不存在）等其他 427xx 不误入——
// 消息里带 "does not exist" 不等于表不存在，猜消息会把「列写错」
// 误判成「全新库」。
func TestMissingTableClassification(t *testing.T) {
	if !missingTable(fakeSQLState{msg: `pq: relation "schema_migrations" does not exist`, state: "42P01"}) {
		t.Fatal("SQLSTATE 42P01 应判为表不存在")
	}
	if missingTable(fakeSQLState{msg: `pq: column "tenant_id" does not exist`, state: "42703"}) {
		t.Fatal("42703 是列不存在，不应判为表不存在")
	}
	if !missingTable(stderrors.New("SQL logic error: no such table: schema_migrations (1)")) {
		t.Fatal("SQLite 消息 no such table 应判为表不存在")
	}
	if missingTable(stderrors.New("file is not a database")) {
		t.Fatal("库损坏不应判为表不存在")
	}
	if missingTable(nil) {
		t.Fatal("nil 不是表不存在")
	}
}

// TestApplyStepFailure 覆盖前向脚本执行失败：必须整体回滚且报 RDS-400-001。
func TestApplyStepFailure(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", dir)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0001_bad.up.sql", "CREATE TABLE bad (;;;")
	write("0001_bad.down.sql", "DROP TABLE bad;")

	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err == nil {
		t.Fatal("非法前向脚本应报错")
	} else if ae, ok := errors.As(err); !ok || ae.Code != rdbms.ErrBadStatement.Code {
		t.Fatalf("前向脚本失败应报 RDS-400-001，实际 %v", err)
	}
	// 失败后版本号不得推进。
	v, err := s.currentVersion(ctx)
	if err != nil {
		t.Fatalf("读取版本失败：%v", err)
	}
	if v != "" {
		t.Fatalf("迁移失败后版本号应保持不变，实际 %q", v)
	}
	// 缺回滚脚本直接拒绝加载。
	write("0002_no_down.up.sql", "CREATE TABLE b (id TEXT);")
	if _, err := LoadMigrations(dir); err == nil {
		t.Fatal("缺 .down.sql 应拒绝加载")
	}
	// 指定目标版本早于当前版本时不产生增量。
	write("0002_no_down.down.sql", "DROP TABLE b;")
	write("0003_c.up.sql", "CREATE TABLE c (id TEXT);")
	write("0003_c.down.sql", "DROP TABLE c;")
	mig, err := s.Migrate(ctx, rdbms.MigrateRequest{TargetVersion: "0000"})
	if err != nil {
		t.Fatalf("目标版本早于当前不应失败：%v", err)
	}
	if len(mig.AppliedSteps) != 0 {
		t.Fatalf("不应有增量：%#v", mig.AppliedSteps)
	}
}

// TestRollbackScriptFailure 覆盖回滚脚本执行失败：已完成的步骤要返回，且报错。
func TestRollbackScriptFailure(t *testing.T) {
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
	// 回滚脚本故意引用不存在的表，使执行失败。
	write("0001_a.down.sql", "DROP TABLE not_exist;")

	if _, err := s.Migrate(ctx, rdbms.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if _, err := s.Rollback(ctx, "0000"); err == nil {
		t.Fatal("回滚脚本失败应报错")
	}
	// schema_migrations 表本身不应被回滚清掉。
	if _, err := s.currentVersion(ctx); err != nil {
		t.Fatalf("当前版本不可读：%v", err)
	}
}

// TestQueryReadOnlyWhitelist 覆盖 isReadOnly 白名单与 Limit 拼接。
func TestQueryReadOnlyWhitelist(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE t (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"SELECT 1", "with x as (select 1) select * from x", "VALUES (1)", "EXPLAIN SELECT 1", "PRAGMA user_version"} {
		if !isReadOnly(stmt) {
			t.Fatalf("应判定为只读：%s", stmt)
		}
	}
	for _, stmt := range []string{"INSERT INTO t VALUES (1)", "UPDATE t SET id=1", "DELETE FROM t", "DROP TABLE t", "ATTACH"} {
		if isReadOnly(stmt) {
			t.Fatalf("不应判定为只读：%s", stmt)
		}
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO t VALUES ('a')"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Query(ctx, rdbms.QueryRequest{Statement: "SELECT id FROM t", Limit: 1})
	if err != nil || len(rows.Rows) != 1 {
		t.Fatalf("Limit 拼接后查询异常：%#v err=%v", rows.Rows, err)
	}
	// 查询不存在的表 → RDS-404-003。
	_, err = s.Query(ctx, rdbms.QueryRequest{Statement: "SELECT * FROM missing"})
	if err == nil {
		t.Fatal("查询不存在的表应报错")
	} else if ae, ok := errors.As(err); !ok || ae.Code != rdbms.ErrNotFound.Code {
		t.Fatalf("查询不存在的表应报 RDS-404-003，实际 %v", err)
	}
	// 事务内语句构造失败（未知操作类型在 validateOps 已被拦截，这里覆盖 buildWrite 的 default）。
	if _, _, err := buildWrite(rdbms.Op{Kind: rdbms.OpKind("nope"), Table: "t"}, SQLite); err == nil {
		t.Fatal("未知操作应报错")
	}
}
