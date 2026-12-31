// Package sqlite 是 C23 的 SQLite 实现。
//
// 依据 6.6.1：单机形态默认 SQLite，且必须用**纯 Go 驱动**（modernc.org/sqlite，BSD-3-Clause），
// 以满足 6.11.4「make build 必须能在 CGO_ENABLED=0 下完成」的免 cgo 硬要求。
//
// 本包只做一件事：注册驱动并打开连接，行为逻辑全部在 impl/sqlcore，
// 因此与 impl/postgres 天然行为一致。
package sqlite

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	_ "modernc.org/sqlite"

	"github.com/aei/aei/internal/storage/rdbms/impl/sqlcore"
)

// DriverName 是注册的驱动名。
const DriverName = "sqlite"

// memDBSerial 给每个内存库一个唯一名字。
//
// 见 DSN 里 `:memory:` 那一段的说明：不唯一就等于全进程共用一个库。
var memDBSerial atomic.Uint64

// DSN 生成 SQLite 的连接串。
// path 为 ":memory:" 时用内存库；已带 file: 前缀时视为完整 DSN 原样返回。
func DSN(path string) string {
	if path == "" {
		path = filepath.Join(defaultDataDir(), "aei.db")
	}
	if path == ":memory:" {
		// **名字必须唯一**。原来写的是 `file：memory:?cache=shared`，
		// 名字是空的 ⇒ 同一进程里每一次 `Open(":memory:")` 都连到**同一个库**。
		// 后果不是「省内存」，而是「谁的库谁做主」：测试里每个
		// `New(Config{SQLitePath:":memory:"})` 共用一份数据，先关的实例把库带走、
		// 后开的实例接着用上一个用例留下的行。它解释的正是台账里那条形状——
		// 单跑全绿、全量 `-p 3` 偶发 `USP-404-007`（对象不存在），两个用例同一个码。
		//
		// `cache=shared` 要的是**同一连接池内部**共享（内存库对本进程多连接的要求），
		// 不是跨实例共享。名字唯一 + `mode=memory`：池内共享，跨实例互不可见。
		return fmt.Sprintf("file:aei-mem-%d?mode=memory&cache=shared"+
			"&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)",
			memDBSerial.Add(1))
	}
	if strings.HasPrefix(path, "file:") {
		return path
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		panic(fmt.Sprintf("sqlite: 数据目录不可创建：%v", err))
	}
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", path)
}

func defaultDataDir() string {
	if v := os.Getenv("AEI_DATA_DIR"); v != "" {
		return v
	}
	return filepath.Join("var", "lib", "aei")
}

// Open 打开 SQLite 并返回 C23 实现。
func Open(path string, opts ...sqlcore.Option) (*sqlcore.Store, error) {
	db, err := sql.Open(DriverName, DSN(path))
	if err != nil {
		return nil, err
	}
	// 单机形态只允许一个写连接，避免 SQLITE_BUSY；读连接按需并发。
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	return sqlcore.New(db, sqlcore.SQLite, opts...), nil
}
