// Package contract 定义 **C25 对象存储适配器**（Object Storage Adapter）的接口契约。
//
// 契约来源：设计文档 5.18（第四批契约卡）。
//
//   - 职责：承载原始文件与非结构化对象；同时服务输入模块（旧C19/旧C21/旧C22 的落盘）与文档管理（旧C43）
//   - 接口：Put / Get / Delete / Presign（同步调用，大对象分片上传）
//   - 错误码：OBJ-404-001 对象不存在／OBJ-422-002 checksum 校验失败或分片不完整／
//     OBJ-403-003 越权访问，或本地模式下被要求外传／OBJ-503-004 存储后端不可用
//   - 超时：小对象 10s、大对象每分片 60s；写入重试 3 次指数退避；分片上传支持断点续传
//   - 降级：本地模式下不触发任何外部网络上传（策略阻断 OBJ-403-003，可用抓包验证）；
//     删除同步清理引用避免孤儿对象；后端不可用时不产生半成品对象
//   - 指标：aei_obj_put_total / aei_obj_get_total / aei_obj_bytes_total / aei_obj_orphan_total
//   - 版本：契约 v1；**S3 兼容 API 是唯一契约**，本地文件系统只是它的一个 impl
package contract

import (
	"context"
	"io"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C25"

// Domain 错误码域。
const Domain = "OBJ"

// 契约卡定义的错误码。
var (
	// ErrNotFound 对象不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 1), "对象不存在")
	// ErrChecksum checksum 校验失败或分片不完整。
	ErrChecksum = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "checksum 校验失败或分片不完整")
	// ErrForbidden 越权访问，或本地模式下被要求外传。
	ErrForbidden = errors.New(errors.NewCode(Domain, errors.Forbidden, 3), "越权访问，或本地模式下被要求外传")
	// ErrUnavailable 存储后端不可用。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "存储后端不可用")
)

// 契约卡声明的超时阈值。
const (
	TimeoutSmall  = 10 * time.Second
	TimeoutChunk  = 60 * time.Second
	ChunkSize     = 8 << 20 // 分片大小 8MB
	MaxObjectSize = 5 << 30 // 单对象上限 5GB
)

// PutRequest 写入请求。Size 必须与实际字节数一致（用于完整性校验）。
type PutRequest struct {
	Bucket      string            `json:"bucket"`
	Key         string            `json:"key"`
	Body        io.Reader         `json:"-"`
	Checksum    string            `json:"checksum,omitempty"` // hex(SHA-256)
	ContentType string            `json:"content_type,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	// LocalOnly 为 true 时，写入绝不允许落到外部网络（本地模式硬约束）。
	LocalOnly bool `json:"local_only,omitempty"`
}

// ObjectRef 对象引用。契约要求 source_ref 必须能回溯到 C25 的原始对象，
// 故 locator 中的 source_ref 直接采用 Bucket + Key。
type ObjectRef struct {
	Bucket    string    `json:"bucket"`
	Key       string    `json:"key"`
	Size      int64     `json:"size"`
	Checksum  string    `json:"checksum"`
	ETag      string    `json:"etag"`
	StoredAt  time.Time `json:"stored_at"`
	LocalOnly bool      `json:"local_only,omitempty"`
}

// DeleteRequest 删除请求。
type DeleteRequest struct {
	Ref ObjectRef `json:"ref"`
	// Cascade 同步清理引用，避免孤儿对象（与 旧C43 的 orphan 告警联动）。
	Cascade bool `json:"cascade,omitempty"`
}

// PresignRequest 预签名 URL 请求。
type PresignRequest struct {
	Ref  ObjectRef     `json:"ref"`
	TTL  time.Duration `json:"ttl_seconds"`
	Mode string        `json:"mode"` // read | write
}

// PresignResult 预签名结果。
type PresignResult struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ObjectStore 是 C25 的对外契约。
type ObjectStore interface {
	Put(ctx context.Context, req PutRequest) (ObjectRef, error)
	Get(ctx context.Context, ref ObjectRef) (io.ReadCloser, error)
	Delete(ctx context.Context, req DeleteRequest) error
	Presign(ctx context.Context, req PresignRequest) (PresignResult, error)
	Health() health.Report
}

// 指标名。
const (
	MetricPutTotal    = "aei_obj_put_total"
	MetricGetTotal    = "aei_obj_get_total"
	MetricBytesTotal  = "aei_obj_bytes_total"
	MetricOrphanTotal = "aei_obj_orphan_total"
)
