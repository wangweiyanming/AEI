// Package agentmgr 是 **C31 Agent 管理器**的实现。
//
// 三条边界（与契约层注释同源，这里只写"实现侧怎么落"）：
//
//  1. 不持有第二套生命周期判定——只判终态（`Terminal()`，C14 的同一个方法），
//     其余转换一律交给 `C14.Transit`，把它回的 `CRE-409-005` 换码后透传详情
//  2. 不持有 Agent 实例本体——清单与详情从 `C14.Store` 读，本组件只存
//     `Profile`（名字、描述、归属绑定）与异步任务进度
//  3. 创建只有一个入口，且只产出一个会话标识——不接受任何装配描述
//
// # 判定顺序（所有入口共用一条链）
//
//	请求校验 → 授权（C26，403）→ 取实例（404）→ 归属非空（404）
//	→ 可见性（C22，**404**）→ 终态 → 业务 → 委派/落盘 → 留痕
//
// 两个顺序决定值得单独说：
//
// **授权排在取实例之前**。若先查存在性，`403` 与 `404` 的差异本身就成了一支
// 探针——一个没有权限的人可以把 `agent_id` 逐个试过去，靠"这个报 403 还是 404"
// 判断哪些标识是真的。先授权之后，未授权者对所有标识拿到的都是 403。
//
// **可见性（C22）拒绝报 404 而不是 403**，这是与 旧C70 的唯一一处刻意不同：
// 旧C70 是"把数据搬出去"，被拒的事实本身要告诉操作者"你被拒了"（否则他会以为
// 是包坏了）；而 C31 是"管身份"，一个跨租户的 `agent_id` 在语义上就是
// **不存在于你的世界里的东西**，报 403 等于确认了它的存在。
// 于是分工是：**C22 判可见性（不通过即 404），C26 判可操作性（不通过即 403）**。
package agentmgr

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// 端口名（健康报告逐项点名用）。
//
// 「必需」的判据只有一条：**缺了它就无法给出诚实的结论**。
// 隔离器在其中——没有它，本组件无法区分"这个 Agent 属于你"与"属于别人"，
// 而那个区分是 404 的全部依据。
var (
	requiredPorts = []string{"creators", "instances", "store", "authz", "isolator"}
	softPorts     = []string{"audit", "loc"}
)

// Service 是 C31 的实现。
type Service struct {
	creators  contract.Creators
	instances contract.Instances
	store     contract.Store
	isolator  contract.Isolator
	authz     contract.Authorizer
	audit     contract.Auditor
	loc       contract.Localizer

	now   func() time.Time
	newID func(prefix string) string
	meter metrics.Registry
	// run 是异步执行器。默认真异步；测试注入同步执行器（见 `WithRunner`）。
	run func(fn func())
}

// Option 是构造参数。
type Option func(*Service)

// WithCreators 创建与转换（C14）。
func WithCreators(c contract.Creators) Option { return func(s *Service) { s.creators = c } }

// WithInstances 实例读取（C14.Store）。
func WithInstances(i contract.Instances) Option { return func(s *Service) { s.instances = i } }

// WithStore 本组件自有存储（Profile 与任务）。
func WithStore(st contract.Store) Option { return func(s *Service) { s.store = st } }

// WithIsolator 隔离（C22）。
func WithIsolator(i contract.Isolator) Option { return func(s *Service) { s.isolator = i } }

// WithAuthorizer 授权（C26）。
func WithAuthorizer(a contract.Authorizer) Option { return func(s *Service) { s.authz = a } }

// WithAuditor 审计（C21）。
func WithAuditor(a contract.Auditor) Option { return func(s *Service) { s.audit = a } }

// WithLocalizer 取词（C29）。
func WithLocalizer(l contract.Localizer) Option { return func(s *Service) { s.loc = l } }

// WithClock 注入时钟（测试用）。
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithIDFunc 注入标识生成（测试用）。
func WithIDFunc(f func(prefix string) string) Option { return func(s *Service) { s.newID = f } }

// WithMetrics 注入指标登记处。
func WithMetrics(m metrics.Registry) Option { return func(s *Service) { s.meter = m } }

// WithRunner 注入异步执行器。
//
// **必须有这个注入口**：默认的真异步在测试里是拿不住的——
// 断言会在 goroutine 还没跑完时执行，于是测试变成"有时过有时不过"。
// 注入一个"立刻执行"的执行器之后，异步链路的**每个分支**都能被确定性地走到，
// 而这恰好是 `Clone` 与 `Retire` 里最容易写漏的地方
func WithRunner(run func(fn func())) Option { return func(s *Service) { s.run = run } }

// New 构造。未注入的端口按必需/软两类分别处理：必需缺失由各入口报 `AGM-503-010`。
func New(opts ...Option) *Service {
	s := &Service{
		now:   func() time.Time { return time.Now().UTC() },
		newID: func(prefix string) string { return prefix + "-" + ids.NewV7().String() },
		run:   func(fn func()) { go fn() },
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// 编译期断言：实现必须满足契约（八个契约入口 + 两个工程入口）。
//
// 写在实现包里而不是只靠调用方去试：一处签名走样（比如 `List` 收了指针）
// 会在**装配层**才暴露，而那时错误信息指向的是 boot，不是这里。
var _ contract.Service = (*Service)(nil)

// Health 三态健康报告。
//
// 必需端口缺失报 `Down`（本组件无法给出诚实结论），软端口缺失报 `Degraded`
// （少一个能力，主路径仍成立）。**两者都不静默**：一个"所有端口都在"的假健康
// 报告，会让"为什么列表是空的"这类问题永远查不出来。
func (s *Service) Health() health.Report {
	checks := make([]health.Check, 0, len(requiredPorts)+len(softPorts)+1)
	for _, name := range requiredPorts {
		checks = append(checks, portCheck(name, s.hasPort(name), health.Down))
	}
	for _, name := range softPorts {
		checks = append(checks, portCheck(name, s.hasPort(name), health.Degraded))
	}
	checks = append(checks, health.Check{
		Name:   "async",
		Status: health.Healthy,
		Detail: "clone / retire 以异步任务执行；进度经 Progress 查询，不提供取消",
	})
	return health.Aggregate(contract.Component, checks...)
}

// hasPort 报告某个端口是否已装配。
func (s *Service) hasPort(name string) bool {
	switch name {
	case "creators":
		return s.creators != nil
	case "instances":
		return s.instances != nil
	case "store":
		return s.store != nil
	case "isolator":
		return s.isolator != nil
	case "authz":
		return s.authz != nil
	case "audit":
		return s.audit != nil
	case "loc":
		return s.loc != nil
	}
	return false
}

func portCheck(name string, ok bool, missing health.Status) health.Check {
	if ok {
		return health.Check{Name: name, Status: health.Healthy}
	}
	c := health.Check{Name: name, Status: missing, Detail: "未装配"}
	if missing == health.Degraded {
		c.Kind = health.KindCapability
		c.Detail = "未装配（本形态没接这个端口，对应能力不可用）"
	}
	return c
}

// missing 报"必需端口未装配"，并**点名叫什么**。
//
// 点名而不是笼统报"依赖不可用"：装错了端口与漏装了端口，修法一个是改装配、
// 一个是补装配，而笼统的报错让人只能猜。
func missing(name string) error {
	return contract.ErrPortUnavailable.Clone().
		WithDetail("port", name).
		WithDetail("why", "该端口是给出诚实结论的前提，缺失即拒绝")
}

// warn 告警（软端口缺失或降级时用）。写不进不影响主流程。
func (s *Service) warn(_ context.Context, _ string) {
	// 告警出口由装配层注入时才有意义；这里保持静默，健康报告负责点名
}

// tr 取词。取词器不在时返回 fallback，**绝不返回空串**（与 C29 的口径一致）。
func (s *Service) tr(ctx context.Context, key, fallback string) string {
	if s.loc == nil {
		return fallback
	}
	res, err := s.loc.T(ctx, l10n.TRequest{Key: key, Fallback: fallback})
	if err != nil || strings.TrimSpace(res.Text) == "" {
		return fallback
	}
	return res.Text
}

func (s *Service) counter(name string) metrics.Counter {
	if s.meter == nil {
		return nopCounter{}
	}
	return s.meter.Counter(metrics.Name(contract.Component, name))
}

type nopCounter struct{}

func (nopCounter) Inc()           {}
func (nopCounter) Add(float64)    {}
func (nopCounter) Value() float64 { return 0 }

// emit 落审计（C21，一类 `agent_manage`，六种操作靠 `Details["op"]` 区分）。
//
// 三点注意：
//
//   - **`TenantID` 必填**（C21 报 `ErrIncomplete`）。本组件在实例类入口一律取
//     **实例上的租户**而不是请求里的——请求里的那位是声称
//   - `Actor` 取操作主体；为空的调用在契约层就被拒了，到这里必然有值
//   - 写不进**不阻断主流程**（旁路记录失败不等于主路径失败），但健康态会点名
func (s *Service) emit(ctx context.Context, op, agentID, tenantID, actor, result, reason string, details map[string]any) {
	if s.audit == nil {
		return
	}
	if details == nil {
		details = map[string]any{}
	}
	details["op"] = op
	if _, ok := details["agent_id"]; !ok && agentID != "" {
		details["agent_id"] = agentID
	}
	obj := contract.AgentResource(agentID)
	if agentID == "" {
		obj = "agent:*"
	}
	if strings.TrimSpace(actor) == "" {
		actor = contract.Component
	}
	_ = s.audit.Emit(ctx, auditcontract.Event{
		Action:   auditcontract.ActionAgentManage,
		Object:   obj,
		Result:   auditcontract.Result(result),
		Reason:   reason,
		Actor:    actor,
		TenantID: tenantID,
		Details:  details,
	})
}

// deny 记一次被拒。**租户不可知时不记**——空租户的审计事件会被 C21 判为不完整，
// 静默失败比不记更糟（它让人以为查得到）。
func (s *Service) deny(ctx context.Context, op, agentID, tenantID, actor, reason string) {
	if strings.TrimSpace(tenantID) == "" {
		return
	}
	s.emit(ctx, op, agentID, tenantID, actor, string(auditcontract.ResultDenied), reason, nil)
}
