// Package boot：专家技能链装配（C08 → C09 → C10 → C11 → C12 → C13）。
//
// 3.3.4 的经验四环节「输入 → 存档 → 萃取 → 固化」里，
// 本文件承担后两环：C09 从 C08 存下的原始经验中萃取条目，
// 专家确认后由 C11 发布专业技能包的新版本。
//
// C12 是这条链的另一头：**已经固化下来的专业技能包，什么时候该被启用**。
// 它读的是同一份 C11 包内容，只是取 `triggers` 那一段。
//
// C13 是这条链上唯一一处**人直接动手改内容**的入口：
// 它同样读 C11，但改完之后要按"打开时的版本"校验再写回去，
// 且每一笔改动都要过授权与审计。
//
// C07 是这条链的**运行期那一头**：C08—C13 管的是经验怎么进来、怎么沉淀、
// 怎么被人改；C07 管的是沉淀好的包在运行期怎么被解析、怎么被检索出来交给推理环节。
// 它读的是同一份 C11 内容，但要求"热加载新版本不影响在途推理"——
// 前面那些组件改的是内容，C07 改的是"当前生效的那一版"。
//
// 装配顺序上有意放在 L2 之后：C09 / C10 要用到 C01（模型网关）、C05（输出解析器）、
// C08（原始经验库）与 C11（包仓库），它们都在 `l2.go` 里先行装配。
package boot

import (
	"context"

	"github.com/aei/aei/internal/expertise/distiller/contract"
	"github.com/aei/aei/internal/expertise/distiller/impl/distiller"
	"github.com/aei/aei/internal/expertise/distiller/impl/memdraft"
	edcontract "github.com/aei/aei/internal/expertise/editor/contract"
	"github.com/aei/aei/internal/expertise/editor/impl/editor"
	evcontract "github.com/aei/aei/internal/expertise/evaluator/contract"
	"github.com/aei/aei/internal/expertise/evaluator/impl/evaluator"
	mgrcontract "github.com/aei/aei/internal/expertise/manager/contract"
	"github.com/aei/aei/internal/expertise/manager/impl/manager"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	trgcontract "github.com/aei/aei/internal/expertise/trigger/contract"
	"github.com/aei/aei/internal/expertise/trigger/impl/trigger"
	"github.com/aei/aei/internal/platform/health"
)

// Expertise 是装配后的专家技能链。
//
// 与 `L2` 分开，是因为它们是不同层：C09 属 5.2.1 的 **L3 领域能力层**，
// 门限同为 80%，但分层归属不同（C04/C05 已在 L2 结构里，属历史遗留，
// 后续统一迁入 L3 时本结构就是落点）。
type Expertise struct {
	Distiller *distiller.Service // C09
	Drafts    *memdraft.Memory   // C09 的草稿库（单机形态；生产形态换 C23）
	Evaluator *evaluator.Service // C10
	Manager   *manager.Service   // C07
	Trigger   *trigger.Service   // C12
	Editor    *editor.Service    // C13
}

// wireExpertise 装配专家技能链。
func (s *System) wireExpertise() (*Expertise, error) {
	drafts := memdraft.New()
	e := &Expertise{
		Drafts: drafts,
	}
	// C10 先于 C09 构造：C09 的固化路径要持有它，
	// 顺序反过来就得让 C09 接受一个"以后才有的"评估器。
	ev, err := evaluator.New(
		evalSuites{repo: s.L2.PkgRepo},
		// 与对话装配同一条规则——配置了真模型就用它，
		// 没配置才回落到回显占位。写死占位的结果是「评估永远在跟替身打分」，
		// 而评估结论又要决定能不能沉淀（C10 的闸），两边都是假的。
		evalPredictor{gw: s.L2.Gateway, defaultModel: s.chatModelForAssembly()},
		s.Registry,
	)
	if err != nil {
		return nil, err
	}
	e.Evaluator = ev
	e.Distiller = distiller.New(
		distiller.WithRawArchive(distillArchive{ar: s.L2.RawArchive}),
		distiller.WithRawContent(rawContentStore{obj: s.Object, bucket: "aei"}),
		distiller.WithModel(distillModel{gw: s.L2.Gateway}),
		distiller.WithParser(distillParser{p: s.L2.Parser}),
		// 固化目标接到 C11：C07 未落地前，包的新版本由包仓库直接发布。
		distiller.WithTarget(distillTarget{repo: s.L2.PkgRepo, sink: s.auditOut()}),
		distiller.WithAuthorizer(distillAuthorizer{iam: s.IAM}),
		distiller.WithAudit(distillAuditor{sink: s.auditOut()}),
		distiller.WithAlerter(alertAdapter{emit: s.alerts.emit}),
		distiller.WithStore(drafts),
		distiller.WithMetrics(s.Registry),
		distiller.WithTenant(l2Tenant),
		// 同一条选择规则（`pickChatModel`），只回落不同。
		// 改之前这里写死 `dev-distill`，而热重载按「第一个对话模型」重设——
		// 同一份配置，重启前后跑不同模型。
		distiller.WithDefaultModel(s.distillModelForRun()),
		// 固化前的最后一道闸：评估没通过（或做不了）就不许沉淀。
		distiller.WithEvaluator(evalAdapter{ev: ev}),
	)
	// C12 挂在 C11 上：条件来自同一份包内容，只是取 `triggers` 那一段。
	//
	// `throttle` 接 旧C52（**延迟适配器**，见 `trThrottle`）：旧C52 在 L4，装配顺序上
	// 排在本组件之后，因此这里不直接取对象，只登记取用路径。
	// 未装配即放行——缺去抖只会多触发（安全方向），不会误触发。
	tg, err := trigger.New(trigSource{repo: s.L2.PkgRepo, mode: pkg.ModeSystem}, trThrottle{sys: s}, s.Registry)
	if err != nil {
		return nil, err
	}
	e.Trigger = tg
	// 装配即刻加载一次：条件没加载时 C12 的判定不可用，
	// 而"装配完成却不可用"比"装配失败"更难发现——
	// 后者在启动日志里一眼可见，前者要等到推理路径上才暴露。
	if err := tg.Reload(context.Background()); err != nil {
		return nil, err
	}
	// C13 的三个端口分别落到 C11（内容）、C26（受治理策略）、C21（审计）。
	ed, err := editor.New(
		editorStore{repo: s.L2.PkgRepo},
		editorPolicy{iam: s.IAM},
		editorAudit{sink: s.auditOut()},
		s.Registry,
	)
	if err != nil {
		return nil, err
	}
	e.Editor = ed
	// C07 挂在 C11 + C12 上：包内容来自 C11，触发标注来自 C12。
	//
	// 与 旧C26 的 `expLink` 不同的一处：这里的触发结论**只作标注不参与过滤**
	// （C07 契约硬边界第 4 条），所以 C12 不可用时 C07 照常检索。
	//
	// **装配时不预加载任何包**：C07 的 `Load` 是显式调用，
	// 框架不知道某个部署要用哪些包——预加载等于替部署方做选择。
	// 未加载时 `Match` 返回空数组（合法结果），`GetVersion` 报 404-002。
	mgr, err := manager.New(
		pkgSource{repo: s.L2.PkgRepo, mode: pkg.ModeSystem},
		trigLink{trig: tg},
		chainSink{rec: s.DecisionChain},
		ruleAudit{sink: s.auditOut()},
		s.Registry,
	)
	if err != nil {
		return nil, err
	}
	e.Manager = mgr
	return e, nil
}

// Health 汇总专家技能链的健康态。
// Health 汇总经验域各组件的三态健康（供 /healthz）。
func (e *Expertise) Health() health.Report {
	return health.Merge(e.healthReports()...)
}

// healthReports 返回未合并的逐组件报告（用途见 L2.healthReports 的注释）。
func (e *Expertise) healthReports() []health.Report {
	if e == nil {
		return []health.Report{health.Aggregate("expertise")}
	}
	return []health.Report{
		e.Distiller.Health(), e.Drafts.Health(), e.Evaluator.Health(),
		e.Manager.Health(), e.Trigger.Health(), e.Editor.Health(),
	}
}

// DistillExperience 从原始经验中萃取待确认的条目。
//
// **产物是草稿，包内容一个字节都不会变**——写入只发生在 `ConfirmExperience`。
func (s *System) DistillExperience(ctx context.Context, req contract.DistillRequest) (contract.Draft, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Distiller.Distill(ctx, req)
}

// ConfirmExperience 专家确认后固化条目，返回包的新旧版本（可对比、可回滚）。
func (s *System) ConfirmExperience(ctx context.Context, req contract.ConfirmRequest) (contract.ConfirmResult, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Distiller.Confirm(ctx, req)
}

// EvaluateExperience 评估一批条目是否提升判断质量（C10）。
//
// 返回值语义见 C10 的实现注释：**被拦截时也返回完整报告**，
// 调用方只判 error 就是 fail-closed，要看明细也有。
func (s *System) EvaluateExperience(ctx context.Context, req evcontract.EvaluateRequest) (evcontract.Report, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	// 给这次评估设一个整体预算。
	//
	// C10 **不在内部起定时器**（契约明说「超时由调用方的 ctx 决定，常量只用于
	// 装配层给调用方设默认预算」）——本版之前谁也没设，于是 TimeoutMin / TimeoutMax
	// 声明了却没人读。这里补上读取点：预算耗尽即 ctx 到期，C10 按自己的
	// 「超时」类目如实报错，不会留下一个跑到天亮的评估。
	ctx, cancel := context.WithTimeout(ctx, Params{sys: s}.EvaluatorTimeout(ctx))
	defer cancel()
	return s.Expertise.Evaluator.Evaluate(ctx, req)
}

// CompareExperience 同一用例集下对比改前与改后（C10）。
//
// 这是"新条目是否提升判断质量"的正式问法：
// 只跑改后那一次得到的命中率，没有对照，说明不了任何问题。
func (s *System) CompareExperience(ctx context.Context, req evcontract.CompareRequest) (evcontract.Report, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Evaluator.Compare(ctx, req)
}

// ExperienceReport 按 run_id 回取评估报告（长任务轮询 / 事后查看）。
func (s *System) ExperienceReport(ctx context.Context, runID string) (evcontract.Report, bool, error) {
	return s.Expertise.Evaluator.Get(ctx, runID)
}

// TriggerEvaluate 判定本次推理该启用哪些专业技能包（C12）。
//
// 返回**空数组**是合法且常见的结果（没有包该启用）；
// 返回错误表示判定没工作——调用方必须区分这两者：
// 前者的正确反应是继续，后者是告警并降级为不启用任何专业技能。
func (s *System) TriggerEvaluate(ctx context.Context, c trgcontract.Context) ([]trgcontract.TriggerHit, error) {
	return s.Expertise.Trigger.Evaluate(ctx, c)
}

// OpenPackage 打开一个专业技能包的编辑会话（C13）。
//
// 拿到的是**运行期加载的同一份内容**（C11），不是快照也不是副本——
// 契约卡要求"所见必须与运行期实际加载一致"。
func (s *System) OpenPackage(ctx context.Context, req edcontract.OpenRequest) (edcontract.PackageView, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Editor.Open(ctx, req)
}

// EditPackage 编辑包内容（C13）。改动只落在会话里，保存前包内容一个字节都不会变。
func (s *System) EditPackage(ctx context.Context, req edcontract.EditRequest) (edcontract.PackageView, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Editor.Edit(ctx, req)
}

// SavePackage 保存编辑结果（C13）。
//
// **冲突时要求合并而非覆盖**：返回错误时说明"别人在你打开之后改过了"，
// 调用方应当重新打开、比对（`DiffPackage`）再决定怎么合并。
func (s *System) SavePackage(ctx context.Context, req edcontract.SaveRequest) (edcontract.Version, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.Expertise.Editor.Save(ctx, req)
}

// DiffPackage 对比一个包两个版本的内容差异（C13）。
func (s *System) DiffPackage(ctx context.Context, req edcontract.DiffRequest) ([]edcontract.Change, error) {
	return s.Expertise.Editor.Diff(ctx, req)
}

// LoadExpertise 加载（或热加载）一个专业技能包（C07）。
//
// **热加载不影响在途推理**：已返回的 `Package` 值不会被之后的加载改写，
// 调用方可以先拿着旧版本把这一轮推理跑完。
//
// 失败时若包已加载过，返回的是**沿用中的旧版本**并带降级标记——
// 判据是 `LoadResult.Degraded`，不是 error 是否为 nil 的反面：
// 两者同时成立正是契约卡要的"沿用上一个可用版本并告警"。
//
// 不补缺省租户：本组件不经过 C26，租户由调用方给。
func (s *System) LoadExpertise(ctx context.Context, req mgrcontract.LoadRequest) (mgrcontract.LoadResult, error) {
	return s.Expertise.Manager.Load(ctx, req)
}

// MatchExpertise 检索与上下文相关的经验条目（C07）。
//
// 返回**空数组**是合法且常见的结果（没有相关经验）；
// 返回错误表示检索没工作——调用方必须区分这两者。
//
// 给的是**候选**，不是决定：用不用、用哪条由推理环节判断。
func (s *System) MatchExpertise(ctx context.Context, req mgrcontract.MatchRequest) ([]mgrcontract.Entry, error) {
	return s.Expertise.Manager.Match(ctx, req)
}

// ExpertiseVersion 查询一个包当前生效的版本（C07）。
//
// 决策链需要它来回答"这次判断依据的是哪一版经验"，
// 所以未加载时是 **404** 而不是空串。
func (s *System) ExpertiseVersion(ctx context.Context, ref string) (mgrcontract.LoadedVersion, error) {
	return s.Expertise.Manager.GetVersion(ctx, ref)
}

// ExpertiseVersions 列出全部已加载包的版本（C07）。
func (s *System) ExpertiseVersions(ctx context.Context) []mgrcontract.LoadedVersion {
	return s.Expertise.Manager.Versions(ctx)
}

// ExpertiseMisses 最近一次匹配的未命中原因（C07，供排查）。
func (s *System) ExpertiseMisses() []mgrcontract.Miss {
	return s.Expertise.Manager.Misses()
}

// ReloadTriggers 重新加载触发条件（C12）。
//
// 条件变更**即时生效，无需重启**：包发新版本后调一次即可。
// 返回错误时旧条件仍在服务（见 C12 的失败语义），
// 所以要判返回值并告警，不要当作"没变化"。
func (s *System) ReloadTriggers(ctx context.Context) error {
	return s.Expertise.Trigger.Reload(ctx)
}
