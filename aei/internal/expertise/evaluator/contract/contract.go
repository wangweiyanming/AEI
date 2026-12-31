// Package contract 定义 **C10 经验评估器**（Experience Evaluator）的对外契约。
//
// 契约卡（5.16）要点：
//   - 职责：按专业技能包中 `evaluation` 定义的评估标准验证条目变更是否提升判断质量，
//     驱动正向循环
//   - 接口：`Evaluate(entryIDs, suiteRef) -> Report`；`Compare(before, after) -> Report`。
//     同步或异步（长任务返回 RunID）
//   - 输入：`{ entry_ids*, suite_ref*（evaluation 用例集）, metrics?[] }`；
//     `Compare{ before_ref*, after_ref* }`
//   - 输出：`Report{ metrics{}, delta{}, passed*(bool), regressions?[] }`
//   - 错误码：`EVA-400-001` 用例集缺失或非法；`EVA-404-002` 条目不存在；
//     `EVA-422-003` 指标下降（**拦截**）
//   - 超时与重试：按用例集 10—300s；确定性可重放；长任务支持轮询
//   - 降级：评估不可用→**新增或变更条目不得生效**（沉淀环节 fail-closed）；
//     评估结果必须可导出
//   - 依赖：C07 Expertise 管理器、C11 专业技能包仓库、C01 模型网关
//   - 指标：`aei_evaluate_run_total`、`aei_evaluate_regression_total`、
//     `aei_evaluate_duration_ms`
//   - 契约 v1。指标定义与 3.3.2 的 `evaluation` 配置同源，变更需同步
//
// 四条本组件自己的硬边界：
//
//  1. **"评不了"与"没通过"是同一类结果，都拦截。** 预测器不可用、用例集取不到、
//     条目不存在，一律报错而不是返回 `passed=true`。评估是沉淀路径上最后一道闸，
//     **闸本身失效时默认状态必须是"关"**——否则一次模型故障就会让未经评估的
//     条目直接进包，而没人知道它没被验证过
//  2. **结论比对只做规范化，不做语义相似度。** `expected` 与模型结论先裁剪空白、
//     折叠大小写再比相等。用"看起来差不多"的模糊匹配会让评估结论随模型措辞漂移，
//     那样评估就不再是评估，而是给一个主观印象盖章
//  3. **下降必须给出可追的明细。** `Report.regressions` 带 before / after / delta，
//     并保留逐用例结果（`case_results`）。只说"没通过"的评估，
//     无法让人知道该回退哪一条
//  4. **评估结果必须可导出。** 每次运行留 `run_id`，报告可回取、可导出规范 JSON。
//     评估结论是要给专家看、要进审计的，查不到等于没做
//
// **本组件不 import C07 / C11 / C01 的包**：契约自带端口投影，由装配层适配
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C10"

// Domain 错误码域。
const Domain = "EVA"

// 契约卡定义的规模与时长边界。
const (
	// MaxCases 单次评估的用例上限。超过就得分批——
	// 一次跑上万条用例既不可能在 300s 内完成，出问题时也无法定位到具体用例。
	MaxCases = 1000
	// MaxEntryIDs 单次评估的条目上限。
	MaxEntryIDs = 512
	// TimeoutMin / TimeoutMax 契约卡给出的"按用例集 10—300s"窗口。
	// 本组件不在内部起定时器：超时由调用方的 ctx 决定，
	// 常量只用于装配层给调用方设默认预算。
	TimeoutMin = 10 * time.Second
	TimeoutMax = 300 * time.Second
	// DefaultTimeout 装配层给调用方设的默认预算。
	//
	// 它此前不是一个常量：装配层直接调 Evaluate，谁也没给 ctx 设截止时间，
	// TimeoutMin / TimeoutMax 便成了「声明了却没人读」的两个数。
	// 参数页把这两条窗口变成可改项之后，默认预算必须有个明确的出处——
	// 取 60s：单次评估在一分钟量级，既不逼近 300s 上限，也留得下重试余量。
	DefaultTimeout = 60 * time.Second
	// DefaultTolerance 指标比对的默认容差。
	//
	// 为什么不是 0：指标是均值与比率，浮点累加的末位噪声会让
	// "数值没变"被判成"下降了一亿分之一"。用 1e-9 吸收这类噪声，
	// 同时远小于任何有实际意义的指标差异。
	DefaultTolerance = 1e-9
	// RunHistorySize 报告留存条数（环形）。
	//
	// 报告要能回取与导出，但**不能无限增长**：评估可能在沉淀热路径上高频触发，
	// 无上限地留报告等于给自己造一个内存泄漏。超出后覆盖最旧的一条。
	RunHistorySize = 128
)

// 契约卡定义的指标名。
const (
	MetricRunTotal        = "aei_evaluate_run_total"
	MetricRegressionTotal = "aei_evaluate_regression_total"
	MetricDurationMs      = "aei_evaluate_duration_ms"
)

// 契约卡定义的错误码。
var (
	// ErrSuiteInvalid 用例集缺失或非法。
	//
	// "取不到"与"取到了但不能用"合成一个码：对调用方而言二者没有区别——
	// 都是"这次评估做不了"。区分它们只会让调用方多写一条分支，
	// 而根因在 detail 里已经带上了。
	ErrSuiteInvalid = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "用例集缺失或非法")
	// ErrEntryNotFound 条目不存在。
	//
	// 评估一组"不存在的条目"没有意义：条目被删了或 ID 打错了，
	// 报告里写"通过"会让一次无效操作看起来像验证过了。
	ErrEntryNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 2), "待评估条目不存在")
	// ErrRegression 指标下降（**拦截**）。
	//
	// 这是本组件唯一的"业务性"错误码：其余错误都是"没跑成"，
	// 只有它代表"跑成了，但结论是不许放行"。
	ErrRegression = errors.New(errors.NewCode(Domain, errors.Unprocessable, 3), "指标下降，已拦截")
	// ErrUnavailable 评估执行失败（依赖不可用）。
	//
	// 契约卡没列这个码，但"评估不可用→不得生效"这条降级要求必须有个载体：
	// 预测器挂掉时若还返回 `passed=true`，fail-closed 就成了空话。
	// 取 503 而非 422：失败原因在依赖侧，不在入参，也不在被评估的内容。
	ErrUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "评估执行失败")
	// ErrBadRequest 请求非法（缺必填字段、参数超限、指标名未知）。
	//
	// 与 400-001 分开：400-001 说的是"用例集这份**数据**有问题"（配置错了，
	// 改用例集），400-005 说的是"这次**请求**有问题"（调用方写错了，改调用方）。
	// 合成一个码时，运维看到"用例集非法"会先去查用例集，白跑一趟。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 5), "评估请求非法")
)

// Case 一个评估用例——对应 3.3.2 `evaluation.test_cases` 的一条。
//
// Input 是特征值（`{ vibration_2x: 0.6, speed: 3000 }`），
// Expected 是期望结论（`"Unbalance"`）。
type Case struct {
	// ID 用例标识；为空时由实现按序号补（`case-1` …），**保证报告可追**。
	ID string `json:"id,omitempty"`
	// Input 输入特征。允许为空——有些评估只靠提示词，不需要特征。
	Input map[string]any `json:"input,omitempty"`
	// Expected 期望结论，必填。
	Expected string `json:"expected,omitempty"`
}

// Suite 用例集——对应 3.3.2 的 `evaluation` 配置。
type Suite struct {
	// Ref 用例集引用（装配层口径通常为 `pkg:<包引用>`）。
	Ref string `json:"ref"`
	// PackageRef 用例集所属包（供条目存在性校验与预测上下文）。
	PackageRef string `json:"package_ref,omitempty"`
	// SuccessCriteria 成功标准（人读的判据说明，不参与机器判定）。
	SuccessCriteria string `json:"success_criteria,omitempty"`
	// MinAccuracy 命中率下限（0—1）。**为 0 表示不设下限**。
	//
	// 为什么不默认设一个下限：不同领域的基线天差地别，
	// 一个写死的默认值在多数领域要么形同虚设、要么根本达不到。
	// 没有下限时不拦截阈值，只做"相对基线是否下降"的判定。
	MinAccuracy float64 `json:"min_accuracy,omitempty"`
	// Cases 用例。
	Cases []Case `json:"cases"`
}

// PredictRequest 一次判定请求（C01 侧投影）。
type PredictRequest struct {
	// PackageRef 目标包（提供领域知识与提示词上下文）。
	PackageRef string `json:"package_ref,omitempty"`
	// EntryIDs 参与本次判定的条目（新增/变更后的候选条目）。
	EntryIDs []string `json:"entry_ids,omitempty"`
	// Input 用例输入特征。
	Input map[string]any `json:"input,omitempty"`
	// Question 判定时要问的话（由实现按包内容与用例拼装）。
	Question string `json:"question,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// PredictResult 一次判定的结果。
type PredictResult struct {
	// Conclusion 模型给出的结论。
	Conclusion string `json:"conclusion"`
	// Confidence 置信度。
	Confidence float64 `json:"confidence,omitempty"`
	// Estimated 置信度为**估计值**而非模型自评（5.14 全局约定：无自评能力须标注）。
	Estimated bool `json:"estimated,omitempty"`
	// Model 实际使用的模型（可空；用于报告留痕）。
	Model string `json:"model,omitempty"`
}

// SuiteStore 用例集与条目的来源（C11 / C07 侧投影）。
type SuiteStore interface {
	// LoadSuite 按引用加载用例集；不存在或非法由实现返回错误，
	// 本组件统一映射为 EVA-400-001。
	LoadSuite(ctx context.Context, ref string) (Suite, error)
	// HasEntries 校验条目是否存在，返回**缺失的**条目 ID（全部存在时返回空）。
	//
	// 返回缺失而不是存在，是因为调用方只关心"缺了什么"——
	// 缺的那几个要进错误 detail 给人看。
	HasEntries(ctx context.Context, packageRef string, entryIDs []string) ([]string, error)
}

// Predictor 判定来源（C01 模型网关侧投影）。
//
// **这个端口就是"判断质量"的测量点**：给同一批输入，
// 加了候选条目之后模型答得更准，才说明这批条目有价值。
type Predictor interface {
	// Predict 对一条用例给出结论。
	Predict(ctx context.Context, req PredictRequest) (PredictResult, error)
}

// EvaluateRequest 评估请求。
type EvaluateRequest struct {
	// SuiteRef 用例集引用，必填。
	SuiteRef string `json:"suite_ref"`
	// EntryIDs 待评估条目，必填（至少一个）。
	//
	// 为什么必填：评估的对象就是"这批条目"。允许空等于允许
	// "什么都不改也来跑一次评估"，那样的报告会被当成对新内容的背书。
	EntryIDs []string `json:"entry_ids"`
	// PackageRef 条目归属包；为空时取用例集的 PackageRef。
	PackageRef string `json:"package_ref,omitempty"`
	// Metrics 只计算指定指标（为空表示全部）。
	Metrics []string `json:"metrics,omitempty"`
	// Baseline 基线指标（用于"相对基线是否下降"的判定）。
	Baseline map[string]float64 `json:"baseline,omitempty"`
	// Tolerance 比对容差；非正值取 DefaultTolerance。
	Tolerance float64 `json:"tolerance,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// Variant 对比的一侧：包引用 + 参与判定的条目。
//
// `Compare` 两侧的用例集必须相同——**换用例集的对比没有意义**，
// 那是在比两场不同的考试。
type Variant struct {
	// Ref 包引用（含确定版本，便于复现）。
	Ref string `json:"ref"`
	// EntryIDs 参与判定的条目。
	EntryIDs []string `json:"entry_ids,omitempty"`
}

// CompareRequest 对比请求：同一用例集下，改前与改后各跑一次。
type CompareRequest struct {
	// SuiteRef 用例集引用，必填。
	SuiteRef string `json:"suite_ref"`
	// Before 基线侧（改前）。
	Before Variant `json:"before"`
	// After 变更侧（改后）。
	After Variant `json:"after"`
	// Metrics 只计算指定指标。
	Metrics []string `json:"metrics,omitempty"`
	// Tolerance 比对容差。
	Tolerance float64 `json:"tolerance,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// Regression 一处指标下降（或阈值未达标）。
type Regression struct {
	// Metric 指标名。
	Metric string `json:"metric"`
	// Before 基线值（或阈值）。
	Before float64 `json:"before"`
	// After 实测值。
	After float64 `json:"after"`
	// Delta after - before（按方向解释：越大越好的指标为负即下降）。
	Delta float64 `json:"delta"`
	// Reason 判定理由（阈值未达标 / 相对基线下降 / 指标缺失）。
	Reason string `json:"reason"`
	// Intercepting 是否参与拦截（观测型指标下降只记录）。
	Intercepting bool `json:"intercepting"`
}

// CaseResult 单个用例的判定结果。
type CaseResult struct {
	// CaseID 用例标识。
	CaseID string `json:"case_id"`
	// Expected 期望结论。
	Expected string `json:"expected"`
	// Got 实际结论。
	Got string `json:"got"`
	// Match 是否命中。
	Match bool `json:"match"`
	// Confidence 置信度。
	Confidence float64 `json:"confidence,omitempty"`
	// Estimated 置信度为估计值。
	Estimated bool `json:"estimated,omitempty"`
}

// Report 评估报告。
//
// **即使被拦截也返回完整报告**（同时返回 EVA-422-003 错误）：
// 调用方若只判 error，得到的是 fail-closed；若要落审计或给专家看明细，
// 报告里一应俱全。少返回报告等于让人无从知道该回退哪一条。
type Report struct {
	// RunID 本次运行的标识（UUIDv7），用于回取与导出。
	RunID string `json:"run_id"`
	// SuiteRef 用例集引用。
	SuiteRef string `json:"suite_ref"`
	// SuiteChecksum 用例集指纹。
	//
	// 有了它，"这次评估和上次跑的是不是同一批用例"才能被判出来——
	// 用例集被改过而 metrics 变了，那是考试换了，不是条目变差了。
	SuiteChecksum string `json:"suite_checksum"`
	// PackageRef 包引用。
	PackageRef string `json:"package_ref,omitempty"`
	// BeforeRef / AfterRef 对比两侧的引用（仅 `Compare` 填充）。
	//
	// 报告里必须看得出"跟谁比"——只给 delta 不给对比对象，
	// 过两周回头看这份报告的人无从判断它还能不能作数。
	BeforeRef string `json:"before_ref,omitempty"`
	AfterRef  string `json:"after_ref,omitempty"`
	// Metrics 本次实测指标。
	Metrics map[string]float64 `json:"metrics"`
	// Baseline 基线指标（阈值或上一次结果）。
	Baseline map[string]float64 `json:"baseline,omitempty"`
	// Delta after - before。
	Delta map[string]float64 `json:"delta,omitempty"`
	// Passed 是否通过。
	Passed bool `json:"passed"`
	// Regressions 下降明细（可为空）。
	Regressions []Regression `json:"regressions,omitempty"`
	// CaseResults 逐用例结果。
	CaseResults []CaseResult `json:"case_results,omitempty"`
	// Cases 用例总数。
	Cases int `json:"cases"`
	// DurationMs 耗时。
	DurationMs int64 `json:"duration_ms"`
	// CreatedAt 生成时间（UTC）。
	CreatedAt time.Time `json:"created_at"`
	// Blocked 是否被拦截（与 Passed 互补，冗余但便于查询与导出）。
	Blocked bool `json:"blocked"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`
}

// Evaluator 是 C10 的对外契约。
//
// 五个方法全是同步的：评估按契约卡可长可短，本实现把长耗时留在调用方的 ctx 里，
// 而不是引入一套异步任务框架——**轮询只需要 `run_id` 与 `Get`**，
// 为此引入队列与状态机是过度设计。
type Evaluator interface {
	// Evaluate 验证待评估条目是否提升判断质量。
	Evaluate(ctx context.Context, req EvaluateRequest) (Report, error)
	// Compare 同一用例集下对比改前与改后。
	Compare(ctx context.Context, req CompareRequest) (Report, error)
	// Get 按 run_id 回取报告（长任务轮询 / 事后查看）。
	Get(ctx context.Context, runID string) (Report, bool, error)
	// Export 导出报告的规范 JSON（契约卡：评估结果必须可导出）。
	Export(ctx context.Context, runID string) ([]byte, error)
	// Health 三态健康检查。
	Health() health.Report
}
