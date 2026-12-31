// Package contract 定义 **C23 结构化存储适配器**（RDBMS Adapter）的接口契约。
//
// 契约来源：设计文档 5.18（第四批契约卡）。实现必须严格对齐下列字段，
// 换实现（SQLite / PostgreSQL）不改本文件。
//
//   - 职责：统一访问 SQLite（默认）与 PostgreSQL（生产）；承载台账、规则集、版本、
//     会话与元数据的持久化
//   - 接口：Tx(ops) / Query(statement, params) / Migrate(target) / Backup / Restore
//   - 错误码：RDS-400-001 语句或参数非法（禁止拼接 SQL，只允许参数化）
//     RDS-409-002 事务冲突或死锁（可重试）／RDS-404-003 表或记录不存在／RDS-503-004 连接池耗尽
//   - 超时：单语句 5s、事务 30s；只读与幂等写可重试 3 次，非幂等写不自动重试
//   - 降级：两个实现行为一致（共用同一套契约与契约测试）；迁移必须向前兼容且配回滚脚本
//   - 健康与指标：aei_rdbms_query_total / aei_rdbms_tx_conflict_total /
//     aei_rdbms_pool_in_use / aei_rdbms_query_latency_ms
//   - 版本：契约 v1；业务表必须带 tenant_id 与时间戳，该约定冻结
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C23"

// Domain 错误码域。
const Domain = "RDS"

// 契约卡定义的错误码。
var (
	// ErrBadStatement 语句或参数非法：禁止拼接 SQL，只允许参数化。
	ErrBadStatement = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "语句或参数非法（只允许参数化查询）")
	// ErrConflict 事务冲突或死锁，可重试。
	ErrConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 2), "事务冲突或死锁")
	// ErrNotFound 表或记录不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "表或记录不存在")
	// ErrUnavailable 连接池耗尽或存储不可用。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "连接池耗尽或存储不可用")
)

// OpKind 写操作类型。
type OpKind string

const (
	OpInsert OpKind = "insert"
	OpUpdate OpKind = "update"
	OpDelete OpKind = "delete"
	OpUpsert OpKind = "upsert"
)

// Op 是事务内的一个写操作。
// Values 为列值映射；Where 为条件（等值匹配）；ConflictKeys 仅 upsert 使用，
// 缺省取 "id"。
//
// **Where 的作用面**：update 与 delete 用它是"改/删哪些行"；
// upsert 用它是**条件写**——它落在 `ON CONFLICT … DO UPDATE … WHERE` 上，只约束
// **冲突分支**（即对已有行的改写），对插入分支不生效（没有冲突就不存在"前置状态"，
// 这正是 CAS 的语义：行还不存在时，第一个写者天然获胜）。
//
// 条件不满足**不是错误**：那一行不写，`TxResult.Affected` 少计一行，事务照常提交。
// 调用方据此判「我这一写生效了没有」——把"没生效"报成失败会让调用方去重试一个
// 必然不成立的前置条件；把它当成功又会让"被覆盖"这件事看不见。见旧C19 断点写
// （`boot/checkpointstore.go`）与另一半。
type Op struct {
	Kind           OpKind         `json:"op"`
	Table          string         `json:"table"`
	Values         map[string]any `json:"values"`
	Where          map[string]any `json:"where,omitempty"`
	ConflictKeys   []string       `json:"conflict_keys,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
	// Truncate 为 true 时允许无条件删除整表；**仅在 TxRequest.Maintenance 为 true 时生效**，
	// 业务路径一律禁止全表删除。
	Truncate bool `json:"truncate,omitempty"`
}

// TxRequest 事务请求。
// SkipTenantCheck 仅用于系统表（如 schema_migrations）与迁移过程——
// 业务表必须带 tenant_id。
// Maintenance 标记这是运维路径（备份恢复、迁移），放开全表删除等业务禁止的操作；
// 业务组件不得置位。
type TxRequest struct {
	Ops             []Op `json:"ops"`
	SkipTenantCheck bool `json:"skip_tenant_check,omitempty"`
	Maintenance     bool `json:"maintenance,omitempty"`
}

// TxResult 事务结果。
type TxResult struct {
	Committed bool           `json:"committed"`
	Affected  int64          `json:"affected"`
	Versions  map[string]any `json:"versions,omitempty"`
}

// Isolation 事务隔离级别。
type Isolation string

const (
	ReadCommitted Isolation = "read_committed"
	Serializable  Isolation = "serializable"
)

// QueryRequest 查询请求。Statement 必须是参数化语句（占位符由实现按方言转换）。
type QueryRequest struct {
	Statement string    `json:"statement"`
	Params    []any     `json:"params"`
	Limit     int       `json:"limit,omitempty"`
	Isolation Isolation `json:"isolation,omitempty"`
}

// Rows 查询结果。
type Rows struct {
	Columns []string         `json:"columns"`
	Rows    []map[string]any `json:"rows"`
	Cursor  string           `json:"cursor,omitempty"`
}

// MigrateRequest 迁移请求。DryRun 只返回将要执行的步骤，不落库。
type MigrateRequest struct {
	TargetVersion string `json:"target_version"`
	DryRun        bool   `json:"dry_run,omitempty"`
}

// Migration 迁移结果。RollbackScriptRef 必填——每个迁移必须配回滚脚本。
type Migration struct {
	From              string    `json:"from"`
	To                string    `json:"to"`
	AppliedSteps      []string  `json:"applied_steps"`
	RollbackScriptRef string    `json:"rollback_script_ref"`
	AppliedAt         time.Time `json:"applied_at,omitempty"`
}

// Snapshot 备份快照。
type Snapshot struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // logical（逻辑转储）| physical（物理文件拷贝）
	Data    []byte    `json:"data"`
	TakenAt time.Time `json:"taken_at"`
}

// Store 是 C23 的对外契约。所有组件的持久化都经此接口，不直连具体存储。
type Store interface {
	// Tx 在一个事务内执行 ops；任一 op 失败则整体回滚。
	Tx(ctx context.Context, req TxRequest) (TxResult, error)
	// Query 执行只读查询。
	Query(ctx context.Context, req QueryRequest) (Rows, error)
	// Migrate 把 schema 迁移到目标版本；返回已执行的步骤与回滚脚本引用。
	Migrate(ctx context.Context, req MigrateRequest) (Migration, error)
	// Backup 产出快照。
	Backup(ctx context.Context) (Snapshot, error)
	// Restore 从快照恢复。
	Restore(ctx context.Context, snap Snapshot) error
	// Close 释放连接池。
	Close() error
	// Health 三态健康检查。
	Health() health.Report
}

// 契约卡声明的超时阈值，供调用方与实现共同引用，避免各写一套。
const (
	TimeoutQuery     = 5 * time.Second
	TimeoutTx        = 30 * time.Second
	TimeoutMigrate   = 60 * time.Second
	TimeoutBackup    = 5 * time.Minute
	MaxPayloadValues = 200 // 单次 op 的列数上限，防止拼接出的语句失控
)

// 指标名（5.14：aei_<component>_<metric>）。
const (
	MetricQueryTotal     = "aei_rdbms_query_total"
	MetricTxConflict     = "aei_rdbms_tx_conflict_total"
	MetricPoolInUse      = "aei_rdbms_pool_in_use"
	MetricQueryLatencyMS = "aei_rdbms_query_latency_ms"
)
