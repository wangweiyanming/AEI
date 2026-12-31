// Package contract 定义 **C18 记忆组件**（Memory Service）的接口契约。
//
// 契约来源：设计文档 5.18（第四批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：各模块共用的**底层记忆能力**——
//     存储对话历史、用户偏好、专家技能使用记录与案例库；提供关键词与向量相似度检索
//   - 接口：Write(scope, entry)；Retrieve(scope, query, opts) -> []Entry；
//     ClearSession(sessionID)；Forget(scope)（用户一键清除）。均为同步调用
//   - 错误码：MEM-403-001 跨 Agent / 跨用户访问被拒（隔离判定失败）；
//     MEM-404-002 会话或条目不存在；MEM-422-003 内容为空或超出长度上限；
//     MEM-503-004 存储或向量库不可用
//   - 超时：写入阈值 1s、检索 2s；可重试错误 3 次指数退避；
//     写入失败转本地补写队列后重试
//   - 降级：**任一 Agent 不可读取其他 Agent 的记忆**——隔离性为硬约束，
//     判定失败即拒绝（fail-closed）；**检索经旧C42 时必须以 `scope` 传入
//     `agent_id` 与 `user_id`**（旧C42 的 `filters.scope`），不得依赖旧C42 自行推断；
//     写入后必须立即可被检索；过期会话按策略清理；
//     用户一键清除必须彻底（**含索引，物理删除而非标记**）；
//     检索不可用→返回明确错误，由上层跳过注入并标 `partial`（与 C03 一致）
//   - 依赖：C23 结构化存储适配器、旧C41 向量化服务、旧C42 向量检索服务、
//     C22 实例与租户隔离器、C26 身份与访问服务、C28 脱敏服务（写入前）
//   - 健康与指标：aei_memory_write_total／aei_memory_retrieve_total／
//     aei_memory_denied_total／aei_memory_purge_total
//   - 版本：契约 v1。`scope` 四态与 3.7.3 一致；
//     清除语义（物理删除）冻结，变更须提供等价清理保证
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C18"

// Domain 错误码域。
const Domain = "MEM"

// 契约卡定义的错误码。
var (
	// ErrDenied 跨 Agent / 跨用户访问被拒——**判定失败即拒绝（fail-closed）**。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 1), "跨 Agent / 跨用户访问被拒")
	// ErrNotFound 会话或条目不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 2), "会话或条目不存在")
	// ErrBadContent 内容为空或超出长度上限。
	ErrBadContent = errors.New(errors.NewCode(Domain, errors.Unprocessable, 3), "内容为空或超出长度上限")
	// ErrUnavailable 存储或向量库不可用——**不静默返回空结果**。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "存储或向量库不可用")
)

// 契约卡声明的阈值与默认值。
const (
	// WriteTimeout 写入阈值。
	WriteTimeout = time.Second
	// RetrieveTimeout 检索阈值。
	RetrieveTimeout = 2 * time.Second
	// MaxRetries 可重试错误的重试次数（指数退避）。
	MaxRetries = 3
	// MaxContentRunes 单条记忆内容长度上限。
	MaxContentRunes = 8192
	// DefaultTopK 检索默认返回条数。
	DefaultTopK = 10
)

// 指标名。
const (
	MetricWriteTotal    = "aei_memory_write_total"
	MetricRetrieveTotal = "aei_memory_retrieve_total"
	MetricDeniedTotal   = "aei_memory_denied_total"
	MetricPurgeTotal    = "aei_memory_purge_total"
)

// Kind 记忆类型——四态与 3.7.3 一致。
type Kind string

const (
	// KindSession 会话历史。
	KindSession Kind = "session"
	// KindPreference 用户偏好。
	KindPreference Kind = "preference"
	// KindExperience 专家技能使用记录。
	KindExperience Kind = "experience"
	// KindCase 案例库。
	KindCase Kind = "case"
)

// IsValidKind 类型枚举校验。
func IsValidKind(k Kind) bool {
	switch k {
	case KindSession, KindPreference, KindExperience, KindCase:
		return true
	}
	return false
}

// Scope 记忆归属——**隔离判定就靠它**。
type Scope struct {
	// AgentID 智能体标识，必填。
	AgentID string `json:"agent_id"`
	// UserID 用户标识，必填。
	UserID string `json:"user_id"`
	// Kind 记忆类型，必填。
	Kind Kind `json:"kind"`
	// SessionID 会话标识；Kind=session 时必填。
	SessionID string `json:"session_id,omitempty"`
	// TenantID 租户标识（多租户部署必填）。
	TenantID string `json:"tenant_id,omitempty"`
}

// Validate 校验作用域——缺隔离维度一律拒绝（fail-closed）。
func (s Scope) Validate() error {
	if s.AgentID == "" {
		return errors.Wrap(ErrDenied.Code, "scope.agent_id 必填（隔离维度缺失）", nil)
	}
	if s.UserID == "" {
		return errors.Wrap(ErrDenied.Code, "scope.user_id 必填（隔离维度缺失）", nil)
	}
	if !IsValidKind(s.Kind) {
		return errors.Wrap(ErrBadContent.Code, "scope.kind 非法："+string(s.Kind), nil)
	}
	if s.Kind == KindSession && s.SessionID == "" {
		return errors.Wrap(ErrBadContent.Code, "kind=session 时 scope.session_id 必填", nil)
	}
	return nil
}

// Same 判定两个作用域是否同一主体——**跨 Agent / 跨用户一律 false**。
func (s Scope) Same(o Scope) bool {
	if s.AgentID != o.AgentID || s.UserID != o.UserID {
		return false
	}
	if s.TenantID != "" && o.TenantID != "" && s.TenantID != o.TenantID {
		return false
	}
	return true
}

// Entry 一条记忆。
type Entry struct {
	// EntryID 条目标识。
	EntryID string `json:"entry_id"`
	// Scope 归属。
	Scope Scope `json:"scope"`
	// Content 内容。
	Content string `json:"content"`
	// Metadata 附加信息。
	Metadata map[string]string `json:"metadata,omitempty"`
	// Score 检索相似度；写入场景为 0。
	Score float64 `json:"score,omitempty"`
	// CreatedAt 创建时间。
	CreatedAt time.Time `json:"created_at"`
	// SourceRef 来源定位，可回溯。
	SourceRef string `json:"source_ref,omitempty"`
}

// RetrieveMode 检索模式。
type RetrieveMode string

const (
	// ModeKeyword 关键词检索。
	ModeKeyword RetrieveMode = "keyword"
	// ModeVector 向量检索。
	ModeVector RetrieveMode = "vector"
	// ModeHybrid 混合检索。
	ModeHybrid RetrieveMode = "hybrid"
)

// IsValidMode 检索模式校验。
func IsValidMode(m RetrieveMode) bool {
	switch m {
	case ModeKeyword, ModeVector, ModeHybrid:
		return true
	}
	return false
}

// Filters 检索过滤条件。
type Filters struct {
	Kinds []Kind `json:"kinds,omitempty"`
	// Since / Until 时间窗。
	Since time.Time `json:"since,omitempty"`
	Until time.Time `json:"until,omitempty"`
	// Metadata 元数据等值过滤。
	Metadata map[string]string `json:"metadata,omitempty"`
}

// RetrieveOptions 检索选项。
type RetrieveOptions struct {
	// Query 查询文本，必填。
	Query string `json:"query"`
	// TopK 返回条数，默认 10。
	TopK int `json:"top_k,omitempty"`
	// Mode 检索模式，必填。
	Mode RetrieveMode `json:"mode"`
	// Filters 过滤条件。
	Filters Filters `json:"filters,omitempty"`
}

// ForgetResult 清除结果——**物理删除，含索引**。
type ForgetResult struct {
	// Purged 清除的条目数。
	Purged int `json:"purged"`
	// IndexPurged 索引侧是否也清干净了；false 即残留，必须告警。
	IndexPurged bool `json:"index_purged"`
	// Residual 索引残留条数（应为 0）。
	Residual int `json:"residual,omitempty"`
}

// Isolator C22 判定端口。**判定归 C22，本组件只调用不自行判定**；
// 未注入时按 Scope.Same 严格比对（fail-closed）。
type Isolator func(ctx context.Context, want Scope, got Scope) bool

// Auditor C21 留痕端口。
type Auditor func(ctx context.Context, ev AuditEvent)

// AuditEvent 交给 C21 留痕的事件。
type AuditEvent struct {
	Action  string    `json:"action"` // write | retrieve | clear_session | forget | denied
	AgentID string    `json:"agent_id,omitempty"`
	UserID  string    `json:"user_id,omitempty"`
	Result  string    `json:"result"`
	Detail  string    `json:"detail,omitempty"`
	At      time.Time `json:"at"`
}

// Alerter 旧C65 告警端口（清除残留必须告警）。
type Alerter func(ctx context.Context, a Alert)

// Alert 交给 旧C65 告警的事件。
type Alert struct {
	Level  string    `json:"level"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Masker C28 脱敏端口——**写入前**过一遍。
type Masker interface {
	Mask(ctx context.Context, text string) (string, error)
}

// IndexStore 索引端口（旧C41 向量化 + 旧C42 检索侧）。
//
// 契约要求：写入后必须立即可被检索；清除必须**物理删除**索引，不得只打标记。
type IndexStore interface {
	// Upsert 写入或覆盖一条索引。
	Upsert(ctx context.Context, e Entry) error
	// Delete 物理删除某作用域的全部索引；返回删除条数。
	Delete(ctx context.Context, scope Scope) (int, error)
	// Search 检索；调用方**必须**以 scope 传入 agent_id 与 user_id。
	Search(ctx context.Context, scope Scope, opts RetrieveOptions) ([]Entry, error)
}

// Memory 是 C18 的对外契约。
type Memory interface {
	// Write 写入一条记忆；写入后必须立即可被检索。
	Write(ctx context.Context, scope Scope, entry Entry) (Entry, error)
	// Retrieve 检索；隔离维度由 scope 给出，判定归 C22。
	Retrieve(ctx context.Context, scope Scope, opts RetrieveOptions) ([]Entry, error)
	// ClearSession 清理某会话。
	ClearSession(ctx context.Context, scope Scope, sessionID string) (int, error)
	// Forget 用户一键清除——**含索引，物理删除而非标记**。
	Forget(ctx context.Context, scope Scope) (ForgetResult, error)
	// Health 三态健康检查。
	Health() health.Report
}

// Store 记忆台账持久化端口。
//
// 记忆条目此前只存进程内——serve 重启后对话历史、用户偏好、专家经验
// 与案例全部消失，「各模块共用的底层记忆能力」在跨进程口径下从未
// 成立。注入后：写路径先库后内存，**库写不进去转本地补写队列并报
// MEM-503-004**（契约语义「写入失败转本地补写队列后重试」——记忆是
// 运行数据，区别于治理态的管理写失败即失败）；删除路径先库后内存，
// 库删不进去即失败（Forget 的「物理删除必须彻底」——内存删了库没删
// 等于重启后复活）；启动时 Load 按写入序重建。
//
// DeleteEntries 按**主键列表**删而不是按 scope 匹配删：隔离匹配语义
// （Scope.Same）只活在实现内存一处，库侧复制一份匹配逻辑只会让两处
// 悄悄漂移（Same 的租户空值豁免、会话过滤都是内存语义）。
//
// 本端口只承载条目台账；**索引侧（旧C41 向量化 / 旧C42 检索）的持久化
// 不在本端口**——单机形态索引为内存实现，重启后 vector 检索对历史
// 条目不成立（keyword 检索经台账重建仍然成立），索引持久化归
// 旧C41/旧C42 的规模化形态，此处挂账不改契约。
//
// 本地补写队列（pending）**不在本端口**：队列落本地
// `<data_dir>/memory.pending.wal`（见 impl/scoped/pending.go），由重放
// 驱动按轮询周期补写——队列不能住在库里，因为库写不进去正是队列存在
// 的唯一理由。本端口只承载「已经写成功的条目」的台账。
type Store interface {
	// UpsertEntry 覆盖写一条记忆（同 entry_id 冲突只更新业务列）。
	UpsertEntry(ctx context.Context, e Entry) error
	// DeleteEntries 按主键列表物理删除；返回实际删除条数。
	DeleteEntries(ctx context.Context, entryIDs []string) (int, error)
	// LoadEntries 按写入序全量读出。
	LoadEntries(ctx context.Context) ([]Entry, error)
}
