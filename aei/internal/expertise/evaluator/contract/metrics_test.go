package contract

import (
	"testing"
)

func TestMetricsFrom(t *testing.T) {
	results := []CaseResult{
		{CaseID: "c1", Match: true, Confidence: 0.9},
		{CaseID: "c2", Match: false, Confidence: 0.5},
		{CaseID: "c3", Match: true, Confidence: 0.7},
		{CaseID: "c4", Match: true}, // 无置信度
	}
	got := MetricsFrom(results, nil)
	if want := 0.75; got[MetricAccuracy] != want {
		t.Errorf("命中率应为 %v，实际 %v", want, got[MetricAccuracy])
	}
	// 平均置信度只在有置信度的用例上取均值（(0.9+0.5+0.7)/3）。
	// 用容差比较：运行时是逐次累加，与常量表达式的末位不同属正常。
	if want := 0.7; abs(got[MetricAvgConfidence]-want) > 1e-9 {
		t.Errorf("平均置信度应为 %v，实际 %v", want, got[MetricAvgConfidence])
	}

	// 只算指定指标。
	got = MetricsFrom(results, []string{MetricAccuracy})
	if _, ok := got[MetricAvgConfidence]; ok {
		t.Error("未指定的指标不应出现")
	}
	if _, ok := got[MetricAccuracy]; !ok {
		t.Error("指定的指标应出现")
	}

	// 没有用例：指标取 0 而不是"缺项"——
	// 缺项会被下游读成"指标没变化"，而事实是根本没评估。
	got = MetricsFrom(nil, nil)
	if got[MetricAccuracy] != 0 || got[MetricAvgConfidence] != 0 {
		t.Errorf("无用例时指标应全为 0，实际 %#v", got)
	}
}

func TestValidateMetricNames(t *testing.T) {
	if err := ValidateMetricNames(nil); err != nil {
		t.Errorf("空列表应通过：%v", err)
	}
	if err := ValidateMetricNames([]string{MetricAccuracy}); err != nil {
		t.Errorf("已知指标应通过：%v", err)
	}
	if err := ValidateMetricNames([]string{"nope"}); err == nil {
		t.Error("未知指标应被拒绝")
	}
	if err := ValidateMetricNames([]string{MetricAccuracy, MetricAccuracy}); err == nil {
		t.Error("重复指定应被拒绝")
	}
}

func TestDelta(t *testing.T) {
	before := map[string]float64{MetricAccuracy: 0.8, MetricAvgConfidence: 0.7}
	after := map[string]float64{MetricAccuracy: 0.9, MetricAvgConfidence: 0.65}
	got := Delta(before, after, nil)
	if got[MetricAccuracy] < 0.0999 || got[MetricAccuracy] > 0.1001 {
		t.Errorf("accuracy 增量应为 +0.1，实际 %v", got[MetricAccuracy])
	}
	if got[MetricAvgConfidence] > -0.0499 || got[MetricAvgConfidence] < -0.0501 {
		t.Errorf("avg_confidence 增量应为 -0.05，实际 %v", got[MetricAvgConfidence])
	}
	// 单侧缺失不出增量。
	one := map[string]float64{MetricAccuracy: 0.8}
	got = Delta(before, one, nil)
	if _, ok := got[MetricAvgConfidence]; ok {
		t.Errorf("缺项不应给出增量：实际 %#v", got)
	}
}

func TestDiffDetectsDeclineByDirection(t *testing.T) {
	before := map[string]float64{MetricAccuracy: 0.8, MetricAvgConfidence: 0.7}
	cases := []struct {
		name       string
		after      map[string]float64
		tol        float64
		wantMetric string
		wantNone   bool
	}{
		{"命中率下降", map[string]float64{MetricAccuracy: 0.7, MetricAvgConfidence: 0.7}, 0, MetricAccuracy, false},
		{"命中率提升", map[string]float64{MetricAccuracy: 0.9, MetricAvgConfidence: 0.7}, 0, "", true},
		{"容差内的抖动不算下降", map[string]float64{MetricAccuracy: 0.8 - 1e-12, MetricAvgConfidence: 0.7}, DefaultTolerance, "", true},
		{"观测指标下降也记录", map[string]float64{MetricAccuracy: 0.8, MetricAvgConfidence: 0.5}, 0, MetricAvgConfidence, false},
		{"缺指标一律判下降", map[string]float64{MetricAvgConfidence: 0.7}, 0, MetricAccuracy, false},
	}
	for _, c := range cases {
		got := Diff(before, c.after, c.tol, nil)
		if c.wantNone {
			if len(got) != 0 {
				t.Errorf("%s：不应有下降，实际 %#v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].Metric != c.wantMetric {
			t.Errorf("%s：应只报 %s，实际 %#v", c.name, c.wantMetric, got)
		}
	}
}

// TestDiffInterceptingFlag 验证观测型指标下降**记录但不拦截**。
//
// 这是"拦截项"与"观测项"分开设定的全部意义：
// 模型自评习惯变了就拦截沉淀，人很快会学会绕过评估。
func TestDiffInterceptingFlag(t *testing.T) {
	before := map[string]float64{MetricAccuracy: 0.8, MetricAvgConfidence: 0.7}
	after := map[string]float64{MetricAccuracy: 0.8, MetricAvgConfidence: 0.5}
	got := Diff(before, after, 0, nil)
	if len(got) != 1 {
		t.Fatalf("应只报一处，实际 %#v", got)
	}
	if got[0].Intercepting {
		t.Error("avg_confidence 不应参与拦截")
	}

	after[MetricAccuracy] = 0.7
	got = Diff(before, after, 0, nil)
	found := false
	for _, r := range got {
		if r.Metric == MetricAccuracy && r.Intercepting {
			found = true
		}
	}
	if !found {
		t.Errorf("accuracy 下降应参与拦截，实际 %#v", got)
	}
}

// TestDiffSkipsMetricsWithoutBaseline 验证没有基线的指标不参与比对。
func TestDiffSkipsMetricsWithoutBaseline(t *testing.T) {
	before := map[string]float64{MetricAccuracy: 0.8}
	after := map[string]float64{MetricAccuracy: 0.9}
	if got := Diff(nil, after, 0, nil); len(got) != 0 {
		t.Errorf("无基线不应报下降，实际 %#v", got)
	}
	if got := Diff(before, after, 0, []string{MetricAvgConfidence}); len(got) != 0 {
		t.Errorf("只算指定指标时不该带上别的，实际 %#v", got)
	}
}

func TestSelectedKeepsKnownOrder(t *testing.T) {
	got := selected([]string{MetricAvgConfidence, MetricAccuracy})
	if len(got) != 2 || got[0].Name != MetricAccuracy {
		t.Errorf("应按 KnownMetrics 的顺序返回，实际 %#v", got)
	}
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
