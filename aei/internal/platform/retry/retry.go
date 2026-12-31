// Package retry 提供统一的重试与指数退避。
//
// 依据 5.14 全局约定：可重试错误默认 3 次指数退避（含抖动），不可重试错误立即失败并留痕。
// 各契约卡在此默认之上声明自己的次数与阈值，如：
//   - C19 决策链：写入超时 1s，重试 3 次，100ms 起
//   - C20 凭据库：解析重试 2 次；Store/Revoke 不重试（需幂等键）；轮换不可自动重试
//   - C22 隔离器 / C26 授权判定 / C28 脱敏：本地计算，不重试，失败即拒绝（fail-closed）
package retry

import (
	"context"
	"crypto/rand"
	"math/big"
	"time"

	"github.com/aei/aei/internal/platform/errors"
)

// Policy 重试策略。
type Policy struct {
	Max      int           // 最大尝试次数（含首次），0 表示用 Default
	Base     time.Duration // 首次退避基数
	MaxDelay time.Duration // 退避上限
	Jitter   bool          // 是否加抖动，避免重试风暴
}

// Default 是 5.14 规定的默认策略：3 次、100ms 起、含抖动。
var Default = Policy{Max: 3, Base: 100 * time.Millisecond, MaxDelay: 2 * time.Second, Jitter: true}

// None 是不重试策略，用于 fail-closed 与需幂等键的写操作。
var None = Policy{Max: 1}

func (p Policy) withDefaults() Policy {
	if p.Max <= 0 {
		p.Max = Default.Max
	}
	if p.Base <= 0 {
		p.Base = Default.Base
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = Default.MaxDelay
	}
	return p
}

// Delay 计算第 attempt 次（从 1 开始）失败后的退避时长。
func (p Policy) Delay(attempt int) time.Duration {
	p = p.withDefaults()
	d := p.Base
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= p.MaxDelay {
			d = p.MaxDelay
			break
		}
	}
	if !p.Jitter {
		return d
	}
	// 抖动：在 [d/2, d) 区间随机，保证不同实例不同步重试。
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d/2)+1))
	if err != nil || d/2 == 0 {
		return d
	}
	return d/2 + time.Duration(n.Int64())
}

// Do 按策略执行 fn。返回最后一次的错误（或 ctx 错误）。
// 若错误被显式声明为不可重试（errors.Error.AsRetryable(false)），立即返回不重试。
func Do(ctx context.Context, p Policy, fn func(attempt int) error) error {
	p = p.withDefaults()
	var last error
	for attempt := 1; attempt <= p.Max; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = fn(attempt)
		if last == nil {
			return nil
		}
		if !errors.IsRetryable(last) {
			return last
		}
		if attempt == p.Max {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.Delay(attempt)):
		}
	}
	return last
}

// Deadline 构造一个带超时的 context——各契约卡声明的"超时阈值"统一由此落地。
func Deadline(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}
