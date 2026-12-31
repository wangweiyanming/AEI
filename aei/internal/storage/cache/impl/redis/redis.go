// Package redis 是 C24 缓存与会话存储的 **Redis 实现**（标准与规模化形态的默认实现）。
//
// 依据 6.6.5 与 6.1.1：Redis 以**独立外部服务**接入——框架通过 RESP 协议网络访问它，
// **不链接其服务端代码、不分发其二进制、不把它作为服务端组件纳入依赖树**；因此其
// 许可（RSAL / SSPL）**不构成框架的授权负担**，客户也不需要为此取得任何授权。
// 客户端库 github.com/redis/go-redis/v9 为 BSD-2-Clause，落在 6.10.3 允许清单内。
//
// 兼容性：Valkey、以及各家云厂商的 Redis 协议兼容服务（Tair / ElastiCache 等）
// 走**同一个 C24 契约**，切换只改连接配置、不改代码。
//
// 三条降级语义与 impl/memory 完全一致，两者共用同一套契约测试：
//  1. 缓存不可用→返回 ErrUnavailable 并计 degraded，由调用方回源 C23，绝不返回脏数据
//  2. 分布式锁以 fencing token（全局单调递增序号）+ Lua 比较删除保证不失效
//  3. 限流计数丢失时按保守策略限流，而非放行
package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	cache "github.com/aei/aei/internal/storage/cache/contract"
)

// AddrEnv 连接地址的环境变量名。
const AddrEnv = "AEI_REDIS_ADDR"

// UsernameEnv / PasswordEnv 凭据的环境变量名。
//
// 与 Addr 同一套「环境变量优先、文件兜底」的合并规则（见 boot 的
// resolveStorage）——「站点配地址、口令留在部署环境」是合法组合，
// 与 S3 密钥同一条先例。口令**只在进程内使用，任何输出不回显**。
const (
	UsernameEnv = "AEI_REDIS_USERNAME"
	PasswordEnv = "AEI_REDIS_PASSWORD"
)

// DefaultAddr 默认连接地址。
const DefaultAddr = "127.0.0.1:6379"

// fenceSeqKey 是 fencing token 的序号键。它带 aei: 前缀，落在契约的命名空间内。
const fenceSeqKey = "aei:_lockseq"

// Options 连接参数。零值取 Defaults()。
type Options struct {
	Addr         string
	Username     string
	Password     string
	DB           int
	PoolSize     int
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
}

// Defaults 返回契约阈值对齐的默认连接参数。
func Defaults() Options {
	return Options{
		Addr:         Addr(),
		PoolSize:     32,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  cache.TimeoutOp,
		WriteTimeout: cache.TimeoutOp,
	}
}

// Addr 返回连接地址；未显式设置时读 AEI_REDIS_ADDR，再退回本机默认端口。
func Addr() string {
	if v := os.Getenv(AddrEnv); v != "" {
		return v
	}
	return DefaultAddr
}

func (o Options) fill() Options {
	d := Defaults()
	if o.Addr == "" {
		o.Addr = d.Addr
	}
	if o.PoolSize <= 0 {
		o.PoolSize = d.PoolSize
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = d.DialTimeout
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = d.ReadTimeout
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = d.WriteTimeout
	}
	return o
}

// Cache 是 C24 的 Redis 实现。
type Cache struct {
	client *goredis.Client
	owns   bool // 是否由本对象负责关闭连接

	reg      metrics.Registry
	lookups  metrics.Counter
	hits     metrics.Counter
	conflict metrics.Counter
	throttle metrics.Counter
	degraded metrics.Counter

	mu     sync.Mutex
	closed bool
}

// Open 建立连接并返回 C24 实现。closeFn 由调用方负责调用（通常为进程退出时）。
func Open(opts Options, reg metrics.Registry) (*Cache, error) {
	opts = opts.fill()
	client := goredis.NewClient(&goredis.Options{
		Addr:         opts.Addr,
		Username:     opts.Username,
		Password:     opts.Password,
		DB:           opts.DB,
		PoolSize:     opts.PoolSize,
		DialTimeout:  opts.DialTimeout,
		ReadTimeout:  opts.ReadTimeout,
		WriteTimeout: opts.WriteTimeout,
	})
	c := newCache(client, reg)
	c.owns = true
	return c, nil
}

// New 用既有客户端构造实现，供测试注入（如指向 miniredis）与复用连接池。
func New(client *goredis.Client, reg metrics.Registry) *Cache {
	return newCache(client, reg)
}

func newCache(client *goredis.Client, reg metrics.Registry) *Cache {
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Cache{
		client:   client,
		reg:      reg,
		lookups:  reg.Counter("aei_cache_lookup_total"),
		hits:     reg.Counter("aei_cache_hit_total"),
		conflict: reg.Counter(cache.MetricLockConflict),
		throttle: reg.Counter(cache.MetricThrottleTotal),
		degraded: reg.Counter(cache.MetricDegradedTotal),
	}
}

// Client 暴露底层客户端，供运维脚本与基准测试使用（不用于业务调用）。
func (c *Cache) Client() *goredis.Client { return c.client }

// Close 关闭连接。关闭后所有操作返回 ErrUnavailable，触发调用方回源——
// 绝不返回已失效的脏数据。
func (c *Cache) Close() error {
	c.mu.Lock()
	c.closed = true
	owns := c.owns
	c.mu.Unlock()
	if owns {
		return c.client.Close()
	}
	return nil
}

// FlushDB 清空当前库。**仅供测试与运维**，本方法不做任何鉴权——
// 生产环境调用须经 C26 授权与 C21 审计，不得直接暴露给业务路径。
func (c *Cache) FlushDB(ctx context.Context) error {
	return c.client.FlushDB(ctx).Err()
}

func (c *Cache) alive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *Cache) opCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cache.TimeoutOp)
}

// markDegraded 记录一次降级并抬升 degraded 计数。
func (c *Cache) markDegraded() {
	c.degraded.Inc()
}

// unavailable 把后端错误统一翻译为契约错误码 CAC-503-004，
// 不透出底层驱动细节（避免把连接串一类信息带进错误面）。
func unavailable() error {
	return errors.New(cache.ErrUnavailable.Code, cache.ErrUnavailable.Message)
}

func (c *Cache) Get(ctx context.Context, req cache.GetRequest) (cache.GetResult, error) {
	if err := cache.ValidateKey(req.Key); err != nil {
		return cache.GetResult{}, err
	}
	if !c.alive() {
		c.markDegraded()
		return cache.GetResult{}, unavailable()
	}
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	c.lookups.Inc()
	v, err := c.client.Get(ctx, req.Key).Bytes()
	if err != nil {
		if stderrors.Is(err, goredis.Nil) {
			// 未命中不是错误：返回 Hit=false，由调用方回源。
			return cache.GetResult{Hit: false}, nil
		}
		c.markDegraded()
		return cache.GetResult{}, unavailable()
	}
	c.hits.Inc()
	return cache.GetResult{Hit: true, Value: v}, nil
}

func (c *Cache) Set(ctx context.Context, req cache.SetRequest) error {
	if err := cache.ValidateKey(req.Key); err != nil {
		return err
	}
	if err := cache.ValidateTTL(req.TTL); err != nil {
		return errors.New(cache.ErrBadKey.Code, cache.ErrBadKey.Message).WithDetail("ttl", req.TTL.String())
	}
	if len(req.Value) > cache.MaxValueBytes {
		return errors.New(cache.ErrBadKey.Code, "单值超过 1MB，大对象请走 C25 对象存储")
	}
	if !c.alive() {
		c.markDegraded()
		return unavailable()
	}
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	if req.NX {
		ok, err := c.client.SetNX(ctx, req.Key, req.Value, req.TTL).Result()
		if err != nil {
			c.markDegraded()
			return unavailable()
		}
		if !ok {
			c.conflict.Inc()
			return errors.New(cache.ErrLockHeld.Code, "key 已存在且指定了 NX").AsRetryable(false)
		}
		return nil
	}
	if err := c.client.Set(ctx, req.Key, req.Value, req.TTL).Err(); err != nil {
		c.markDegraded()
		return unavailable()
	}
	return nil
}

func (c *Cache) Delete(ctx context.Context, key string) error {
	if err := cache.ValidateKey(key); err != nil {
		return err
	}
	if !c.alive() {
		c.markDegraded()
		return unavailable()
	}
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	if err := c.client.Del(ctx, key).Err(); err != nil {
		c.markDegraded()
		return unavailable()
	}
	return nil
}

// releaseScript 比较 token 后再删除：只有持有者能释放自己的锁。
// 返回 -1 表示锁不存在或已过期，0 表示 token 不匹配，1 表示已释放。
var releaseScript = goredis.NewScript(`
if redis.call("exists", KEYS[1]) == 0 then
  return -1
end
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("del", KEYS[1])
end
return 0
`)

func (c *Cache) Acquire(ctx context.Context, req cache.AcquireRequest) (cache.Lease, error) {
	if err := cache.ValidateKey(req.Key); err != nil {
		return cache.Lease{}, err
	}
	if err := cache.ValidateTTL(req.TTL); err != nil {
		return cache.Lease{}, errors.New(cache.ErrBadKey.Code, cache.ErrBadKey.Message)
	}
	if !c.alive() {
		c.markDegraded()
		return cache.Lease{}, unavailable()
	}
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	// fencing token：序号全局单调递增，下游据此拒绝过期持有者的写入。
	seq, err := c.client.Incr(ctx, fenceSeqKey).Result()
	if err != nil {
		c.markDegraded()
		return cache.Lease{}, unavailable()
	}
	token := fmt.Sprintf("%s:%016x", newToken(), uint64(seq))
	ok, err := c.client.SetNX(ctx, req.Key, token, req.TTL).Result()
	if err != nil {
		c.markDegraded()
		return cache.Lease{}, unavailable()
	}
	if !ok {
		c.conflict.Inc()
		// 锁获取失败不重试，立即返回，由调用方决定（契约卡明确规定）。
		return cache.Lease{}, errors.New(cache.ErrLockHeld.Code, cache.ErrLockHeld.Message).AsRetryable(false)
	}
	return cache.Lease{Token: token, ExpiresAt: time.Now().Add(req.TTL)}, nil
}

func (c *Cache) Release(ctx context.Context, req cache.ReleaseRequest) error {
	if err := cache.ValidateKey(req.Key); err != nil {
		return err
	}
	if strings.TrimSpace(req.Token) == "" {
		return errors.New(cache.ErrBadKey.Code, "释放锁必须携带 token")
	}
	if !c.alive() {
		c.markDegraded()
		return unavailable()
	}
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	n, err := releaseScript.Run(ctx, c.client, []string{req.Key}, req.Token).Int()
	if err != nil {
		c.markDegraded()
		return unavailable()
	}
	switch n {
	case 1:
		return nil
	case -1:
		return errors.New(cache.ErrNotFound.Code, "锁不存在或已过期")
	default:
		// fencing：token 不匹配说明持有者已变更，拒绝释放。
		return errors.New(cache.ErrLockHeld.Code, "fencing token 不匹配，拒绝释放他人持有的锁")
	}
}

// incrScript 窗口计数：首次自增时设置过期时间，保证窗口自动滚动而非永久累加。
var incrScript = goredis.NewScript(`
local c = redis.call("incr", KEYS[1])
if c == 1 then
  redis.call("pexpire", KEYS[1], ARGV[1])
end
return c
`)

func (c *Cache) Incr(ctx context.Context, req cache.IncrRequest) (cache.IncrResult, error) {
	if err := cache.ValidateKey(req.Key); err != nil {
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
	ctx, cancel := c.opCtx(ctx)
	defer cancel()
	ms := req.Window.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	n, err := incrScript.Run(ctx, c.client, []string{req.Key}, ms).Int64()
	if err != nil {
		// 计数不可用时同样保守限流——不得因为拿不到计数就放行。
		c.throttle.Inc()
		return cache.IncrResult{Count: 0, Limited: true}, nil
	}
	limited := req.Limit > 0 && n > req.Limit
	if limited {
		c.throttle.Inc()
	}
	return cache.IncrResult{Count: n, Limited: limited}, nil
}

// Health 三态：PING 通过为 healthy；不可达为 down（调用方须回源 C23）。
func (c *Cache) Health() health.Report {
	checks := []health.Check{}
	if !c.alive() {
		checks = append(checks, health.Check{Name: "backend", Status: health.Down, Detail: "缓存已关闭，调用方须回源 C23"})
		return health.Aggregate(cache.Component, checks...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cache.TimeoutOp)
	defer cancel()
	if err := c.client.Ping(ctx).Err(); err != nil {
		checks = append(checks, health.Check{
			Name:   "backend",
			Status: health.Down,
			Detail: "redis 不可达，调用方须回源 C23",
		})
		return health.Aggregate(cache.Component, checks...)
	}
	pool := c.client.PoolStats()
	checks = append(checks, health.Check{
		Name:   "backend",
		Status: health.Healthy,
		Detail: "addr=" + c.client.Options().Addr,
	})
	checks = append(checks, health.Check{
		Name:   "pool",
		Status: health.Healthy,
		Detail: "hits=" + itoa(int(pool.Hits)) + " misses=" + itoa(int(pool.Misses)) +
			" timeouts=" + itoa(int(pool.Timeouts)),
	})
	return health.Aggregate(cache.Component, checks...)
}

func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tk0"
	}
	return hex.EncodeToString(b[:])
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
