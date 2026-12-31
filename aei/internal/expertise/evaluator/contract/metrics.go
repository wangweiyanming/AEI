package contract

import (
	"fmt"
	"sort"
	"strings"
)

// 指标名。与 3.3.2 的 `evaluation` 配置同源——改这里必须同步改文档。
const (
	// MetricAccuracy 命中率：命中用例数 / 用例总数。
	MetricAccuracy = "accuracy"
	// MetricAvgConfidence 平均置信度：**观测型**，下降只记录不拦截。
	//
	// 为什么不拦截它：模型换个说法、换个采样温度，置信度就会整体浮动几个点，
	// 而判断质量未必变差。把观测指标设成拦截项的结果是
	// "条目没问题，但因为模型的自评习惯变了而不许沉淀"——
	// 那会让人学会绕过评估，比没有评估更糟。
	MetricAvgConfidence = "avg_confidence"
)

// MetricDef 指标定义：方向决定"下降"怎么判，拦截位决定是否影响放行。
type MetricDef struct {
	// Name 指标名。
	Name string `json:"name"`
	// HigherIsBetter 方向；true 表示越大越好。
	HigherIsBetter bool `json:"higher_is_better"`
	// Intercepting 是否参与拦截。
	Intercepting bool `json:"intercepting"`
	// Label 人读说明。
	Label string `json:"label"`
}

// KnownMetrics 全部已知指标（顺序固定，保证报告可复现）。
var KnownMetrics = []MetricDef{
	{Name: MetricAccuracy, HigherIsBetter: true, Intercepting: true, Label: "命中率"},
	{Name: MetricAvgConfidence, HigherIsBetter: true, Intercepting: false, Label: "平均置信度（观测）"},
}

// MetricDefOf 按名取定义。
func MetricDefOf(name string) (MetricDef, bool) {
	for _, d := range KnownMetrics {
		if d.Name == name {
			return d, true
		}
	}
	return MetricDef{}, false
}

// ValidateMetricNames 校验调用方指定的指标名；未知名直接拒绝。
//
// 为什么拒绝而不是忽略：写错指标名的人想要的是"只算这两项"，
// 静默忽略会让他拿到一份看起来完整、实际缺项的报告。
func ValidateMetricNames(names []string) error {
	if len(names) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, n := range names {
		if _, ok := MetricDefOf(n); !ok {
			return fmt.Errorf("未知指标 %q（已知：%s）", n, strings.Join(MetricNames(), ", "))
		}
		if seen[n] {
			return fmt.Errorf("指标 %q 重复指定", n)
		}
		seen[n] = true
	}
	return nil
}

// MetricNames 全部指标名（按已知顺序）。
func MetricNames() []string {
	out := make([]string, 0, len(KnownMetrics))
	for _, d := range KnownMetrics {
		out = append(out, d.Name)
	}
	return out
}

// selected 求"要算哪些指标"：未指定时取全部，指定了就按 KnownMetrics 的顺序排，
// 保证同一份请求永远得到同一份键序。
func selected(only []string) []MetricDef {
	if len(only) == 0 {
		return KnownMetrics
	}
	want := map[string]bool{}
	for _, n := range only {
		want[n] = true
	}
	out := make([]MetricDef, 0, len(want))
	for _, d := range KnownMetrics {
		if want[d.Name] {
			out = append(out, d)
		}
	}
	return out
}

// MetricsFrom 从逐用例结果算出指标。
//
// 用例数为 0 时命中率取 0 而不是"跳过"：**没有用例就已经是失败**，
// 返回空 map 会让下游把"根本没评估"读成"指标没变化"。
func MetricsFrom(results []CaseResult, only []string) map[string]float64 {
	out := map[string]float64{}
	if len(results) == 0 {
		for _, d := range selected(only) {
			out[d.Name] = 0
		}
		return out
	}
	matched := 0
	confSum := 0.0
	confN := 0
	for _, r := range results {
		if r.Match {
			matched++
		}
		if r.Confidence > 0 {
			confSum += r.Confidence
			confN++
		}
	}
	for _, d := range selected(only) {
		switch d.Name {
		case MetricAccuracy:
			out[d.Name] = float64(matched) / float64(len(results))
		case MetricAvgConfidence:
			if confN == 0 {
				out[d.Name] = 0
				continue
			}
			out[d.Name] = confSum / float64(confN)
		default:
			out[d.Name] = 0
		}
	}
	return out
}

// Delta 计算 after - before；只在两侧都有的指标上出结果。
func Delta(before, after map[string]float64, only []string) map[string]float64 {
	out := map[string]float64{}
	for _, d := range selected(only) {
		bv, bok := before[d.Name]
		av, aok := after[d.Name]
		if !bok || !aok {
			continue
		}
		out[d.Name] = av - bv
	}
	return out
}

// Diff 比对基线与实际，给出下降明细。
//
// 三条判定：
//  1. 基线里没有的指标不参与比对（没有基线就没有"下降"可言）；
//  2. 实际报告里缺了该指标 → **一律判下降**（指标算不出来 != 指标没变）；
//  3. 方向决定符号：越大越好的指标取 `delta < -tol`，越小越好取 `delta > tol`。
func Diff(before, after map[string]float64, tol float64, only []string) []Regression {
	if tol < 0 {
		tol = 0
	}
	var out []Regression
	for _, d := range selected(only) {
		bv, bok := before[d.Name]
		if !bok {
			continue
		}
		av, aok := after[d.Name]
		if !aok {
			out = append(out, Regression{
				Metric: d.Name, Before: bv, After: 0, Delta: -bv,
				Reason: "本次未产出该指标", Intercepting: d.Intercepting,
			})
			continue
		}
		delta := av - bv
		declined := delta < -tol
		if !d.HigherIsBetter {
			declined = delta > tol
		}
		if !declined {
			continue
		}
		out = append(out, Regression{
			Metric: d.Name, Before: bv, After: av, Delta: delta,
			Reason:       "相对基线下降",
			Intercepting: d.Intercepting,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Metric < out[j].Metric })
	return out
}
