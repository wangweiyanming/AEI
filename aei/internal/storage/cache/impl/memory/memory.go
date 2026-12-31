// Package memory 是 C24 的进程内实现，用于单机形态与契约测试。
//
// 依据契约卡：单机模式可回落 aei-core 进程内实现；规模化形态换成 Valkey
// 两者共用同一套契约测试。
//
// 三条降级语义在本实现中逐条落地：
//  1. 缓存不可用→回源 C23 并标记 degraded，绝不返回脏数据或假命中
//     ——本实现不可用时返回 ErrUnavailable，由调用方回源，不返回过期值
//  2. 分布式锁以 fencing token 保证不失效——token 全局单调递增
//  3. 限流计数丢失时按保守策略限流，而非放行
package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	cache "github.com/aei/aei/internal/storage/cache/contract"
)

// Cache 进程内缓存。
type Cache struct {
	mu       sync.Mutex
	entries  map[string]entry
	locks    map[string]lockEntry
	counters map[string]counterEntry
	fence    uint64
	closed   bool

	reg      metrics.Registry
	lookups  metrics.Counter
	hits     metrics.Counter
	conflict metrics.Counter
	throttle metrics.Counter
	degraded metrics.Counter
}

type entry struct {
	value  []byte
	expiry time.Time
}

type lockEntry struct {
	owner    string
	token    string
	expiry   time.Time
	sequence uint64
}

type counterEntry struct {
	count   int64
	expiry  time.Time
	limited bool
}

// New 创建进程内缓存。
func New(reg metrics.Registry) *Cache {
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Cache{
		entries:  map[string]entry{},
		locks:    map[string]lockEntry{},
		counters: map[string]counterEntry{},
		reg:      reg,
		lookups:  reg.Counter("aei_cache_lookup_total"),
		hits:     reg.Counter("aei_cache_hit_total"),
		conflict: reg.Counter(cache.MetricLockConflict),
		throttle: reg.Counter(cache.MetricThrottleTotal),
		degraded: reg.Counter(cache.MetricDegradedTotal),
	}
}

// Close 关闭缓存。关闭后所有操作返回 ErrUnavailable，触发调用方回源——
// 绝不返回已失效的脏数据。
func (c *Cache) Close() {
	c.mu.Lock()
	c.closed = true
	c.entries = map[string]entry{}
	c.locks = map[string]lockEntry{}
	c.counters = map[string]counterEntry{}
	c.mu.Unlock()
}

func (c *Cache) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *Cache) Get(ctx context.Context, req cache.GetRequest) (cache.GetResult, error) {
	if err := validateKey(req.Key); err != nil {
		return cache.GetResult{}, err
	}
	if !c.alive() {
		c.degraded.Inc()
		return cache.GetResult{}, errors.New(cache.ErrUnavailable.Code, cache.ErrUnavailable.Message)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups.Inc()
	e, ok := c.entries[req.Key]
	if !ok || time.Now().After(e.expiry) {
		if ok {
			delete(c.entries, req.Key) // 过期立即清理，避免读到脏数据
		}
		return cache.GetResult{Hit: false}, nil
	}
	c.hits.Inc()
	out := make([]byte, len(e.value))
	copy(out, e.value)
	return cache.GetResult{Hit: true, Value: out}, nil
}

func (c *Cache) Set(ctx context.Context, req cache.SetRequest) error {
	if err := validateKey(req.Key); err != nil {
		return err
	}
	if req.TTL < cache.MinTTL || req.TTL > cache.MaxTTL {
		return errors.New(cache.ErrBadKey.Code, cache.ErrBadKey.Message).WithDetail("ttl", req.TTL.String())
	}
	if len(req.Value) > cache.MaxValueBytes {
		return errors.New(cache.ErrBadKey.Code, "单值超过 1MB，大对象请走 C25 对象存储")
	}
	if !c.alive() {
		c.degraded.Inc()
		return errors.New(cache.ErrUnavailable.Code, cache.ErrUnavailable.Message)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.NX {
		if e, ok := c.entries[req.Key]; ok && time.Now().Before(e.expiry) {
			return errors.New(cache.ErrLockHeld.Code, "key 已存在且指定了 NX").AsRetryable(false)
		}
	}
	v := make([]byte, len(req.Value))
	copy(v, req.Value)
	c.entries[req.Key] = entry{value: v, expiry: time.Now().Add(req.TTL)}
	return nil
}

func (c *Cache) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
	return nil
}

func (c *Cache) Acquire(ctx context.Context, req cache.AcquireRequest) (cache.Lease, error) {
	if err := validateKey(req.Key); err != nil {
		return cache.Lease{}, err
	}
	if req.TTL < cache.MinTTL || req.TTL > cache.MaxTTL {
		return cache.Lease{}, errors.New(cache.ErrBadKey.Code, cache.ErrBadKey.Message)
	}
	if !c.alive() {
		c.degraded.Inc()
		return cache.Lease{}, errors.New(cache.ErrUnavailable.Code, cache.ErrUnavailable.Message)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if cur, ok := c.locks[req.Key]; ok && now.Before(cur.expiry) {
		c.conflict.Inc()
		// 锁获取失败不重试，立即返回，由调用方决定（契约卡明确规定）。
		return cache.Lease{}, errors.New(cache.ErrLockHeld.Code, cache.ErrLockHeld.Message).AsRetryable(false)
	}
	c.fence++
	token := newToken()
	c.locks[req.Key] = lockEntry{
		owner:    req.Owner,
		token:    token,
		expiry:   now.Add(req.TTL),
		sequence: c.fence,
	}
	return cache.Lease{Token: token + ":" + hexSeq(c.fence), ExpiresAt: now.Add(req.TTL)}, nil
}

func (c *Cache) Release(ctx context.Context, req cache.ReleaseRequest) error {
	if err := validateKey(req.Key); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.locks[req.Key]
	if !ok {
		return errors.New(cache.ErrNotFound.Code, "锁不存在或已过期")
	}
	if req.Token != "" && !strings.HasPrefix(req.Token, cur.token) {
		// fencing：token 不匹配说明持有者已变更，拒绝释放。
		return errors.New(cache.ErrLockHeld.Code, "fencing token 不匹配，拒绝释放他人持有的锁")
	}
	delete(c.locks, req.Key)
	return nil
}

func (c *Cache) Incr(ctx context.Context, req cache.IncrRequest) (cache.IncrResult, error) {
	if err := validateKey(req.Key); err != nil {
		return cache.IncrResult{}, err
	}
	if req.Window <= 0 {
		return cache.IncrResult{}, errors.New(cache.ErrBadKey.Code, "窗口时长必须为正")
	}
	if !c.alive() {
		// 计数丢失：按保守策略限流，而非放行（契约卡降级语义）。
		c.throttle.Inc()
		return cache.IncrResult{Count: 0, Limited: true}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	e, ok := c.counters[req.Key]
	if !ok || now.After(e.expiry) {
		e = counterEntry{count: 0, expiry: now.Add(req.Window)}
	}
	e.count++
	limited := false
	if req.Limit > 0 && e.count > req.Limit {
		limited = true
		c.throttle.Inc()
	}
	c.counters[req.Key] = e
	return cache.IncrResult{Count: e.count, Limited: limited}, nil
}

// Health 三态：正常 healthy；发生过降级（Close 或后端不可用）为 degraded/down。
func (c *Cache) Health() health.Report {
	checks := []health.Check{{Name: "backend", Status: health.Healthy}}
	c.mu.Lock()
	closed := c.closed
	entries := len(c.entries)
	locks := len(c.locks)
	c.mu.Unlock()
	if closed {
		checks[0] = health.Check{Name: "backend", Status: health.Down, Detail: "缓存已关闭，调用方须回源 C23"}
	}
	checks = append(checks, health.Check{
		Name:   "state",
		Status: health.Healthy,
		Detail: "entries=" + itoa(entries) + " locks=" + itoa(locks),
	})
	return health.Aggregate("C24", checks...)
}

// validateKey 委托契约的统一判据，避免与 impl/redis 分叉。
func validateKey(k string) error {
	return cache.ValidateKey(k)
}

func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tk0"
	}
	return hex.EncodeToString(b[:])
}

func hexSeq(v uint64) string {
	var b [8]byte
	for i := 7; i >= 0; i-- {
		b[i] = byte(v & 0xff)
		v >>= 8
	}
	return hex.EncodeToString(b[:])
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
