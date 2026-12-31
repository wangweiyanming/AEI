// Package sqlcore 是 C23 的 driver 无关实现核心。
//
// 设计取舍：SQLite 与 PostgreSQL 同为 `database/sql` 驱动，差异只在
// ① 占位符（? 与 $n）② 少量系统表查询。把差异收敛到 Dialect，
// 行为逻辑只有一份，从结构上保证契约卡要求的"两个实现行为一致"。
// 具体驱动由 impl/sqlite 与 impl/postgres 注册后传入本包。
package sqlcore

import (
	"context"
	"database/sql"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

// Dialect 收敛 SQLite 与 PostgreSQL 的差异。
type Dialect struct {
	Name string
	// Placeholder 把第 i 个参数（从 1 开始）渲染为方言的占位符。
	Placeholder func(i int) string
	// ListTables 返回列出用户表的语句。
	ListTables string
	// SerialFailure 判定底层错误是否为可重试的串行化失败/死锁。
	SerialFailure func(err error) bool
}

// SQLite 方言。
var SQLite = Dialect{
	Name:        "sqlite",
	Placeholder: func(int) string { return "?" },
	ListTables:  "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name",
	SerialFailure: func(err error) bool {
		if err == nil {
			return false
		}
		s := strings.ToLower(err.Error())
		return strings.Contains(s, "locked") || strings.Contains(s, "busy") || strings.Contains(s, "conflict")
	},
}

// Postgres 方言。
var Postgres = Dialect{
	Name:        "postgres",
	Placeholder: func(i int) string { return fmt.Sprintf("$%d", i) },
	ListTables:  "SELECT tablename FROM pg_tables WHERE schemaname='public' ORDER BY tablename",
	SerialFailure: func(err error) bool {
		if err == nil {
			return false
		}
		s := strings.ToLower(err.Error())
		return strings.Contains(s, "deadlock detected") ||
			strings.Contains(s, "could not serialize") ||
			strings.Contains(s, "serialization_failure")
	},
}

// Store 是 C23 的实现。
type Store struct {
	db      *sql.DB
	dialect Dialect
	reg     metrics.Registry

	mu      sync.Mutex
	lastErr string

	qTotal   metrics.Counter
	qLatency metrics.Histogram
	txConfl  metrics.Counter
	poolUse  metrics.Gauge
}

// Option 配置存储实例。
type Option func(*Store)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Store) { s.reg = r } }

// New 用已打开的 *sql.DB 构造实现。驱动由调用方注册（见 impl/sqlite、impl/postgres）。
func New(db *sql.DB, d Dialect, opts ...Option) *Store {
	s := &Store{db: db, dialect: d, reg: metrics.NewMem()}
	for _, o := range opts {
		o(s)
	}
	s.qTotal = s.reg.Counter(rdbms.MetricQueryTotal)
	s.qLatency = s.reg.Histogram(rdbms.MetricQueryLatencyMS)
	s.txConfl = s.reg.Counter(rdbms.MetricTxConflict)
	s.poolUse = s.reg.Gauge(rdbms.MetricPoolInUse)
	return s
}

// DB 暴露底层句柄，仅供迁移脚本与运维工具使用；业务组件不得绕过契约直连。
func (s *Store) DB() *sql.DB { return s.db }

// Dialect 返回方言名。
func (s *Store) Dialect() string { return s.dialect.Name }

// Close 关闭连接池。
func (s *Store) Close() error { return s.db.Close() }

// Tx 在一个事务内执行所有 op，任一失败整体回滚。
func (s *Store) Tx(ctx context.Context, req rdbms.TxRequest) (rdbms.TxResult, error) {
	if len(req.Ops) == 0 {
		return rdbms.TxResult{}, errors.New(rdbms.ErrBadStatement.Code, "事务至少包含一个操作")
	}
	if err := validateOps(req); err != nil {
		return rdbms.TxResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, rdbms.TimeoutTx)
	defer cancel()

	start := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return rdbms.TxResult{}, s.wrap(err)
	}
	var affected int64
	for _, op := range req.Ops {
		stmt, args, err := buildWrite(op, s.dialect)
		if err != nil {
			_ = tx.Rollback()
			return rdbms.TxResult{}, err
		}
		res, err := tx.ExecContext(ctx, stmt, args...)
		if err != nil {
			_ = tx.Rollback()
			return rdbms.TxResult{}, s.wrap(err)
		}
		n, _ := res.RowsAffected()
		affected += n
	}
	if err := tx.Commit(); err != nil {
		return rdbms.TxResult{}, s.wrap(err)
	}
	s.qTotal.Inc()
	s.qLatency.Observe(float64(time.Since(start).Milliseconds()))
	return rdbms.TxResult{Committed: true, Affected: affected}, nil
}

// Query 执行只读查询。Statement 只允许参数化——本方法不做任何字符串拼接进 SQL 文本。
func (s *Store) Query(ctx context.Context, req rdbms.QueryRequest) (rdbms.Rows, error) {
	if strings.TrimSpace(req.Statement) == "" {
		return rdbms.Rows{}, errors.New(rdbms.ErrBadStatement.Code, "查询语句为空")
	}
	if !isReadOnly(req.Statement) {
		return rdbms.Rows{}, errors.New(rdbms.ErrBadStatement.Code, "Query 只允许只读语句，写操作请用 Tx")
	}
	ctx, cancel := context.WithTimeout(ctx, rdbms.TimeoutQuery)
	defer cancel()

	statement := s.renderRead(req.Statement)
	if req.Limit > 0 {
		// Limit 是 int，由本包自己格式化，不经过任何外部字符串，故不存在注入面。
		statement += fmt.Sprintf(" LIMIT %d", req.Limit)
	}

	start := time.Now()
	rows, err := s.db.QueryContext(ctx, statement, req.Params...)
	if err != nil {
		return rdbms.Rows{}, s.wrap(err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return rdbms.Rows{}, s.wrap(err)
	}
	out := rdbms.Rows{Columns: cols}
	for rows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return rdbms.Rows{}, s.wrap(err)
		}
		rec := make(map[string]any, len(cols))
		for i, c := range cols {
			rec[c] = normalizeValue(cells[i])
		}
		out.Rows = append(out.Rows, rec)
	}
	if err := rows.Err(); err != nil {
		return rdbms.Rows{}, s.wrap(err)
	}
	s.qTotal.Inc()
	s.qLatency.Observe(float64(time.Since(start).Milliseconds()))
	return out, nil
}

// Migrate 应用 migrations 目录下的成对脚本（*.up.sql / *.down.sql）。
// 回滚脚本引用必填——对应 6.6.6「每个迁移必须配回滚脚本」。
func (s *Store) Migrate(ctx context.Context, req rdbms.MigrateRequest) (rdbms.Migration, error) {
	ctx, cancel := context.WithTimeout(ctx, rdbms.TimeoutMigrate)
	defer cancel()

	if err := s.ensureMigrationTable(ctx); err != nil {
		return rdbms.Migration{}, err
	}
	current, err := s.currentVersion(ctx)
	if err != nil {
		return rdbms.Migration{}, err
	}
	steps, err := LoadMigrations(s.migrationsDir())
	if err != nil {
		return rdbms.Migration{}, err
	}
	// **空迁移目录 + 空库 = 装了个空壳**。
	//
	// 这一步以前返回「成功，0 步」：库里连业务表都没有，报告却写着
	// 「库已初始化并迁移到 x.y」。迁移脚本缺失（装错目录、交付包漏拷）
	// 是最常见的安装事故，而它是**静默**的——装上之后要等到第一次写数据
	// 才炸，那时排障的人已经在怀疑存储层了。
	// 已有版本号时另说：那是「问一个已迁移的库要不要再迁」，无增量是正常结果。
	if len(steps) == 0 && current == "" {
		return rdbms.Migration{From: current, To: current},
			errors.Wrap(rdbms.ErrBadStatement.Code, "迁移目录里没有脚本，无法初始化库："+s.migrationsDir(), nil)
	}
	target := req.TargetVersion
	if target == "" {
		if len(steps) == 0 {
			return rdbms.Migration{From: current, To: current}, nil
		}
		target = steps[len(steps)-1].Version
	}
	var applied []string
	for _, st := range steps {
		if !after(st.Version, current) || after(st.Version, target) {
			continue
		}
		applied = append(applied, st.Version+" "+st.Name)
		if req.DryRun {
			continue
		}
		if err := s.applyStep(ctx, st); err != nil {
			return rdbms.Migration{From: current, To: current, AppliedSteps: applied}, err
		}
	}
	to := current
	if len(applied) > 0 && !req.DryRun {
		to = target
	}
	ref := ""
	if len(applied) > 0 {
		last := steps[len(applied)-1]
		ref = "migrations/" + s.dialect.Name + "/" + last.Version + "_" + last.Name + ".down.sql"
	}
	return rdbms.Migration{
		From:              current,
		To:                to,
		AppliedSteps:      applied,
		RollbackScriptRef: ref,
		AppliedAt:         time.Now().UTC(),
	}, nil
}

// Backup 做逻辑转储：按表导出全部行，两个方言通用。
func (s *Store) Backup(ctx context.Context) (rdbms.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, rdbms.TimeoutBackup)
	defer cancel()
	tables, err := s.listTables(ctx)
	if err != nil {
		return rdbms.Snapshot{}, err
	}
	dump := map[string][]map[string]any{}
	for _, t := range tables {
		rows, err := s.Query(ctx, rdbms.QueryRequest{Statement: "SELECT * FROM " + quoteIdent(t)})
		if err != nil {
			return rdbms.Snapshot{}, err
		}
		dump[t] = rows.Rows
	}
	data, err := json.Marshal(dump)
	if err != nil {
		return rdbms.Snapshot{}, err
	}
	return rdbms.Snapshot{ID: ids.NewV7().String(), Kind: "logical", Data: data, TakenAt: time.Now().UTC()}, nil
}

// Restore 用逻辑快照覆盖当前数据。用于演练与回滚验证。
func (s *Store) Restore(ctx context.Context, snap rdbms.Snapshot) error {
	ctx, cancel := context.WithTimeout(ctx, rdbms.TimeoutBackup)
	defer cancel()
	if snap.Kind != "logical" {
		return errors.New(rdbms.ErrBadStatement.Code, "只支持逻辑快照恢复")
	}
	dump := map[string][]map[string]any{}
	if err := json.Unmarshal(snap.Data, &dump); err != nil {
		return errors.New(rdbms.ErrBadStatement.Code, "快照数据非法")
	}
	tables := make([]string, 0, len(dump))
	for t := range dump {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	var ops []rdbms.Op
	for _, t := range tables {
		ops = append(ops, rdbms.Op{Kind: rdbms.OpDelete, Table: t, Truncate: true})
		for _, row := range dump[t] {
			ops = append(ops, rdbms.Op{Kind: rdbms.OpInsert, Table: t, Values: row})
		}
	}
	// 恢复是运维路径：允许整表重写，但仍要求 tenant_id 约束以外的完整性。
	_, err := s.Tx(ctx, rdbms.TxRequest{Ops: ops, SkipTenantCheck: true, Maintenance: true})
	return err
}

// Health 三态：能 Ping 且连接池未满为 healthy；池占用超 90% 为 degraded；Ping 失败为 down。
func (s *Store) Health() health.Report {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stats := s.db.Stats()
	s.poolUse.Set(float64(stats.InUse))
	checks := []health.Check{
		{Name: "ping", Status: health.Healthy},
		{Name: "pool", Status: health.Healthy, Detail: fmt.Sprintf("in_use=%d max=%d", stats.InUse, stats.MaxOpenConnections)},
	}
	if err := s.db.PingContext(ctx); err != nil {
		s.setLastErr(err.Error())
		checks[0] = health.Check{Name: "ping", Status: health.Down, Detail: err.Error()}
	}
	if stats.MaxOpenConnections > 0 && float64(stats.InUse)/float64(stats.MaxOpenConnections) > 0.9 {
		checks[1] = health.Check{Name: "pool", Status: health.Degraded, Detail: "连接池占用超过 90%"}
	}
	return health.Aggregate("C23", checks...)
}

// ---------- 内部：SQL 构造与校验 ----------

func validateOps(req rdbms.TxRequest) error {
	for i, op := range req.Ops {
		if op.Table == "" {
			return errors.New(rdbms.ErrBadStatement.Code, fmt.Sprintf("第 %d 个操作缺少表名", i+1))
		}
		if !validIdent(op.Table) {
			return errors.New(rdbms.ErrBadStatement.Code, "表名含非法字符："+op.Table)
		}
		switch op.Kind {
		case rdbms.OpInsert, rdbms.OpUpsert:
			if len(op.Values) == 0 {
				return errors.New(rdbms.ErrBadStatement.Code, "insert/upsert 缺少 values")
			}
		case rdbms.OpUpdate:
			if len(op.Values) == 0 {
				return errors.New(rdbms.ErrBadStatement.Code, "update 缺少 values")
			}
			if len(op.Where) == 0 {
				return errors.New(rdbms.ErrBadStatement.Code, "update 必须带 where，禁止全表更新")
			}
		case rdbms.OpDelete:
			if len(op.Where) == 0 && !(op.Truncate && req.Maintenance) {
				return errors.New(rdbms.ErrBadStatement.Code, "delete 必须带 where，禁止全表删除")
			}
		default:
			return errors.New(rdbms.ErrBadStatement.Code, "未知操作类型："+string(op.Kind))
		}
		for k := range op.Values {
			if !validIdent(k) {
				return errors.New(rdbms.ErrBadStatement.Code, "列名含非法字符："+k)
			}
		}
		for k := range op.Where {
			if !validIdent(k) {
				return errors.New(rdbms.ErrBadStatement.Code, "条件列名含非法字符："+k)
			}
		}
		if len(op.Values) > rdbms.MaxPayloadValues {
			return errors.New(rdbms.ErrBadStatement.Code, "列数超过上限")
		}
		// 业务表必须带 tenant_id。
		if !req.SkipTenantCheck && !isSystemTable(op.Table) {
			if _, ok := op.Values["tenant_id"]; !ok && (op.Kind == rdbms.OpInsert || op.Kind == rdbms.OpUpsert) {
				return errors.New(rdbms.ErrBadStatement.Code,
					"业务表写入必须带 tenant_id："+op.Table).WithDetail("table", op.Table)
			}
		}
	}
	return nil
}

// buildWrite 生成参数化语句。所有值都走占位符，绝不拼接进 SQL 文本。
func buildWrite(op rdbms.Op, d Dialect) (string, []any, error) {
	var b strings.Builder
	var args []any
	switch op.Kind {
	case rdbms.OpInsert:
		cols := sortedKeys(op.Values)
		b.WriteString("INSERT INTO " + quoteIdent(op.Table) + " (")
		for i, c := range cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteIdent(c))
		}
		b.WriteString(") VALUES (")
		for i, c := range cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(d.Placeholder(i + 1))
			args = append(args, op.Values[c])
		}
		b.WriteString(")")
	case rdbms.OpUpsert:
		cols := sortedKeys(op.Values)
		keys := op.ConflictKeys
		if len(keys) == 0 {
			keys = []string{"id"}
		}
		b.WriteString("INSERT INTO " + quoteIdent(op.Table) + " (")
		for i, c := range cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteIdent(c))
		}
		b.WriteString(") VALUES (")
		for i, c := range cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(d.Placeholder(i + 1))
			args = append(args, op.Values[c])
		}
		b.WriteString(") ON CONFLICT (")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteIdent(k))
		}
		b.WriteString(") DO UPDATE SET ")
		first := true
		for _, c := range cols {
			if containsKey(keys, c) {
				continue
			}
			if !first {
				b.WriteString(", ")
			}
			first = false
			b.WriteString(quoteIdent(c) + " = " + d.Placeholder(len(args)+1))
			args = append(args, op.Values[c])
		}
		if first {
			// 全部列都是冲突键：退化为何也不做，仅保证语句合法。
			b.WriteString(quoteIdent(keys[0]) + " = " + quoteIdent(op.Table) + "." + quoteIdent(keys[0]))
		}
		// 条件写：只在**冲突分支**上加 WHERE，语句形如
		//   … ON CONFLICT (k) DO UPDATE SET a = ? WHERE t.k2 = ?
		// 两种方言都支持 DO UPDATE 带 WHERE（SQLite ≥ 3.24 / PostgreSQL ≥ 9.5），
		// 条件不满足时这一行不被改写、`RowsAffected` 为 0 —— 调用的 CAS 判据就是它。
		//
		// 列名**带表名限定**：ON CONFLICT 的 SET/WHERE 里未限定的名字在 SQLite 与
		// PostgreSQL 里都指"已有行"，但 PG 里还有一个 `excluded` 伪表能同名撞上；
		// 限定成 `表.列` 就一处歧义都没有（旧C19 断点写正是要跟"已有行"比）。
		if len(op.Where) > 0 {
			b.WriteString(" WHERE ")
			firstCond := true
			for _, c := range sortedKeys(op.Where) {
				if !firstCond {
					b.WriteString(" AND ")
				}
				firstCond = false
				b.WriteString(quoteIdent(op.Table) + "." + quoteIdent(c) +
					" = " + d.Placeholder(len(args)+1))
				args = append(args, op.Where[c])
			}
		}
	case rdbms.OpUpdate:
		b.WriteString("UPDATE " + quoteIdent(op.Table) + " SET ")
		cols := sortedKeys(op.Values)
		for i, c := range cols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(quoteIdent(c) + " = " + d.Placeholder(i+1))
			args = append(args, op.Values[c])
		}
		b.WriteString(" WHERE ")
		wkeys := sortedKeys(op.Where)
		for i, k := range wkeys {
			if i > 0 {
				b.WriteString(" AND ")
			}
			b.WriteString(quoteIdent(k) + " = " + d.Placeholder(len(args)+1))
			args = append(args, op.Where[k])
		}
	case rdbms.OpDelete:
		if len(op.Where) == 0 {
			// 仅运维路径（Maintenance）可整表删除；业务路径已由 validateOps 拦截。
			if !op.Truncate {
				return "", nil, errors.New(rdbms.ErrBadStatement.Code, "delete 必须带 where")
			}
			b.WriteString("DELETE FROM " + quoteIdent(op.Table))
			return b.String(), nil, nil
		}
		b.WriteString("DELETE FROM " + quoteIdent(op.Table) + " WHERE ")
		wkeys := sortedKeys(op.Where)
		for i, k := range wkeys {
			if i > 0 {
				b.WriteString(" AND ")
			}
			b.WriteString(quoteIdent(k) + " = " + d.Placeholder(i+1))
			args = append(args, op.Where[k])
		}
	default:
		return "", nil, errors.New(rdbms.ErrBadStatement.Code, "未知操作类型")
	}
	return b.String(), args, nil
}

// renderRead 把查询语句里的中性 `?` 占位符按方言渲染。
//
// 契约（5.18）写的是「Statement 必须是参数化语句（占位符由实现按方言
// 转换）」——调用方一律写 `?`，$n 形态由这里给出。此前没有带参的
// 生产查询，这条承诺处于「没人用上」的状态；C26 的账号存在性判定是
// 第一个用上它的调用方，缺了这一步它在 PostgreSQL 上必炸。
func (s *Store) renderRead(stmt string) string {
	if s.dialect.Placeholder == nil {
		return stmt
	}
	var b strings.Builder
	n := 0
	for _, r := range stmt {
		if r == '?' {
			n++
			b.WriteString(s.dialect.Placeholder(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *Store) wrap(err error) error {
	s.setLastErr(err.Error())
	switch {
	case stderrors.Is(err, sql.ErrNoRows):
		return errors.Wrap(rdbms.ErrNotFound.Code, "记录不存在", err)
	case missingTable(err):
		return errors.Wrap(rdbms.ErrNotFound.Code, "表不存在", err)
	case s.dialect.SerialFailure(err):
		s.txConfl.Inc()
		return errors.Wrap(rdbms.ErrConflict.Code, rdbms.ErrConflict.Message, err)
	case stderrors.Is(err, context.DeadlineExceeded):
		return errors.Wrap(rdbms.ErrUnavailable.Code, "操作超时", err)
	default:
		return errors.Wrap(rdbms.ErrUnavailable.Code, rdbms.ErrUnavailable.Message, err)
	}
}

// missingTable 判定底层错误是否为「表不存在」。
//
// 为什么必须有它：契约卡给 RDS-404-003 的语义是「表或记录不存在」，
// 但此前只有 sql.ErrNoRows 落到它头上，驱动报「表不存在」一律落进
// 503 兜底——调用方（如装配层读 schema_migrations 判「库是不是全新的」）
// 根本没有渠道区分「全新库」与「库坏了」，只能把所有失败都当诚实空集
// 吞下去：库真坏时整机照常起，管理员恒 401 而日志一句报错都没有。
//
// 判定口径按驱动，不 import 任何驱动包（sqlcore 与驱动解耦是本包的骨架）：
//   - PostgreSQL（lib/pq）：SQLState 42P01（undefined_table），经接口断言
//     取 SQLState()——不局限在消息文本上猜，列不存在(42703)等其他
//     427xx 不会误入；
//   - SQLite（modernc/mattn 同口径）：驱动错误无 SQLSTATE，按消息
//     "no such table" 匹配。
func missingTable(err error) bool {
	if err == nil {
		return false
	}
	var st interface{ SQLState() string }
	if stderrors.As(err, &st) {
		return st.SQLState() == "42P01"
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such table")
}

func (s *Store) setLastErr(msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
}

// LastError 返回最近一次失败原因，供运维排查。
func (s *Store) LastError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func containsKey(keys []string, k string) bool {
	for _, x := range keys {
		if x == k {
			return true
		}
	}
	return false
}

func validIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// isReadOnly 只放行只读语句，避免 Query 被用来写库。
func isReadOnly(stmt string) bool {
	head := strings.ToLower(strings.TrimSpace(stmt))
	if i := strings.IndexAny(head, " \t\n("); i > 0 {
		head = head[:i]
	}
	switch head {
	case "select", "with", "values", "explain", "pragma":
		return true
	}
	return false
}

func isSystemTable(t string) bool {
	switch t {
	case "schema_migrations", "sqlite_sequence", "sqlite_stat1":
		return true
	}
	return false
}

func normalizeValue(v any) any {
	switch t := v.(type) {
	case []byte:
		return string(t)
	default:
		return v
	}
}

func (s *Store) listTables(ctx context.Context) ([]string, error) {
	rows, err := s.Query(ctx, rdbms.QueryRequest{Statement: s.dialect.ListTables})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		for _, v := range r {
			if name, ok := v.(string); ok {
				out = append(out, name)
			}
		}
	}
	return out, nil
}
