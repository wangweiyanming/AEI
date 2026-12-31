package bench

import (
	"testing"
	"time"
)

// TestClockResolution 记录本机时钟的实际分辨率——它决定了测量方法。
//
// 2026-11-07 实测（windows/amd64，8 核开发机）：连续两次 `time.Now()` 的差值
// 在 1000 次采样里 **1000 次为 0**，而忙等 1ms 能读到 1.0162ms。也就是说
// 单次调用的读数落在时钟刻度里，分辨不出「0」与「亚微秒」。
//
// 这条用例不判死，只把事实留在测试输出里：后面所有基线都用**批平均**
// （跑 K 次量总时长再除以 K）来抵消这个粒度，谁改了测量方式，先看这里。
func TestClockResolution(t *testing.T) {
	same := 0
	for i := 0; i < 1000; i++ {
		if time.Since(time.Now()) == 0 {
			same++
		}
	}
	start := time.Now()
	for time.Since(start) < time.Millisecond {
	}
	busy := time.Since(start)
	t.Logf("连续两次 Now 差值为 0 的占比：%d/1000；忙等 1ms 实测 %dns", same, busy.Nanoseconds())
	if busy <= 0 {
		t.Fatal("忙等 1ms 读到非正数：时钟不可用，基线测量无从谈起")
	}
}
