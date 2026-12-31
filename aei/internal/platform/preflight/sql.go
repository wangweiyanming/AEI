package preflight

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"time"

	// 版本探针需要一个纯 Go 的 PostgreSQL 驱动。这里用的 lib/pq
	// 与 C23 的 postgres 实现是同一个包实例——不新增依赖、不引入 cgo，
	// 因此不破坏"单静态二进制 / 免 cgo"的硬约束。
	// 之所以在本包而不是在调用方引入：`aei doctor` 必须开箱可用，
	// 不能要求使用者为了自检去额外接线。
	_ "github.com/lib/pq"
)

// KindPostgres 是关系库服务的检查类型。
const KindPostgres = "postgres"

// SQLProbe 检查关系库（标准与规模化形态下的 PostgreSQL）的连通性与版本。
//
// 探针只发一条**只读**的版本查询，不建表、不改数据——doctor 会在生产库上跑，
// 任何写副作用都不可接受。
type SQLProbe struct {
	Driver string // 默认 "postgres"
	DSN    string // 为空表示未配置（SQLite / 单机形态），报 skip
	Query  string // 版本查询；默认按驱动给出

	// Opener 是打开连接的可注入接缝，便于在测试里用替身驱动验证各分支。
	// 为空时用 database/sql 的 sql.Open。**生产路径不要注入。**
	Opener func(driver, dsn string) (SQLConn, error)
}

// SQLConn 是探针需要的最小连接能力，*sql.DB 天然满足。
type SQLConn interface {
	QueryRowContext(ctx context.Context, query string, args ...any) SQLRow
	Close() error
}

// SQLRow 是探针需要的最小行能力，*sql.Row 天然满足。
type SQLRow interface {
	Scan(dest ...any) error
}

// dbConn 把 *sql.DB 适配成 SQLConn。
//
// Go 的接口实现不做返回值协变：`(*sql.DB).QueryRowContext` 返回 `*sql.Row`，
// 而接口要求返回 `SQLRow`，因此不能直接把 *sql.DB 当 SQLConn 用，必须包一层。
// 这层只是转发，不含任何行为差异。
type dbConn struct {
	db *sql.DB
}

// QueryRowContext 转发给底层 *sql.DB，把返回值装箱成接口。
func (c dbConn) QueryRowContext(ctx context.Context, query string, args ...any) SQLRow {
	return c.db.QueryRowContext(ctx, query, args...)
}

// Close 关闭底层连接。
func (c dbConn) Close() error { return c.db.Close() }

// Kind 返回检查类型。
func (p SQLProbe) Kind() string { return KindPostgres }

// Name 返回展示名。
func (p SQLProbe) Name() string { return "PostgreSQL 关系库（C23）" }

// Target 返回**已脱敏**的目标：保留 scheme/host/db，口令一律替换为 ***。
func (p SQLProbe) Target() string {
	if p.DSN == "" {
		return "(未配置)"
	}
	return RedactDSN(p.DSN)
}

// Check 执行一次连通性与版本检查。
func (p SQLProbe) Check(ctx context.Context) Result {
	if p.DSN == "" {
		return skipped(KindPostgres, p.Name(), p.Target(),
			"未配置 PostgreSQL 连接串——SQLite / 单机形态不需要外部关系库，属正常情形")
	}

	driver := p.Driver
	if driver == "" {
		driver = "postgres"
	}
	query := p.Query
	if query == "" {
		query = defaultVersionQuery(driver)
	}

	opener := p.Opener
	if opener == nil {
		opener = func(d, dsn string) (SQLConn, error) {
			db, oerr := sql.Open(d, dsn)
			if oerr != nil {
				return nil, oerr
			}
			return dbConn{db: db}, nil
		}
	}

	conn, err := opener(driver, p.DSN)
	if err != nil {
		// 打开就失败，通常是驱动未注册或 DSN 语法错——这是**配置**问题，不是连通性问题。
		return Result{
			Kind:   KindPostgres,
			Name:   p.Name(),
			Target: p.Target(),
			Status: StatusError,
			Detail: "打开连接失败：" + oneLine(err.Error()),
			Advice: "① 检查连接串语法（当前 " + p.Target() + "）；② 确认驱动已注册（postgres 形态需引入 lib/pq）；" +
				"③ 如本意就是 SQLite / 单机形态，请清空 AEI_PG_DSN",
		}
	}
	defer func() { _ = conn.Close() }()

	opCtx, cancel := context.WithTimeout(ctx, DefaultOpTimeout)
	defer cancel()

	start := time.Now()
	var raw string
	if err := conn.QueryRowContext(opCtx, query).Scan(&raw); err != nil {
		return Result{
			Kind:    KindPostgres,
			Name:    p.Name(),
			Target:  p.Target(),
			Status:  StatusError,
			Latency: ms(time.Since(start)),
			Detail:  "版本查询失败：" + oneLine(err.Error()),
			Advice: "① 确认数据库已启动且可访问（当前 " + p.Target() + "）；" +
				"② 检查用户名口令、库名与 sslmode；③ 检查 pg_hba.conf 是否放通本客户端地址；" +
				"④ 检查网络与安全组。注意：doctor **只做只读查询**，不会建库建表，" +
				"若库不存在请先初始化再重跑",
		}
	}
	cost := time.Since(start)

	version := ParseVersion(raw)
	vStatus, vDetail := CheckVersion(KindPostgres, version)
	return Result{
		Kind:    KindPostgres,
		Name:    p.Name(),
		Target:  p.Target(),
		Status:  worstStatus(StatusOK, vStatus), // 查询已成功；版本不可得时保持 ok
		Version: version,
		Latency: ms(cost),
		Detail:  "版本查询通：" + vDetail,
		Advice: func() string {
			if vStatus == StatusWarn {
				return "升级 PostgreSQL 到 " + MinVersions[KindPostgres] + " 及以上（6.6.2 版本基线，推荐 16+）"
			}
			return ""
		}(),
	}
}

// defaultVersionQuery 给出各驱动的只读版本查询。
func defaultVersionQuery(driver string) string {
	switch driver {
	case "postgres", "pgx":
		return "SELECT version()"
	default:
		return "SELECT version()"
	}
}

// RedactDSN 脱敏连接串：保留 scheme / 主机 / 端口 / 库名与非敏感查询项，
// **口令与含 secret 的字段一律替换为 `***`**。
//
// 为什么必须有它：doctor 的输出会进安装日志与工单，而连接串里几乎必然带口令。
// 直接回显等于把生产库口令写进日志——这是必须在入口就掐断的信息泄露（C28 脱敏）。
//
// 为什么不用 url.Parse + url.String() 往返：url.String() 会对用户信息段做百分号编码，
// 把 `***` 变成 `%2A%2A%2A`，既不直观也让"到底脱没脱敏"难以一眼确认。
// 这里手工拼接，输出保持人可读。
//
// 两种连接串形态都要覆盖：
//   - URL 形态 `postgres://user:pw@host/db?sslmode=...`（口令在用户信息段或查询串）
//   - **关键字形态** `host=... user=... password=...`（lib/pq 同样支持）
//     后者不含 `://`，若只按 URL 处理会**整条原样回显**——那正是最容易漏的一条路径。
func RedactDSN(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		scheme, rest := dsn[:i+3], dsn[i+3:]

		var query string
		if j := strings.IndexByte(rest, '?'); j >= 0 {
			query, rest = rest[j+1:], rest[:j]
		}
		var userinfo string
		if k := strings.LastIndexByte(rest, '@'); k >= 0 {
			userinfo, rest = rest[:k], rest[k+1:]
		}
		if c := strings.IndexByte(userinfo, ':'); c >= 0 {
			userinfo = userinfo[:c] + ":***" // 保留用户名，抹掉口令
		}

		out := scheme
		if userinfo != "" {
			out += userinfo + "@"
		}
		out += rest
		if query != "" {
			out += "?" + redactKVSecret(query)
		}
		return out
	}
	// 无 scheme：按关键字形态处理（含不带 scheme 的 URL 式串，一并兜底）。
	return redactKVSecret(dsn)
}

// kvSecretRe 匹配 `key=value` 形式的敏感字段；值取到下一个分隔符为止。
//
// 键名后允许 `[A-Za-z0-9_]*` 后缀，是为了覆盖 `secret_key`、`auth_token`、`db_password`
// 这类派生名——攻击者/误配不会刚好只写裸的 `password`。
// 因此这里刻意**不加 `\b` 边界**：`auth_token` 中 `token` 前是下划线（属单词字符），
// 加了边界反而匹配不上，正好漏掉最常见的那一种。
var kvSecretRe = regexp.MustCompile(`(?i)(password|passwd|secret|token|credential)[A-Za-z0-9_]*\s*=\s*[^\s;&]*`)

// redactKVSecret 把敏感键的值替换为 `***`，键名与大小写原样保留。
func redactKVSecret(s string) string {
	return kvSecretRe.ReplaceAllStringFunc(s, func(m string) string {
		loc := kvSecretRe.FindStringSubmatchIndex(m)
		if loc == nil {
			return m
		}
		return m[loc[2]:loc[3]] + "=***"
	})
}
