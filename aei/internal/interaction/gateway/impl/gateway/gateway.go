// Package gateway 是 **C16 开放接口网关**的默认实现。
//
// 定位：**只做「谁能调、调了几次、结果送到哪儿」**。
// 本组件不生成任何答案——执行由 C17 承担，配置判定在 旧C37 / 旧C38，
// 契约里没有 C01 的位置。没有生成能力就没有什么可以伪造，
// 这与 C15 那条「不持有任何生成答案的端口」是同一个道理。
//
// 另一条同等重要的边界：**本组件不是创建入口**。Agent 只能由对话式创建
// （C14）产生；网关上任何带创建形状的请求一律 `OAG-403-002`，
// 且这条判定**排在所有业务判定之前**。
package gateway

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/interaction/gateway/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
)

// Service 开放接口网关服务。
type Service struct {
	mu    sync.Mutex
	store contract.Store

	// executor 执行引擎（C17）：调用、查轨迹、中止都由它承担。
	executor contract.Executor
	// streamer 流式通道（开发态留空，如实报告不支持）。
	streamer contract.Streamer
	// dispatcher 回调投递出口。
	dispatcher contract.Dispatcher
	// authorizer 授权（C26）。
	authorizer contract.Authorizer
	// isolator 实例与租户隔离（C22）。
	isolator contract.Isolator
	// agents Agent 台账（C14）：判目标存不存在。
	agents contract.Agents
	// quota 配额计数（C24）。
	quota contract.Quota
	// secrets 凭据解析（C20）。
	secrets contract.Secrets
	// localizer 取词（C29）。
	localizer contract.Localizer
	// auditor 审计（C21）。
	auditor contract.Auditor

	alert contract.Alerter
	reg   metrics.Registry

	lastErr string

	nowF func() time.Time
	idF  func() string
}

// Option 装配选项。
type Option func(*Service)

// WithStore 注入台账存储。
func WithStore(v contract.Store) Option { return func(s *Service) { s.store = v } }

// WithExecutor 注入执行引擎（C17）。
func WithExecutor(v contract.Executor) Option { return func(s *Service) { s.executor = v } }

// WithStreamer 注入流式通道。
func WithStreamer(v contract.Streamer) Option { return func(s *Service) { s.streamer = v } }

// WithDispatcher 注入回调投递出口。
func WithDispatcher(v contract.Dispatcher) Option { return func(s *Service) { s.dispatcher = v } }

// WithAuthorizer 注入授权服务（C26）。
func WithAuthorizer(v contract.Authorizer) Option { return func(s *Service) { s.authorizer = v } }

// WithIsolator 注入隔离器（C22）。
func WithIsolator(v contract.Isolator) Option { return func(s *Service) { s.isolator = v } }

// WithAgents 注入 Agent 台账（C14）。
func WithAgents(v contract.Agents) Option { return func(s *Service) { s.agents = v } }

// WithQuota 注入配额计数（C24）。
func WithQuota(v contract.Quota) Option { return func(s *Service) { s.quota = v } }

// WithSecrets 注入凭据解析（C20）。
func WithSecrets(v contract.Secrets) Option { return func(s *Service) { s.secrets = v } }

// WithLocalizer 注入取词服务（C29）。
func WithLocalizer(v contract.Localizer) Option { return func(s *Service) { s.localizer = v } }

// WithAuditor 注入审计（C21）。
func WithAuditor(v contract.Auditor) Option { return func(s *Service) { s.auditor = v } }

// WithAlerter 注入告警通道。
func WithAlerter(v contract.Alerter) Option { return func(s *Service) { s.alert = v } }

// WithMetrics 注入指标注册中心。
func WithMetrics(v metrics.Registry) Option { return func(s *Service) { s.reg = v } }

// WithNow 注入时间源（**测试与契约套件用**）。
func WithNow(v func() time.Time) Option { return func(s *Service) { s.nowF = v } }

// WithID 注入标识生成器（**测试与契约套件用**）。
func WithID(v func() string) Option { return func(s *Service) { s.idF = v } }

// New 建立服务。
func New(opts ...Option) *Service {
	s := &Service{
		reg:  metrics.NewMem(),
		nowF: time.Now,
		idF:  func() string { return ids.NewV7().String() },
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ---------- 时间源、指标、告警与取词 ----------

func (s *Service) now() time.Time {
	if s.nowF == nil {
		return time.Now()
	}
	return s.nowF()
}

func (s *Service) count(name string) {
	if s.reg == nil {
		return
	}
	s.reg.Counter(name).Inc()
}

func (s *Service) observe(name string, ms float64) {
	if s.reg == nil {
		return
	}
	s.reg.Histogram(name).Observe(ms)
}

func (s *Service) warn(ctx context.Context, msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	if s.alert != nil {
		s.alert.Alert(ctx, "warn", msg)
	}
}

// alarm 出事故了（比 warn 高一级）。
func (s *Service) alarm(ctx context.Context, msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	if s.alert != nil {
		s.alert.Alert(ctx, "error", msg)
	}
}

// text 取一句用户可见的文案。
//
// **没有 C29 时用兜底文本并告警**，绝不因此让动作失败
func (s *Service) text(ctx context.Context, locale, key, fallback string) string {
	if s.localizer == nil {
		s.warn(ctx, "本地化服务（C29）未装配，词条 "+key+" 用兜底文本："+fallback)
		return fallback
	}
	res, err := s.localizer.T(ctx, l10n.TRequest{Key: key, Locale: locale})
	if err != nil || strings.TrimSpace(res.Text) == "" {
		s.warn(ctx, "词条 "+key+" 取词失败，用兜底文本："+fallback)
		return fallback
	}
	if !res.Hit {
		s.warn(ctx, "词条 "+key+" 在语言 "+locale+" 下缺词，已回退")
	}
	return res.Text
}

// recovery 给一个错误附上可自助恢复的指引。
func (s *Service) recovery(ctx context.Context, e *errors.Error, code errors.Code, locale, fallback string) *errors.Error {
	return e.WithDetail("recovery", s.text(ctx, locale, contract.RecoveryKeyOf(code), fallback))
}

// emit 落一条审计。
//
// **写不进去只告警，不让动作失败**
func (s *Service) emit(ctx context.Context, ev auditcontract.Event) {
	if s.auditor == nil {
		s.warn(ctx, "审计（C21）未装配，动作 "+string(ev.Action)+" 未落痕")
		return
	}
	if err := s.auditor.Emit(ctx, ev); err != nil {
		s.warn(ctx, "审计落痕失败："+err.Error())
	}
}

// ---------- 通用前置判定 ----------

// blockedAgentStates 开放网关拒绝接活的生命周期状态（4.7 八态的子集）。
//
// 只收**确定不可用**的三态：`suspended`（管理员停用）、`retired` /
// `discarded`（终态）。`draft`/`configuring`/`ready` **不拦**——与工作台
// 入口（`portal.blockedAgentStates`）同一张表、同一批值，两处必须一致：
// 对不齐的表现是「经网关能调、经工作台不能问」，而这正是当时
// 担心的那种分裂。
var blockedAgentStates = map[string]string{
	"suspended": "这个 Agent 已被管理员停用，重新启用后才能调用。",
	"retired":   "这个 Agent 已退役，不能再调用。",
	"discarded": "这个 Agent 已被放弃，不能再调用。",
}

// authenticate 凭据存在性判定 + 用 C26 把凭据换成主体。
//
// 为什么这一步排在最前：**后面每一步都要拿「是谁」去做判断**。
// 连钥匙都没有的时候，讨论隔离与授权没有意义，
// 讨论「这个 Agent 存不存在」更没有意义。
//
// 为什么主体只能由 C26 给出：请求里带的 `Subject` 是调用方自己写的，
// 认它等于让调用方自己声明自己是谁。**凭据是唯一可信的输入**，
// 换不出主体就一律拒绝（`OAG-401-001`），不退回「请求里那个」
func (s *Service) authenticate(ctx context.Context, apiKey, locale string) (string, error) {
	if strings.TrimSpace(apiKey) == "" {
		// 凭据不过关要计数——契约卡里的
		// auth_fail 指标之前在这里悄无声息
		s.count(contract.MetricAuthFailTotal)
		return "", s.recovery(ctx,
			errors.Wrap(contract.ErrNoCredential.Code, "缺少 API Key", nil),
			contract.ErrNoCredential.Code, locale,
			"请在请求头里带上 API Key（X-AEI-Key），或重新签发一把密钥。")
	}
	if s.authorizer == nil {
		return "", s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：凭据换不出主体", nil),
			contract.ErrAuthorizerUnavailable.Code, locale,
			"身份服务暂时不可用，为避免匿名调用已拒绝本次请求，请稍后重试。")
	}
	sess, err := s.authorizer.Authenticate(ctx, iam.Credential{
		// **凭据形态必须是 `apikey`**：交成 `local` 的话，C26 会去找
		// 用户名与口令，而这两样在系统对系统的调用里根本不存在——
		// 于是每一次外部调用都是「缺少用户名或口令」。
		// 这正是单元测试抓不到、只有端到端才现形的一类：
		// 替身只看 payload、不看 Type
		Type:    iam.CredAPIKey,
		Payload: map[string]string{"api_key": apiKey},
	})
	if err != nil || strings.TrimSpace(sess.Subject) == "" {
		// 坏钥匙与「凭据换不出主体」同口径计数
		s.count(contract.MetricAuthFailTotal)
		return "", s.recovery(ctx,
			errors.Wrap(contract.ErrUnauthorized.Code, "API Key 校验失败", err),
			contract.ErrUnauthorized.Code, locale,
			"API Key 无效或已过期，请检查密钥是否正确，或重新签发一把。")
	}
	return sess.Subject, nil
}

// gateIsolation 隔离边界（C22）。判不了即拒绝，绝不 fail-open。
func (s *Service) gateIsolation(ctx context.Context, subject, tenantID, agentID, locale string) error {
	if s.isolator == nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrIsolatorUnavailable.Code,
				"实例与租户隔离器（C22）未装配：隔离判不了的时候一律拒绝", nil),
			contract.ErrIsolatorUnavailable.Code, locale,
			"安全校验暂时不可用，为避免越权已拒绝本次调用，请稍后重试。")
	}
	if _, err := s.isolator.Scope(ctx, iso.Context{
		Subject: subject, TenantID: tenantID, AgentID: agentID,
	}); err != nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrNotPermitted.Code,
				"跨主体访问被隔离器（C22）阻断："+err.Error(), err),
			contract.ErrNotPermitted.Code, locale,
			"这把密钥没有这个 Agent 的访问权限，请联系管理员开通。")
	}
	return nil
}

// gateAuthorize 授权（C26）。不可用即拒绝。
//
// **先看 `d.Allowed` 再看 `err`**：C26 拒绝时会同时给出结论与错误
// （两者是同一件事的两种表达）。先判 err 会把「明确拒绝」报成「判定失败」
func (s *Service) gateAuthorize(ctx context.Context, action iam.Action, subject, agentID, tenantID, locale string) error {
	if s.authorizer == nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：授权判不了的时候一律拒绝", nil),
			contract.ErrAuthorizerUnavailable.Code, locale,
			"权限校验暂时不可用，为避免越权已拒绝本次调用，请稍后重试。")
	}
	d, err := s.authorizer.Authorize(ctx, iam.AuthorizeRequest{
		Subject:  subject,
		Action:   action,
		Resource: agentID,
		Ctx:      iam.AuthzCtx{TenantID: tenantID, AgentID: agentID},
	})
	if !d.Allowed {
		// 授权拒绝同样计入 auth_fail——
		// 认证与授权失败对运营侧都是「这道门在拦人」的同一个信号
		s.count(contract.MetricAuthFailTotal)
		return s.recovery(ctx,
			errors.Wrap(contract.ErrNotPermitted.Code,
				"该密钥无权调用此 Agent："+string(action), nil),
			contract.ErrNotPermitted.Code, locale,
			"这把密钥没有这个 Agent 的访问权限，请联系管理员开通。")
	}
	if err != nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权判定失败："+err.Error(), err),
			contract.ErrAuthorizerUnavailable.Code, locale,
			"权限校验暂时不可用，为避免越权已拒绝本次调用，请稍后重试。")
	}
	return nil
}

// ---------- 加载与终态 ----------

// load 只做「存在 → 归属 → 过期」三道判定，**不判终态**。
//
// 为什么把终态从加载里拆出去：`load` 是所有入口的第一件事，
// 终态判定与「存在 → 归属 → 过期」分开，后续入口才能按自己的语义组合
func (s *Service) load(ctx context.Context, taskID, subject, tenantID, locale string) (contract.TaskRecord, error) {
	if s.store == nil {
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code, "网关台账存储未装配", nil),
			contract.ErrStoreUnavailable.Code, locale, "网关暂时不可用，请稍后重试。")
	}
	rec, ok, err := s.store.GetTask(ctx, taskID)
	if err != nil {
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"网关台账读取失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, locale, "网关暂时不可用，请稍后重试。")
	}
	if !ok {
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrTaskNotFound.Code, "任务不存在："+taskID, nil),
			"OAG-404-008", locale, "这个任务不存在，请检查任务标识是否正确。")
	}
	if subject != "" && rec.Subject != subject {
		// 一律报无权而不是不存在：真正的越权要告警要留痕，
		// 手滑打错标识什么都不用做，两者不该混在一起
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrNotPermitted.Code, "该任务不属于当前密钥", nil),
			contract.ErrNotPermitted.Code, locale, "这把密钥没有这个任务的访问权限。")
	}
	if tenantID != "" && rec.TenantID != tenantID {
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrNotPermitted.Code, "跨租户访问被阻断", nil),
			contract.ErrNotPermitted.Code, locale, "这把密钥不属于这个租户。")
	}
	if rec.Expired(s.now()) {
		return contract.TaskRecord{}, s.recovery(ctx,
			errors.Wrap(contract.ErrTaskNotFound.Code, "任务台账已过保留期："+taskID, nil),
			"OAG-404-008", locale, "这个任务已超出保留期，请重新发起调用。")
	}
	return rec, nil
}

// ---------- 契约入口一：Invoke ----------

// Invoke 发起一次调用。
//
// 判定顺序固定：**凭据存在 → 凭据合法（C26）→ 隔离（C22）→ 授权
// （C26，`execute`）→ 请求校验 → 配额 → 目标存在（C14）
// → 交执行层 → 落台账 → 审计**。
//
// 最容易写反的：**授权排在交执行层之前**（无权的人不该拿到一个
// 已经跑起来的执行）。Lite 已删除 旧C34 幂等与补偿器，同键不再重放
func (s *Service) Invoke(ctx context.Context, req contract.InvokeRequest) (contract.InvokeResponse, error) {
	started := s.now()
	req.Normalize()

	subject, err := s.authenticate(ctx, req.APIKey, req.Locale)
	if err != nil {
		return contract.InvokeResponse{}, err
	}
	req.Subject = subject

	if err := s.gateIsolation(ctx, subject, req.TenantID, req.AgentID, req.Locale); err != nil {
		s.emitDenied(ctx, req, subject, "isolation")
		return contract.InvokeResponse{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionExecute, subject, req.AgentID, req.TenantID, req.Locale); err != nil {
		s.emitDenied(ctx, req, subject, "authorize")
		return contract.InvokeResponse{}, err
	}
	if err := req.Validate(); err != nil {
		return contract.InvokeResponse{}, err
	}

	if s.store == nil {
		return contract.InvokeResponse{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code, "网关台账存储未装配", nil),
			contract.ErrStoreUnavailable.Code, req.Locale,
			"网关暂时不可用，请稍后重试。")
	}
	if limited, err := s.consumeQuota(ctx, req); err != nil {
		return contract.InvokeResponse{}, err
	} else if limited {
		// 限流拒绝要计数——契约卡里的
		// throttle 指标之前在真被限流时悄无声息
		s.count(contract.MetricThrottleTotal)
		return contract.InvokeResponse{}, s.recovery(ctx,
			errors.Wrap(contract.ErrThrottled.Code, "超出调用配额", nil).
				WithDetail("api_key_fp", contract.CredentialFP(req.APIKey)),
			contract.ErrThrottled.Code, req.Locale,
			"调用次数已超出配额，请稍后再试，或联系管理员调整配额。")
	}

	// 目标存在（C14）。引擎未装配是另一回事（`OAG-503-004`），
	// 两个都不该被这条盖住
	if s.agents != nil {
		ref, ok, err := s.agents.Exists(ctx, req.AgentID)
		if err != nil {
			return contract.InvokeResponse{}, s.recovery(ctx,
				errors.Wrap(contract.ErrAgentsUnavailable.Code,
					"Agent 台账（C14）读不出来，确认不了目标是否存在："+err.Error(), err),
				contract.ErrAgentsUnavailable.Code, req.Locale,
				"暂时确认不了这个 Agent 在不在，请稍后重试。")
		}
		if !ok {
			return contract.InvokeResponse{}, s.recovery(ctx,
				errors.Wrap(contract.ErrAgentNotFound.Code, "Agent 不存在："+req.AgentID, nil),
				contract.ErrAgentNotFound.Code, req.Locale,
				"这个 Agent 不存在或已退役，请检查标识是否正确。")
		}
		// 台账说这个 Agent 属于别的租户：一律拒绝，不靠「执行层大概率也会拒」
		if ref.TenantID != "" && ref.TenantID != req.TenantID {
			return contract.InvokeResponse{}, s.recovery(ctx,
				errors.Wrap(contract.ErrNotPermitted.Code,
					"这个 Agent 不属于该租户："+req.AgentID, nil),
				contract.ErrNotPermitted.Code, req.Locale,
				"这把密钥没有这个 Agent 的访问权限，请联系管理员开通。")
		}
		// 停用/终态的 Agent 不接活。
		//
		// `AgentRef.Status` 原来的注释是「只用于提示，不参与放行判定」——
		// 那句话把「没有生命周期闸」写成了纪律，于是停用一个 Agent 之后，
		// 经开放网关的调用照常跑完，管理员看到的是「停用了但一切如常」。
		// 状态是台账带过来的事实，而事实不能用来看；要么用它判定，要么
		// 别取它。这里判定。
		//
		// 报 422 而不是 403/404：这个 Agent **存在、也可能属于你**，
		// 只是现在不接活；报 404 会让调用方以为标识写错了，报 403 会让人
		// 去改密钥权限。三态的取值与工作台 `blockedAgentStates` 同源。
		if why, blocked := blockedAgentStates[ref.Status]; blocked {
			return contract.InvokeResponse{}, s.recovery(ctx,
				errors.Wrap(contract.ErrInputInvalid.Code,
					"Agent "+req.AgentID+" 处于 "+ref.Status+" 态，拒绝调用", nil).
					WithDetail("status", ref.Status),
				contract.ErrInputInvalid.Code, req.Locale, why)
		}
	} else {
		s.warn(ctx, "Agent 台账（C14）未装配：本次调用不判目标是否存在，结果由执行层给出")
	}

	if s.executor == nil {
		return contract.InvokeResponse{}, s.recovery(ctx,
			errors.Wrap(contract.ErrExecutorUnavailable.Code,
				"执行引擎（C17）未装配：网关自己没有执行能力", nil),
			contract.ErrExecutorUnavailable.Code, req.Locale,
			"执行服务暂时不可用，请稍后重试。")
	}

	res, err := s.executor.InvokeAgent(ctx, contract.ExecutionRequest{
		AgentID:  req.AgentID,
		TenantID: req.TenantID,
		Subject:  subject,
		Input:    req.Input,
		TraceID:  req.TraceID,
	})
	if err != nil {
		return contract.InvokeResponse{}, s.recovery(ctx,
			errors.Wrap(contract.ErrExecutorUnavailable.Code,
				"上游执行引擎（C17）调用失败："+err.Error(), err),
			contract.ErrExecutorUnavailable.Code, req.Locale,
			"执行服务暂时不可用，请稍后重试。")
	}

	now := s.now()
	rec := contract.NewTaskRecord(req.AgentID, req.TenantID, subject,
		req.TraceID, now, 0)
	rec.APIKeyFP = contract.CredentialFP(req.APIKey)
	rec.TaskID = res.TaskID
	rec.State = res.State
	rec.Result = res.Result
	rec.Error = res.Error

	if err := s.store.PutTask(ctx, rec); err != nil {
		// 台账写不进只告警，绝不把一次已发生的执行报成失败：
		// 报成失败会让调用方重试，而重试必然再跑一遍
		s.warn(ctx, "任务台账写入失败："+err.Error())
	}
	// 事件台账：任务状态变了就要有一条事件，**类型与状态逐值对应**。
	// 不落事件的话，订阅登记得再好也没有东西可投——`ListEvents` 永远是空的，
	// 而「回调可重放且幂等」这条就没有对象
	if et, ok := contract.EventTypeOfState(rec.State); ok {
		if err := s.store.PutEvent(ctx, contract.EventRecord{
			EventID:  s.newID(),
			TaskID:   rec.TaskID,
			AgentID:  rec.AgentID,
			TenantID: rec.TenantID,
			Type:     et,
			Data: map[string]any{
				"task_id": rec.TaskID, "state": string(rec.State),
				"result": rec.Result, "error": rec.Error,
			},
			// 落盘即「待投递」：投递由 `Deliver` 驱动（可由外部工作进程拉），
			// 不挂在请求路径上——否则调用方要把对端的响应时间也算进自己的超时里
			State:     contract.DeliveryPending,
			TraceID:   req.TraceID,
			CreatedAt: now,
			UpdatedAt: now,
			ExpiresAt: now.Add(contract.EventTTL),
		}); err != nil {
			s.warn(ctx, "事件台账写入失败："+err.Error())
		}
	} else {
		// 状态枚举是冻结的；映射不到就说明上游给了一个不该出现的取值。
		// 悄悄挑一个等于把一次数据错误埋进事件流
		s.warn(ctx, "任务状态 "+string(rec.State)+" 没有对应的事件类型，未落事件台账")
	}

	s.emit(ctx, auditcontract.Event{
		Ts:       now,
		Actor:    subject,
		Action:   auditcontract.ActionAgentInvoke,
		Object:   req.AgentID,
		Result:   auditcontract.ResultSuccess,
		TraceID:  req.TraceID,
		TenantID: req.TenantID,
		Details: map[string]any{
			"op":         "invoke",
			"transport":  string(contract.TransportREST),
			"task_id":    rec.TaskID,
			"state":      string(rec.State),
			"api_key_fp": contract.CredentialFP(req.APIKey),
		},
	})
	s.count(contract.MetricInvokeTotal)
	s.observe(contract.MetricLatencyMS, float64(s.now().Sub(started).Milliseconds()))
	return contract.InvokeResponse{
		TaskID: rec.TaskID, State: rec.State, Result: rec.Result, Error: rec.Error,
		FlowID: res.FlowID, FlowRef: res.FlowRef, FlowSource: res.FlowSource,
	}, nil
}

// ---------- 契约入口二：GetTask ----------

// GetTask 查一次任务。
//
// **无权一律报无权而不是不存在**（与 `load` 的归属判定同口径）
func (s *Service) GetTask(ctx context.Context, req contract.GetTaskRequest) (contract.TaskView, error) {
	req.Normalize()
	subject, err := s.authenticate(ctx, req.APIKey, req.Locale)
	if err != nil {
		return contract.TaskView{}, err
	}
	if err := req.Validate(); err != nil {
		return contract.TaskView{}, err
	}
	if s.authorizer == nil {
		return contract.TaskView{}, s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：授权判不了的时候一律拒绝", nil),
			contract.ErrAuthorizerUnavailable.Code, req.Locale,
			"权限校验暂时不可用，为避免越权已拒绝本次查询，请稍后重试。")
	}
	if s.isolator == nil {
		return contract.TaskView{}, s.recovery(ctx,
			errors.Wrap(contract.ErrIsolatorUnavailable.Code,
				"实例与租户隔离器（C22）未装配：隔离判不了的时候一律拒绝", nil),
			contract.ErrIsolatorUnavailable.Code, req.Locale,
			"安全校验暂时不可用，为避免越权已拒绝本次查询，请稍后重试。")
	}
	rec, err := s.load(ctx, req.TaskID, subject, req.TenantID, req.Locale)
	if err != nil {
		return contract.TaskView{}, err
	}
	if err := s.gateIsolation(ctx, rec.Subject, req.TenantID, rec.AgentID, req.Locale); err != nil {
		s.emit(ctx, auditcontract.Event{
			Ts: s.now(), Actor: subject, Action: auditcontract.ActionDeniedAction,
			Object: req.TaskID, Result: auditcontract.ResultDenied,
			Reason: "isolation", TraceID: req.TraceID, TenantID: req.TenantID,
			Details: map[string]any{"op": "get_task"},
		})
		return contract.TaskView{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionRead, rec.Subject, rec.AgentID, rec.TenantID, req.Locale); err != nil {
		return contract.TaskView{}, err
	}
	return contract.TaskViewOf(rec), nil
}

// ---------- 契约入口三：OpenStream ----------

// OpenStream 打开一条流。
//
// **要了流就必须给得出**：不支持的时候报 `OAG-503-018`，
// 而不是给一个连不上的假端点——假端点在调用方那里就是一个
// 永远没有数据的连接，他无从区分「没有数据」与「连不上」
func (s *Service) OpenStream(ctx context.Context, req contract.StreamRequest) (contract.StreamEndpoint, error) {
	req.Normalize()
	subject, err := s.authenticate(ctx, req.APIKey, req.Locale)
	if err != nil {
		return contract.StreamEndpoint{}, err
	}
	if err := req.Validate(); err != nil {
		return contract.StreamEndpoint{}, err
	}
	if s.authorizer == nil {
		return contract.StreamEndpoint{}, s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：授权判不了的时候一律拒绝", nil),
			contract.ErrAuthorizerUnavailable.Code, req.Locale,
			"权限校验暂时不可用，为避免越权已拒绝本次请求，请稍后重试。")
	}
	if err := s.gateIsolation(ctx, subject, req.TenantID, req.AgentID, req.Locale); err != nil {
		return contract.StreamEndpoint{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionRead, subject, req.AgentID, req.TenantID, req.Locale); err != nil {
		return contract.StreamEndpoint{}, err
	}

	// 任务必须存在：流不能凭空造出一个还不存在的结果
	rec, err := s.load(ctx, req.TaskID, subject, req.TenantID, req.Locale)
	if err != nil {
		return contract.StreamEndpoint{}, err
	}
	if s.streamer == nil || !s.streamer.StreamCapable() {
		return contract.StreamEndpoint{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStreamUnavailable.Code,
				"当前部署不支持流式输出（任务 "+rec.TaskID+"）", nil),
			contract.ErrStreamUnavailable.Code, req.Locale,
			"这个部署没有开启流式通道，请改用同步调用或回调接收结果。")
	}
	ep, err := s.streamer.Open(ctx, req.TaskID)
	if err != nil {
		return contract.StreamEndpoint{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStreamUnavailable.Code,
				"流式端点打开失败："+err.Error(), err),
			contract.ErrStreamUnavailable.Code, req.Locale,
			"流式通道暂时不可用，请稍后重试，或改用同步调用。")
	}
	s.count(contract.MetricStreamTotal)
	return ep, nil
}

// ---------- 工程入口：订阅 ----------

// Subscribe 注册一个回调订阅。
//
// **回调地址在落库之前就要过三条判据**：落进去之后再判，
// 那条记录已经是一张可以被用来打内网的票
func (s *Service) Subscribe(ctx context.Context, req contract.SubscribeRequest) (contract.Subscription, error) {
	req.Normalize()
	subject, err := s.authenticate(ctx, req.APIKey, req.Locale)
	if err != nil {
		return contract.Subscription{}, err
	}
	if err := req.Validate(); err != nil {
		return contract.Subscription{}, err
	}
	if s.authorizer == nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：授权判不了的时候一律拒绝", nil),
			contract.ErrAuthorizerUnavailable.Code, req.Locale,
			"权限校验暂时不可用，为避免越权已拒绝本次操作，请稍后重试。")
	}
	if err := s.gateIsolation(ctx, subject, req.TenantID, req.AgentID, req.Locale); err != nil {
		return contract.Subscription{}, err
	}
	// 配置订阅属配置类动作：用 `configure` 而不是泛化的 `write`
	if err := s.gateAuthorize(ctx, iam.ActionConfigure, subject, req.AgentID, req.TenantID, req.Locale); err != nil {
		return contract.Subscription{}, err
	}
	if s.store == nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code, "网关台账存储未装配", nil),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}

	// 同一 Agent + 同一地址不重复登记：重复登记之后，一次事件会被
	// 推两遍，而调用方那边看到的是「同一条回调收到两次」
	if prev, ok, err := s.store.FindSubByCallback(ctx, req.AgentID, req.CallbackURL); err == nil && ok {
		return prev, nil
	}

	now := s.now()
	sub := contract.Subscription{
		SubscriptionID: s.newID(),
		AgentID:        req.AgentID,
		TenantID:       req.TenantID,
		CallbackURL:    req.CallbackURL,
		SecretRef:      req.SecretRef,
		Events:         req.Events,
		Status:         contract.SubActive,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.store.PutSubscription(ctx, sub); err != nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"订阅台账写入失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	s.emit(ctx, auditcontract.Event{
		Ts: now, Actor: subject, Action: auditcontract.ActionConfigChange,
		Object: req.AgentID, Result: auditcontract.ResultSuccess,
		TraceID: req.TraceID, TenantID: req.TenantID,
		Details: map[string]any{"op": "subscribe", "subscription_id": sub.SubscriptionID},
	})
	return sub, nil
}

// Unsubscribe 吊销一个订阅（**只吊销不删除**，台账保留）。
func (s *Service) Unsubscribe(ctx context.Context, req contract.UnsubscribeRequest) (contract.Subscription, error) {
	req.Normalize()
	subject, err := s.authenticate(ctx, req.APIKey, req.Locale)
	if err != nil {
		return contract.Subscription{}, err
	}
	if err := req.Validate(); err != nil {
		return contract.Subscription{}, err
	}
	if s.authorizer == nil || s.isolator == nil || s.store == nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code, "网关台账或安全端口未装配", nil),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	sub, ok, err := s.store.GetSubscription(ctx, req.SubscriptionID)
	if err != nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"订阅台账读取失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	if !ok {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrTaskNotFound.Code, "订阅不存在："+req.SubscriptionID, nil),
			"OAG-404-008", req.Locale, "这个订阅不存在，请检查标识是否正确。")
	}
	if req.TenantID != "" && sub.TenantID != req.TenantID {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrNotPermitted.Code, "跨租户访问被阻断", nil),
			contract.ErrNotPermitted.Code, req.Locale, "这把密钥不属于这个租户。")
	}
	if err := s.gateIsolation(ctx, subject, sub.TenantID, sub.AgentID, req.Locale); err != nil {
		return contract.Subscription{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionConfigure, subject, sub.AgentID, sub.TenantID, req.Locale); err != nil {
		return contract.Subscription{}, err
	}
	now := s.now()
	sub.Status = contract.SubRevoked
	sub.UpdatedAt = now
	if err := s.store.PutSubscription(ctx, sub); err != nil {
		return contract.Subscription{}, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"订阅台账写入失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	s.emit(ctx, auditcontract.Event{
		Ts: now, Actor: subject, Action: auditcontract.ActionConfigChange,
		Object: sub.AgentID, Result: auditcontract.ResultSuccess,
		Reason: req.Reason, TraceID: req.TraceID, TenantID: sub.TenantID,
		Details: map[string]any{"op": "unsubscribe", "subscription_id": sub.SubscriptionID},
	})
	return sub, nil
}

// ---------- 工程入口：投递与重放 ----------

// Deliver 投递一条事件（第一次送；预算耗尽即置 `dead` 并告警）。
//
// **永不静默丢弃**：预算耗尽的事件留在台账里，状态置 `dead`，
// 走 error 级告警，等待人工或补投递
func (s *Service) Deliver(ctx context.Context, req contract.DeliverRequest) (contract.DeliverResult, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.DeliverResult{}, err
	}
	return s.push(ctx, req.EventID, req.TraceID, false)
}

// Replay 重放一条事件（**重置**重试预算，人工介入用）。
func (s *Service) Replay(ctx context.Context, req contract.ReplayRequest) (contract.DeliverResult, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.DeliverResult{}, err
	}
	return s.push(ctx, req.EventID, req.TraceID, true)
}

// push 送一条事件。
//
// 三条口径：
//  1. **签名在出港这一刻算**（`BuildEnvelope`），不落库——密钥轮换之后
//     落库时算的签名就成了一张对不上的旧票
//  2. **幂等靠 `event_id`**：同一条事件重复投递被吸收，重放不算新事件
//  3. **预算耗尽只置 `dead` 并告警**，不删记录——删了之后
//     「这条到底送没送过」就再也答不上来了
func (s *Service) push(ctx context.Context, eventID, traceID string, reset bool) (contract.DeliverResult, error) {
	if s.store == nil {
		return contract.DeliverResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code,
			"网关台账存储未装配", nil)
	}
	rec, ok, err := s.store.GetEvent(ctx, eventID)
	if err != nil {
		return contract.DeliverResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code,
			"事件台账读取失败："+err.Error(), err)
	}
	if !ok {
		return contract.DeliverResult{}, errors.Wrap(contract.ErrTaskNotFound.Code,
			"事件不存在："+eventID, nil)
	}
	if rec.State.Terminal() && !reset {
		// 已送达或已死信：直接回当前状态，不再多送一遍。
		return contract.DeliverResult{
			EventID: rec.EventID, State: rec.State,
			Attempts: rec.Attempts, Error: rec.LastError,
		}, nil
	}
	if reset {
		rec.Attempts = 0
		rec.LastError = ""
		rec.State = contract.DeliveryPending
	}
	if rec.Attempts >= contract.MaxCallbackRetries {
		rec.State = contract.DeliveryDead
		rec.LastError = "重试预算耗尽（上限 " + strconv.Itoa(contract.MaxCallbackRetries) + " 次）"
		if err := s.store.PutEvent(ctx, rec); err != nil {
			s.warn(ctx, "事件台账写入失败："+err.Error())
		}
		s.alarm(ctx, "回调投递彻底失败：事件 "+eventID)
		return contract.DeliverResult{
			EventID: rec.EventID, State: rec.State,
			Attempts: rec.Attempts, Error: rec.LastError,
		}, nil
	}

	sub, ok, err := s.lookup(ctx, rec)
	if err != nil {
		return contract.DeliverResult{}, err
	}
	if !ok {
		// 没有订阅不是故障：没人登记要收，就不送。
		return contract.DeliverResult{
			EventID: rec.EventID, State: rec.State,
			Attempts: rec.Attempts,
		}, nil
	}

	secret := ""
	if s.secrets != nil {
		b, err := s.secrets.Resolve(ctx, sub.SecretRef)
		if err != nil || len(b) == 0 {
			s.warn(ctx, "回调签名密钥解析失败：ref="+sub.SecretRef)
		} else {
			secret = string(b)
		}
	}
	if secret == "" {
		return contract.DeliverResult{}, s.recovery(ctx,
			errors.Wrap(contract.ErrSignatureInvalid.Code,
				"回调签名密钥不可用：ref="+sub.SecretRef, nil),
			"OAG-401-012", "",
			"请检查订阅上的签名密钥引用是否有效。")
	}

	env, err := contract.BuildEnvelope(secret, rec)
	if err != nil {
		return contract.DeliverResult{}, errors.Wrap(contract.ErrDeliveryDead.Code,
			"回调信封构造失败："+err.Error(), err)
	}
	if s.dispatcher == nil {
		return contract.DeliverResult{}, s.recovery(ctx,
			errors.Wrap(contract.ErrDeliveryDead.Code, "回调投递出口未装配", nil),
			contract.ErrDeliveryDead.Code, "",
			"回调通道暂时不可用，请稍后重试。")
	}
	out, err := s.dispatcher.Send(ctx, contract.DispatchRequest{
		URL:       sub.CallbackURL,
		Envelope:  env,
		SecretRef: sub.SecretRef,
		Timeout:   contract.TimeoutCallback,
	})
	now := s.now()
	rec.Attempts++
	rec.UpdatedAt = now
	switch {
	case err == nil && out.OK:
		rec.State = contract.DeliveryDelivered
		rec.LastError = ""
	case err != nil:
		rec.State = contract.DeliveryFailed
		rec.LastError = err.Error()
	default:
		rec.State = contract.DeliveryFailed
		rec.LastError = out.Error
		s.count(contract.MetricCallbackRetries)
	}
	if !out.OK && rec.Attempts >= contract.MaxCallbackRetries {
		rec.State = contract.DeliveryDead
		if strings.TrimSpace(rec.LastError) == "" {
			rec.LastError = "重试预算耗尽"
		}
		// 转死信要计数——死信数是
		// 「回调链路整体健康度」的底线指标，悄无声息等于坏账不可见
		s.count(contract.MetricDeliveryDeadTotal)
		s.alarm(ctx, "回调投递彻底失败：事件 "+eventID)
	}
	if err := s.store.PutEvent(ctx, rec); err != nil {
		s.warn(ctx, "事件台账写入失败："+err.Error())
	}
	return contract.DeliverResult{
		EventID: rec.EventID, State: rec.State,
		Attempts: rec.Attempts, Error: rec.LastError,
	}, nil
}

// lookup 找一条事件对应的生效订阅。
func (s *Service) lookup(ctx context.Context, rec contract.EventRecord) (contract.Subscription, bool, error) {
	if s.store == nil {
		return contract.Subscription{}, false, errors.Wrap(contract.ErrStoreUnavailable.Code,
			"网关台账存储未装配", nil)
	}
	subs, err := s.store.ListSubscriptions(ctx, contract.ListSubscriptionsRequest{
		AgentID: rec.AgentID, TenantID: rec.TenantID,
		Status: contract.SubActive,
	})
	if err != nil {
		return contract.Subscription{}, false, errors.Wrap(contract.ErrStoreUnavailable.Code,
			"订阅台账读取失败："+err.Error(), err)
	}
	for _, sub := range subs {
		if len(sub.Events) == 0 {
			return sub, true, nil
		}
		for _, e := range sub.Events {
			if e == rec.Type {
				return sub, true, nil
			}
		}
	}
	return contract.Subscription{}, false, nil
}

// ---------- 工程入口：列表 ----------

// ListEvents 列出事件台账（**空切片不是 nil**）。
func (s *Service) ListEvents(ctx context.Context, req contract.ListEventsRequest) ([]contract.EventRecord, error) {
	req.Normalize()
	if _, err := s.authenticate(ctx, req.APIKey, req.Locale); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	recs, err := s.store.ListEvents(ctx, req)
	if err != nil {
		return nil, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"事件台账读取失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	if recs == nil {
		recs = []contract.EventRecord{}
	}
	return recs, nil
}

// ListSubscriptions 列出订阅台账（**空切片不是 nil**）。
func (s *Service) ListSubscriptions(ctx context.Context, req contract.ListSubscriptionsRequest) ([]contract.Subscription, error) {
	req.Normalize()
	if _, err := s.authenticate(ctx, req.APIKey, req.Locale); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	recs, err := s.store.ListSubscriptions(ctx, req)
	if err != nil {
		return nil, s.recovery(ctx,
			errors.Wrap(contract.ErrStoreUnavailable.Code,
				"订阅台账读取失败："+err.Error(), err),
			contract.ErrStoreUnavailable.Code, req.Locale, "网关暂时不可用，请稍后重试。")
	}
	if recs == nil {
		recs = []contract.Subscription{}
	}
	return recs, nil
}

// ---------- 健康 ----------

// Health 三态健康检查。
//
// **逐项点名**，理由与 C14 / C15 / 旧C49 一致：一句笼统的「依赖未装配」
// 定位不到该修谁。
//
// fail-closed 四缺判 **down**：store / executor(C17) / isolator(C22) /
// authorizer(C26)——这四个缺任何一个，网关都无法
// 回答「这次调用该不该发生」。
//
// 其余只影响文案与推送完整性，判 **degraded**
func (s *Service) Health() health.Report {
	checks := []health.Check{
		checkOf("store", s.store != nil, "网关任务／事件／订阅台账"),
		checkOf("executor", s.executor != nil, "执行引擎（C17）"),
		checkOf("isolator", s.isolator != nil, "实例与租户隔离器（C22）"),
		checkOf("authorizer", s.authorizer != nil, "授权服务（C26）"),
	}
	for _, c := range checks {
		if c.Status == health.Down {
			return health.Aggregate(contract.Component, withLastErr(checks, s.lastErrOf())...)
		}
	}
	soft := []health.Check{
		softCheckOf("agents", s.agents != nil, "Agent 台账（C14）"),
		softCheckOf("quota", s.quota != nil, "配额计数（C24）"),
		softCheckOf("secrets", s.secrets != nil, "凭据解析（C20）"),
		softCheckOf("dispatcher", s.dispatcher != nil, "回调投递出口"),
		softCheckOf("streamer", s.streamer != nil, "流式通道"),
		softCheckOf("localizer", s.localizer != nil, "本地化服务（C29）"),
		softCheckOf("auditor", s.auditor != nil, "审计（C21）"),
	}
	return health.Aggregate(contract.Component, withLastErr(append(checks, soft...), s.lastErrOf())...)
}

func (s *Service) lastErrOf() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func checkOf(name string, ok bool, detail string) health.Check {
	if ok {
		return health.Check{Name: name, Status: health.Healthy, Detail: detail + " 已装配"}
	}
	return health.Check{Name: name, Status: health.Down, Detail: detail + " 未装配"}
}

// softCheckOf 软端口的健康项：缺了只判 degraded。
//
// 为什么要与 `checkOf` 分开：软端口缺一个，网关仍然能回答
// 「这次调用该不该发生」——缺配额会让调用被限流（保守），
// 缺流式会让 `OpenStream` 报 503（如实），缺取词只是文案退回兜底。
// 全判 down 之后，一个缺翻译的部署会被整机摘掉，而那正是把
// 「体验降级」写成了「不可用」
func softCheckOf(name string, ok bool, detail string) health.Check {
	if ok {
		return health.Check{Name: name, Status: health.Healthy, Detail: detail + " 已装配"}
	}
	return health.Unassembled(name, detail+" 未装配（不影响主链路）")
}

func withLastErr(in []health.Check, lastErr string) []health.Check {
	if strings.TrimSpace(lastErr) == "" {
		return in
	}
	return append(in, health.Check{Name: "last_error", Status: health.Degraded, Detail: lastErr})
}

// consumeQuota 消费一次配额。
//
// 三条口径：
//  1. **配额按「密钥指纹」而不是明文计数**——计数键会落进 C24，
//     而密钥原文不得出现在任何键值里
//  2. **后端异常时限流而不是放行**（`Limited` 在异常时为 true）：
//     计数丢失时按保守策略处理，宁可少放一次也不能敞开。
//     这与 C24 契约卡里那条「限流计数丢失时按保守策略限流」是同一口径
//  3. **配额端口未装配即拒**（fail-closed）：没有配额就没有限流，
//     而没有限流的对外入口等于把执行层暴露给任意频率的调用
func (s *Service) consumeQuota(ctx context.Context, req contract.InvokeRequest) (bool, error) {
	if s.quota == nil {
		return false, s.recovery(ctx,
			errors.Wrap(contract.ErrThrottled.Code,
				"配额服务（C24）未装配：没有限流的对外入口一律不接受调用", nil),
			contract.ErrThrottled.Code, req.Locale,
			"网关暂时无法校验调用配额，请稍后重试。")
	}
	key := contract.CredentialFP(req.APIKey)
	res, err := s.quota.Incr(ctx, cachecontract.IncrRequest{
		// 键名必须以 C24 的命名空间前缀 `aei:` 开头——缓存只接受带前缀的键，
		// 不带的那一次会被判成「键非法」，而配额这一侧把这种失败按限流处理，
		// 于是**每一次外部调用都变成 429**。
		// 这一条单元测试抓不到：替身不校验键，真实现校验
		Key:    cachecontract.KeyPrefix + "oag:quota:" + key,
		Window: contract.QuotaWindow,
		Limit:  contract.DefaultQuotaPerWindow,
	})
	if err != nil {
		// **判定不了就按限流处理**：宁可让调用方稍后再来，
		// 也不能在一个出故障的配额后面敞开执行层
		s.warn(ctx, "配额计数失败，按限流处理（key_fp="+key+"）："+err.Error())
		return true, nil
	}
	return res.Limited, nil
}

func (s *Service) emitDenied(ctx context.Context, req contract.InvokeRequest, subject, stage string) {
	s.emit(ctx, auditcontract.Event{
		Ts: s.now(), Actor: subject, Action: auditcontract.ActionDeniedAction,
		Object: req.AgentID, Result: auditcontract.ResultDenied, Reason: stage,
		TraceID: req.TraceID, TenantID: req.TenantID,
		Details: map[string]any{
			"op":         "invoke",
			"api_key_fp": contract.CredentialFP(req.APIKey),
		},
	})
}

func (s *Service) newID() string {
	if s.idF == nil {
		return ids.NewV7().String()
	}
	return s.idF()
}
