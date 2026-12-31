// Package contract 定义 **C24 缓存与会话存储**（Cache Service）的接口契约。
//
// 契约来源：设计文档 5.18（第四批契约卡）。
//
//   - 职责：承载热点数据、短期会话状态与分布式锁；支撑幂等键（旧C34）与限流计数
//   - 接口：Get / Set / Acquire / Incr（均为同步调用）
//   - 错误码：CAC-400-001 key 非法或 TTL 越界／CAC-409-002 锁已被占用／
//     CAC-404-003 key 不存在或已过期／CAC-503-004 缓存后端不可用
//   - 超时：单次 200ms、重试 2 次；锁获取失败不重试（立即返回，由调用方决定）
//   - 降级：缓存不可用→回源 C23 并标记 degraded，绝不返回脏数据或假命中；
//     分布式锁以 fencing token 保证不失效；限流计数丢失时按保守策略限流，而非放行
//   - 指标：aei_cache_hit_ratio / aei_cache_lock_conflict_total /
//     aei_cache_throttle_total / aei_cache_degraded_total
//   - 版本：契约 v1。标准与规模化形态默认实现为 Redis；Valkey 等 Redis 协议兼容服务为可替换实现，
//     只改连接配置不改代码。单机模式可回落 aei-core 进程内实现。
//     选型依据见 6.1.1（四项判据：授权 / 性能 / 稳定性 / 普遍使用度）。
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C24"

// Domain 错误码域。
const Domain = "CAC"

// 契约卡定义的错误码。
var (
	// ErrBadKey key 非法或 TTL 越界。
	ErrBadKey = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "key 非法或 TTL 越界")
	// ErrLockHeld 锁已被占用（获取失败），不可重试。
	ErrLockHeld = errors.New(errors.NewCode(Domain, errors.Conflict, 2), "锁已被占用")
	// ErrNotFound key 不存在或已过期。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "key 不存在或已过期")
	// ErrUnavailable 缓存后端不可用。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "缓存后端不可用")
)

// 契约卡声明的超时阈值。
const (
	TimeoutOp     = 200 * time.Millisecond
	MaxTTL        = 7 * 24 * time.Hour // TTL 上限：超过即视为会话泄漏
	MinTTL        = time.Second
	KeyPrefix     = "aei:"
	MaxKeyLength  = 512
	MaxValueBytes = 1 << 20 // 单值上限 1MB，缓存不承载大对象（大对象走 C25）
)

// GetRequest 读取请求。
type GetRequest struct {
	Key string `json:"key"`
}

// GetResult 读取结果。Hit=false 时调用方须回源（C23）并不得把未命中当作空值使用。
type GetResult struct {
	Hit   bool   `json:"hit"`
	Value []byte `json:"value,omitempty"`
}

// SetRequest 写入请求。NX 为 true 时仅在 key 不存在时写入（用于幂等键占位）。
type SetRequest struct {
	Key   string        `json:"key"`
	Value []byte        `json:"value"`
	TTL   time.Duration `json:"ttl_seconds"`
	NX    bool          `json:"nx,omitempty"`
}

// AcquireRequest 获取分布式锁。
type AcquireRequest struct {
	Key   string        `json:"key"`
	Owner string        `json:"owner"`
	TTL   time.Duration `json:"ttl_seconds"`
}

// Lease 锁租约。Token 是单调递增的 fencing token——下游据此拒绝过期持有者的写入，
// 保证"分布式锁在高并发下不失效"。
type Lease struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ReleaseRequest 释放锁；Token 不匹配则拒绝，防止误释放他人持有的锁。
type ReleaseRequest struct {
	Key   string `json:"key"`
	Token string `json:"token"`
}

// IncrRequest 窗口计数。Limit>0 时返回是否已被限流。
type IncrRequest struct {
	Key            string        `json:"key"`
	Window         time.Duration `json:"window_seconds"`
	Limit          int64         `json:"limit,omitempty"`
	IdempotencyKey string        `json:"idempotency_key,omitempty"`
}

// IncrResult 计数结果。
// 契约卡降级语义：限流计数丢失时按保守策略限流，而非放行——故 Limited 在
// 后端异常时为 true。
type IncrResult struct {
	Count   int64 `json:"count"`
	Limited bool  `json:"limited"`
}

// Cache 是 C24 的对外契约。
type Cache interface {
	Get(ctx context.Context, req GetRequest) (GetResult, error)
	Set(ctx context.Context, req SetRequest) error
	Delete(ctx context.Context, key string) error
	Acquire(ctx context.Context, req AcquireRequest) (Lease, error)
	Release(ctx context.Context, req ReleaseRequest) error
	Incr(ctx context.Context, req IncrRequest) (IncrResult, error)
	Health() health.Report
}

// 指标名。
const (
	MetricHitRatio      = "aei_cache_hit_ratio"
	MetricLockConflict  = "aei_cache_lock_conflict_total"
	MetricThrottleTotal = "aei_cache_throttle_total"
	MetricDegradedTotal = "aei_cache_degraded_total"
)

// ValidateKey 校验键名。所有实现共用同一份判据——分散到各 impl 会出现
// "一个实现严、另一个实现松"的分叉，届时替换实现即改变行为。
func ValidateKey(k string) error {
	if !strings.HasPrefix(k, KeyPrefix) {
		return errors.New(ErrBadKey.Code, "key 必须以 "+KeyPrefix+" 开头（命名空间前缀）")
	}
	if len(k) > MaxKeyLength {
		return errors.New(ErrBadKey.Code, "key 超长")
	}
	return nil
}

// ValidateTTL 校验 TTL 上下限。与 ValidateKey 同理，由契约统一判定。
func ValidateTTL(ttl time.Duration) error {
	if ttl < MinTTL || ttl > MaxTTL {
		return errors.New(ErrBadKey.Code, "TTL 越界")
	}
	return nil
}
