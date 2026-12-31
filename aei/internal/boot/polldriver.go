package boot

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// 装配层的轮转驱动时基。
//
// 有两个维护动作需要「按周期醒来做一趟」：C18 的补写队列重放、旧C52 的
// 去重键清扫。两者形状完全一样（醒来 → 做一趟 → 失败告警 → 下一轮），
// 所以只有一个驱动类型——**两处各写一份只会让「幂等收口」「未启动也能停」
// 这些细节在其中一份上漂走**。
//
// 与 docs.go 的 rebuildDriver 同款纪律：
//   - goroutine 只负责时基，动作收在 tickOnce 里——判据直接驱动 tickOnce，
//     不必跟调度延迟赛跑
//   - start/stop 幂等；stop 等循环退出后才返回（否则 Close 之后还有一趟
//     在跑，会对着已关闭的库发起写入）
//   - 失败必须告警：吞掉它就没人知道「积压没人补」「清扫停了」
//
// 启动时先同步跑一趟（tickOnce）：跨进程的欠账必须在整机对外服务之前
// 处理，晚一个周期才动等于让用户在重启后的一段时间里看到「记忆没了」
// 或「过期键还在」。那一趟失败不拒起——库不可用时整机本该以降级态起来，
// 健康面如实报积压，但告警必须留下。
const (
	// memoryReplayPoll C18 补写队列的重放轮询粒度。
	//
	// 积压是降级态，30s 的补写延迟对「记忆」这类运行数据可接受；更密
	// 没有意义——库没恢复时每趟都是一次失败的库调用。
	memoryReplayPoll = 30 * time.Second
	// triggerSweepPoll 旧C52 过期去重键的清扫轮询粒度。
	//
	// 清扫的是空间而不是正确性（过期键本就不再抑制触发），十分钟一趟
	// 足够；去重键按分钟级生成，这个粒度下台账行数不会失控。
	triggerSweepPoll = 10 * time.Minute
)

// pollDriver 周期驱动的通用时基（C18 补写重放、旧C52 去重键清扫共用）。
type pollDriver struct {
	name    string // 告警文案里的主体（「记忆补写队列」等）
	run     func(ctx context.Context) error
	onAlert func(level, message string)
	poll    time.Duration

	started  atomic.Bool
	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}
}

func newPollDriver(name string, poll time.Duration, run func(ctx context.Context) error, alert func(level, message string)) *pollDriver {
	return &pollDriver{
		name:    name,
		run:     run,
		onAlert: alert,
		poll:    poll,
		stopCh:  make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// tickOnce 走一趟；失败告警但不上抛（驱动器的失败处理就是「下一轮再来」）。
func (d *pollDriver) tickOnce(ctx context.Context) error {
	if d.run == nil {
		return nil
	}
	if err := d.run(ctx); err != nil {
		if d.onAlert != nil {
			d.onAlert("warn", d.name+"单趟失败（下一轮重试）："+err.Error())
		}
		return err
	}
	return nil
}

// start 启动循环（幂等）。
func (d *pollDriver) start() {
	if !d.started.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer close(d.done)
		tick := time.NewTicker(d.poll)
		defer tick.Stop()
		for {
			select {
			case <-d.stopCh:
				return
			case <-tick.C:
			}
			d.tickOnce(context.Background())
		}
	}()
}

// stop 收口（幂等；从未 start 过也安全——只 close(stopCh) 就返回会让
// 「从未启动」的路径等一个永远不会 close 的 done）。
func (d *pollDriver) stop() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
	if d.started.Load() {
		<-d.done
	}
}
