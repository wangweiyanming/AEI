package evaluator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/evaluator/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

// fakeSuites 用例集替身：按 ref 返回固定用例集，条目存在性按白名单判。
type fakeSuites struct {
	suite   contract.Suite
	err     error
	entries map[string]bool
	missErr error
	loads   int
}

func (f *fakeSuites) LoadSuite(ctx context.Context, ref string) (contract.Suite, error) {
	f.loads++
	if f.err != nil {
		return contract.Suite{}, f.err
	}
	if f.suite.Ref == "" {
		return contract.Suite{}, errors.New("用例集不存在：" + ref)
	}
	return f.suite, nil
}

func (f *fakeSuites) HasEntries(ctx context.Context, packageRef string, ids []string) ([]string, error) {
	if f.missErr != nil {
		return nil, f.missErr
	}
	if f.entries == nil {
		return nil, nil // 不校验
	}
	var missing []string
	for _, id := range ids {
		if !f.entries[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// fakePredictor 判定替身：按用例输入中的 `want` 给结论，
// 从而能用一份替身表达"全对 / 全错 / 部分对"三种情形。
type fakePredictor struct {
	// answers 用例 ID → 给出的结论
	answers map[string]string
	// conf 置信度
	conf float64
	// err 非空时 Predict 一律失败
	err error
	// delay 用于验证 ctx 取消路径
	delay time.Duration
	// seen 记录收到的问句，用于验证输入渲染稳定
	seen []string
}

func (p *fakePredictor) Predict(ctx context.Context, req contract.PredictRequest) (contract.PredictResult, error) {
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return contract.PredictResult{}, ctx.Err()
		}
	}
	if p.err != nil {
		return contract.PredictResult{}, p.err
	}
	p.seen = append(p.seen, req.Question)
	id := ""
	if v, ok := req.Input["_case"].(string); ok {
		id = v
	}
	ans, ok := p.answers[id]
	if !ok {
		return contract.PredictResult{}, nil // 空结论 = 未命中
	}
	return contract.PredictResult{Conclusion: ans, Confidence: p.conf, Estimated: true}, nil
}

// ---------- 帮手 ----------

// vibSuite 振动诊断的迷你用例集。
func vibSuite() contract.Suite {
	return contract.Suite{
		Ref:             "pkg:demo/vib@1.0.0",
		PackageRef:      "demo/vib@1.0.0",
		SuccessCriteria: "故障修复后设备运行参数恢复正常",
		Cases: []contract.Case{
			{ID: "c1", Input: map[string]any{"_case": "c1", "vibration_2x": 0.6, "speed": 3000}, Expected: "Unbalance"},
			{ID: "c2", Input: map[string]any{"_case": "c2", "vibration_2x": 0.1, "speed": 1500}, Expected: "Misalignment"},
			{ID: "c3", Input: map[string]any{"_case": "c3", "vibration_2x": 0.9, "speed": 6000}, Expected: "Bearing wear"},
			{ID: "c4", Input: map[string]any{"_case": "c4", "vibration_2x": 0.3, "speed": 900}, Expected: "Normal"},
		},
	}
}

func newSvc(t *testing.T, s *fakeSuites, p contract.Predictor) (*Service, metrics.Registry) {
	t.Helper()
	reg := metrics.NewMem()
	svc, err := New(s, p, reg)
	if err != nil {
		t.Fatalf("构造评估器失败：%v", err)
	}
	return svc, reg
}

func codeOf(t *testing.T, err error) string {
	t.Helper()
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望 AEI 契约错误，实际 %v", err)
	}
	return string(e.Code)
}

// ---------- 正常路径 ----------

func TestEvaluatePassesWhenAllCasesHit(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}, conf: 0.9}
	svc, reg := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	})
	if err != nil {
		t.Fatalf("全命中应通过：%v", err)
	}
	if !rep.Passed || rep.Blocked {
		t.Fatalf("应通过，实际 %#v", rep)
	}
	if rep.Metrics[contract.MetricAccuracy] != 1 {
		t.Errorf("命中率应为 1，实际 %v", rep.Metrics[contract.MetricAccuracy])
	}
	if rep.Cases != 4 || len(rep.CaseResults) != 4 {
		t.Errorf("用例数不符：%d / %d", rep.Cases, len(rep.CaseResults))
	}
	if rep.SuiteChecksum == "" || rep.RunID == "" {
		t.Error("报告必须带 run_id 与用例集指纹")
	}
	if reg.Snapshot()[contract.MetricRunTotal] != 1 {
		t.Errorf("run_total 应为 1，实际 %v", reg.Snapshot())
	}
}

// TestEvaluateNormalizesAnswers 验证结论比对只做规范化（大小写 / 空白）。
func TestEvaluateNormalizesAnswers(t *testing.T) {
	s := &fakeSuites{suite: contract.Suite{
		Ref: "s", PackageRef: "p",
		Cases: []contract.Case{
			{ID: "c1", Input: map[string]any{"_case": "c1"}, Expected: "Bearing Wear"},
			{ID: "c2", Input: map[string]any{"_case": "c2"}, Expected: "Unbalance"},
		},
	}}
	p := &fakePredictor{answers: map[string]string{"c1": " bearing   wear ", "c2": "UNBALANCE"}}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "s", EntryIDs: []string{"rule:0"},
	})
	if err != nil {
		t.Fatalf("规范化后应命中：%v", err)
	}
	if rep.Metrics[contract.MetricAccuracy] != 1 {
		t.Errorf("应全部命中，实际 %v", rep.Metrics[contract.MetricAccuracy])
	}
}

// TestEvaluateBlocksOnAccuracyDrop 验证相对基线下降即拦截（EVA-422-003）。
func TestEvaluateBlocksOnAccuracyDrop(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Unbalance", "c3": "Bearing wear", "c4": "Normal",
	}}
	svc, reg := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		Baseline: map[string]float64{contract.MetricAccuracy: 1},
	})
	if got := codeOf(t, err); got != string(contract.ErrRegression.Code) {
		t.Fatalf("下降应报 %s，实际 %s", contract.ErrRegression.Code, got)
	}
	// **被拦截也必须有完整报告**——否则无从知道该回退哪一条。
	if len(rep.Regressions) == 0 || len(rep.CaseResults) != 4 {
		t.Fatalf("被拦截时报告也应完整，实际 %#v", rep)
	}
	if rep.Passed {
		t.Error("下降不应标记通过")
	}
	if rep.Metrics[contract.MetricAccuracy] >= 1 {
		t.Errorf("实测命中率应低于基线，实际 %v", rep.Metrics[contract.MetricAccuracy])
	}
	if reg.Snapshot()[contract.MetricRegressionTotal] != 1 {
		t.Errorf("regression_total 应为 1，实际 %v", reg.Snapshot())
	}
}

// TestEvaluateBlocksBelowSuiteFloor 验证用例集自带的下限生效。
func TestEvaluateBlocksBelowSuiteFloor(t *testing.T) {
	suite := vibSuite()
	suite.MinAccuracy = 0.9 // 命中率须 ≥ 0.9，实际 0.75
	s := &fakeSuites{suite: suite}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Unbalance", "c3": "Bearing wear", "c4": "Normal",
	}}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	})
	if got := codeOf(t, err); got != string(contract.ErrRegression.Code) {
		t.Fatalf("低于下限应报 %s，实际 %s", contract.ErrRegression.Code, got)
	}
	found := false
	for _, r := range rep.Regressions {
		if r.Reason == "低于用例集下限" {
			found = true
		}
	}
	if !found {
		t.Errorf("应给出「低于用例集下限」的下降项，实际 %#v", rep.Regressions)
	}
}

// TestEvaluateObservedMetricDoesNotBlock 验证观测型指标下降只记录不拦截。
func TestEvaluateObservedMetricDoesNotBlock(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}, conf: 0.3}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		Baseline: map[string]float64{contract.MetricAccuracy: 1, contract.MetricAvgConfidence: 0.9},
	})
	if err != nil {
		t.Fatalf("观测指标下降不应拦截：%v（回归项 %#v）", err, rep.Regressions)
	}
	if len(rep.Regressions) != 1 || rep.Regressions[0].Metric != contract.MetricAvgConfidence {
		t.Errorf("应只记录 avg_confidence，实际 %#v", rep.Regressions)
	}
}

// ---------- 失败路径：全部 fail-closed ----------

func TestEvaluateRejectsBadRequest(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{}}
	svc, _ := newSvc(t, s, p)
	ctx := context.Background()

	cases := []struct {
		name string
		req  contract.EvaluateRequest
	}{
		{"缺 suite_ref", contract.EvaluateRequest{EntryIDs: []string{"rule:0"}}},
		{"缺 entry_ids", contract.EvaluateRequest{SuiteRef: "s"}},
		{"entry_ids 超限", contract.EvaluateRequest{SuiteRef: "s", EntryIDs: manyIDs(contract.MaxEntryIDs + 1)}},
		{"未知指标", contract.EvaluateRequest{SuiteRef: "s", EntryIDs: []string{"rule:0"}, Metrics: []string{"nope"}}},
	}
	for _, c := range cases {
		if got := codeOf(t, mustErr(svc.Evaluate(ctx, c.req))); got != string(contract.ErrBadRequest.Code) {
			t.Errorf("%s：应报 %s，实际 %s", c.name, contract.ErrBadRequest.Code, got)
		}
	}
}

func mustErr(_ contract.Report, err error) error { return err }

func manyIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "rule:" + itoa(i)
	}
	return out
}

// TestEvaluateFailsClosedOnSuiteProblems 验证用例集取不到或非法 → 拦截。
func TestEvaluateFailsClosedOnSuiteProblems(t *testing.T) {
	ctx := context.Background()

	// ① 用例集取不到
	svc, _ := newSvc(t, &fakeSuites{err: errors.New("连接不上包仓库")}, &fakePredictor{})
	if got := codeOf(t, mustErr(svc.Evaluate(ctx, contract.EvaluateRequest{
		SuiteRef: "s", EntryIDs: []string{"rule:0"},
	}))); got != string(contract.ErrSuiteInvalid.Code) {
		t.Errorf("用例集取不到应报 %s，实际 %s", contract.ErrSuiteInvalid.Code, got)
	}

	// ② 用例集非法（缺 expected）
	bad := contract.Suite{Ref: "s", PackageRef: "p", Cases: []contract.Case{{ID: "c1"}}}
	svc, _ = newSvc(t, &fakeSuites{suite: bad}, &fakePredictor{})
	if got := codeOf(t, mustErr(svc.Evaluate(ctx, contract.EvaluateRequest{
		SuiteRef: "s", EntryIDs: []string{"rule:0"},
	}))); got != string(contract.ErrSuiteInvalid.Code) {
		t.Errorf("用例集非法应报 %s，实际 %s", contract.ErrSuiteInvalid.Code, got)
	}
}

// TestEvaluateReportsMissingEntries 验证条目不存在 → EVA-404-002 且带明细。
func TestEvaluateReportsMissingEntries(t *testing.T) {
	s := &fakeSuites{suite: vibSuite(), entries: map[string]bool{"rule:0": true}}
	svc, _ := newSvc(t, s, &fakePredictor{})

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0", "rule:9"},
	})
	if got := codeOf(t, err); got != string(contract.ErrEntryNotFound.Code) {
		t.Fatalf("条目不存在应报 %s，实际 %s", contract.ErrEntryNotFound.Code, got)
	}
	e, _ := aerrors.As(err)
	if d, ok := e.Details["missing"]; !ok || !strings.Contains(d.(string), "rule:9") {
		t.Errorf("错误详情应列出缺失条目，实际 %#v", e.Details)
	}
	_ = rep
}

// TestEvaluateFailsClosedWhenPredictorDown 验证预测器失败 → 整批失败，不凑部分结果。
func TestEvaluateFailsClosedWhenPredictorDown(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{err: errors.New("模型不可用")}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	})
	if got := codeOf(t, err); got != string(contract.ErrUnavailable.Code) {
		t.Fatalf("预测器失败应报 %s，实际 %s", contract.ErrUnavailable.Code, got)
	}
	if len(rep.CaseResults) != 0 {
		t.Errorf("失败时不得给出部分用例结果，实际 %d 条", len(rep.CaseResults))
	}
	if svc.Health().Status != health.Degraded {
		t.Error("最近一次失败应让健康态降级")
	}
}

// TestEvaluateFailsOnCancel 验证 ctx 取消被当成失败而不是"跑完了"。
func TestEvaluateFailsOnCancel(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{delay: 50 * time.Millisecond}
	svc, _ := newSvc(t, s, p)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if got := codeOf(t, mustErr(svc.Evaluate(ctx, contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	}))); got != string(contract.ErrUnavailable.Code) {
		t.Errorf("中断应报 %s，实际 %s", contract.ErrUnavailable.Code, got)
	}
}

// ---------- Compare ----------

// TestComparePassesOnImprovement 验证改后更好 → 通过且带上对比引用。
func TestComparePassesOnImprovement(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	// 改前只会答对两条，改后全对：判定结果随包引用切换。
	p := &predictorByRef{
		answers: map[string]map[string]string{
			"demo/vib@1.0.0": {"c1": "Unbalance", "c2": "Misalignment"},
			"demo/vib@1.1.0": {"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal"},
		},
		conf: 0.8,
	}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Compare(context.Background(), contract.CompareRequest{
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
		t.Errorf("基线 0.5 → 实测 1，实际 %v / %v",
			rep.Baseline[contract.MetricAccuracy], rep.Metrics[contract.MetricAccuracy])
	}
	if rep.Delta[contract.MetricAccuracy] <= 0 {
		t.Errorf("增量应为正，实际 %v", rep.Delta[contract.MetricAccuracy])
	}
}

// TestCompareBlocksOnRegression 验证改后变差 → 拦截。
func TestCompareBlocksOnRegression(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &predictorByRef{
		answers: map[string]map[string]string{
			"demo/vib@1.0.0": {"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal"},
			"demo/vib@1.1.0": {"c1": "Unbalance"},
		},
	}
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Compare(context.Background(), contract.CompareRequest{
		SuiteRef: "pkg:demo/vib@1.0.0",
		Before:   contract.Variant{Ref: "demo/vib@1.0.0"},
		After:    contract.Variant{Ref: "demo/vib@1.1.0", EntryIDs: []string{"rule:7"}},
	})
	if got := codeOf(t, err); got != string(contract.ErrRegression.Code) {
		t.Fatalf("变差应报 %s，实际 %s", contract.ErrRegression.Code, got)
	}
	if len(rep.Regressions) == 0 || rep.Regressions[0].Metric != contract.MetricAccuracy {
		t.Errorf("应报 accuracy 下降，实际 %#v", rep.Regressions)
	}
}

// TestCompareRejectsBadRequest 验证对比请求的两侧引用必填。
func TestCompareRejectsBadRequest(t *testing.T) {
	svc, _ := newSvc(t, &fakeSuites{suite: vibSuite()}, &fakePredictor{})
	ctx := context.Background()
	cases := []struct {
		name string
		req  contract.CompareRequest
	}{
		{"缺 suite_ref", contract.CompareRequest{Before: contract.Variant{Ref: "a"}, After: contract.Variant{Ref: "b"}}},
		{"缺 before.ref", contract.CompareRequest{SuiteRef: "s", After: contract.Variant{Ref: "b"}}},
		{"缺 after.ref", contract.CompareRequest{SuiteRef: "s", Before: contract.Variant{Ref: "a"}}},
		{"未知指标", contract.CompareRequest{SuiteRef: "s",
			Before: contract.Variant{Ref: "a"}, After: contract.Variant{Ref: "b"}, Metrics: []string{"nope"}}},
	}
	for _, c := range cases {
		if got := codeOf(t, mustErr(svc.Compare(ctx, c.req))); got != string(contract.ErrBadRequest.Code) {
			t.Errorf("%s：应报 %s，实际 %s", c.name, contract.ErrBadRequest.Code, got)
		}
	}
}

// predictorByRef 按包引用给出不同判定结果（用于表达"改前/改后"的差异）。
type predictorByRef struct {
	answers map[string]map[string]string
	conf    float64
}

func (p *predictorByRef) Predict(ctx context.Context, req contract.PredictRequest) (contract.PredictResult, error) {
	id := ""
	if v, ok := req.Input["_case"].(string); ok {
		id = v
	}
	byCase, ok := p.answers[req.PackageRef]
	if !ok {
		return contract.PredictResult{}, nil
	}
	return contract.PredictResult{Conclusion: byCase[id], Confidence: p.conf, Estimated: true}, nil
}

// ---------- 回取、导出与健康 ----------

func TestGetAndExport(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}}
	svc, _ := newSvc(t, s, p)
	ctx := context.Background()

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
	if got.RunID != rep.RunID || got.Cases != rep.Cases {
		t.Errorf("回取内容不符：%#v", got)
	}

	b, err := svc.Export(ctx, rep.RunID)
	if err != nil || len(b) == 0 {
		t.Fatalf("导出失败：%v", err)
	}
	if !strings.Contains(string(b), rep.SuiteChecksum) {
		t.Errorf("导出内容应含用例集指纹，实际 %s", b)
	}

	if _, ok, _ := svc.Get(ctx, "no-such-run"); ok {
		t.Error("不存在的 run_id 应返回 false")
	}
	if _, err := svc.Export(ctx, "no-such-run"); err == nil {
		t.Error("导出不存在的报告应报错")
	}
	if _, _, err := svc.Get(ctx, "  "); err == nil {
		t.Error("空 run_id 应报错")
	}
}

// TestReportRingEvictsOldest 验证报告留存有上限（不会无界增长）。
func TestReportRingEvictsOldest(t *testing.T) {
	s := &fakeSuites{suite: contract.Suite{
		Ref: "s", PackageRef: "p",
		Cases: []contract.Case{{ID: "c1", Input: map[string]any{"_case": "c1"}, Expected: "Unbalance"}},
	}}
	p := &fakePredictor{answers: map[string]string{"c1": "Unbalance"}}
	svc, _ := newSvc(t, s, p)
	ctx := context.Background()

	first := ""
	for i := 0; i < contract.RunHistorySize+5; i++ {
		rep, err := svc.Evaluate(ctx, contract.EvaluateRequest{SuiteRef: "s", EntryIDs: []string{"rule:0"}})
		if err != nil {
			t.Fatalf("第 %d 次评估失败：%v", i, err)
		}
		if i == 0 {
			first = rep.RunID
		}
	}
	if _, ok, _ := svc.Get(ctx, first); ok {
		t.Error("超出留存上限后最早的报告应被覆盖（否则就是内存泄漏）")
	}
}

// TestHealthTransitions 验证健康态随最近一次结果变化。
func TestHealthTransitions(t *testing.T) {
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}}
	svc, _ := newSvc(t, &fakeSuites{suite: vibSuite()}, p)
	if got := svc.Health().Status; got != health.Healthy {
		t.Errorf("未运行时应为 healthy，实际 %s", got)
	}
	if svc.Health().Component != contract.Component {
		t.Errorf("健康检查应带组件号，实际 %q", svc.Health().Component)
	}

	// 通过一次 → 仍 healthy
	if _, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	}); err != nil {
		t.Fatalf("评估失败：%v", err)
	}
	if got := svc.Health().Status; got != health.Healthy {
		t.Errorf("通过一次后应为 healthy，实际 %s", got)
	}

	// 被拦截 → degraded（不是 down：本组件不承载对外服务能力）
	// 让改后的判定答错一条，命中率从 1 降到 0.75。
	p.answers["c1"] = "Misalignment"
	if _, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
		Baseline: map[string]float64{contract.MetricAccuracy: 1},
	}); err == nil {
		t.Fatal("命中率下降时应被拦截")
	}
	if got := svc.Health().Status; got != health.Degraded {
		t.Errorf("最近一次被拦截应为 degraded，实际 %s", got)
	}
}

// ---------- 可重放 ----------

// TestEvaluateIsReplayable 验证同一用例集重复运行得到同一份指标。
//
// 契约卡要求"确定性可重放"。这里的可重放指的是**指标可比**——
// run_id 与耗时每次都不同（它们标识的是"这一次运行"，不是"这份内容"）。
func TestEvaluateIsReplayable(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{
		"c1": "Unbalance", "c2": "Misalignment", "c3": "Bearing wear", "c4": "Normal",
	}}
	svc, _ := newSvc(t, s, p)
	ctx := context.Background()
	req := contract.EvaluateRequest{SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"}}

	a, err := svc.Evaluate(ctx, req)
	if err != nil {
		t.Fatalf("第一次评估失败：%v", err)
	}
	b, err := svc.Evaluate(ctx, req)
	if err != nil {
		t.Fatalf("第二次评估失败：%v", err)
	}
	if a.SuiteChecksum != b.SuiteChecksum {
		t.Error("同一用例集的指纹应一致")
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

// TestQuestionIsStable 验证问句渲染稳定（输入特征的键序固定）。
func TestQuestionIsStable(t *testing.T) {
	suite := vibSuite()
	q1 := questionOf(suite, suite.Cases[0])
	q2 := questionOf(suite, suite.Cases[0])
	if q1 != q2 {
		t.Error("同一用例的问句应稳定")
	}
	if !strings.Contains(q1, "speed=3000") || !strings.Contains(q1, "vibration_2x=0.6") {
		t.Errorf("问句应按固定键序渲染特征，实际 %q", q1)
	}
	if !strings.Contains(q1, "成功标准") {
		t.Errorf("问句应带上成功标准，实际 %q", q1)
	}
}

// TestNewRequiresPorts 验证缺端口时在装配阶段就报错。
func TestNewRequiresPorts(t *testing.T) {
	if _, err := New(nil, &fakePredictor{}, nil); err == nil {
		t.Error("缺用例集来源应报错")
	}
	if _, err := New(&fakeSuites{}, nil, nil); err == nil {
		t.Error("缺判定来源应报错")
	}
}

// TestEvaluateBlocksOnZeroHit 验证"一条都没答对"必须拦截。
//
// 这是最容易被漏掉的一种放行：没有基线也没有阈值时，
// accuracy=0 在算术上"没有下降"，于是会被判成通过——
// 那等于给一批完全没用的条目盖了"已验证"的章。
func TestEvaluateBlocksOnZeroHit(t *testing.T) {
	s := &fakeSuites{suite: vibSuite()}
	p := &fakePredictor{answers: map[string]string{}} // 一条都答不出来
	svc, _ := newSvc(t, s, p)

	rep, err := svc.Evaluate(context.Background(), contract.EvaluateRequest{
		SuiteRef: "pkg:demo/vib@1.0.0", EntryIDs: []string{"rule:0"},
	})
	if got := codeOf(t, err); got != string(contract.ErrRegression.Code) {
		t.Fatalf("零命中应报 %s，实际 %s", contract.ErrRegression.Code, got)
	}
	found := false
	for _, r := range rep.Regressions {
		if strings.Contains(r.Reason, "零命中") && r.Intercepting {
			found = true
		}
	}
	if !found {
		t.Errorf("应给出「零命中」的拦截项，实际 %#v", rep.Regressions)
	}
	if rep.Metrics[contract.MetricAccuracy] != 0 {
		t.Errorf("零命中时命中率应为 0，实际 %v", rep.Metrics[contract.MetricAccuracy])
	}
}
