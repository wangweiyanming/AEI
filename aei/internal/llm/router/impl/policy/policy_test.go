package policy

import (
	"context"
	"testing"

	rtr "github.com/aei/aei/internal/llm/router/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// grayFixture 两个能力相当的模型：full（全量）与 gray（灰度）。
func grayFixture(grayPercent int) []rtr.Capability {
	return []rtr.Capability{
		{ModelID: "model-full", Provider: "registry",
			MaxComplexity: rtr.ComplexityMedium, LatencyMS: 100,
			MaxSensitivity: rtr.SensitivityInternal,
			Enabled:        true, GrayPercent: 0},
		// 灰度模型各项更优：只要滚点放它进候选，它就必然胜出——
		// 「是否被选中」即「滚点是否放行」，判据不用猜排序。
		{ModelID: "model-gray", Provider: "registry",
			MaxComplexity: rtr.ComplexityMedium, LatencyMS: 10,
			MaxSensitivity: rtr.SensitivityInternal,
			Enabled:        true, GrayPercent: grayPercent},
	}
}

func grayRoute(t *testing.T, caps []rtr.Capability, traceID string) string {
	t.Helper()
	s := New(WithStaticCapabilities(caps), WithRegistry(metrics.NewMem()))
	dec, err := s.Route(context.Background(), rtr.Task{
		Complexity: rtr.ComplexityLow, TraceID: traceID,
	})
	if err != nil {
		t.Fatalf("路由失败：%v", err)
	}
	return dec.ModelID
}

// TestGrayPercentGatesByRequestFingerprint 灰度必须真的按百分比放量
// GrayPercent 以前在注册中心写了、全库无一处
// 读取——Status=gray 等于全量生效。修法：路由侧按**请求指纹**滚点。
func TestGrayPercentGatesByRequestFingerprint(t *testing.T) {
	caps := grayFixture(30)
	hitGray := 0
	const rounds = 100
	for i := 0; i < rounds; i++ {
		trace := "trace-" + itoaGray(i)
		got := grayRoute(t, caps, trace)
		again := grayRoute(t, caps, trace)
		if got != again {
			t.Fatalf("同一 trace 的滚点必须稳定（%s）：%s vs %s", trace, got, again)
		}
		if got == "model-gray" {
			hitGray++
		}
	}
	// 30% 灰度：既不能全量（=旧缺陷），也不能一个都不放量（=假灰度）。
	if hitGray == 0 || hitGray == rounds {
		t.Fatalf("30%% 灰度必须真的只放一部分：命中 %d/%d", hitGray, rounds)
	}
	// 100% 灰度：等价全量，正常参与竞争。
	sawGray := false
	for i := 0; i < 20; i++ {
		if grayRoute(t, grayFixture(100), "t100-"+itoaGray(i)) == "model-gray" {
			sawGray = true
		}
	}
	if !sawGray {
		t.Fatal("100% 灰度应等价全量参与竞争")
	}
	// 无 trace / 无 agent 的匿名流量也要有稳定的灰度边界。
	for i := 0; i < 5; i++ {
		a := grayRoute(t, caps, "")
		b := grayRoute(t, caps, "")
		if a != b {
			t.Fatalf("匿名请求的滚点必须稳定：%s vs %s", a, b)
		}
	}
}

func itoaGray(n int) string {
	if n == 0 {
		return "0"
	}
	out := ""
	for n > 0 {
		out = string(rune('0'+n%10)) + out
		n /= 10
	}
	return out
}
