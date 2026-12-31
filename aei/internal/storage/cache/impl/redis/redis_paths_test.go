package redis

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	aerrors "github.com/aei/aei/internal/platform/errors"
	cache "github.com/aei/aei/internal/storage/cache/contract"
)

// codeOf 取出错误码，非 AEI 错误时直接失败——契约要求对外只暴露契约错误码。
func codeOf(t *testing.T, err error) string {
	t.Helper()
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望 AEI 契约错误，实际 %v", err)
	}
	return string(e.Code)
}

// TestNewDoesNotOwnClient 验证 New 注入的客户端不由本对象关闭。
//
// 这条语义决定了连接池能否被复用：若 New 也去关客户端，
// 调用方持有的连接会被背后的组件悄悄关掉，故障现象是"偶发不可用"，极难排查。
func TestNewDoesNotOwnClient(t *testing.T) {
	srv := miniredis.RunT(t)
	cli := goredis.NewClient(&goredis.Options{Addr: srv.Addr()})
	c := New(cli, nil)
	if err := c.Close(); err != nil {
		t.Fatalf("非持有模式下关闭不应报错：%v", err)
	}
	// 底层客户端仍然可用。
	if err := cli.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("Close 不应关闭注入的客户端：%v", err)
	}
	_ = cli.Close()
}

func TestFlushDB(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:x", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := c.FlushDB(ctx); err != nil {
		t.Fatalf("FlushDB 失败：%v", err)
	}
	if got, err := c.Get(ctx, cache.GetRequest{Key: "aei:x"}); err != nil || got.Hit {
		t.Fatalf("FlushDB 后不应命中：%#v err=%v", got, err)
	}
}

// TestValidationRejectsBadInput 覆盖入参校验分支——
// 校验必须在发起网络请求前完成，否则一次非法 key 也会打穿到后端。
func TestValidationRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)

	if _, err := c.Get(ctx, cache.GetRequest{}); codeOf(t, err) != string(cache.ErrBadKey.Code) {
		t.Errorf("空 key 应报 %s，实际 %v", cache.ErrBadKey.Code, err)
	}
	if got := codeOf(t, c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: 0})); got != string(cache.ErrBadKey.Code) {
		t.Errorf("非法 TTL 应报 %s，实际 %s", cache.ErrBadKey.Code, got)
	}
	// 超长 TTL（契约上限 7 天）。
	if got := codeOf(t, c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: 30 * 24 * time.Hour})); got != string(cache.ErrBadKey.Code) {
		t.Errorf("超限 TTL 应报 %s，实际 %s", cache.ErrBadKey.Code, got)
	}
	// 超大值：必须被拒并提示走 C25，而不是硬塞进缓存。
	if got := codeOf(t, c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: make([]byte, cache.MaxValueBytes+1), TTL: time.Minute})); got != string(cache.ErrBadKey.Code) {
		t.Errorf("超大值应报 %s，实际 %s", cache.ErrBadKey.Code, got)
	}
	if got := codeOf(t, c.Delete(ctx, "bad")); got != string(cache.ErrBadKey.Code) {
		t.Errorf("非法 key 删除应报 %s，实际 %s", cache.ErrBadKey.Code, got)
	}
	if _, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:rl", Window: 0}); codeOf(t, err) != string(cache.ErrBadKey.Code) {
		t.Errorf("窗口非正应报 %s，实际 %v", cache.ErrBadKey.Code, err)
	}
	// 锁：非法 TTL 与空 token。
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:lock", TTL: 0}); codeOf(t, err) != string(cache.ErrBadKey.Code) {
		t.Errorf("锁非法 TTL 应报 %s，实际 %v", cache.ErrBadKey.Code, err)
	}
	if got := codeOf(t, c.Release(ctx, cache.ReleaseRequest{Key: "aei:lock", Token: "  "})); got != string(cache.ErrBadKey.Code) {
		t.Errorf("空 token 释放应报 %s，实际 %s", cache.ErrBadKey.Code, got)
	}
}

// TestClosedPathsReturnUnavailable 覆盖"已关闭"这一条降级通路的所有方法。
//
// 关闭后的语义必须**一致**：一律返回 CAC-503-004，让调用方回源 C23，
// 绝不能有的方法报错、有的返回空值（后者就是脏数据）。
func TestClosedPathsReturnUnavailable(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}

	want := string(cache.ErrUnavailable.Code)
	if got := codeOf(t, c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute})); got != want {
		t.Errorf("关闭后 Set 应报 %s，实际 %s", want, got)
	}
	if got := codeOf(t, c.Delete(ctx, "aei:k")); got != want {
		t.Errorf("关闭后 Delete 应报 %s，实际 %s", want, got)
	}
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:lock", TTL: time.Minute}); codeOf(t, err) != want {
		t.Errorf("关闭后 Acquire 应报 %s，实际 %v", want, err)
	}
	if got := codeOf(t, c.Release(ctx, cache.ReleaseRequest{Key: "aei:lock", Token: "t"})); got != want {
		t.Errorf("关闭后 Release 应报 %s，实际 %s", want, got)
	}
}

// TestBackendDownPathsAreConservative 覆盖"进程还活着、但后端连不上"这一条。
//
// 与"已关闭"的区别：这是**真实故障场景**（Redis 挂了但 AEI 没重启），
// 也是更容易出事的一条——此时若某个方法悄悄返回成功，调用方会以为写进去了。
func TestBackendDownPathsAreConservative(t *testing.T) {
	ctx := context.Background()
	srv := miniredis.RunT(t)
	c, err := Open(Options{Addr: srv.Addr()}, nil)
	if err != nil {
		t.Fatalf("连接失败：%v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	srv.Close() // 后端消失，但本对象未关闭

	want := string(cache.ErrUnavailable.Code)
	if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:k"}); codeOf(t, err) != want {
		t.Errorf("后端不可用时 Get 应报 %s，实际 %v", want, err)
	}
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); codeOf(t, err) != want {
		t.Errorf("后端不可用时 Set 应报 %s，实际 %v", want, err)
	}
	if err := c.Delete(ctx, "aei:k"); codeOf(t, err) != want {
		t.Errorf("后端不可用时 Delete 应报 %s，实际 %v", want, err)
	}
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:lock", TTL: time.Minute}); codeOf(t, err) != want {
		t.Errorf("后端不可用时 Acquire 应报 %s，实际 %v", want, err)
	}
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:lock", Token: "t"}); codeOf(t, err) != want {
		t.Errorf("后端不可用时 Release 应报 %s，实际 %v", want, err)
	}
	// 计数拿不到：保守限流，不报错也不放行。
	res, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:rl", Window: time.Minute, Limit: 10})
	if err != nil {
		t.Fatalf("计数不可用不应返回错误：%v", err)
	}
	if !res.Limited {
		t.Error("计数不可用时必须保守限流")
	}
	if rep := c.Health(); rep.Status != "down" {
		t.Errorf("后端不可用时健康态应为 down，实际 %s", rep.Status)
	}
}

// TestSetNXConflict 验证 NX 写入冲突报 CAC-409-002 且不可重试。
func TestSetNXConflict(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	req := cache.SetRequest{Key: "aei:nx", Value: []byte("v"), TTL: time.Minute, NX: true}
	if err := c.Set(ctx, req); err != nil {
		t.Fatalf("首次 NX 写入应成功：%v", err)
	}
	err := c.Set(ctx, req)
	if got := codeOf(t, err); got != string(cache.ErrLockHeld.Code) {
		t.Fatalf("重复 NX 写入应报 %s，实际 %s", cache.ErrLockHeld.Code, got)
	}
	e, _ := aerrors.As(err)
	// Retryable 是指针：nil 表示沿用类别默认（409 默认可重试），
	// 契约卡要求锁冲突立即返回、由调用方决定，因此必须被显式覆盖为 false。
	if e.Retryable == nil || *e.Retryable {
		t.Error("锁冲突应被显式标记为不可重试（契约卡：立即返回，由调用方决定）")
	}
}

// TestReleaseWrongTokenIsRejected 验证用别人的 token 释放会被 fencing 拒绝。
func TestReleaseWrongTokenIsRejected(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:lock2", Owner: "a", TTL: time.Minute}); err != nil {
		t.Fatalf("获取锁失败：%v", err)
	}
	err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:lock2", Token: "someone-else:0000000000000001"})
	if got := codeOf(t, err); got != string(cache.ErrLockHeld.Code) {
		t.Fatalf("错误 token 应报 %s，实际 %s", cache.ErrLockHeld.Code, got)
	}
}

// TestIncrWindowRoundsUpToMillisecond 验证亚毫秒窗口被抬到 1ms——
// 否则 pexpire 0 会让键永不过期，窗口计数永久累加（限流永远生效 = 永久拒绝）。
func TestIncrWindowRoundsUpToMillisecond(t *testing.T) {
	ctx := context.Background()
	c := newTestCache(t)
	if _, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:sub", Window: 100 * time.Microsecond}); err != nil {
		t.Fatalf("亚毫秒窗口不应报错：%v", err)
	}
	ttl, err := c.Client().PTTL(ctx, "aei:sub").Result()
	if err != nil {
		t.Fatalf("读取 TTL 失败：%v", err)
	}
	if ttl <= 0 {
		t.Errorf("亚毫秒窗口应设置正的过期时间，实际 %v", ttl)
	}
}

// TestAddrFallsBackToDefault 验证未设环境变量时退回本机默认端口。
func TestAddrFallsBackToDefault(t *testing.T) {
	t.Setenv(AddrEnv, "")
	if got := Addr(); got != DefaultAddr {
		t.Errorf("未配置应退回 %s，实际 %s", DefaultAddr, got)
	}
}

// TestDefaultsAreContractAligned 验证默认超时与契约阈值对齐。
func TestDefaultsAreContractAligned(t *testing.T) {
	t.Setenv(AddrEnv, "")
	o := Defaults()
	if o.ReadTimeout != cache.TimeoutOp || o.WriteTimeout != cache.TimeoutOp {
		t.Errorf("读写超时应与契约 TimeoutOp(%s) 对齐，实际读=%s 写=%s",
			cache.TimeoutOp, o.ReadTimeout, o.WriteTimeout)
	}
	if !strings.HasPrefix(o.Addr, "127.0.0.1:") {
		t.Errorf("默认地址应指向本机，实际 %s", o.Addr)
	}
}
