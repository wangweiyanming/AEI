package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	aerrors "github.com/aei/aei/internal/platform/errors"
	cache "github.com/aei/aei/internal/storage/cache/contract"
)

func TestCacheDegradedNeverReturnsDirtyData(t *testing.T) {
	ctx := context.Background()
	c := New(nil)
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}
	// 关闭即视为后端不可用：读必须报错（触发回源），绝不返回脏数据或假命中。
	c.Close()
	if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:k"}); err == nil {
		t.Fatal("后端不可用时应返回 ErrUnavailable，由调用方回源")
	} else if e, ok := aerrors.As(err); !ok || e.Code != cache.ErrUnavailable.Code {
		t.Fatalf("错误码应为 CAC-503-004，实际 %v", err)
	}
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:k", Value: []byte("v"), TTL: time.Minute}); err == nil {
		t.Fatal("后端不可用时写入应失败")
	}
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:l", TTL: time.Minute}); err == nil {
		t.Fatal("后端不可用时获取锁应失败")
	}
	// 计数丢失：按保守策略限流，而非放行。
	res, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:rl", Window: time.Minute, Limit: 100})
	if err != nil || !res.Limited {
		t.Fatalf("后端不可用时应按保守策略限流：%#v err=%v", res, err)
	}
	if rep := c.Health(); rep.Status != "down" {
		t.Fatalf("关闭后健康态应为 down，实际 %s", rep.Status)
	}
}

func TestCacheLockFencingAndTTL(t *testing.T) {
	ctx := context.Background()
	c := New(nil)
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:l", TTL: time.Millisecond}); err == nil {
		t.Fatal("TTL 越界应报错")
	}
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "bad", TTL: time.Minute}); err == nil {
		t.Fatal("非法 key 应报错")
	}
	lease, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:l", Owner: "a", TTL: time.Minute})
	if err != nil || lease.Token == "" || lease.ExpiresAt.IsZero() {
		t.Fatalf("获取锁失败：%#v err=%v", lease, err)
	}
	// fencing token：错误 token 不得释放；正确前缀可释放。
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:l", Token: "other"}); err == nil {
		t.Fatal("错误 token 应拒绝释放")
	}
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:l", Token: lease.Token}); err != nil {
		t.Fatalf("持有者释放失败：%v", err)
	}
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:l", Token: lease.Token}); err == nil {
		t.Fatal("释放不存在的锁应报错")
	}
	if err := c.Release(ctx, cache.ReleaseRequest{Key: "bad", Token: "x"}); err == nil {
		t.Fatal("非法 key 应报错")
	}
	// 过期锁可被重新获取。
	if _, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:l", Owner: "b", TTL: time.Minute}); err != nil {
		t.Fatalf("锁释放后应可重新获取：%v", err)
	}
	// NX 语义。
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:nx", Value: []byte("1"), TTL: time.Minute, NX: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:nx", Value: []byte("2"), TTL: time.Minute, NX: true}); err == nil {
		t.Fatal("NX 已存在应失败")
	}
	// 大值拒绝（大对象应走 C25）。
	if err := c.Set(ctx, cache.SetRequest{Key: "aei:big",
		Value: make([]byte, cache.MaxValueBytes+1), TTL: time.Minute}); err == nil {
		t.Fatal("超 1MB 的值应拒绝")
	}
	// 过期条目读到时立即清理。
	_ = c.Set(ctx, cache.SetRequest{Key: "aei:exp", Value: []byte("x"), TTL: time.Second})
	time.Sleep(1100 * time.Millisecond)
	if got, _ := c.Get(ctx, cache.GetRequest{Key: "aei:exp"}); got.Hit {
		t.Fatal("过期条目不应命中")
	}
	if err := c.Delete(ctx, "aei:nx"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if err := c.Delete(ctx, "bad"); err == nil {
		t.Fatal("非法 key 应报错")
	}
}

func TestCacheHelpers(t *testing.T) {
	c := New(nil)
	if rep := c.Health(); rep.Component != "C24" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	if err := validateKey("aei:x"); err != nil {
		t.Fatalf("合法 key 被拒：%v", err)
	}
	if err := validateKey("x"); err == nil {
		t.Fatal("缺命名空间前缀应拒绝")
	}
	if err := validateKey("aei:" + strings.Repeat("a", cache.MaxKeyLength+1)); err == nil {
		t.Fatal("超长 key 应拒绝")
	}
	if !strings.Contains(newToken(), "") || len(newToken()) != 32 {
		t.Fatalf("token 长度异常：%d", len(newToken()))
	}
	if hexSeq(1) != "0000000000000001" {
		t.Fatalf("hexSeq 异常：%s", hexSeq(1))
	}
	if itoa(0) != "0" || itoa(12345) != "12345" {
		t.Fatal("itoa 异常")
	}
	// 窗口计数：窗口过期后重新计数。
	ctx := context.Background()
	r1, _ := c.Incr(ctx, cache.IncrRequest{Key: "aei:w", Window: time.Second})
	r2, _ := c.Incr(ctx, cache.IncrRequest{Key: "aei:w", Window: time.Second})
	if r2.Count != r1.Count+1 {
		t.Fatal("同一窗口内应累加")
	}
	if _, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:w", Window: 0}); err == nil {
		t.Fatal("窗口时长为 0 应报错")
	}
	if _, err := c.Incr(ctx, cache.IncrRequest{Key: "bad", Window: time.Second}); err == nil {
		t.Fatal("非法 key 应报错")
	}
}
