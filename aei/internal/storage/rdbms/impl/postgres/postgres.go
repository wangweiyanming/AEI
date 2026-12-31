// Package postgres 是 C23 的 PostgreSQL 实现。
//
// 依据 6.6.2：标准与规模化形态用 PostgreSQL（许可证 PostgreSQL License，在允许清单内）。
// 驱动 lib/pq（MIT）为纯 Go，不引入 cgo。
//
// 与 impl/sqlite 一样，本包只负责注册驱动与打开连接，行为逻辑共享。
package postgres

import (
	"database/sql"
	"os"
	"time"

	_ "github.com/lib/pq"

	"github.com/aei/aei/internal/platform/envnames"

	"github.com/aei/aei/internal/storage/rdbms/impl/sqlcore"
)

// DriverName 是注册的驱动名。
const DriverName = "postgres"

// DSNEnv 是连接串的环境变量名。
//
// **导出它**：装配层（`boot.openRDBMS`）要按「这个变量非空」来决定用不用
// PostgreSQL，而 preflight 的探针也读同一个名字。名字写在两个地方，
// 迟早会出现「自检连的是 A、运行连的是 B」——那比不检查更糟。
const DSNEnv = envnames.PostgresDSN

// DSN 返回连接串；未显式传入时读环境变量 AEI_PG_DSN。
func DSN() string {
	if v := os.Getenv(DSNEnv); v != "" {
		return v
	}
	return "postgres://aei:aei@127.0.0.1:5432/aei?sslmode=disable"
}

// Open 打开 PostgreSQL 并返回 C23 实现。
func Open(dsn string, opts ...sqlcore.Option) (*sqlcore.Store, error) {
	if dsn == "" {
		dsn = DSN()
	}
	db, err := sql.Open(DriverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(8)
	db.SetConnMaxLifetime(30 * time.Minute)
	return sqlcore.New(db, sqlcore.Postgres, opts...), nil
}
