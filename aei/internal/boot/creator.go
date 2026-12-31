package boot

import (
	"context"
	"strings"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"

	cre "github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/interaction/creator/impl/creator"
	cremem "github.com/aei/aei/internal/interaction/creator/impl/memstore"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Creator Agent 创建代理（C14）。
type Creator struct {
	Service *creator.Service
}

// finalRegisterHook 仅供判据观测「补登记真的跳过了已在位实例」。
// 生产路径为 nil，零开销（与 drtcommon.go 的确定性交错钩子同款）：
// 拆掉 HasInstance 那一半，钩子就会在每次重启补登记时被触发，判据必红。
var finalRegisterHook func(instanceID string)

// rehydrateIsolation 从创建台账把 C22 的实例投影补登记回来。
//
// 为什么读台账而不是让 C22 自己持久化：实例事实的权威源是创建台账
// （`creator_agents`）——谁在建实例的那一刻写下归属，谁就是唯一真相。
// C22 自己再落一份表就是同一件事的第二处真相，重启补登记时两份对不上
// （先建后停、先停后建）谁也说不清。这里只做一件事：把权威源重放成
// C22 的进程内投影，与 C26 `LoadPersisted` 的启动侧纪律相同。
//
// 在线计数（C32 态势的唯一权威）跟着重放：重启后 gauge 从零起，
// 补登记的每个实例都是「现在在线的 Agent」——不补的话，态势盘上
// 「系统里有几个 Agent」在重启后归零而台账明明有货。
//
// **读取失败即装配失败**：补不出来就装配不出来——放行装配的结果是
// 每个既有 Agent 都 404（隔离判定不可得），那比启动失败更难排查。
func (s *System) rehydrateIsolation(ctx context.Context, ledger creatorLedgerStore) error {
	agents, err := ledger.ListAgents(ctx, "", 0)
	if err != nil {
		return errors.Wrap("BOOT-503-000", "C22 实例登记补载失败（创建台账读不出来）", err)
	}
	online := s.Registry.Gauge(MetricAgentsOnline)
	for _, a := range agents {
		if a.AgentID == "" {
			continue
		}
		// C22 落库（0025）后，这一步从「全量补登记」退役为
		// **幂等重放**。台账仍是实例事实的唯一权威，但登记表已被
		// LoadPersisted 读回内存——已在位的实例不再重复写库（重复写
		// 不改变事实，却白跑一次事务）；在线 gauge 每次重启都从零起，
		// 仍按台账全量重放，跳过它 C32 态势盘会说「一个 Agent 都没有」。
		if !s.Isolation.HasInstance(a.AgentID) {
			if finalRegisterHook != nil {
				finalRegisterHook(a.AgentID)
			}
			if err := s.Isolation.RegisterInstance(a.AgentID, a.TenantID, ""); err != nil {
				return errors.Wrap("BOOT-503-000", "C22 实例补登记落库失败", err)
			}
		}
		if online != nil {
			online.Add(1)
		}
	}
	return nil
}

// wireCreator 装配 Agent 创建代理。
//
// 排在配置对话代理（旧C37）之后，是 **B7 的第一段，也是 L5 的第一个组件**。
// 顺序不是排班而是依赖：C14 要问「装配依赖组件是不是健康」，
// 而它问的正是 C17 与旧C51——这两个在 B5 就位，C14 排在它们后面才有得可问。
//
// 六个端口：
//
//   - **C22 实例与租户隔离**（`sys.Isolation`）：经 `creatorIsolator` 适配。
//     `Commit` 建实例时**登记实例归属**（`Register`）再问作用域（4.7「Agent
//     实例与存储隔离创建」），`retired` / `discarded` 时经 `Purge` 彻底清理
//   - **C26 授权**（`sys.IAM`）：直连。创建与状态转换都是实体级动作，
//     不可用即 fail-closed
//   - **C19 / C21**：与旧C33 / 旧C59 同一对适配器，直连
//   - **C17 执行引擎 / 旧C51 工具注册中心**：**只问健康**。旧C51 在装配期不注册工具，
//     因此如实留空，**不编一个把工具存起来的适配器**。
//     **C17 的流程不走端口**：生成器是 C17 契约里的纯函数
//     （`ResolveFlow`），C14 直接拿装配事实调它即可——编一个「把流程存起来」
//     的适配器，只会让装配记录说「已登记」而引擎根本不知道有这份流程。
//     问健康的理由却是硬的：4.6 的验收是「创建的 Agent 立即可用」，
//     引擎或注册中心不健康时创建出来的 Agent 跑不了，却看起来创建成功了
//   - **旧C59 试跑**：经 `creatorDryRunner` 直连（旧C59 在 B6 第七段就位）。
//     `Commit` 的判据是「生成 → `Validate` → 试跑 → 通过才落库」，
//     注入即强制，**不再有 `dry_run=unwired` 那条路**。
//     拦住它的两类前置已分别解决：① 在生成器一侧把引用改成
//     真值（五类绑定见 `rtm.Bindings`）；② 标准规则集与工具条目由
//     `aei seed` 按旧C27 的起草→提交→审批、旧C51 的注册投进系统
//     （清单在 `deploy/seed/`）。
//     **未投放的系统上创建会失败，这是对的**：试跑拿不到 `flow-standard`，
//     报告里记 `missing.rule_set`、`passed=false`，创建被拦下。
//     这句话要能被读懂——「规则集没投放」与「Agent 创建失败」是两件事，
//     前者找运维（跑一次 `aei seed`），后者才查装配。旧C59 已按类别分开报，
//     C14 的 `dryRunWhy` 把缺项原样带进错误消息，本适配器**不做二次归因**
//   - **意图理解**：**开发态用确定性槽位抽取器**（`creatorInterpreter`）。
//     生产替换点是 C01 模型网关——但换的只是「槽位的值从哪来」：
//     槽位是否齐全、模块怎么判、复杂度怎么定，判据全在 C14 里，
//     不由模型决定（与旧C37 那条「安全强制项由冻结表盖章、不由模型判断」同源）
//
// 生产替换点：`cremem`（接 C23）。
func (s *System) wireCreator() (*Creator, error) {
	// C14 台账持久化：Agent 实例、创建会话、装配快照、
	// 规约与转换幂等此前只存进程内——重启后 Agent 整路消失（WBP-404-003
	// 实测）。库随进程消亡的演练态保持 cremem；0015 表见 migrations。
	storeOpt := creator.WithStore(cremem.New())
	ledger := wireCreatorStore(s.storage, s.RDBMS)
	if ledger.db != nil {
		storeOpt = creator.WithStore(ledger)
		// 补登记：台账是实例事实的唯一权威，
		// C22 的登记表只是它的进程内投影——重启后投影丢了而台账还在，
		// C31 `visible` 对未登记实例 fail-closed 报 404，黑盒实测
		// 「刚建的 Agent 命名一律 404 USP-404-007」。这里从权威源把
		// 投影重放一遍（与 C26 `LoadPersisted` 同一条纪律：加载失败
		// 即装配失败——静默放行的结果是清单里看得见、点什么都 404，
		// 而日志里一句报错都没有）。
		//
		// 演练态（内存台账）不走这条路：台账本身就活不过重启，
		// 没有可补的事实。
		if err := s.rehydrateIsolation(context.Background(), ledger); err != nil {
			return nil, err
		}
	}
	opts := []creator.Option{
		storeOpt,
		creator.WithInterpreter(creatorInterpreter{}),
		creator.WithIsolator(creatorIsolator{
			iso:    s.Isolation,
			online: s.Registry.Gauge(MetricAgentsOnline),
		}), // C22
		creator.WithAuthorizer(creatorAuthorizer{svc: s.IAM}), // C26
		creator.WithChain(chainSink{rec: s.DecisionChain}),    // C19
		creator.WithAudit(ruleAudit{sink: s.auditOut()}),      // C21
		creator.WithAlerter(creatorAlerter{emit: s.alerts.emit}),
		creator.WithMetrics(s.Registry),
	}
	// C17：只问健康。旧C59 试跑与 旧C51 工具链已随 Lite 删除。
	if s.Runtime != nil && s.Runtime.Engine != nil {
		opts = append(opts, creator.WithRuntime(s.Runtime.Engine))
	}
	return &Creator{Service: creator.New(opts...)}, nil
}

// Health 健康报告。
func (c *Creator) Health() health.Report {
	if c == nil || c.Service == nil {
		return health.Aggregate(cre.Component, health.Check{
			Name: "service", Status: health.Down, Detail: "Agent 创建代理（C14）未装配",
		})
	}
	return c.Service.Health()
}

func (c *Creator) healthReports() []health.Report {
	return []health.Report{c.Health()}
}

func (s *System) creatorOrErr() (*creator.Service, error) {
	if s.Creator == nil || s.Creator.Service == nil {
		return nil, errors.Wrap(cre.ErrStoreUnavailable.Code,
			"Agent 创建代理（C14）未装配", nil)
	}
	return s.Creator.Service, nil
}

// ---------- 适配器 ----------

// creatorAuthorizer 授权（C26 侧投影）。
//
// 只用窄接口：C14 不该知道 C26 除了「判一次」之外还有什么能力
type creatorAuthorizer struct {
	svc interface {
		Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
	}
}

// Authorize 判定一次创建或状态转换。
func (a creatorAuthorizer) Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	if a.svc == nil {
		return iam.Decision{}, errors.Wrap(cre.ErrAuthorizerUnavailable.Code,
			"授权服务（C26）未装配", nil)
	}
	return a.svc.Authorize(ctx, req)
}

// creatorIsolator 把 C22 的隔离器包成 C14 需要的窄接口。
//
// 多这一层只为一件事：C14 的隔离端口里有一个 `Register`（登记实例归属），
// 而 C22 的登记入口叫 `RegisterInstance`，名字不同是小事，**登记必须发生在建实例的那一步**才是关键——
// 不登记的话 C22 眼里这个实例不存在，此后任何以它为 AgentID 的访问判定
// 都会 fail-closed 地拒绝：Agent 建成功了却什么都访问不了，
// 而装配记录上写着「隔离边界已建出」。
type creatorIsolator struct {
	iso interface {
		Scope(ctx context.Context, c iso.Context) (iso.TenantScope, error)
		Purge(ctx context.Context, instanceID string) (iso.PurgeResult, error)
		RegisterInstance(instanceID, tenantID, boundary string) error
	}
	// online 在线实例计数量（C32 实时态势的唯一权威来源）：
	// 登记 +1、清理 −1。不经这一层的话，「系统里现在有几个 Agent」
	// 就要么去数 C14 的私有存储，要么编一个数——两个方向都不可接受。
	online metrics.Gauge
}

func (a creatorIsolator) Register(ctx context.Context, instanceID, tenantID, boundary string) error {
	if a.iso == nil {
		return errors.Wrap(cre.ErrIsolatorUnavailable.Code, "实例与租户隔离器（C22）未装配", nil)
	}
	if err := a.iso.RegisterInstance(instanceID, tenantID, boundary); err != nil {
		// 登记落库失败即创建失败：不能留一个 C22 眼里不存在的 Agent
		// （此后任何以它为 AgentID 的访问判定都会 fail-closed 拒绝）。
		return errors.Wrap(cre.ErrIsolatorUnavailable.Code, "实例归属登记失败（C22 台账）", err)
	}
	if a.online != nil {
		a.online.Add(1)
	}
	return nil
}

func (a creatorIsolator) Scope(ctx context.Context, c iso.Context) (iso.TenantScope, error) {
	if a.iso == nil {
		return iso.TenantScope{}, errors.Wrap(cre.ErrIsolatorUnavailable.Code, "实例与租户隔离器（C22）未装配", nil)
	}
	return a.iso.Scope(ctx, c)
}

func (a creatorIsolator) Purge(ctx context.Context, instanceID string) (iso.PurgeResult, error) {
	if a.iso == nil {
		return iso.PurgeResult{}, errors.Wrap(cre.ErrIsolatorUnavailable.Code, "实例与租户隔离器（C22）未装配", nil)
	}
	res, err := a.iso.Purge(ctx, instanceID)
	if err == nil && a.online != nil {
		a.online.Add(-1)
	}
	return res, err
}

var _ cre.Isolator = creatorIsolator{}

// creatorInterpreter 开发态意图理解：**确定性槽位抽取器**。
//
// 判据只有一条——**这一轮话就是当前那个缺失槽位的答案**。
// 这与「一次只问一个槽位」是同一件事的两面：既然一次只问一个，
// 用户那一句回答就是那一个的答案，不需要模型去猜。
//
// 生产形态换成 C01 模型网关时，替换的只是「槽位的值从哪来」：
// 槽位是否齐全（`MissingSlots`）与模块怎么判（`ModulesOf`）都在契约里。
type creatorInterpreter struct{}

func (creatorInterpreter) Understand(ctx context.Context, req cre.UnderstandRequest) (cre.Understanding, error) {
	u := strings.TrimSpace(req.Utterance)
	if u == "" {
		return cre.Understanding{}, nil
	}
	out := cre.Understanding{}
	// 整句话作为线索交给模块判定。
	out.Hints = append(out.Hints, u)

	// 本轮问的是哪一槽由契约给出（`Asking`）；没给时退回第一个缺失槽位。
	slot := req.Asking
	if slot == "" {
		for _, s := range req.Missing {
			slot = s
			break
		}
	}
	if slot == "" {
		// 已经问完就把整句并进线索（场景可能在这一句里被改写）。
		for _, v := range req.Filled {
			out.Hints = append(out.Hints, v)
		}
		return out, nil
	}

	// Lite 三槽全部必填：本轮问的那一槽，用户这句话就是答案。
	out.Filled = map[string]string{string(slot): u}
	if slot == cre.SlotScenario {
		out.Scenario = u
	}
	return out, nil
}

// creatorAlerter 告警适配器。
type creatorAlerter struct {
	emit func(level string, message string)
}

func (a creatorAlerter) Warn(ctx context.Context, message string) {
	if a.emit != nil {
		a.emit("warn", message)
	}
}

// ---------- 对外入口 ----------

// CreatorStart 开一次创建会话（**唯一的创建方式的第一步**）。
//
// 这个入口之后只有 `CreatorAnswer` 与 `CreatorCommit`；
// 装配层不暴露任何「提交一份装配描述」的入口——2.4 与 5.18 的红线
func (s *System) CreatorStart(ctx context.Context, req cre.StartRequest) (cre.Session, cre.Question, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.Session{}, cre.Question{}, err
	}
	return svc.Start(ctx, req)
}

// CreatorAnswer 回答一轮，返回下一个提问或一份装配预览。
func (s *System) CreatorAnswer(ctx context.Context, req cre.AnswerRequest) (cre.AnswerResult, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.AnswerResult{}, err
	}
	return svc.Answer(ctx, req)
}

// CreatorCommit 提交创建（**需用户确认**）。
func (s *System) CreatorCommit(ctx context.Context, req cre.CommitRequest) (cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.AgentInstance{}, err
	}
	return svc.Commit(ctx, req)
}

// CreatorTransit 一次生命周期状态转换（承载 4.7 状态机）。
func (s *System) CreatorTransit(ctx context.Context, req cre.TransitRequest) (cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.AgentInstance{}, err
	}
	return svc.Transit(ctx, req)
}

// CreatorAbandon 放弃一次创建会话。
func (s *System) CreatorAbandon(ctx context.Context, req cre.AbandonRequest) (cre.Session, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.Session{}, err
	}
	return svc.Abandon(ctx, req)
}

// CreatorGetSession 取回创建会话。
func (s *System) CreatorGetSession(ctx context.Context, sessionID string) (cre.Session, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.Session{}, err
	}
	return svc.GetSession(ctx, sessionID)
}

// CreatorGetAgent 取回 Agent 实例。
func (s *System) CreatorGetAgent(ctx context.Context, agentID string) (cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.AgentInstance{}, err
	}
	return svc.GetAgent(ctx, agentID)
}

// CreatorListAgents 列出某主体的 Agent 实例。
func (s *System) CreatorListAgents(ctx context.Context, req cre.ListRequest) ([]cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return nil, err
	}
	return svc.ListAgents(ctx, req)
}

// CreatorListAgentsByTenant 列出某租户的 Agent 实例。
//
// 单独一个入口而不是给 `CreatorListAgents` 加一个"可选租户"字段：那个入口的
// 空 `UserID` 已经表示"不过滤"，再往同一个结构里塞第二个可选维度，
// 迟早出现"两个都空"的调用而没人说得清它该列什么。
func (s *System) CreatorListAgentsByTenant(ctx context.Context, req cre.ListTenantRequest) ([]cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return nil, err
	}
	return svc.ListAgentsByTenant(ctx, req)
}

// CreatorSnapshot 生成装配版本快照（4.7 明确由 C14 负责）。
func (s *System) CreatorSnapshot(ctx context.Context, agentID string) (cre.Snapshot, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.Snapshot{}, err
	}
	return svc.Snapshot(ctx, agentID)
}

// CreatorRestore 按快照回滚装配（**不改身份**）。
func (s *System) CreatorRestore(ctx context.Context, ref string, operator string) (cre.AgentInstance, error) {
	svc, err := s.creatorOrErr()
	if err != nil {
		return cre.AgentInstance{}, err
	}
	return svc.Restore(ctx, ref, operator)
}
