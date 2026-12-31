// Package contract 定义 **C08 原始经验库**（Raw Experience Archive）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：永久存档专家的文字 / 语音原始输入，**只增不改**，
//     支持语音转写原文落盘与批量导出复核
//   - 接口：`Append(record) -> RecordID`；`Get(id) -> Record`；`Export(filter) -> JobID`。
//     **不提供 Update 与 Delete**
//   - 输入：`{ domain*, source*(enum: text|voice|file), content*（原文或对象引用）,
//     author*, ts*(RFC3339), metadata?{} }`
//   - 输出：`RecordID(uuidv7)`；`Get → Record{ ..., transcript?, source_ref }`
//   - 错误码：`RAW-400-001` 必填字段缺失；`RAW-403-002` 尝试修改或删除被拒（只增不改）；
//     `RAW-404-003` 记录不存在
//   - 超时与重试：写入超时 2s、重试 3 次；失败落 WAL 后补写
//   - 降级：**绝不丢失专家原始输入**——写入失败落本地预写日志并告警，
//     恢复后补写（与 C19 同构）；只增不改语义由存储层强制
//   - 依赖：C25 对象存储、C20 凭据库、旧C25 血缘与留痕记录器
//   - 指标：`aei_raw_append_total`、`aei_raw_size_bytes`、`aei_raw_wal_pending`
//   - 契约 v1。**只增不改是本组件的语义红线**，
//     任何新增写操作接口都属破坏性变更
//
// 三条本组件自己的硬边界：
//  1. **绝不丢失专家原始输入**：只要进了 WAL 就没丢，调用方可以正常继续；
//     只有 WAL 也进不去才算真丢，那时才报错。这与旧C25（血缘）同构——
//     "写入失败"不等于"这次输入作废"
//  2. **只增不改靠可判的约束落地，不靠"我们没写 Update"**：
//     接口层面确实不导出 Update/Delete，但重放路径（`Append` 带既有的 `RecordID`）
//     必须能区分"同内容幂等重放"（放行）与"换内容覆盖"（`RAW-403-002`），
//     否则"只增不改"只是一句口号
//  3. **原始内容一律走 C25，结构化记录只留 ref 与 hash**：
//     原文可能是几十 MB 的录音，塞进结构化存储会把行撑爆；
//     而且统一走对象存储后"批量导出复核"才有统一入口
//
// 关于 `Get` 返回什么：输出 Schema 写的是 `Record{ ..., transcript?, source_ref }`——
// **给转写文本，不给原始内容本体**。原始内容是音频或文件，量级不可控，
// 只给 `source_ref` 由消费方按需取；转写是文本，量级可控，读回后直接给。
//
// **本组件不 import C25 / 旧C25 / C20 的包**：契约自带端口投影，由装配层适配
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C08"

// Domain 错误码域。
const Domain = "RAW"

// 契约卡定义的错误码。
var (
	// ErrMissingField 必填字段缺失。
	ErrMissingField = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "必填字段缺失")
	// ErrImmutable 尝试修改或删除被拒（只增不改）。
	//
	// 这是本组件的语义红线落在代码里的那一处：**换内容覆盖既有 id 就是违约**。
	// 同内容重放不算（那是幂等补写），见 `AppendRequest.RecordID` 的注释。
	ErrImmutable = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "原始经验只增不改，不接受修改或删除")
	// ErrNotFound 记录不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "记录不存在")
	// ErrBadInput 请求入参非法（工程补充：source 取值越界、ts 非法、domain 写法非法、
	// 内容超限）。
	//
	// 与 ErrMissingField 的判据：**那是"没填"，这是"填了但填得不对"**。
	// 分开报是因为排障路径不同——前者查调用方漏字段，后者查取值口径。
	ErrBadInput = errors.New(errors.NewCode(Domain, errors.BadRequest, 4), "请求入参非法")
	// ErrUnavailable 依赖不可用（工程补充：C25 不可写且 WAL 也落不下）。
	//
	// **这是唯一允许 Append 失败的情形**：只要进了 WAL 就没丢，就不算失败。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 5), "原始经验无法落盘，本地预写日志也不可用")
)

// 契约卡声明的阈值。
const (
	// AppendTimeout 写入超时（契约卡：2s）。
	AppendTimeout = 2 * time.Second
	// MaxAppendRetries 写入重试次数（契约卡：3 次）。
	MaxAppendRetries = 3
	// GetTimeout 读取超时（工程补充：契约卡未声明，取同一量级）。
	GetTimeout = 2 * time.Second
)

// 工程补充的容量上限。
const (
	// MaxContentBytes 单条原始内容的字节上限。
	//
	// 超过这个量级就不是"一次专家输入"，而是应当先切分或单独归档的材料。
	MaxContentBytes = 8 << 20
	// MaxTranscriptBytes 转写文本上限。
	MaxTranscriptBytes = 1 << 20
	// MaxDomainLen domain 长度上限。
	MaxDomainLen = 128
	// MaxAuthorLen author 长度上限。
	MaxAuthorLen = 128
	// MaxMetadataKeys metadata 键数上限。
	MaxMetadataKeys = 32
	// MaxMetadataValueLen metadata 单个值的长度上限。
	MaxMetadataValueLen = 512
	// MaxExportRecords 单次导出的记录数上限。
	MaxExportRecords = 10000
	// MaxExportFilterSpan 单次导出的时间跨度上限（90 天）。
	//
	// 不加限制的话"导出全量"会把整个库读穿，而导出本来就是给复核用的，
	// 复核不会同时看三年的原始输入。
	MaxExportFilterSpan = 90 * 24 * time.Hour
)

// ---------- 枚举 ----------

// Source 原始输入的来源形态。
type Source string

const (
	// SourceText 文字输入。
	SourceText Source = "text"
	// SourceVoice 语音输入（通常带转写原文）。
	SourceVoice Source = "voice"
	// SourceFile 文件输入。
	SourceFile Source = "file"
)

// IsValidSource 判定来源形态是否合法。
func IsValidSource(s Source) bool {
	switch s {
	case SourceText, SourceVoice, SourceFile:
		return true
	}
	return false
}

// ---------- 数据结构 ----------

// Record 一条原始经验记录。
//
// **只留元信息与引用**：原始内容本体在 C25 里，这里只有 `SourceRef` 与 `Hash`。
// 这样结构化存储的行大小恒定，批量导出复核也不会把整库内容读进内存。
type Record struct {
	// ID 记录标识（uuidv7）。
	ID string `json:"id"`
	// Domain 领域（`expertise/[domain]/raw/` 中的 domain），必填。
	Domain string `json:"domain"`
	// Source 来源形态，必填。
	Source Source `json:"source"`
	// Author 输入者，必填。
	Author string `json:"author"`
	// CreatedAt 输入时刻（RFC3339），必填。
	CreatedAt time.Time `json:"created_at"`
	// SourceRef 原始内容在 C25 中的对象引用，必填。
	//
	// 输出 Schema 要求的 `source_ref` 就是它：**必须能回溯到原始对象**，
	// 否则"可完整回溯任意一次输入"这条验收要求就成了空话。
	SourceRef string `json:"source_ref"`
	// Hash 原始内容的 SHA-256（hex），必填。
	//
	// 两个用途：① 只增不改的判据（同 id 换内容即 hash 不同）② 去重与完整性核对。
	Hash string `json:"hash"`
	// Size 原始内容字节数。
	Size int64 `json:"size"`
	// ContentType 原始内容的媒体类型（便于导出与复核时判断怎么打开）。
	ContentType string `json:"content_type,omitempty"`
	// TranscriptRef 转写原文在 C25 中的对象引用；无转写时为空。
	TranscriptRef string `json:"transcript_ref,omitempty"`
	// Transcript 转写文本。**由 `Get` 读回填充，不落结构化存储**——
	// 落两遍就会出现"记录里的转写"和"对象里的转写"不一致的孤儿状态。
	Transcript string `json:"transcript,omitempty"`
	// Metadata 附加元信息（键与值都有限长）。
	Metadata map[string]string `json:"metadata,omitempty"`
	// TenantID 租户标识。
	TenantID string `json:"tenant_id,omitempty"`
	// TraceID 链路标识（便于与 C19 / 旧C25 关联）。
	TraceID string `json:"trace_id,omitempty"`
	// Degraded 本次写入是否落到了 WAL 待补写。
	//
	// **true 不等于失败**：内容已经进了本地预写日志，没丢。
	// 标出来是让调用方知道"这条还没进主库"。
	Degraded bool `json:"degraded,omitempty"`
}

// AppendRequest 追加一条原始经验。
type AppendRequest struct {
	// Domain 领域，必填。
	Domain string `json:"domain"`
	// Source 来源形态，必填。
	Source Source `json:"source"`
	// Content 原始内容本体；与 ContentRef 二者必填其一。
	Content []byte `json:"content,omitempty"`
	// ContentRef 已有对象引用（`obj://...`）；本组件不重新落盘，只登记引用。
	ContentRef string `json:"content_ref,omitempty"`
	// ContentType 媒体类型；Content 非空时用于落盘。
	ContentType string `json:"content_type,omitempty"`
	// Transcript 语音转写原文；语音输入时应当给。
	Transcript string `json:"transcript,omitempty"`
	// Author 输入者，必填。
	Author string `json:"author"`
	// CreatedAt 输入时刻（RFC3339），必填。
	//
	// 契约卡把它列为必填：**这是专家"当时说的"，不是"系统收到的"**——
	// 缺省成 now() 会把离线补录的输入时间洗掉。
	CreatedAt time.Time `json:"created_at"`
	// Metadata 附加元信息。
	Metadata map[string]string `json:"metadata,omitempty"`
	// RecordID 指定记录标识。
	//
	// **只给 WAL 补写重放用**：补写必须按原 id 重放，否则同一条输入会变成两条。
	// 该 id 已存在时：hash 相同 → 幂等重放放行；hash 不同 → `RAW-403-002`。
	RecordID string `json:"record_id,omitempty"`
	// TenantID 租户标识。
	TenantID string `json:"tenant_id"`
	// TraceID 链路标识。
	TraceID string `json:"-"`
}

// Validate 入参校验。
func (r AppendRequest) Validate() error {
	missing := make([]string, 0, 5)
	if strings.TrimSpace(r.Domain) == "" {
		missing = append(missing, "domain")
	}
	if !IsValidSource(r.Source) {
		missing = append(missing, "source")
	}
	if strings.TrimSpace(r.Author) == "" {
		missing = append(missing, "author")
	}
	if r.CreatedAt.IsZero() {
		missing = append(missing, "ts")
	}
	if len(r.Content) == 0 && strings.TrimSpace(r.ContentRef) == "" {
		missing = append(missing, "content")
	}
	if len(missing) > 0 {
		return errors.Wrap(ErrMissingField.Code, "缺少必填字段："+strings.Join(missing, "、"), nil)
	}
	if len(r.Content) > 0 && strings.TrimSpace(r.ContentRef) != "" {
		return errors.Wrap(ErrBadInput.Code, "content 与 content_ref 只能给一个", nil)
	}
	if len(r.Domain) > MaxDomainLen {
		return errors.Wrap(ErrBadInput.Code, "domain 超过 "+itoa(MaxDomainLen)+" 字符", nil)
	}
	if len(r.Author) > MaxAuthorLen {
		return errors.Wrap(ErrBadInput.Code, "author 超过 "+itoa(MaxAuthorLen)+" 字符", nil)
	}
	if len(r.Content) > MaxContentBytes {
		return errors.Wrap(ErrBadInput.Code, "原始内容超过 "+itoa(MaxContentBytes)+" 字节上限", nil)
	}
	if len(r.Transcript) > MaxTranscriptBytes {
		return errors.Wrap(ErrBadInput.Code, "转写文本超过 "+itoa(MaxTranscriptBytes)+" 字节上限", nil)
	}
	if err := checkMetadata(r.Metadata); err != nil {
		return err
	}
	return nil
}

func checkMetadata(m map[string]string) error {
	if len(m) > MaxMetadataKeys {
		return errors.Wrap(ErrBadInput.Code, "metadata 键数超过 "+itoa(MaxMetadataKeys), nil)
	}
	for k, v := range m {
		if strings.TrimSpace(k) == "" {
			return errors.Wrap(ErrBadInput.Code, "metadata 键不得为空", nil)
		}
		if len(k) > MaxMetadataValueLen || len(v) > MaxMetadataValueLen {
			return errors.Wrap(ErrBadInput.Code, "metadata 键或值超过 "+itoa(MaxMetadataValueLen)+" 字符", nil)
		}
	}
	return nil
}

// GetRequest 取一条记录。
type GetRequest struct {
	// ID 记录标识，必填。
	ID string `json:"id"`
	// TenantID 租户标识。
	TenantID string `json:"-"`
}

// Validate 入参校验。
func (r GetRequest) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return errors.Wrap(ErrMissingField.Code, "缺少必填字段：id", nil)
	}
	return nil
}

// ExportFilter 导出筛选条件。
//
// **所有字段都是"与"关系**；全为空表示导出该租户下全部记录（仍受条数上限约束）。
type ExportFilter struct {
	// Domain 领域；为空表示不限。
	Domain string `json:"domain,omitempty"`
	// Source 来源形态；为空表示不限。
	Source Source `json:"source,omitempty"`
	// Author 输入者；为空表示不限。
	Author string `json:"author,omitempty"`
	// From 起始时刻（含）。
	From *time.Time `json:"from,omitempty"`
	// To 结束时刻（含）。
	To *time.Time `json:"to,omitempty"`
}

// Validate 入参校验。
func (f ExportFilter) Validate() error {
	if f.From != nil && f.To != nil && f.To.Before(*f.From) {
		return errors.Wrap(ErrBadInput.Code, "导出时间区间非法：to 早于 from", nil)
	}
	if f.From != nil && f.To != nil && f.To.Sub(*f.From) > MaxExportFilterSpan {
		// 见 MaxExportFilterSpan 的注释：导出是给复核用的，不是全量搬运。
		return errors.Wrap(ErrBadInput.Code,
			"导出时间跨度超过 "+itoa(int(MaxExportFilterSpan.Hours()/24))+" 天上限", nil)
	}
	return nil
}

// ExportRequest 导出请求。
type ExportRequest struct {
	// Filter 筛选条件。
	Filter ExportFilter `json:"filter"`
	// TenantID 租户标识。
	TenantID string `json:"-"`
	// TraceID 链路标识。
	TraceID string `json:"-"`
}

// ExportJob 一个导出任务。
type ExportJob struct {
	// ID 任务标识（同时是导出产物的可回溯标识）。
	ID string `json:"id"`
	// Status 任务状态：done | failed。
	//
	// 本版导出是同步完成的（量级受 MaxExportRecords 约束），
	// 所以只有这两个终态——**不引入"进行中"这种说不清什么时候结束的状态**。
	Status string `json:"status"`
	// Ref 导出产物的对象引用；failed 时为空。
	Ref string `json:"ref,omitempty"`
	// Count 导出的记录条数。
	Count int `json:"count"`
	// Reason 失败原因。
	Reason string `json:"reason,omitempty"`
}

// 导出任务状态。
const (
	// ExportDone 已完成。
	ExportDone = "done"
	// ExportFailed 失败。
	ExportFailed = "failed"
)

// ---------- 端口 ----------

// ContentStore 原始内容存储端口（C25 投影）。
//
// **只增不改**：本组件不要求它提供删除，也不要覆盖写——
// 覆盖一个已存在的 key 等于把专家的原始输入换掉。
type ContentStore interface {
	// Put 写入一段内容并返回对象引用；`key` 由实现决定，调用方只看返回的 ref。
	Put(ctx context.Context, key string, body []byte, contentType string) (string, error)
	// Get 按对象引用读回内容。
	Get(ctx context.Context, ref string) ([]byte, error)
}

// Store 记录元信息存储端口（C23 投影）。**只有追加与读取**。
type Store interface {
	// Append 追加一条记录；同 id 已存在时返回 ErrImmutable（除幂等重放）。
	Append(ctx context.Context, r Record) error
	// Get 按 id 取一条记录；不存在返回 ErrNotFound。
	Get(ctx context.Context, id string) (Record, error)
	// List 按筛选条件列出记录（按 CreatedAt 升序，稳定）。
	List(ctx context.Context, filter ExportFilter, tenantID string, limit int) ([]Record, error)
	// Exists 判定 id 是否已存在；返回已存在记录的 hash。
	Exists(ctx context.Context, id string) (string, bool, error)
}

// WAL 本地预写端口：**写入失败时的最后一站**。
type WAL interface {
	// Enqueue 把记录放入待补写队列。
	Enqueue(ctx context.Context, r Record) error
	// Pending 待补写条数。
	Pending() int
	// Drain 取出全部待补写记录并清空队列（补写用）。
	Drain(ctx context.Context) ([]Record, error)
}

// Alerter 告警端口。
type Alerter interface {
	Alert(ctx context.Context, level, message string)
}

// Archive 是 C08 的对外契约。
type Archive interface {
	// Append 追加一条原始经验；返回记录标识。
	Append(ctx context.Context, req AppendRequest) (string, error)
	// Get 取一条记录（含读回的转写文本）。
	Get(ctx context.Context, req GetRequest) (Record, error)
	// Export 按筛选条件导出；返回任务标识。
	Export(ctx context.Context, req ExportRequest) (string, error)
	// ExportJob 查导出任务（工程补充：没有它，JobID 无法消费）。
	ExportJob(ctx context.Context, jobID string) (ExportJob, error)
	// Flush 把 WAL 中待补写的记录写回主库（工程补充：恢复后的补写触发点）。
	Flush(ctx context.Context) (int, error)
	// Health 三态健康检查。
	Health() health.Report
}

// 常量。
const (
	// ArchiveVersion 存档口径版本（随记录回带，便于事后对账"按哪版口径存的"）。
	ArchiveVersion = "raw@1"
	// LandingModule 血缘落点模块：与 C11 的 `expertise` 域对齐。
	LandingModule = "expertise"
	// SourceSystemName 血缘里的来源系统名。
	SourceSystemName = "expert-input"
)

// LandingRefOf 血缘落点引用 `raw:<domain>`。
//
// 带上 domain 而不是只写 `raw`：同一租户下不同领域的原始经验是不同批资产，
// 落点不同才不会被 旧C25 判成"同落点但来源不同"的冲突。
func LandingRefOf(domain string) string { return "raw:" + domain }

// itoa 小整数转字符串（避免为一条报错引入 strconv）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
