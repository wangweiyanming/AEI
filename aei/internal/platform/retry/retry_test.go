package retry

import (
	"context"
	"errors"
	"testing"
	"time"

	aeierrors "github.com/aei/aei/internal/platform/errors"
)

var retryable503 = aeierrors.New(aeierrors.NewCode("TST", aeierrors.Unavailable, 1), "依赖不可用")
var nonRetryable400 = aeierrors.New(aeierrors.NewCode("TST", aeierrors.BadRequest, 2), "参数错误")

func fast(p Policy) Policy { // 测试用：退避压到纳秒级
	p.Base = time.Nanosecond
	p.MaxDelay = time.Microsecond
	return p
}

func TestDoSuccessFirstTry(t *testing.T) {
	calls := 0
	err := Do(context.Background(), Default, func(int) error { calls++; return nil })
	if err != nil || calls != 1 {
		t.Fatalf("首次成功应只调一次：calls=%d err=%v", calls, err)
	}
}

func TestDoRetriesUntilSuccess(t *testing.T) {
	calls := 0
	err := Do(context.Background(), fast(Policy{Max: 3}), func(int) error {
		calls++
		if calls < 3 {
			return retryable503
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("第三次成功：calls=%d err=%v", calls, err)
	}
}

func TestDoNonRetryableStopsImmediately(t *testing.T) {
	calls := 0
	err := Do(context.Background(), fast(Policy{Max: 5}), func(int) error { calls++; return nonRetryable400 })
	if calls != 1 || err != nonRetryable400 {
		t.Fatalf("不可重试错误应立即返回：calls=%d err=%v", calls, err)
	}
}

func TestDoNonAEIErrorIsNotRetryable(t *testing.T) {
	calls := 0
	plain := errors.New("io error")
	err := Do(context.Background(), fast(Policy{Max: 5}), func(int) error { calls++; return plain })
	if calls != 1 || err != plain {
		t.Fatalf("非 AEI 错误一律不重试：calls=%d", calls)
	}
}

func TestDoExhaustsAndReturnsLast(t *testing.T) {
	calls := 0
	err := Do(context.Background(), fast(Policy{Max: 3}), func(int) error { calls++; return retryable503 })
	if calls != 3 || err != retryable503 {
		t.Fatalf("耗尽应返回最后一次错误：calls=%d err=%v", calls, err)
	}
}

func TestDoNonePolicyRunsOnce(t *testing.T) {
	calls := 0
	_ = Do(context.Background(), fast(None), func(int) error { calls++; return retryable503 })
	if calls != 1 {
		t.Fatalf("None 策略应只执行一次：calls=%d", calls)
	}
}

func TestDoCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := Do(ctx, fast(Policy{Max: 3}), func(int) error { calls++; return nil })
	if err != context.Canceled || calls != 0 {
		t.Fatalf("已取消的 ctx 不应进入 fn：calls=%d err=%v", calls, err)
	}
}

func TestDoCancelledDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	calls := 0
	// 退避基数 10s：第一次失败后必然在退避中被 ctx 截断
	err := Do(ctx, Policy{Max: 3, Base: 10 * time.Second, MaxDelay: 10 * time.Second}, func(int) error {
		calls++
		return retryable503
	})
	if err != context.DeadlineExceeded || calls != 1 {
		t.Fatalf("退避中被取消应返回 ctx 错误：calls=%d err=%v", calls, err)
	}
}

func TestDelayExponentialAndCap(t *testing.T) {
	p := Policy{Max: 10, Base: 100 * time.Millisecond, MaxDelay: 250 * time.Millisecond}
	if got := p.Delay(1); got != 100*time.Millisecond && !p.Jitter {
		t.Fatalf("Delay(1) 应为基数：%v", got)
	}
	q := p
	q.Jitter = false
	if got := q.Delay(1); got != 100*time.Millisecond {
		t.Fatalf("无抖动 Delay(1)：%v", got)
	}
	if got := q.Delay(2); got != 200*time.Millisecond {
		t.Fatalf("无抖动 Delay(2)：%v", got)
	}
	if got := q.Delay(3); got != 250*time.Millisecond {
		t.Fatalf("无抖动 Delay(3) 应封顶 MaxDelay：%v", got)
	}
	if got := q.Delay(9); got != 250*time.Millisecond {
		t.Fatalf("封顶后不再翻倍：%v", got)
	}
}

func TestDelayJitterBounds(t *testing.T) {
	p := Policy{Max: 3, Base: 100 * time.Millisecond, MaxDelay: time.Second, Jitter: true}
	for i := 0; i < 200; i++ {
		got := p.Delay(1)
		if got < 50*time.Millisecond || got >= 100*time.Millisecond {
			t.Fatalf("抖动应落在 [d/2, d)：%v", got)
		}
	}
}

func TestDelayZeroPolicyUsesDefault(t *testing.T) {
	p := Policy{}
	got := p.withDefaults()
	if got.Max != Default.Max || got.Base != Default.Base || got.MaxDelay != Default.MaxDelay {
		t.Fatalf("零策略应回填默认：%+v", got)
	}
}

func TestDeadline(t *testing.T) {
	ctx, cancel := Deadline(context.Background(), 0) // d<=0：无超时
	defer cancel()
	if _, has := ctx.Deadline(); has {
		t.Fatalf("d<=0 不应带截止时间")
	}
	ctx2, cancel2 := Deadline(context.Background(), time.Hour)
	defer cancel2()
	if _, has := ctx2.Deadline(); !has {
		t.Fatalf("d>0 应带截止时间")
	}
}
