// Package adminconsole 是 **C32 管理控制台**的默认实现。
//
// 实现只编排下游权威组件：C26 管会话与授权，C27 管租户与成员，C31 管 Agent，
// 旧C38 管配置通道，旧C70 管导入导出，C21 管审计检索与留痕，6.8 指标源管态势。
// 本站自有 Store 只有幂等记录与确认令牌两样事实，不复制任何本体。
package adminconsole

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

var (
	requiredPorts = []string{"sessions", "store", "authz"}
	featurePorts  = []string{"tenants", "agents", "config", "params", "metrics", "auditsearch", "storage"}
	softPorts     = []string{"audit", "loc"}
)

// Service 是 C32 的实现。
type Service struct {
	sessions        contract.Sessions
	authz           contract.Authorizer
	tenants         contract.Tenants
	roles           contract.RoleBindings
	agents          contract.Agents
	config          contract.ConfigChannel
	params          contract.ParamCatalogSource
	metricsSrc      contract.MetricsSource
	auditSearch     contract.AuditSearch
	loc             contract.Localizer
	audit           contract.Auditor
	store           contract.Store
	storage         contract.StorageProvisioner
	runtimeServices contract.RuntimeServices

	now      func() time.Time
	newID    func(prefix string) string
	newToken func() (string, error)
	meter    metrics.Registry
}

// Option 是构造参数。
type Option func(*Service)

func WithSessions(v contract.Sessions) Option     { return func(s *Service) { s.sessions = v } }
func WithAuthorizer(v contract.Authorizer) Option { return func(s *Service) { s.authz = v } }
func WithTenants(v contract.Tenants) Option       { return func(s *Service) { s.tenants = v } }
func WithRoleBindings(v contract.RoleBindings) Option {
	return func(s *Service) { s.roles = v }
}
func WithAgents(v contract.Agents) Option { return func(s *Service) { s.agents = v } }

func WithConfigChannel(v contract.ConfigChannel) Option {
	return func(s *Service) { s.config = v }
}
func WithParamCatalog(v contract.ParamCatalogSource) Option {
	return func(s *Service) { s.params = v }
}
func WithMetricsSource(v contract.MetricsSource) Option {
	return func(s *Service) { s.metricsSrc = v }
}
func WithAuditSearch(v contract.AuditSearch) Option { return func(s *Service) { s.auditSearch = v } }
func WithLocalizer(v contract.Localizer) Option     { return func(s *Service) { s.loc = v } }
func WithAuditor(v contract.Auditor) Option         { return func(s *Service) { s.audit = v } }
func WithStore(v contract.Store) Option             { return func(s *Service) { s.store = v } }
func WithStorageProvisioner(v contract.StorageProvisioner) Option {
	return func(s *Service) { s.storage = v }
}
func WithRuntimeServices(v contract.RuntimeServices) Option {
	return func(s *Service) { s.runtimeServices = v }
}
func WithClock(v func() time.Time) Option           { return func(s *Service) { s.now = v } }
func WithIDFunc(v func(string) string) Option       { return func(s *Service) { s.newID = v } }
func WithTokenFunc(v func() (string, error)) Option { return func(s *Service) { s.newToken = v } }
func WithMetrics(v metrics.Registry) Option         { return func(s *Service) { s.meter = v } }

// New 构造服务。功能端口缺失只使对应入口不可用，并在健康报告中逐项点名。
func New(opts ...Option) *Service {
	s := &Service{
		now:   func() time.Time { return time.Now().UTC() },
		newID: func(prefix string) string { return prefix + "-" + ids.NewV7().String() },
		newToken: func() (string, error) {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				return "", err
			}
			return hex.EncodeToString(buf), nil
		},
		meter: metrics.NewMem(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var _ contract.Service = (*Service)(nil)

// Health 必需端口缺失为 Down，功能与软端口缺失为 Degraded。
func (s *Service) Health() health.Report {
	checks := make([]health.Check, 0, len(requiredPorts)+len(featurePorts)+len(softPorts))
	for _, name := range requiredPorts {
		checks = append(checks, s.portCheck(name, health.Down))
	}
	for _, name := range featurePorts {
		checks = append(checks, s.portCheck(name, health.Degraded))
	}
	for _, name := range softPorts {
		checks = append(checks, s.portCheck(name, health.Degraded))
	}
	return health.Aggregate(contract.Component, checks...)
}

// portCheck 检查一个端口是否已装配。
//
// 缺功能/软端口（missing = Degraded）标为**能力边界**：站点少一个可选能力
// 是形态问题，不是坏了；缺必需端口（Down）是故障，零值即故障。
func (s *Service) portCheck(name string, missing health.Status) health.Check {
	if s.hasPort(name) {
		return health.Check{Name: name, Status: health.Healthy}
	}
	c := health.Check{Name: name, Status: missing, Detail: "未装配"}
	if missing == health.Degraded {
		c.Kind = health.KindCapability
		c.Detail = "未装配（本形态没接这个端口，对应能力不可用）"
	}
	return c
}

func (s *Service) hasPort(name string) bool {
	switch name {
	case "sessions":
		return s.sessions != nil
	case "store":
		return s.store != nil
	case "authz":
		return s.authz != nil
	case "tenants":
		return s.tenants != nil
	case "agents":
		return s.agents != nil
	case "config":
		return s.config != nil
	case "params":
		return s.params != nil
	case "metrics":
		return s.metricsSrc != nil
	case "auditsearch":
		return s.auditSearch != nil
	case "storage":
		return s.storage != nil
	case "audit":
		return s.audit != nil
	case "loc":
		return s.loc != nil
	}
	return false
}

func missing(name string) error {
	return contract.ErrPortUnavailable.Clone().WithDetail("port", name)
}

// unavailable 返回具体类型（而非 error）：调用方多在「端口缺失」处直接
// 返回它，另一些点（downstream）要在其上补 why 细节——返回 *perrors.Error
// 两边都成立，具体类型满足 error 接口不受影响。
func unavailable(name string) *perrors.Error {
	return contract.ErrDependencyUnavailable.Clone().WithDetail("port", name)
}

// downstream 翻译跨组件错误的安全类别；业务判据错误保留原码与详情。
// 特别是 C31 的「不可见即 404」在控制台仍是 404，
// 不翻成 403，否则控制台会变成资产存在性探针。
//
// 类别翻译不等于原因可以丢：换码只解决「控制台
// 不泄露组件内部错误面」，**为什么失败**必须以 `why` 细节带回来——
// 存储切换失败时只给一句「port=storage 不可用」，排查的人只能去翻
// 整机日志；带上下游原文后一眼可判（连不上 / 未迁移 / 权限）。
// 非 AEI 错误按既有口径原样透传（见 5.19 契约 downstream 注记）。
func downstream(port string, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := perrors.As(err); ok {
		why := e.Message
		switch e.Code.Category() {
		case perrors.Forbidden:
			return contract.ErrDenied.Clone().WithDetail("port", port).WithDetail("why", why)
		case perrors.Unauthenticated:
			return contract.ErrBadCredential.Clone().WithDetail("port", port).WithDetail("why", why)
		case perrors.NotFound:
			return contract.ErrTargetNotFound.Clone().WithDetail("port", port).WithDetail("why", why)
		case perrors.Unavailable:
			return unavailable(port).WithDetail("why", why)
		}
	}
	return err
}

// principal 校验会话并返回唯一可信的主体与租户。
// 认证失败与依赖故障严格分开：前者是 401，后者是 503；
// 二者都不得回退到请求里的自报字段。
func (s *Service) principal(ctx context.Context, token string) (iam.Session, error) {
	if s.sessions == nil {
		return iam.Session{}, missing("sessions")
	}
	sess, err := s.sessions.ValidateSession(ctx, token)
	if err != nil {
		if e, ok := perrors.As(err); ok && e.Code.Category() == perrors.Unauthenticated {
			return iam.Session{}, contract.ErrBadCredential.Clone().WithDetail("why", "会话无效、过期或已注销")
		}
		return iam.Session{}, unavailable("sessions")
	}
	if strings.TrimSpace(sess.Subject) == "" || strings.TrimSpace(sess.TenantID) == "" {
		return iam.Session{}, contract.ErrBadCredential.Clone().WithDetail("why", "会话缺少主体或租户")
	}
	return sess, nil
}

// adminGate 管理员角色门槛：只回答「能不能进控制台」。
// 动作级权限仍逐次问 C26（authorize），两者缺一不放行。
func (s *Service) adminGate(ctx context.Context, sess iam.Session) error {
	for _, r := range sess.Roles {
		if contract.IsAdminRole(r) {
			return nil
		}
	}
	s.meter.Counter(contract.MetricDeniedTotal).Inc()
	s.emit(ctx, sess, "denied", "admin:console", auditcontract.ResultDenied, map[string]any{
		"why": "非管理员角色",
	})
	return contract.ErrDenied.Clone().WithDetail("why", "需要管理员角色")
}

// authorize 动作级权限，唯一判定点是 C26。
//
// 授权结论为「不允许」是 ADC-403-001；授权服务本身故障是 ADC-503-011——
// 两者不可混报：把 C26 宕机报成「没权限」，管理员会去改角色配置，
// 而真正该做的是把 C26 修起来（与 旧C38 的 CVR-503-005 同理）。
// 无论哪一种，结果都是拒绝：判定失败即拒绝，绝不 fail-open。
func (s *Service) authorize(ctx context.Context, sess iam.Session, action iam.Action, resource string) error {
	if s.authz == nil {
		return missing("authz")
	}
	d, err := s.authz.Authorize(ctx, iam.AuthorizeRequest{
		Subject: sess.Subject, Action: action, Resource: resource,
		Ctx: iam.AuthzCtx{TenantID: sess.TenantID},
	})
	if err != nil {
		// C26 的「拒绝」以 Forbidden 类错误返回——那是判定结论，不是服务故障；
		// 其余错误才是 authz 自身不可用（503）。两者都拒绝，但报错的方向不同。
		if e, ok := perrors.As(err); ok && e.Code.Category() == perrors.Forbidden {
			return s.deny(ctx, sess, resource, action, "动作级授权未通过")
		}
		return unavailable("authz")
	}
	if !d.Allowed {
		return s.deny(ctx, sess, resource, action, "动作级授权未通过")
	}
	return nil
}

func (s *Service) deny(ctx context.Context, sess iam.Session, resource string, action iam.Action, why string) error {
	s.meter.Counter(contract.MetricDeniedTotal).Inc()
	s.emit(ctx, sess, "denied", resource, auditcontract.ResultDenied, map[string]any{
		"why": why,
	})
	return contract.ErrDenied.Clone().WithDetail("resource", resource).
		WithDetail("action", string(action))
}

// claim 原子占用幂等键。replay=true 时既有记录一定已完成；
// pending 的重投返回可重试 503，不会被当成成功，也不会再次穿透下游。
func (s *Service) claim(ctx context.Context, sess iam.Session, op, key, fingerprint string) (contract.IdempotencyRecord, bool, error) {
	if s.store == nil {
		return contract.IdempotencyRecord{}, false, missing("store")
	}
	rec, claimed, err := s.store.ClaimIdempotency(ctx, contract.IdempotencyRecord{
		TenantID: sess.TenantID, Subject: sess.Subject, Op: op, Key: strings.TrimSpace(key),
		Fingerprint: fingerprint, CreatedAt: s.now(),
	})
	if err != nil {
		return contract.IdempotencyRecord{}, false, err
	}
	if claimed {
		return rec, false, nil
	}
	if !rec.Done {
		return contract.IdempotencyRecord{}, false, contract.ErrDependencyUnavailable.Clone().
			WithDetail("why", "同一提交仍在执行或等待对账，请稍后查询").
			WithDetail("op", op)
	}
	return rec, true, nil
}

func (s *Service) complete(ctx context.Context, sess iam.Session, op, key, refID string) error {
	if err := s.store.CompleteIdempotency(ctx, sess.TenantID, sess.Subject, op, strings.TrimSpace(key), refID); err != nil {
		return unavailable("store")
	}
	return nil
}

func (s *Service) release(ctx context.Context, sess iam.Session, op, key string) {
	_ = s.store.ReleaseIdempotency(ctx, sess.TenantID, sess.Subject, op, strings.TrimSpace(key))
}

// consumeConfirm 原子核销确认令牌。
//
// 四种失败同码不同因：不存在、已过期、已使用（由 Store 原子保证拿不到）、
// 绑定不匹配（动作 / 目标 / 参数指纹 / 主体任一不符）。
// 不匹配的令牌即作废——一枚绑错对象的令牌没有「留给下次用」的合法场景。
func (s *Service) consumeConfirm(ctx context.Context, sess iam.Session, req contract.ActRequest) error {
	if s.store == nil {
		return missing("store")
	}
	hash := contract.Fingerprint(strings.TrimSpace(req.ConfirmToken))
	rec, ok, err := s.store.ConsumeConfirmToken(ctx, hash)
	if err != nil {
		return unavailable("store")
	}
	if !ok {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌不存在或已使用")
	}
	if !rec.ExpiresAt.After(s.now()) {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌已过期")
	}
	if rec.Action != req.Action || rec.Target != strings.TrimSpace(req.Target) ||
		rec.Fingerprint != contract.ParamsFingerprint(req.Params) || rec.Subject != sess.Subject {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌与动作、目标或参数不匹配")
	}
	return nil
}

// emit 审计是软端口；C21 自身负责持久化与降级。
// 详情只放非敏感的动作维度：op、action、path；令牌与参数值绝不进审计。
func (s *Service) emit(ctx context.Context, sess iam.Session, op, object string, result auditcontract.Result, details map[string]any) {
	if s.audit == nil {
		return
	}
	if details == nil {
		details = map[string]any{}
	}
	details["op"] = op
	_ = s.audit.Emit(ctx, auditcontract.Event{
		ID: s.newID("audit"), Ts: s.now(), Actor: sess.Subject, Action: auditcontract.ActionAdminConsole,
		Object: object, Result: result, TenantID: sess.TenantID, Details: details,
	})
}

// targetID 解析 tenant:<id> / agent:<id> 一类目标，前缀不符即门口拒绝。
func targetID(target, prefix string) (string, error) {
	t := strings.TrimSpace(target)
	if !strings.HasPrefix(t, prefix+":") {
		return "", contract.ErrBadRequest.Clone().WithDetail("field", "target").
			WithDetail("why", "目标必须是 "+prefix+":<标识> 形式")
	}
	id := strings.TrimSpace(strings.TrimPrefix(t, prefix+":"))
	if id == "" {
		return "", contract.ErrBadRequest.Clone().WithDetail("field", "target").WithDetail("why", "目标标识为空")
	}
	return id, nil
}
