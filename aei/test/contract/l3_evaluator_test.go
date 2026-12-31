package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aei/aei/internal/expertise/evaluator/contract"
	"github.com/aei/aei/internal/expertise/evaluator/impl/evaluator"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

// evalSuiteStore 用例集替身（C11 / C07 投影）。
type evalSuiteStore struct {
	suite   contract.Suite
	err     error
	entries map[string]bool
}

func (s *evalSuiteStore) LoadSuite(_ context.Context, ref string) (contract.Suite, error) {
	if s.err != nil {
		return contract.Suite{}, s.err
	}
	return s.suite, nil
}

func (s *evalSuiteStore) HasEntries(_ context.Context, _ string, ids []string) ([]string, error) {
	if s.entries == nil {
		return nil, nil
	}
	var missing []string
	for _, id := range ids {
		if !s.entries[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// evalPredictor 判定替身（C01 投影）：按用例 ID 给出结论，未登记的答空。
type evalPredictor struct {
	answers map[string]string
	fail    bool
	asked   int
}

func (p *evalPredictor) Predict(_ context.Context, req contract.PredictRequest) (contract.PredictResult, error) {
	p.asked++
	if p.fail {
		return contract.PredictResult{}, errors.New("模型不可用")
	}
	id, _ := req.Input["_case"].(string)
	return contract.PredictResult{Conclusion: p.answers[id], Confidence: 0.8, Estimated: true}, nil
}

// ---------- 夹具 ----------

func evalSuite() contract.Suite {
	return contract.Suite{
		Ref:             "pkg:demo/vib@1.0.0",
		PackageRef:      "demo/vib@1.0.0",
		SuccessCriteria: "故障类型判断正确",
		Cases: []contract.Case{
			{ID: "c1", Input: map[string]any{"_case": "c1", "vibration_2x": 0.6}, Expected: "Unbalance"},
			{ID: "c2", Input: map[string]any{"_case": "c2", "vibration_2x": 0.1}, Expected: "Misalignment"},
			{ID: "c3", Input: map[string]any{"_case": "c3", "vibration_2x": 0.9}, Expected: "Bearing wear"},
			{ID: "c4", Input: map[string]any{"_case": "c4", "vibration_2x": 0.3}, Expected: "Normal"},
		},
	}
}

func allHitPredictor() *evalPredictor {
	return &evalPredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}}
}

func newEvaluator(t *testing.T, s *evalSuiteStore, p contract.Predictor) (*evaluator.Service, metrics.Registry) {
	t.Helper()
	reg := metrics.NewMem()
	svc, err := evaluator.New(s, p, reg)
	if err != nil {
		t.Fatalf("构造评估器失败：%v", err)
	}
	return svc, reg
}

func evCode(t *testing.T, err error) string {
	t.Helper()
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望 AEI 契约错误，实际 %v", err)
	}
	return string(e.Code)
}

// ---------- 契约测试 ----------

// TestContractEvaluatorC15 覆盖 C10 契约卡的四类要求：
// 用例集校验、条目存在性、指标下降拦截、结果可导出。
func TestContractEvaluatorC15(t *testing.T) {
	ctx := context.Background()

	t.Run("全命中则通过", func(t *testing.T) {
		svc, reg := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, allHitPredictor())
		rep, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		})
		if err != nil {
			t.Fatalf("全命中应通过：%v", err)
		}
		if rep.Metrics[contract.MetricAccuracy] != 1 {
			t.Errorf("命中率应为 1，实际 %v", rep.Metrics[contract.MetricAccuracy])
		}
		if rep.RunID == "" || rep.SuiteChecksum == "" {
			t.Error("报告必须带 run_id 与用例集指纹")
		}
		if got := reg.Snapshot()[contract.MetricRunTotal]; got != 1 {
			t.Errorf("run_total 应为 1，实际 %v", got)
		}
		if got := svc.Health().Status; got != health.Healthy {
			t.Errorf("健康态应为 healthy，实际 %s", got)
		}
	})

	t.Run("相对基线下降即拦截", func(t *testing.T) {
		p := allHitPredictor()
		p.answers["c3"] = "Unbalance" // 答错一条：1 → 0.75
		svc, reg := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, p)
		rep, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
			Baseline: map[string]float64{contract.MetricAccuracy: 1},
		})
		if got := evCode(t, err); got != string(contract.ErrRegression.Code) {
			t.Fatalf("下降应报 %s，实际 %s", contract.ErrRegression.Code, got)
		}
		// **被拦截也要有完整报告**：没有明细就无法知道该回退哪一条。
		if len(rep.CaseResults) != 4 || len(rep.Regressions) == 0 {
			t.Fatalf("报告不完整：%#v", rep)
		}
		if rep.Delta[contract.MetricAccuracy] >= 0 {
			t.Errorf("增量应为负，实际 %v", rep.Delta[contract.MetricAccuracy])
		}
		if got := reg.Snapshot()[contract.MetricRegressionTotal]; got != 1 {
			t.Errorf("regression_total 应为 1，实际 %v", got)
		}
		if got := svc.Health().Status; got != health.Degraded {
			t.Errorf("最近一次被拦截应为 degraded，实际 %s", got)
		}
	})

	t.Run("零命中必须拦截", func(t *testing.T) {
		svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, &evalPredictor{})
		_, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		})
		if got := evCode(t, err); got != string(contract.ErrRegression.Code) {
			t.Fatalf("零命中应报 %s，实际 %s", contract.ErrRegression.Code, got)
		}
	})

	t.Run("观测指标下降不拦截", func(t *testing.T) {
		svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, allHitPredictor())
		// 命中率持平，仅平均置信度远低于基线。
		_, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
			Baseline: map[string]float64{
				contract.MetricAccuracy: 1, contract.MetricAvgConfidence: 0.99,
			},
		})
		if err != nil {
			t.Fatalf("观测指标下降不应拦截：%v", err)
		}
	})

	t.Run("用例集取不到按不可用处理", func(t *testing.T) {
		svc, _ := newEvaluator(t, &evalSuiteStore{err: errors.New("包仓库连不上")}, allHitPredictor())
		if got := evCode(t, mustErrEval(svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		}))); got != string(contract.ErrSuiteInvalid.Code) {
			t.Errorf("应报 %s，实际 %s", contract.ErrSuiteInvalid.Code, got)
		}
	})

	t.Run("用例集非法被拒", func(t *testing.T) {
		bad := contract.Suite{Ref: "s", PackageRef: "p",
			Cases: []contract.Case{{ID: "c1"}}} // 缺 expected
		svc, _ := newEvaluator(t, &evalSuiteStore{suite: bad}, allHitPredictor())
		if got := evCode(t, mustErrEval(svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "s", EntryIDs: []string{"rule:0"},
		}))); got != string(contract.ErrSuiteInvalid.Code) {
			t.Errorf("应报 %s，实际 %s", contract.ErrSuiteInvalid.Code, got)
		}
	})

	t.Run("条目不存在被拒并列出缺失项", func(t *testing.T) {
		store := &evalSuiteStore{suite: evalSuite(), entries: map[string]bool{"rule:0": true}}
		svc, _ := newEvaluator(t, store, allHitPredictor())
		_, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0", "rule:9"},
		})
		if got := evCode(t, err); got != string(contract.ErrEntryNotFound.Code) {
			t.Fatalf("应报 %s，实际 %s", contract.ErrEntryNotFound.Code, got)
		}
		e, _ := aerrors.As(err)
		if d, ok := e.Details["missing"]; !ok || !strings.Contains(d.(string), "rule:9") {
			t.Errorf("应列出缺失条目，实际 %#v", e.Details)
		}
	})

	t.Run("判定来源不可用则不放行", func(t *testing.T) {
		svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, &evalPredictor{fail: true})
		rep, err := svc.Evaluate(ctx, contract.EvaluateRequest{
			SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		})
		if got := evCode(t, err); got != string(contract.ErrUnavailable.Code) {
			t.Fatalf("应报 %s，实际 %s", contract.ErrUnavailable.Code, got)
		}
		if len(rep.CaseResults) != 0 {
			t.Error("失败时不得给出部分用例结果")
		}
	})

	t.Run("请求非法被拒", func(t *testing.T) {
		svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, allHitPredictor())
		cases := []contract.EvaluateRequest{
			{EntryIDs: []string{"rule:0"}}, // 缺 suite_ref
			{SuiteRef: "s"},                // 缺 entry_ids
			{SuiteRef: "s", EntryIDs: []string{"rule:0"}, Metrics: []string{"nope"}}, // 未知指标
		}
		for i, req := range cases {
			if got := evCode(t, mustErrEval(svc.Evaluate(ctx, req))); got != string(contract.ErrBadRequest.Code) {
				t.Errorf("第 %d 个请求应报 %s，实际 %s", i+1, contract.ErrBadRequest.Code, got)
			}
		}
	})
}

func mustErrEval(_ contract.Report, err error) error { return err }

// TestContractEvaluatorCompare 验证"改前 vs 改后"的对比语义。
//
// 这是 C10 存在的理由：只跑改后那一次得到的命中率没有对照，
// 说明不了这批条目到底有没有提升判断质量。
func TestContractEvaluatorCompare(t *testing.T) {
	ctx := context.Background()

	// byRefPredictor 按包引用给出不同判定：1.0.0 答对两条，1.1.0 全对。
	byRef := &refPredictor{
		answers: map[string]map[string]string{
			"demo/vib@1.0.0": {"c1": "Unbalance", "c2": "Misalignment"},
			"demo/vib@1.1.0": {"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal"},
		},
	}
	svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, byRef)

	rep, err := svc.Compare(ctx, contract.CompareRequest{
		SuiteRef: "pkg:demo/vib@1.0.0",
		Before:   contract.Variant{Ref: "demo/vib@1.0.0"},
		After:    contract.Variant{Ref: "demo/vib@1.1.0", EntryIDs: []string{"rule:7"}},
	})
	if err != nil {
		t.Fatalf("提升应通过：%v", err)
	}
	if rep.BeforeRef != "demo/vib@1.0.0" || rep.AfterRef != "demo/vib@1.1.0" {
		t.Errorf("报告应带上对比两侧引用，实际 %#v", rep)
	}
	if rep.Baseline[contract.MetricAccuracy] != 0.5 || rep.Metrics[contract.MetricAccuracy] != 1 {
		t.Errorf("应为 0.5 → 1，实际 %v → %v",
			rep.Baseline[contract.MetricAccuracy], rep.Metrics[contract.MetricAccuracy])
	}

	// 反过来：改后更差 → 拦截。
	worse := &refPredictor{
		answers: map[string]map[string]string{
			"demo/vib@1.0.0": {"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal"},
			"demo/vib@1.1.0": {"c1": "Unbalance"},
		},
	}
	svc2, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, worse)
	if got := evCode(t, mustErrEval(svc2.Compare(ctx, contract.CompareRequest{
		SuiteRef: "pkg:demo/vib@1.0.0",
		Before:   contract.Variant{Ref: "demo/vib@1.0.0"},
		After:    contract.Variant{Ref: "demo/vib@1.1.0", EntryIDs: []string{"rule:7"}},
	}))); got != string(contract.ErrRegression.Code) {
		t.Errorf("变差应报 %s，实际 %s", contract.ErrRegression.Code, got)
	}
}

// refPredictor 按包引用切换判定结果（表达"改前 / 改后"）。
type refPredictor struct {
	answers map[string]map[string]string
}

func (p *refPredictor) Predict(_ context.Context, req contract.PredictRequest) (contract.PredictResult, error) {
	id, _ := req.Input["_case"].(string)
	return contract.PredictResult{Conclusion: p.answers[req.PackageRef][id], Confidence: 0.8, Estimated: true}, nil
}

// TestContractEvaluatorExport 验证评估报告可回取、可导出（契约卡硬要求）。
func TestContractEvaluatorExport(t *testing.T) {
	ctx := context.Background()
	svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, allHitPredictor())

	rep, err := svc.Evaluate(ctx, contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	})
	if err != nil {
		t.Fatalf("评估失败：%v", err)
	}

	got, ok, err := svc.Get(ctx, rep.RunID)
	if err != nil || !ok {
		t.Fatalf("应能回取报告：ok=%v err=%v", ok, err)
	}
	if got.RunID != rep.RunID {
		t.Errorf("回取到的报告不符：%#v", got)
	}

	b, err := svc.Export(ctx, rep.RunID)
	if err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	var decoded contract.Report
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("导出内容应是合法 JSON：%v（%s）", err, b)
	}
	if decoded.SuiteChecksum != rep.SuiteChecksum || decoded.Cases != rep.Cases {
		t.Errorf("导出内容不符：%#v", decoded)
	}
	if _, err := svc.Export(ctx, "no-such-run"); err == nil {
		t.Error("导出不存在的报告应报错")
	}
}

// TestContractEvaluatorReplayable 验证同一用例集重跑得到同一份指标（确定性可重放）。
func TestContractEvaluatorReplayable(t *testing.T) {
	ctx := context.Background()
	svc, _ := newEvaluator(t, &evalSuiteStore{suite: evalSuite()}, allHitPredictor())
	req := contract.EvaluateRequest{SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"}}

	a, err := svc.Evaluate(ctx, req)
	if err != nil {
		t.Fatalf("第一次失败：%v", err)
	}
	b, err := svc.Evaluate(ctx, req)
	if err != nil {
		t.Fatalf("第二次失败：%v", err)
	}
	if a.SuiteChecksum != b.SuiteChecksum {
		t.Error("同一用例集指纹应一致")
	}
	for k := range a.Metrics {
		if a.Metrics[k] != b.Metrics[k] {
			t.Errorf("指标 %s 应可重放：%v vs %v", k, a.Metrics[k], b.Metrics[k])
		}
	}
	if a.RunID == b.RunID {
		t.Error("每次运行应有独立 run_id")
	}
}
