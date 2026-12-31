// Package userportal 是 **C33 用户站点**的默认实现。
//
// 实现只编排下游权威组件：C26 管账号与会话，C31 管 Agent，C08 管经验，
// 旧C70 管资产携带，旧C65 管通知偏好，C29 管语言清单。本站自有 Store 不含这些本体。
package userportal

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

var (
	requiredPorts = []string{"accounts", "store", "authz"}
	// creators 是 C14 的对话两入口：缺失只让「答一轮 / 提交」不可用，
	// 开一个会话仍然能开——所以它是功能端口，不是必需端口
	featurePorts = []string{"agents", "creators", "records", "loc", "distiller", "packages", "media"}
	softPorts    = []string{"audit", "transcriber", "tagger", "resolver"}
)

// Service 是 C33 的实现。
type Service struct {
	accounts    contract.Accounts
	authz       contract.Authorizer
	agents      contract.Agents
	records     contract.Records
	loc         contract.Localizer
	transcriber contract.Transcriber
	audit       contract.Auditor
	store       contract.Store
	creators    contract.Creators
	distiller   contract.Distiller
	packages    contract.Packages
	// tagger 专业范围归纳软端口；缺失或失败时降级为关键词抽取，不阻断主链路。
	tagger contract.SpecialtyTagger
	// resolver AI 自动排解决策软端口；缺失时只出草稿，人工确认兜底。
	resolver contract.AutoResolver
	// media 媒体写入口。功能端口：
	// 缺失只让经验录入的媒体上传不可用，文字经验与旧 media_ref 路径照常。
	media contract.MediaStore

	// distillPackage 目标经验包名。
	//
	// 与 deploymentBindings 同一份理由：用户只给领域，目标包是
	// 「<领域>/<这个名字>」。它是部署形态的选择（单机形态为 experience），
	// 由装配层注入；零值 = 交付面萃取整体关闭（录入照常，回执标
	// not_required）——不编一个名字顶替，编出来的包名没人能对账。
	distillPackage string

	// defaultTenant 注册账号挂在哪个租户。
	//
	// 在此之前，租户来自注册请求（`tenant_id` 字段）——那等于让请求自报身份，
	// 与 5.19 口径 1 直接冲突；而单机形态本来只有一个租户，没有"选"这件事。
	// 由装配层注入；零值 = 沿用请求里的值（单测与旧形态），但**非零时请求
	// 自报别的租户会被拒**：配置说了算，不能靠表单改。
	defaultTenant string

	// deploymentBindings 部署形态的装配绑定。
	//
	// 单机形态的模板是 `standard-report@1.0`、模型取本机当前配置的对话模型
	// ——这是**部署事实**，不是 C14 编的默认值。站点把它交给 C14 并在审计里
	// 记来源；零值时 `CommitCreate` 报端口级不可用，不替用户编一套。
	//
	// **是函数而不是值**：模型配置可以热重载，取值型字段
	// 会把创建时的那一份钉在构造那一刻，于是「配置改了、新建的还是老模型」。
	// nil 与「返回空模型」同义：`create.go` 都按缺端口处理。
	deploymentBindings func() rtm.Bindings

	now   func() time.Time
	newID func(prefix string) string
	meter metrics.Registry

	// 关键词降级的存量投影改用大模型重算时的节流表，避免每次列资产都打模型。
	specialtyRetryMu sync.Mutex
	specialtyRetryAt map[string]time.Time
}

// Option 是构造参数。
type Option func(*Service)

func WithAccounts(v contract.Accounts) Option       { return func(s *Service) { s.accounts = v } }
func WithAuthorizer(v contract.Authorizer) Option   { return func(s *Service) { s.authz = v } }
func WithAgents(v contract.Agents) Option           { return func(s *Service) { s.agents = v } }
func WithRecords(v contract.Records) Option         { return func(s *Service) { s.records = v } }
func WithLocalizer(v contract.Localizer) Option     { return func(s *Service) { s.loc = v } }
func WithTranscriber(v contract.Transcriber) Option { return func(s *Service) { s.transcriber = v } }

func WithAuditor(v contract.Auditor) Option     { return func(s *Service) { s.audit = v } }
func WithStore(v contract.Store) Option         { return func(s *Service) { s.store = v } }
func WithCreators(v contract.Creators) Option   { return func(s *Service) { s.creators = v } }
func WithDistiller(v contract.Distiller) Option { return func(s *Service) { s.distiller = v } }
func WithPackages(v contract.Packages) Option   { return func(s *Service) { s.packages = v } }
func WithSpecialtyTagger(v contract.SpecialtyTagger) Option {
	return func(s *Service) { s.tagger = v }
}
func WithAutoResolver(v contract.AutoResolver) Option {
	return func(s *Service) { s.resolver = v }
}

// WithMediaStore 装配媒体写入口。缺失只让经验录入的
// 媒体上传不可用；不带旧 media_ref 的既有路径不受影响。
func WithMediaStore(v contract.MediaStore) Option { return func(s *Service) { s.media = v } }

func WithDistillPackage(v string) Option { return func(s *Service) { s.distillPackage = v } }

// WithDefaultTenant 注册账号挂在哪个租户：部署事实，不由请求自报。
func WithDefaultTenant(v string) Option { return func(s *Service) { s.defaultTenant = v } }

// WithDeploymentBindings 注入「当前该用哪一份装配绑定」的取法。
//
// 收函数而不是值：部署形态的模型在运行期可热重载，值型注入等于在构造那一刻
// 拍一张照片。
func WithDeploymentBindings(v func() rtm.Bindings) Option {
	return func(s *Service) { s.deploymentBindings = v }
}
func WithClock(v func() time.Time) Option     { return func(s *Service) { s.now = v } }
func WithIDFunc(v func(string) string) Option { return func(s *Service) { s.newID = v } }
func WithMetrics(v metrics.Registry) Option   { return func(s *Service) { s.meter = v } }

// New 构造服务。功能端口缺失只使对应入口不可用，并在健康报告中逐项点名。
func New(opts ...Option) *Service {
	s := &Service{
		now:              func() time.Time { return time.Now().UTC() },
		newID:            func(prefix string) string { return prefix + "-" + ids.NewV7().String() },
		meter:            metrics.NewMem(),
		specialtyRetryAt: map[string]time.Time{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var _ contract.Service = (*Service)(nil)

// Health 必需端口缺失为 Down，功能与软端口缺失为 Degraded。
// packages 单独如实标 Degraded：这是 C11 当前能力边界，不是一份空资产清单。
func (s *Service) Health() health.Report {
	checks := make([]health.Check, 0, len(requiredPorts)+len(featurePorts)+len(softPorts)+1)
	for _, name := range requiredPorts {
		checks = append(checks, s.portCheck(name, health.Down))
	}
	for _, name := range featurePorts {
		checks = append(checks, s.portCheck(name, health.Degraded))
	}
	for _, name := range softPorts {
		checks = append(checks, s.portCheck(name, health.Degraded))
	}
	checks = append(checks, health.Check{
		Name: "packages", Status: health.Degraded, Detail: contract.PackagesUnavailableReason,
		// C11 当前的能力边界，不是故障：站点上「资产包」这一栏本来就没有。
		Kind: health.KindCapability,
	})
	return health.Aggregate(contract.Component, checks...)
}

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
	case "accounts":
		return s.accounts != nil
	case "store":
		return s.store != nil
	case "authz":
		return s.authz != nil
	case "agents":
		return s.agents != nil
	case "creators":
		return s.creators != nil
	case "records":
		return s.records != nil
	case "loc":
		return s.loc != nil
	case "audit":
		return s.audit != nil
	case "transcriber":
		return s.transcriber != nil
	case "distiller":
		return s.distiller != nil
	case "packages":
		return s.packages != nil
	case "media":
		return s.media != nil
	case "tagger":
		return s.tagger != nil
	case "resolver":
		return s.resolver != nil
	}
	return false
}

func missing(name string) error {
	return contract.ErrPortUnavailable.Clone().WithDetail("port", name)
}

func unavailable(name string) error {
	return contract.ErrDependencyUnavailable.Clone().WithDetail("port", name)
}

// downstream 翻译跨组件错误的安全类别；业务判据错误保留原码与详情。
// 特别是 C31 的「不可见即 404」不能在这里被改成 403，否则会变成资产存在性探针。
//
// **码由这里定，原因必须跟着走**：此前 503 只带 port，
// 下游的 code / message 与它自己填的 detail 全丢——于是「C31 少装了哪个
// 必填端口」这种一句话能说清的事，要在两个进程的日志之间猜。
// 反过来把下游 code 直接当对外码也不行：那会把「不可见即 404」改成 403，
// 变成资产存在性探针。所以这里只做检索性翻译，诊断信息进 details：
//
//	port 哪个下游（面向运维的分组）
//	downstream_code 下游原码
//	downstream_port 下游自己点的端口/字段名（如 creators / instances / store）
//	why 下游给人的说明
func downstream(port string, err error) error {
	if err == nil {
		return nil
	}
	e, ok := perrors.As(err)
	if !ok {
		return err
	}
	why := e.Message
	if why == "" {
		why = e.Error()
	}
	carry := func(base *perrors.Error) error {
		out := base.Clone().
			WithDetail("port", port).
			WithDetail("downstream_code", string(e.Code))
		if why != "" {
			out = out.WithDetail("why", why)
		}
		if v, ok := e.Details["port"]; ok {
			out = out.WithDetail("downstream_port", v)
		}
		return out
	}
	switch e.Code.Category() {
	case perrors.Forbidden:
		return carry(contract.ErrDenied)
	case perrors.Unauthenticated:
		return carry(contract.ErrBadCredential)
	case perrors.NotFound:
		return carry(contract.ErrNotFound)
	case perrors.Unavailable:
		return carry(contract.ErrDependencyUnavailable)
	}
	return err
}

// principal 校验会话并返回唯一可信的主体与租户。
// 认证失败与依赖故障分开：前者是 401，后者是 503；二者都不得回退到请求自报主体。
func (s *Service) principal(ctx context.Context, token string) (iam.Session, error) {
	if s.accounts == nil {
		return iam.Session{}, missing("accounts")
	}
	sess, err := s.accounts.ValidateSession(ctx, token)
	if err != nil {
		if e, ok := perrors.As(err); ok && e.Code.Category() == perrors.Unauthenticated {
			return iam.Session{}, contract.ErrBadCredential.Clone().WithDetail("why", "会话无效、过期或已注销")
		}
		return iam.Session{}, unavailable("accounts")
	}
	if strings.TrimSpace(sess.Subject) == "" || strings.TrimSpace(sess.TenantID) == "" {
		return iam.Session{}, contract.ErrBadCredential.Clone().WithDetail("why", "会话缺少主体或租户")
	}
	return sess, nil
}

// authorize 只用于本站直接处理的资源。C31 / 旧C70 的内部授权仍由各自组件执行。
func (s *Service) authorize(ctx context.Context, sess iam.Session, action iam.Action, resource string) error {
	if s.authz == nil {
		return missing("authz")
	}
	d, err := s.authz.Authorize(ctx, iam.AuthorizeRequest{
		Subject: sess.Subject, Action: action, Resource: resource,
		Ctx: iam.AuthzCtx{TenantID: sess.TenantID},
	})
	if err != nil || !d.Allowed {
		s.meter.Counter(contract.MetricDeniedTotal).Inc()
		return contract.ErrDenied.Clone().WithDetail("resource", resource).
			WithDetail("action", string(action))
	}
	return nil
}

// claim 原子占用幂等键。replay=true 时既有记录一定已完成；
// pending 的重投返回可重试 503，不会被当成成功，也不会再次穿透下游。
func (s *Service) claim(ctx context.Context, sess iam.Session, op, key, fingerprint string) (contract.IdempotencyRecord, bool, error) {
	if s.store == nil {
		return contract.IdempotencyRecord{}, false, missing("store")
	}
	rec, claimed, err := s.store.ClaimIdempotency(ctx, contract.IdempotencyRecord{
		TenantID: sess.TenantID, UserID: sess.Subject, Op: op, Key: strings.TrimSpace(key),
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

// emit 审计是软端口；C21 自身负责持久化与降级。详情只放非敏感的动作维度。
func (s *Service) emit(ctx context.Context, sess iam.Session, op, object string, result auditcontract.Result, details map[string]any) {
	if s.audit == nil {
		return
	}
	if details == nil {
		details = map[string]any{}
	}
	details["op"] = op
	_ = s.audit.Emit(ctx, auditcontract.Event{
		ID: s.newID("audit"), Ts: s.now(), Actor: sess.Subject, Action: auditcontract.ActionUserPortal,
		Object: object, Result: result, TraceID: "", TenantID: sess.TenantID, Details: details,
	})
}

func sessionView(v iam.Session) contract.Session {
	return contract.Session{
		Subject: v.Subject, TenantID: v.TenantID, Roles: append([]string(nil), v.Roles...),
		ExpiresAt: v.ExpiresAt, Token: v.Token,
	}
}
