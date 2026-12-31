// Package evaluator 是 **C10 经验评估器**的默认实现。
//
// 它做的事可以压缩成一句话：**同一批用例，加了候选条目前后各问一遍模型，
// 答得更准才放行。** 其余都是为了让这句话可复现、可解释、可导出。
//
// 三条贯穿实现的口径：
//  1. **报告永远比结论重要**：被拦截时照样返回完整报告（同时返回错误）。
//     调用方只判 error 就是 fail-closed，要看明细也有
//  2. **失败即拦截**：预测器报错、用例集取不到、条目不存在，一律不放行
//  3. **不做模糊匹配**：结论比对只有"规范化后相等"一种结果
package evaluator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/evaluator/contract"
	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 是 C10 的实现。
type Service struct {
	mu     sync.RWMutex
	suites contract.SuiteStore
	pred   contract.Predictor

	reg             metrics.Registry
	runTotal        metrics.Counter
	regressionTotal metrics.Counter
	duration        metrics.Histogram

	// recent 报告留存（环形，上限 contract.RunHistorySize）。
	//
	// 为什么留：契约卡要求"长任务支持轮询"与"评估结果必须可导出"。
	// 为什么有上限：评估挂在沉淀路径上，无上限地留报告等于自造内存泄漏。
	recent []contract.Report
	pos    int

	// 健康态依据：只看最近一次，不看累计——
	// 累计里混着三个月前的一次模型抖动，用它会让健康态永远黄着。
	runs        int64
	blocked     int64
	failed      int64
	lastErr     string
	lastBlocked bool
}

// New 构造评估器。两个端口都是必需的：缺任何一个，评估都只能给出
// "我做不了"——那就该在装配阶段报错，而不是等沉淀时才发现闸是坏的。
func New(suites contract.SuiteStore, pred contract.Predictor, reg metrics.Registry) (*Service, error) {
	if suites == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少用例集来源（C11 / C07 投影）")
	}
	if pred == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少判定来源（C01 模型网关投影）")
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Service{
		suites:          suites,
		pred:            pred,
		reg:             reg,
		runTotal:        reg.Counter(contract.MetricRunTotal),
		regressionTotal: reg.Counter(contract.MetricRegressionTotal),
		duration:        reg.Histogram(contract.MetricDurationMs),
	}, nil
}

// runSpec 一次"跑用例"的入参（内部用，不对外）。
type runSpec struct {
	suiteRef   string
	packageRef string
	entryIDs   []string
	metrics    []string
	traceID    string
	tenantID   string
}

// Evaluate 评估一批条目。
//
// 返回值与错误的组合语义（**刻意如此**）：
//   - 跑成了且通过 → `(报告, nil)`
//   - 跑成了但下降 → `(报告, EVA-422-003)`——报告照样完整，供落审计与给专家看
//   - 跑不成       → `(报告, 对应错误)`——报告可能只填了骨架，但不成 nil，
//     免得调用方写成 `rep, _ := Evaluate(...)` 然后拿空报告当通过
func (s *Service) Evaluate(ctx context.Context, req contract.EvaluateRequest) (contract.Report, error) {
	s.runTotal.Inc()

	if strings.TrimSpace(req.SuiteRef) == "" {
		return contract.Report{}, errors.New(contract.ErrBadRequest.Code, "suite_ref 不能为空")
	}
	if len(req.EntryIDs) == 0 {
		return contract.Report{}, errors.New(contract.ErrBadRequest.Code, "entry_ids 不能为空")
	}
	if len(req.EntryIDs) > contract.MaxEntryIDs {
		return contract.Report{}, errors.New(contract.ErrBadRequest.Code,
			"entry_ids 个数超过上限 "+itoa(contract.MaxEntryIDs)+"："+itoa(len(req.EntryIDs)))
	}
	if err := contract.ValidateMetricNames(req.Metrics); err != nil {
		return contract.Report{}, errors.Wrap(contract.ErrBadRequest.Code, "metrics 非法", err)
	}

	rep, suite, err := s.runOnce(ctx, runSpec{
		suiteRef:   req.SuiteRef,
		packageRef: req.PackageRef,
		entryIDs:   req.EntryIDs,
		metrics:    req.Metrics,
		traceID:    req.TraceID,
		tenantID:   req.TenantID,
	})
	if err != nil {
		return rep, err
	}

	tol := req.Tolerance
	if tol <= 0 {
		tol = contract.DefaultTolerance
	}

	var regs []contract.Regression
	// ① 用例集自带的下限：**阈值当基线用**，这样"没达标"与"相对基线下降"
	// 在报告里是同一种结构，下游不必分两套逻辑去读。
	if suite.MinAccuracy > 0 {
		acc := rep.Metrics[contract.MetricAccuracy]
		if acc < suite.MinAccuracy-tol {
			regs = append(regs, contract.Regression{
				Metric: contract.MetricAccuracy, Before: suite.MinAccuracy, After: acc,
				Delta: acc - suite.MinAccuracy, Reason: "低于用例集下限",
				Intercepting: true,
			})
		}
	}
	// ② 相对调用方给的基线。
	if len(req.Baseline) > 0 {
		rep.Baseline = req.Baseline
		rep.Delta = contract.Delta(req.Baseline, rep.Metrics, req.Metrics)
		regs = append(regs, contract.Diff(req.Baseline, rep.Metrics, tol, req.Metrics)...)
	}
	sort.Slice(regs, func(i, j int) bool { return regs[i].Metric < regs[j].Metric })
	regs = append(regs, zeroHitRegression(rep)...)
	sort.Slice(regs, func(i, j int) bool { return regs[i].Metric < regs[j].Metric })

	rep.Regressions = regs
	rep.Passed = !intercepting(regs)
	rep.Blocked = !rep.Passed
	s.record(rep)

	if !rep.Passed {
		s.regressionTotal.Inc()
		return rep, errors.New(contract.ErrRegression.Code, reasonOf(regs))
	}
	return rep, nil
}

// Compare 同一用例集下对比改前与改后。
//
// 两侧**各自跑一遍模型**（不是复用缓存）：条目变了，模型的行为也就变了，
// 复用改前的判定结果等于假装条目没有影响。
func (s *Service) Compare(ctx context.Context, req contract.CompareRequest) (contract.Report, error) {
	s.runTotal.Inc()

	if strings.TrimSpace(req.SuiteRef) == "" {
		return contract.Report{}, errors.New(contract.ErrBadRequest.Code, "suite_ref 不能为空")
	}
	if strings.TrimSpace(req.Before.Ref) == "" || strings.TrimSpace(req.After.Ref) == "" {
		return contract.Report{}, errors.New(contract.ErrBadRequest.Code,
			"before.ref 与 after.ref 都必须给出——换用例集的对比没有意义")
	}
	if err := contract.ValidateMetricNames(req.Metrics); err != nil {
		return contract.Report{}, errors.Wrap(contract.ErrBadRequest.Code, "metrics 非法", err)
	}

	before, _, err := s.runOnce(ctx, runSpec{
		suiteRef: req.SuiteRef, packageRef: req.Before.Ref,
		entryIDs: req.Before.EntryIDs, metrics: req.Metrics,
		traceID: req.TraceID, tenantID: req.TenantID,
	})
	if err != nil {
		return before, err
	}
	after, suite, err := s.runOnce(ctx, runSpec{
		suiteRef: req.SuiteRef, packageRef: req.After.Ref,
		entryIDs: req.After.EntryIDs, metrics: req.Metrics,
		traceID: req.TraceID, tenantID: req.TenantID,
	})
	if err != nil {
		return after, err
	}

	tol := req.Tolerance
	if tol <= 0 {
		tol = contract.DefaultTolerance
	}

	rep := after
	rep.BeforeRef = req.Before.Ref
	rep.AfterRef = req.After.Ref
	rep.Baseline = before.Metrics
	rep.Delta = contract.Delta(before.Metrics, after.Metrics, req.Metrics)

	regs := contract.Diff(before.Metrics, after.Metrics, tol, req.Metrics)
	if suite.MinAccuracy > 0 {
		acc := rep.Metrics[contract.MetricAccuracy]
		if acc < suite.MinAccuracy-tol {
			regs = append(regs, contract.Regression{
				Metric: contract.MetricAccuracy, Before: suite.MinAccuracy, After: acc,
				Delta: acc - suite.MinAccuracy, Reason: "低于用例集下限",
				Intercepting: true,
			})
		}
	}
	sort.Slice(regs, func(i, j int) bool { return regs[i].Metric < regs[j].Metric })
	regs = append(regs, zeroHitRegression(rep)...)
	sort.Slice(regs, func(i, j int) bool { return regs[i].Metric < regs[j].Metric })

	rep.Regressions = regs
	rep.Passed = !intercepting(regs)
	rep.Blocked = !rep.Passed
	s.record(rep)

	if !rep.Passed {
		s.regressionTotal.Inc()
		return rep, errors.New(contract.ErrRegression.Code, reasonOf(regs))
	}
	return rep, nil
}

// Get 按 run_id 回取报告。
func (s *Service) Get(ctx context.Context, runID string) (contract.Report, bool, error) {
	if strings.TrimSpace(runID) == "" {
		return contract.Report{}, false, errors.New(contract.ErrBadRequest.Code, "run_id 不能为空")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.recent {
		if r.RunID == runID {
			return r, true, nil
		}
	}
	return contract.Report{}, false, nil
}

// Export 导出报告的规范 JSON。
//
// 走 `canonical` 而不是 `json.Marshal`：导出的东西要能被人 diff、被机器校验，
// 键序稳定是前提。
func (s *Service) Export(ctx context.Context, runID string) ([]byte, error) {
	rep, ok, err := s.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New(contract.ErrBadRequest.Code, "报告不存在："+runID)
	}
	return canonical.Bytes(rep)
}

// Health 三态健康检查。
//
// 判据：最近一次失败 → degraded（评估做不了，沉淀会被卡住，要看）；
// 最近一次被拦截 → degraded（不是故障，但**需要人来看**）；其余 healthy。
// **本组件没有 down 态**：它只是沉淀路径上的一道闸，
// 闸本身不承载任何对外服务能力，判 down 会让整机体检无谓地红。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	defer s.mu.RUnlock()

	checks := []health.Check{
		{Name: "ports", Status: health.Healthy, Detail: "用例集来源与判定来源已装配"},
	}
	switch {
	case s.lastErr != "":
		checks = append(checks, health.Check{
			Name: "last_run", Status: health.Degraded,
			Detail: "最近一次评估失败：" + s.lastErr,
		})
	case s.lastBlocked:
		checks = append(checks, health.Check{
			Name: "last_run", Status: health.Degraded,
			Detail: "最近一次评估被拦截（存在参与拦截的指标下降）",
		})
	case s.runs == 0:
		checks = append(checks, health.Check{
			Name: "last_run", Status: health.Healthy, Detail: "尚未运行过评估",
		})
	default:
		checks = append(checks, health.Check{
			Name: "last_run", Status: health.Healthy, Detail: "最近一次评估通过",
		})
	}
	checks = append(checks, health.Check{
		Name: "runs", Status: health.Healthy,
		Detail: "累计 " + itoa(int(s.runs)) + " 次，拦截 " + itoa(int(s.blocked)) + " 次",
	})
	return health.Aggregate(contract.Component, checks...)
}

// ---------- 内部 ----------

// runOnce 跑一遍用例集：加载 → 校验 → 逐例判定 → 汇总指标。
//
// 它**不判定通过与否**——阈值与基线在调用方套用。
// 分开的理由：`Compare` 要跑两遍并互相比对，
// 而每一遍本身都不该被"这一遍是不是低于阈值"影响。
func (s *Service) runOnce(ctx context.Context, spec runSpec) (contract.Report, contract.Suite, error) {
	started := time.Now()
	rep := contract.Report{
		RunID:      ids.NewV7().String(),
		SuiteRef:   spec.suiteRef,
		PackageRef: spec.packageRef,
		Metrics:    map[string]float64{},
		CreatedAt:  time.Now().UTC(),
		TraceID:    spec.traceID,
		TenantID:   spec.tenantID,
	}

	suite, err := s.suites.LoadSuite(ctx, spec.suiteRef)
	if err != nil {
		return s.fail(rep, errors.Wrap(contract.ErrSuiteInvalid.Code,
			"加载用例集失败："+spec.suiteRef, err))
	}
	if err := suite.Validate(); err != nil {
		return s.fail(rep, errors.Wrap(contract.ErrSuiteInvalid.Code, "用例集非法", err))
	}
	suite = suite.Normalize()
	rep.SuiteChecksum = suite.Checksum()
	if rep.PackageRef == "" {
		rep.PackageRef = suite.PackageRef
	}

	if len(spec.entryIDs) > 0 {
		missing, err := s.suites.HasEntries(ctx, rep.PackageRef, spec.entryIDs)
		if err != nil {
			return s.fail(rep, errors.Wrap(contract.ErrUnavailable.Code,
				"校验条目存在性失败", err))
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return s.fail(rep, errors.New(contract.ErrEntryNotFound.Code,
				"待评估条目不存在："+strings.Join(missing, ", ")).WithDetail("missing", strings.Join(missing, ",")))
		}
	}

	results := make([]contract.CaseResult, 0, len(suite.Cases))
	for _, c := range suite.Cases {
		if err := ctx.Err(); err != nil {
			// **取消也是失败**：半途中断的评估若被当成"跑完了"，
			// 报告里就只有前几条用例的命中率，看着挺高。
			return s.fail(rep, errors.Wrap(contract.ErrUnavailable.Code,
				"评估被中断（已完成 "+itoa(len(results))+"/"+itoa(len(suite.Cases))+" 条用例）", err))
		}
		got, err := s.pred.Predict(ctx, contract.PredictRequest{
			PackageRef: rep.PackageRef,
			EntryIDs:   spec.entryIDs,
			Input:      c.Input,
			Question:   questionOf(suite, c),
			TraceID:    spec.traceID,
			TenantID:   spec.tenantID,
		})
		if err != nil {
			// 预测器挂掉就整批失败：**不挑"已经跑出来的几条"凑一份报告**。
			// 部分结果的命中率会随中断位置漂移，那是假数据。
			return s.fail(rep, errors.Wrap(contract.ErrUnavailable.Code,
				"用例 "+c.ID+" 判定失败", err))
		}
		results = append(results, contract.CaseResult{
			CaseID: c.ID, Expected: c.Expected, Got: got.Conclusion,
			Match:      sameAnswer(got.Conclusion, c.Expected),
			Confidence: got.Confidence, Estimated: got.Estimated,
		})
	}

	rep.Metrics = contract.MetricsFrom(results, spec.metrics)
	rep.CaseResults = results
	rep.Cases = len(results)
	rep.DurationMs = time.Since(started).Milliseconds()
	rep.Passed = true
	s.duration.Observe(float64(rep.DurationMs))
	return rep, suite, nil
}

// fail 记录一次失败并返回（报告 + 错误）。
func (s *Service) fail(rep contract.Report, err error) (contract.Report, contract.Suite, error) {
	s.mu.Lock()
	s.failed++
	s.lastErr = err.Error()
	s.mu.Unlock()
	return rep, contract.Suite{}, err
}

// record 留存报告并刷新健康态依据。
func (s *Service) record(rep contract.Report) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs++
	s.lastErr = ""
	s.lastBlocked = rep.Blocked
	if rep.Blocked {
		s.blocked++
	}
	if len(s.recent) < contract.RunHistorySize {
		s.recent = append(s.recent, rep)
		return
	}
	s.recent[s.pos] = rep
	s.pos = (s.pos + 1) % contract.RunHistorySize
}

// questionOf 拼装判定问句。
//
// 输入特征按**键序固定**渲染：模型对同一批特征每次收到不同顺序的字符串，
// 输出会有微小漂移，而评估要的恰恰是"只有条目变了"这一个变量。
func questionOf(suite contract.Suite, c contract.Case) string {
	var b strings.Builder
	b.WriteString("依据该领域的专业技能包，判断下列特征对应的结论。")
	if s := strings.TrimSpace(suite.SuccessCriteria); s != "" {
		b.WriteString("成功标准：" + s + "。")
	}
	b.WriteString("特征：" + renderInput(c.Input) + "。")
	b.WriteString("只输出结论，不要解释。")
	return b.String()
}

// renderInput 把输入特征渲染成稳定的 `k=v, k=v` 文本。
func renderInput(in map[string]any) string {
	if len(in) == 0 {
		return "(无)"
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprintf("%v", in[k]))
	}
	return strings.Join(parts, ", ")
}

// sameAnswer 判定结论是否一致：裁剪空白、折叠内部空白、忽略大小写。
//
// **只做规范化，不做相似度。** 用"看起来差不多"的模糊匹配会让评估结论
// 随模型措辞漂移——那时评估不再是评估，而是在给一个主观印象盖章。
func sameAnswer(got, want string) bool {
	return normalizeAnswer(got) == normalizeAnswer(want)
}

// normalizeAnswer 规范化结论文本。
func normalizeAnswer(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// zeroHitRegression 零命中判定。
//
// 为什么"一条都没答对"必须拦截：没有基线也没有阈值时，
// accuracy=0 在算术上"没有下降"，于是会被判成通过——
// **那等于给一批完全没用的条目盖了"已验证"的章**。
// 放行一条没答对的条目，比不放行任何条目的代价大得多。
//
// 只在该指标确实被算出来时判定（用例数为 0 的情况已在前置校验被拒）。
func zeroHitRegression(rep contract.Report) []contract.Regression {
	if rep.Cases == 0 {
		return nil
	}
	acc, ok := rep.Metrics[contract.MetricAccuracy]
	if !ok || acc > 0 {
		return nil
	}
	return []contract.Regression{{
		Metric: contract.MetricAccuracy, Before: 0, After: 0, Delta: 0,
		Reason:       "零命中（" + itoa(rep.Cases) + " 条用例全部未命中）",
		Intercepting: true,
	}}
}

// intercepting 是否存在参与拦截的下降。
func intercepting(regs []contract.Regression) bool {
	for _, r := range regs {
		if r.Intercepting {
			return true
		}
	}
	return false
}

// reasonOf 把下降明细压成一句错误文案（保持确定性：按指标名排序后拼接）。
func reasonOf(regs []contract.Regression) string {
	if len(regs) == 0 {
		return "未通过评估"
	}
	parts := make([]string, 0, len(regs))
	for _, r := range regs {
		parts = append(parts, r.Metric+" "+r.Reason+
			"（"+ftoa(r.Before)+" → "+ftoa(r.After)+"）")
	}
	return "指标下降，已拦截：" + strings.Join(parts, "；")
}

// itoa / ftoa：本包只用在中低精度文案上，避免为几处格式化引入额外分支差异。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func ftoa(v float64) string {
	// 保留 4 位：再细的位数对"看一眼变化方向"没有帮助，
	// 而 float 原始输出（如 0.8999999999999999）只会让人以为算错了。
	return fmt.Sprintf("%.4f", v)
}
