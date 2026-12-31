// Package contract 定义 **C19 决策链记录器**（Decision Chain Recorder）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。安全强制项之一。
//
//   - 职责：全程记录一次决策的依据与过程，做到可审计、可追责
//   - 接口：Record(event) 写入；Query(filter) 检索；Verify(chainID) 完整性校验；
//     均为同步调用，写入成功后发出 decision.recorded 事件
//   - 错误码：DC-400-001 必填字段缺失／DC-422-002 payload 超长或结构非法／
//     DC-409-003 trace_id 与既有链冲突／DC-503-004 存储不可用（已转本地预写）
//   - 超时：写入 1s，可重试 3 次指数退避（100ms 起，含抖动）；Query/Verify 3s，重试 1 次
//   - 降级：存储不可用→写入**本地预写日志（WAL）**并标记 degraded，恢复后自动补写；
//     补写失败告警。**任何情况下不静默丢弃决策事件**——这是 C21 与 旧C36 的共同前提
//   - 指标：aei_decisionchain_record_total / aei_decisionchain_record_latency_ms /
//     aei_decisionchain_wal_pending / aei_decisionchain_verify_failed_total
//   - 版本：契约 v1；新增字段向后兼容，已定义字段不得删除或改变语义；
//     step 枚举扩展需同步更新 6.8.2 指标口径
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
)

// Component 组件编号。
const Component = "C19"

// Domain 错误码域。
const Domain = "DC"

// 契约卡定义的错误码。
var (
	// ErrMissingField 必填字段缺失。
	ErrMissingField = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "必填字段缺失")
	// ErrBadPayload payload 超长或结构非法。
	ErrBadPayload = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "payload 超长或结构非法")
	// ErrTraceConflict trace_id 与既有链冲突。
	ErrTraceConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "trace_id 与既有链冲突")
	// ErrStoreUnavailable 存储不可用（已转本地预写）。
	ErrStoreUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "存储不可用，已转本地预写日志")
)

// Step 决策链环节枚举。
type Step string

const (
	StepIngest    Step = "ingest"
	StepReason    Step = "reason"
	StepValidate  Step = "validate"
	StepSign      Step = "sign"
	StepDispatch  Step = "dispatch"
	StepReceipt   Step = "receipt"
	StepLifecycle Step = "lifecycle"
	StepAssembly  Step = "assembly"
)

// DecisionEvent 决策链事件。带 * 的字段必填。
type DecisionEvent struct {
	ID                string         `json:"id,omitempty"` // RecordID(uuidv7)，由实现生成
	TraceID           string         `json:"trace_id"`
	AgentID           string         `json:"agent_id"`
	Step              Step           `json:"step"`
	Actor             string         `json:"actor"`   // 组件编号，如旧C26
	Payload           map[string]any `json:"payload"` // ≤64KB
	Refs              []locator.Ref  `json:"refs,omitempty"`
	ConfigFingerprint string         `json:"config_fingerprint,omitempty"`
	Ts                time.Time      `json:"ts"` // RFC3339
	TenantID          string         `json:"tenant_id,omitempty"`
	// Hash 是本条记录的链上摘要（prev_hash + 规范序列化），由实现写入。
	Hash     string `json:"hash,omitempty"`
	PrevHash string `json:"prev_hash,omitempty"`
}

// Query 检索条件。
type Query struct {
	TraceID  string    `json:"trace_id,omitempty"`
	AgentID  string    `json:"agent_id,omitempty"`
	Step     Step      `json:"step,omitempty"`
	From     time.Time `json:"from,omitempty"`
	To       time.Time `json:"to,omitempty"`
	Cursor   string    `json:"cursor,omitempty"`
	Limit    int       `json:"limit,omitempty"` // 默认 50，上限 200
	TenantID string    `json:"tenant_id,omitempty"`
}

// QueryResult 检索结果。
type QueryResult struct {
	Items      []DecisionEvent `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// VerifyResult 完整性校验结果。
type VerifyResult struct {
	Intact   bool   `json:"intact"`
	Hash     string `json:"hash"`
	BrokenAt string `json:"broken_at,omitempty"` // RecordID
}

// Recorder 是 C19 的对外契约。
type Recorder interface {
	Record(ctx context.Context, ev DecisionEvent) (string, error)
	Query(ctx context.Context, q Query) (QueryResult, error)
	Verify(ctx context.Context, traceID string) (VerifyResult, error)
	Health() health.Report
}

// Store 决策链持久化端口。
//
// 决策链此前只存进程内：serve 重启后链史清零——「可审计、可追责」的
// 链证据从未跨进程成立。注入后**库是台账真相**，进程内索引只是查询
// 加速副本；真相通道三级降级（库 → WAL → 报错），与 C21 同口径：
//
//   - Record 先库后索引：库写不进去转 WAL（事件已进不可丢通道，调用
//     仍算成功），库与 WAL 双双不可用则如实报错——绝不静默当写成了；
//   - Append 同键幂等（按记录 ID upsert）：Recover 补写与至少一次
//     重放对同一条记录无害；
//   - Query 注入后走库、库错原样上抛，**绝不静默回落内存**——
//     「报告对结论错」正是 C19 要防的形状；
//   - Load 按**链序**（入库顺序）全量读出，供启动重建内存索引与
//     哈希链；链序由库的自增序号承载，重放不挪序；
//   - 未注入时纯内存仍是合法的单机演练形态。
type Store interface {
	// Append 追加一条**已定链**的记录（含 hash / prev_hash）。
	Append(ctx context.Context, ev DecisionEvent) error
	// Load 全量读出（按链序），供启动重建。
	Load(ctx context.Context) ([]DecisionEvent, error)
	// Query 检索（库侧过滤与翻页，语义与内存版一致）。
	Query(ctx context.Context, q Query) (QueryResult, error)
}

// 契约卡声明的阈值。
const (
	TimeoutRecord = 1 * time.Second
	TimeoutQuery  = 3 * time.Second
	MaxPayloadKB  = 64
	DefaultLimit  = 50
	MaxLimit      = 200
)

// 指标名。
const (
	MetricRecordTotal     = "aei_decisionchain_record_total"
	MetricRecordLatencyMS = "aei_decisionchain_record_latency_ms"
	MetricWALPending      = "aei_decisionchain_wal_pending"
	MetricVerifyFailed    = "aei_decisionchain_verify_failed_total"
	// MetricWALRewriteFailTotal WAL 重写（补写后的收尾写盘）失败次数
	MetricWALRewriteFailTotal = "aei_decisionchain_wal_rewrite_fail_total"
	// MetricAuditFailTotal 审计留痕（C21）写失败次数。
	//
	// 留痕失败**不回滚**写入（决策链是事实记录，不该因为审计口坏了就否认
	// 事实发生过），但绝不能一声不响：连续失败意味着 C21 那段证据链是空的。
	MetricAuditFailTotal = "aei_decisionchain_audit_fail_total"
)
