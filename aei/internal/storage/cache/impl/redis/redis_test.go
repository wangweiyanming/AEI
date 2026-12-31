package redis

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	aerrors "github.com/aei/aei/internal/platform/errors"
	cache "github.com/aei/aei/internal/storage/cache/contract"
)

// newTestCache 用进程内 miniredis 起一个确定可复现的 Redis 替身。
//
// 与 C23 用内存 SQLite 跑契约用例同理：契约测试不依赖任何外部服务，
// CI 每次都能跑；真实 Redis 的验证由 test/contract 的 redis-real 子用例
// （设 AEI_TEST_REDIS_ADDR）与 make bench.cache 承担。
func newTestCache(t *testing.T) *Cache {
	t.Helper()
	srv := miniredis.RunT(t)
	c, err := Open(Options{Addr: srv.Addr()}, nil)
	if err != nil {
		t.Fatalf("连接 miniredis 失败：%v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestGetSetRoundTrip(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, err := c.Get(ctx, cache.GetRequest{Key: "aei:k"})
	if err != nil || !got.Hit || string(got.Value) != "v" {
		t.Fatalf("读取失败：%#v err=%v", got, err)
	}
	// 未命中不得返回脏数据或假命中。
	miss, err := c.Get(ctx, cache.GetRequest{Key: "aei:none"})
	if err != nil || miss.Hit || miss.Value != nil {
		t.Fatalf("未命中结果异常：%#v err=%v", miss, err)
	}
	// 删除后不得再读到。
	if err := c.Delete(ctx, "aei:k"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if got, err := c.Get(ctx, cache.GetRequest{Key: "aei:k"}); err != nil || got.Hit {
		t.Fatalf("删除后不应命中：%#v err=%v", got, err)
	}
}

// TestTTLExpiry 验证 TTL 到期后不得再读到——过期数据等同脏数据。
func TestTTLExpiry(t *testing.T) {
	ctx := context.Background()
	srv := miniredis.RunT(t)
	c, err := Open(Options{Addr: srv.Addr()}, nil)
	if err != nil {
		t.Fatalf("连接 miniredis 失败：%v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if err := c.Set(ctx, cache.SetRequest{Key: "aei:short", Value: []byte("v"), TTL: 2 * time.Second}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if got, _ := c.Get(ctx, cache.GetRequest{Key: "aei:short"}); !got.Hit {
		t.Fatal("TTL 内应命中")
	}
	srv.FastForward(3 * time.Second)
	got, err := c.Get(ctx, cache.GetRequest{Key: "aei:short"})
	if err != nil || got.Hit {
		t.Fatalf("TTL 到期后不应命中（脏数据）：%#v err=%v", got, err)
	}
}

// TestFencingTokenUnderConcurrency 验证契约卡的"分布式锁在高并发下必须有效"：
// 同一把锁 N 个并发竞争者只能有一个成功；且过期持有者的 token 不能释放新持有者的锁。
//
// 错误分两类，必须分开统计（理由同 TestRateLimitExactUnderConcurrency）：
//
//   - `CAC-409-002`：锁已被他人持有——**互斥成立**的证据；
//   - `CAC-503-004`：后端不可用（含超过 `TimeoutOp`）——**降级**，
//     方向是 fail-closed（拿不到锁就不给），同样是契约允许的结果。
//
// 混在一起断言，会把高负载下的正确降级误判成"锁失效"。
// 真正要钉死的是**赢家不超过一个**：那是互斥本身。
func TestFencingTokenUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	const n = 32
	var wg sync.WaitGroup
	var mu sync.Mutex
	winner := 0
	conflicts := 0
	degraded := 0
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := c.Acquire(ctx, cache.AcquireRequest{
				Key: "aei:lock", Owner: "g" + string(rune('a'+i)), TTL: time.Minute,
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				winner++
				return
			}
			e, ok := aerrors.As(err)
			if !ok {
				t.Errorf("应返回 AEI 结构化错误，实际 %v", err)
				return
			}
			switch e.Code {
			case cache.ErrLockHeld.Code:
				conflicts++
			case cache.ErrUnavailable.Code:
				degraded++
			default:
				t.Errorf("并发获取锁只应返回 CAC-409-002 或 CAC-503-004，实际 %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	// 互斥：赢家绝不能多于一个（为 0 意味着全员降级，那也是安全的）。
	if winner > 1 {
		t.Fatalf("同一把锁只能有一个持有者，实际 winner=%d", winner)
	}
	if winner+conflicts+degraded != n {
		t.Fatalf("每一次尝试都必须有交代：winner=%d conflicts=%d degraded=%d ≠ %d",
			winner, conflicts, degraded, n)
	}

	// 过期持有者：先释放，再用旧 token 释放——必须被 fencing 拒绝。
	lease, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:fence", Owner: "a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("获取锁失败：%v", err)
	}
	stale := lease.Token
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:fence", Token: stale}); err != nil {
		t.Fatalf("持有者应能释放：%v", err)
	}
	next, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:fence", Owner: "b", TTL: time.Minute})
	if err != nil {
		t.Fatalf("重新获取锁失败：%v", err)
	}
	if next.Token == stale {
		t.Fatal("新租约的 fencing token 不应与旧 token 相同")
	}
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:fence", Token: stale}); err == nil {
		t.Fatal("过期持有者的 token 不得释放他人持有的锁")
	}
	// 新持有者仍持有锁——用旧 token 释放失败不应影响它。
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:fence", Token: next.Token}); err != nil {
		t.Fatalf("新持有者应仍能释放：%v", err)
	}
	// 再释放一次：锁已不存在，应报 404 而不是 409。
	err = c.Release(ctx, cache.ReleaseRequest{Key: "aei:fence", Token: next.Token})
	e, ok := aerrors.As(err)
	if !ok || e.Code != cache.ErrNotFound.Code {
		t.Fatalf("重复释放应报 CAC-404-003，实际 %v", err)
	}
}

// TestRateLimitExactUnderConcurrency 验证窗口计数在并发下不丢不重。
//
// 每一次请求必须有交代：要么被计数（Count>0），要么因计数不可用被**保守限流**
// （Count==0 且 Limited=true，契约卡的降级语义）——绝不静默放行。
// 高负载下 `TimeoutOp`（200ms）会让一部分请求走到后一条分支，这是契约允许的
// fail-closed 方向（宁可多限流，不可放行），因此两类必须分开统计，
// 混在一起断言会把"正确降级"误判成"计数丢失"。
//
// **"不重"的准确含义是：没有任何两次请求拿到同一个 Count 值。**
// 不能用"底层值 == 被计数的次数"来判——客户端超时不代表服务端没执行：
// Lua 脚本可能已经自增成功，只是响应没回来，于是这一次被记为降级，
// 而底层其实多了一个。这是分布式计数的基本事实，不是缺陷。
func TestRateLimitExactUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	const n = 100
	var wg sync.WaitGroup
	start := make(chan struct{})
	var counted, degraded, over int64
	seen := map[int64]int{} // Count 值 -> 出现次数（**不重**的判据）
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:rl", Window: time.Minute, Limit: 60})
			if err != nil {
				t.Errorf("计数失败：%v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if res.Count > 0 {
				counted++
				seen[res.Count]++
				if res.Limited {
					over++
				}
			} else if res.Limited {
				degraded++
			}
		}()
	}
	close(start)
	wg.Wait()

	// 每一次请求都要有交代：被计数的 + 保守限流的 = 全部。
	if counted+degraded != n {
		t.Fatalf("每次请求都必须被计数或被保守限流：计数 %d + 降级 %d ≠ %d",
			counted, degraded, n)
	}
	// 不重：同一个 Count 值绝不能发给两次请求。
	for v, k := range seen {
		if k > 1 {
			t.Fatalf("计数值 %d 被发给了 %d 次请求（重复计数）", v, k)
		}
	}
	// 直接读底层值核对——不能用 Incr 读，那会再自增一次。
	raw, err := c.Client().Get(ctx, "aei:rl").Int64()
	if err != nil {
		t.Fatalf("读取计数失败：%v", err)
	}
	// 不丢：所有被计数的请求都留下了痕迹，且底层不会超过请求数。
	// 上界留出"客户端超时但服务端已自增"的余量（正是 degraded 那一部分）。
	if raw < counted || raw > counted+degraded {
		t.Fatalf("底层计数应落在 [%d, %d]，实际 %d（不丢不重）",
			counted, counted+degraded, raw)
	}
	// 不重还意味着：被计数的最大值就是底层值（没有跳号也没有重复）。
	if counted > 0 {
		maxSeen := int64(0)
		for v := range seen {
			if v > maxSeen {
				maxSeen = v
			}
		}
		if maxSeen != raw {
			t.Fatalf("被计数的最大值应等于底层值（无跳号）：%d vs %d", maxSeen, raw)
		}
	}
	// Limit=60：被计数的第 61 次起被限流。
	want := int64(0)
	if counted > 60 {
		want = counted - 60
	}
	if over != want {
		t.Fatalf("超限命中次数不符：期望 %d，实际 %d", want, over)
	}
}

// TestUnavailableIsConservative 验证降级语义：缓存不可用时回源而非返回脏数据，
// 且限流计数丢失时按保守策略限流（不放行）。
func TestUnavailableIsConservative(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	_, err := c.Get(ctx, cache.GetRequest{Key: "aei:k"})
	e, ok := aerrors.As(err)
	if !ok || e.Code != cache.ErrUnavailable.Code {
		t.Fatalf("关闭后读取应报 CAC-503-004，实际 %v", err)
	}
	res, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:rl", Window: time.Minute, Limit: 10})
	if err != nil {
		t.Fatalf("计数不可用不应返回错误：%v", err)
	}
	if !res.Limited {
		t.Fatal("计数丢失时必须保守限流，而非放行")
	}
	if rep := c.Health(); rep.Status != "down" {
		t.Fatalf("关闭后健康态应为 down，实际 %s", rep.Status)
	}
}

func TestHealthReportsBackend(t *testing.T) {
	c := newTestCache(t)
	rep := c.Health()
	if rep.Status != "healthy" {
		t.Fatalf("健康态应为 healthy，实际 %s（%s）", rep.Status, rep.Reason)
	}
	if len(rep.Checks) < 2 {
		t.Fatalf("健康检查项不足：%#v", rep.Checks)
	}
}

func TestOptionsDefaults(t *testing.T) {
	t.Setenv(AddrEnv, "redis.internal:6380")
	if got := Addr(); got != "redis.internal:6380" {
		t.Fatalf("Addr 应读环境变量，实际 %s", got)
	}
	o := Options{}.fill()
	if o.Addr != "redis.internal:6380" || o.PoolSize != 32 || o.ReadTimeout != cache.TimeoutOp {
		t.Fatalf("默认值不符：%#v", o)
	}
}
