package sqlcore

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestDialectDir 覆盖方言名到迁移子目录的映射。
//
// **为什么要有这一层**：`AEI_PG_DSN` 配上之后，如果迁移目录还指着
// `migrations/sqlite`，那么建库这一步跑的是 SQLite 的 DDL——在 PostgreSQL 上
// 未必报错（`CREATE TABLE IF NOT EXISTS` 一样成立），只是建出来的表长得不对，
// 而「建过表了」这个结论会一直是对的。判据只能是「按哪个方言建的」。
func TestDialectDir(t *testing.T) {
	cases := map[string]string{
		"postgres":   "postgres",
		"PostgreSQL": "postgres",
		"pg":         "postgres",
		" postgres ": "postgres",
		"sqlite":     "sqlite",
		"SQLite3":    "sqlite",
		"":           "sqlite",
		"mysql":      "sqlite", // 未知方言退回官方支持的默认，不静默选一个没人测过的目录
	}
	for in, want := range cases {
		if got := dialectDir(in); got != want {
			t.Fatalf("dialectDir(%q) = %q，应为 %q", in, got, want)
		}
	}
}

// TestMigrationsDirFor 覆盖按方言解析迁移目录。
func TestMigrationsDirFor(t *testing.T) {
	t.Setenv("AEI_MIGRATIONS_DIR", "")
	// 进程旁边没有 migrations/ 时退回开发态默认值；末尾那一段必须跟着方言走。
	if got := MigrationsDirFor("postgres"); !strings.HasSuffix(filepath.ToSlash(got), "migrations/postgres") {
		t.Fatalf("PostgreSQL 的默认迁移目录应落在 migrations/postgres，实际：%s", got)
	}
	if got := MigrationsDirFor("sqlite"); !strings.HasSuffix(filepath.ToSlash(got), "migrations/sqlite") {
		t.Fatalf("SQLite 的默认迁移目录应落在 migrations/sqlite，实际：%s", got)
	}
	// 显式覆盖是**方言无关**的：设了它的人已经知道自己在指向哪一份脚本。
	t.Setenv("AEI_MIGRATIONS_DIR", "/tmp/pg-migrations")
	if got := MigrationsDirFor("postgres"); got != "/tmp/pg-migrations" {
		t.Fatalf("显式覆盖未生效：%s", got)
	}
}

// TestStoreMigrationsDirFollowsDialect 是本缺口的核心判据。
//
// 它断言的不是 `MigrationsDirFor` 这个函数能返回什么，而是
// **一个连上 PostgreSQL 的 Store，`Migrate` 取脚本时会去哪**：
// 走的是 `s.dialect.Name`，不是写死的 sqlite。
func TestStoreMigrationsDirFollowsDialect(t *testing.T) {
	t.Setenv("AEI_MIGRATIONS_DIR", "")
	pg := &Store{dialect: Postgres}
	lite := &Store{dialect: SQLite}
	if got := pg.migrationsDir(); !strings.HasSuffix(filepath.ToSlash(got), "migrations/postgres") {
		t.Fatalf("PostgreSQL 实例取脚本的目录仍指向：%s", got)
	}
	if got := lite.migrationsDir(); !strings.HasSuffix(filepath.ToSlash(got), "migrations/sqlite") {
		t.Fatalf("SQLite 实例取脚本的目录错误：%s", got)
	}
	if pg.migrationsDir() == lite.migrationsDir() {
		t.Fatal("两种方言取到同一个目录——方言没有参与解析")
	}
}

// TestShippedMigrationsMatchAcrossDialects 断言仓库里两份脚本**版本集合一致**。
//
// 只看目录有没有文件是不够的：PostgreSQL 那份少一版，装出来就是
// 「SQLite 有 10 张表、PostgreSQL 有 9 张」，而这种差异要到某个功能
// 第一次写库时才现形。集合比对是最便宜的那条判据。
func TestShippedMigrationsMatchAcrossDialects(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "migrations")
	versions := func(sub string) []string {
		ups, err := filepath.Glob(filepath.Join(root, sub, "*.up.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if len(ups) == 0 {
			t.Fatalf("%s 下没有前向脚本——这个方言装不成库", sub)
		}
		out := make([]string, 0, len(ups))
		for _, u := range ups {
			base := strings.TrimSuffix(filepath.Base(u), ".up.sql")
			out = append(out, base)
			// 每个前向脚本必须配回滚脚本
			if _, err := os.Stat(filepath.Join(root, sub, base+".down.sql")); err != nil {
				t.Fatalf("%s/%s 缺少回滚脚本", sub, base)
			}
		}
		sort.Strings(out)
		return out
	}
	lite := versions("sqlite")
	pg := versions("postgres")
	if strings.Join(lite, ",") != strings.Join(pg, ",") {
		t.Fatalf("两个方言的迁移版本集合不一致：\nsqlite   = %v\npostgres = %v", lite, pg)
	}
}
