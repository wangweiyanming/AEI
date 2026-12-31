package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestDSNVariants 覆盖 DSN 的四条分支：空路径 / 内存库 / 完整 DSN 原样透传 / 普通路径。
func TestDSNVariants(t *testing.T) {
	t.Setenv("AEI_DATA_DIR", t.TempDir())
	if d := DSN(""); !strings.HasPrefix(d, "file:") || !strings.Contains(d, "aei.db") {
		t.Fatalf("空路径应落到默认数据目录，实际 %s", d)
	}
	if d := DSN(":memory:"); !strings.Contains(d, "cache=shared") || !strings.Contains(d, "busy_timeout") {
		t.Fatalf("内存库 DSN 异常：%s", d)
	}
	full := "file:/tmp/x.db?_pragma=foreign_keys(1)"
	if d := DSN(full); d != full {
		t.Fatalf("已带 file: 前缀应原样返回，实际 %s", d)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "a.db")
	if d := DSN(p); !strings.HasPrefix(d, "file:") || !strings.Contains(d, "sub") {
		t.Fatalf("普通路径 DSN 异常：%s", d)
	}
	// 未设置环境变量时的内置默认目录。
	t.Setenv("AEI_DATA_DIR", "")
	if got := defaultDataDir(); got != filepath.Join("var", "lib", "aei") {
		t.Fatalf("默认数据目录错误：%s", got)
	}
}

// TestOpen 覆盖 Open：驱动已注册且连接串合法时应成功，且方言为 sqlite。
func TestOpen(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("打开内存库失败：%v", err)
	}
	defer func() { _ = st.Close() }()
	if st.Dialect() != DriverName {
		t.Fatalf("方言错误：%s", st.Dialect())
	}
	if rep := st.Health(); rep.Component != "C23" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	dir := t.TempDir()
	st2, err := Open(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatalf("打开文件库失败：%v", err)
	}
	_ = st2.Close()
}

// TestMemoryDSNIsUniquePerOpen 两个 `:memory:` 打开必须是**两个库**。
//
// 原来的 DSN 是 `file：memory:?cache=shared`——名字是空的，于是**同一进程里
// 每一次** `Open(":memory:")` 都连到同一个库。测试里每个
// `New(Config{SQLitePath: ":memory:"})` 因此共用一份数据：先关的实例把库带走、
// 后开的实例接着用前一个用例留下的行。这正是台账里那条形状——
// 「单跑全绿、`-p 3` 全量跑偶发 USP-404-007（对象不存在）」，两个用例同一个码。
//
// `cache=shared` 要的是**同一连接池内部**共享（WAL/内存库对本进程多连接的要求），
// 不是跨实例共享；给每个库一个自己的名字，两件事就分开了。
func TestMemoryDSNIsUniquePerOpen(t *testing.T) {
	a, err := Open(":memory:")
	if err != nil {
		t.Fatalf("开第一个内存库：%v", err)
	}
	defer func() { _ = a.Close() }()
	b, err := Open(":memory:")
	if err != nil {
		t.Fatalf("开第二个内存库：%v", err)
	}
	defer func() { _ = b.Close() }()

	if _, err := a.DB().Exec(`CREATE TABLE probe (n INTEGER)`); err != nil {
		t.Fatalf("在第一个库建表：%v", err)
	}
	if _, err := a.DB().Exec(`INSERT INTO probe(n) VALUES (1)`); err != nil {
		t.Fatalf("在第一个库写行：%v", err)
	}
	var n int
	if err := b.DB().QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&n); err == nil {
		t.Fatalf("两个内存库必须互不可见：第二个库读到了第一个库的表（count=%d）", n)
	}
	// 同一条连接池内部仍然共享：再开一条连接读得到刚写的行。
	var got int
	if err := a.DB().QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("同一实例内部必须共享（count=%d err=%v）", got, err)
	}
}
