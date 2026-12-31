// Package portal 是 **C15 工作台与门户**的默认实现。
//
// 定位：**只做转发与呈现**。本组件不持有任何「生成答案」的端口——
// 契约里没有模型网关（C01）的位置，这不是省事，而是契约卡那句
// 「**绝不展示空白页或伪造结果**」的结构性落点：没有生成能力，
// 就没有什么可以被伪造。
//
// Lite 口径：只保留问答（Ask）与任务查询（GetTask）。材料上传、决策链查询、
// 任务中止与任务列表已随文档模块（旧C43）与列表页一并裁剪。
package portal

import (
	"context"
	"strings"
	"sync"
	"time"

	agmcon "github.com/aei/aei/internal/delivery/agentmgr/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/interaction/workbench/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/platform/recovery"
)

// Service 工作台与门户服务。
type Service struct {
	mu    sync.Mutex
	store contract.Store
	// backend 后端出口（C16；C16 未落地前由开发态适配器落到 C17）。
	backend contract.Backend
	// agents Agent 登记项查询（C14，经装配层的延迟适配器接入）。
	agents contract.Agents
	// isolator 实例与租户隔离（C22）。
	isolator contract.Isolator
	// authorizer 授权（C26）。
	authorizer contract.Authorizer
	// localizer 取词（C29）。
	localizer contract.Localizer

	alert contract.Alerter
	reg   metrics.Registry

	lastErr string

	nowF func() time.Time
	idF  func() string
}

// Option 装配选项。
type Option func(*Service)

// WithStore 注入台账存储。
func WithStore(s contract.Store) Option { return func(v *Service) { v.store = s } }

// WithBackend 注入后端出口。
func WithBackend(b contract.Backend) Option { return func(v *Service) { v.backend = b } }

// WithAgents 注入 Agent 登记项查询（C14）。
func WithAgents(a contract.Agents) Option { return func(v *Service) { v.agents = a } }

// WithIsolator 注入隔离器（C22）。
func WithIsolator(i contract.Isolator) Option { return func(v *Service) { v.isolator = i } }

// WithAuthorizer 注入授权服务（C26）。
func WithAuthorizer(a contract.Authorizer) Option { return func(v *Service) { v.authorizer = a } }

// WithLocalizer 注入取词服务（C29）。
func WithLocalizer(l contract.Localizer) Option { return func(v *Service) { v.localizer = l } }

// WithAlerter 注入告警通道。
func WithAlerter(a contract.Alerter) Option { return func(v *Service) { v.alert = a } }

// WithMetrics 注入指标注册中心。
func WithMetrics(r metrics.Registry) Option { return func(v *Service) { v.reg = r } }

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

// ---------- 时间源 ----------

func (s *Service) now() time.Time {
	if s.nowF == nil {
		return time.Now()
	}
	return s.nowF()
}

// ---------- 指标、告警与取词 ----------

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

// text 取一句用户可见的文案。
//
// **没有 C29 时用兜底文本并告警**，绝不因此让动作失败：
// 取不到词只影响「这句话说得好不好」，而真正该拒绝的是后端不可用——
// 那才是「给不出结论」。
func (s *Service) text(ctx context.Context, locale, key, fallback string) string {
	if s.localizer == nil {
		s.warn(ctx, "本地化服务（C29）未装配，词条 "+key+" 用兜底文本："+fallback)
		return fallback
	}
	res, err := s.localizer.T(ctx, l10n.TRequest{Key: key, Locale: locale, Args: nil})
	if err != nil || strings.TrimSpace(res.Text) == "" {
		s.warn(ctx, "词条 "+key+" 取词失败，用兜底文本："+fallback)
		return fallback
	}
	if !res.Hit {
		// 缺词是要被看见并补上的债，别静悄悄吞掉。
		s.warn(ctx, "词条 "+key+" 在语言 "+locale+" 下缺词，已回退")
	}
	return res.Text
}

// lookup 取一句用户可见的文案，并**如实报告命中与否**。
//
// 为什么不复用 text：text 把「取不到」也变成一句可用的兜底串，
// 调用方看不出这次到底是从词表来的还是代码里写死的。恢复指引需要知道这件事——
// 「键没落表」正是它长期说错话的机制。
func (s *Service) lookup(ctx context.Context, locale, key string) (string, bool) {
	if s.localizer == nil {
		s.warn(ctx, "本地化服务（C29）未装配，词条 "+key+" 无可取词表")
		return "", false
	}
	res, err := s.localizer.T(ctx, l10n.TRequest{Key: key, Locale: locale, Args: nil})
	if err != nil || strings.TrimSpace(res.Text) == "" || !res.Hit {
		return "", false
	}
	return res.Text, true
}

// recovery 给一个错误附上可自助恢复的指引（契约卡：`WBP-503-004` 的硬要求）。
//
// **指引跟着原因走**。三级回退：
//
//	① 原因键 portal.recovery.<码>.<形态>.<原因>
//	② 缺省键 portal.recovery.<码>.<形态>.default
//	③ 兜底串调用点写的那一句（最后一道，且会告警）
//
// 为什么要有 ②：原因分类只覆盖认得的码（见 platform/recovery），认不得的时候
// 退回「这个码的通用说法」比退回一句泛泛的兜底更准。为什么保留 ③：**动作不该
// 因为一句话取不到而失败**——取词失败只影响「这句话说得好不好」。
func (s *Service) recovery(ctx context.Context, e *errors.Error, code string, locale string, surface contract.Surface, fallback string) *errors.Error {
	s.count(contract.MetricRecoveryShown)
	cause := recovery.CauseOf(e)
	if txt, ok := s.lookup(ctx, locale, contract.RecoveryKeyFor(code, surface, cause)); ok {
		return e.WithDetail("recovery", txt)
	}
	if cause != recovery.CauseUnknown {
		if txt, ok := s.lookup(ctx, locale, contract.RecoveryKeyFor(code, surface, recovery.CauseUnknown)); ok {
			return e.WithDetail("recovery", txt)
		}
	}
	// 走到这里说明词表里没有这个码的任何说法：这是**要补的债**，不是正常路径。
	s.warn(ctx, "恢复指引词条缺失（"+code+"，原因 "+string(cause)+"），已用兜底文本")
	return e.WithDetail("recovery", fallback)
}

// ---------- 通用前置判定 ----------

// requireSubject 主体是第一步判定：连是谁都不知道的时候，
// 讨论「他有没有权」没有意义，讨论「这个 Agent 存不存在」更没有意义。
func (s *Service) requireSubject(ctx context.Context, subject, locale string, surface contract.Surface) error {
	if strings.TrimSpace(subject) == "" {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrUnauthenticated.Code, "未登录或会话已过期", nil),
			"WBP-401-001", locale, surface, "登录状态已失效，请重新登录后再试。")
	}
	return nil
}

// gateIsolation 隔离边界（C22）。判不了即拒绝，绝不 fail-open。
func (s *Service) gateIsolation(ctx context.Context, subject, tenantID, agentID, locale string, surface contract.Surface) error {
	if s.isolator == nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrIsolatorUnavailable.Code,
				"实例与租户隔离器（C22）未装配：隔离判不了的时候一律拒绝", nil),
			"WBP-503-014", locale, surface,
			"安全校验暂时不可用，为避免越权已拒绝本次操作，请稍后重试。")
	}
	if _, err := s.isolator.Scope(ctx, iso.Context{Subject: subject, TenantID: tenantID, AgentID: agentID}); err != nil {
		return errors.Wrap(contract.ErrForbidden.Code, "跨主体访问被隔离器（C22）阻断："+err.Error(), err).
			WithDetail("recovery", s.text(ctx, locale, contract.RecoveryKeyOf("WBP-403-002", surface),
				"你没有这个 Agent 的访问权限，请联系管理员开通。"))
	}
	return nil
}

// gateAuthorize 授权（C26）。不可用即拒绝。
func (s *Service) gateAuthorize(ctx context.Context, action iam.Action, subject, agentID, tenantID, locale string, surface contract.Surface) error {
	if s.authorizer == nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code,
				"授权服务（C26）未装配：授权判不了的时候一律拒绝", nil),
			"WBP-503-015", locale, surface,
			"权限校验暂时不可用，为避免越权已拒绝本次操作，请稍后重试。")
	}
	d, err := s.authorizer.Authorize(ctx, iam.AuthorizeRequest{
		Subject:  subject,
		Action:   action,
		Resource: agmcon.AgentResource(agentID),
		Ctx:      iam.AuthzCtx{TenantID: tenantID, AgentID: agentID},
	})
	// **先看结论再看报错**：C26 在拒绝时会同时给出一个 `Decision` 和一个
	// 错误（两者是同一件事的两种表达）。先判 err 的话，「明确拒绝」
	// 会被报成「判定失败」——界面上就变成「权限校验暂时不可用」，
	// 而真相是「你就是没有权限」，这两句话让用户去做的事完全不同
	// （前者等一会儿重试，后者去找管理员）
	if !d.Allowed {
		reason := d.Reason
		if reason == "" {
			reason = "策略未允许该操作"
		}
		return errors.Wrap(contract.ErrForbidden.Code, "无权访问该 Agent："+reason, nil).
			WithDetail("policy_id", d.PolicyID).
			WithDetail("recovery", s.text(ctx, locale, contract.RecoveryKeyOf("WBP-403-002", surface),
				"你没有这个 Agent 的访问权限，请联系管理员开通。"))
	}
	if err != nil {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrAuthorizerUnavailable.Code, "授权判定失败："+err.Error(), err),
			"WBP-503-015", locale, surface,
			"权限校验暂时不可用，为避免越权已拒绝本次操作，请稍后重试。")
	}
	return nil
}

// requireAgent Agent 存在性判定，**排在授权之后**。
func (s *Service) requireAgent(ctx context.Context, agentID, tenantID, locale string, surface contract.Surface) (contract.AgentRef, error) {
	if s.agents == nil {
		// 台账来源未装配：**不猜存在**。猜一个存在等于让每一次提问
		// 都打到一个可能根本不存在的 Agent 上，而界面上什么都不会显示
		return contract.AgentRef{}, s.recovery(ctx,
			errors.Wrap(contract.ErrBackendUnavailable.Code,
				"Agent 台账（C14）未装配：判不了这个 Agent 存不存在", nil),
			"WBP-503-004", locale, surface,
			"暂时无法确认这个 Agent 是否可用，请稍后重试。")
	}
	ref, ok, err := s.agents.Exists(ctx, agentID)
	if err != nil {
		return contract.AgentRef{}, s.recovery(ctx,
			errors.Wrap(contract.ErrBackendUnavailable.Code,
				"Agent 台账查询失败："+err.Error(), err),
			"WBP-503-004", locale, surface,
			"暂时无法确认这个 Agent 是否可用，请稍后重试。")
	}
	if !ok {
		return contract.AgentRef{}, errors.Wrap(contract.ErrNotFound.Code, "Agent "+agentID+" 不存在", nil)
	}
	if ref.TenantID != "" && tenantID != "" && ref.TenantID != tenantID {
		// 存在但属于别的租户：**报无权而不是报不存在**——
		// 「有这个 Agent，但不是你的」与「没有这个 Agent」是两件事
		return contract.AgentRef{}, errors.Wrap(contract.ErrForbidden.Code,
			"Agent "+agentID+" 不属于当前租户", nil)
	}
	// 只拦**确定不可用**的三态（suspended / retired / discarded）：
	// draft / configuring / ready 仍放行，与网关 `invoke` 侧同一张表。
	if why, blocked := blockedAgentStates[ref.Status]; blocked {
		return contract.AgentRef{}, s.recovery(ctx,
			errors.Wrap(contract.ErrAgentNotConfigured.Code,
				"Agent "+agentID+" 处于 "+ref.Status+" 态，不能请教", nil).
				WithDetail("status", ref.Status),
			string(contract.ErrAgentNotConfigured.Code), locale, surface, why)
	}
	return ref, nil
}

// blockedAgentStates 请教入口明确拒绝的生命周期状态（4.7 八态的子集）。
//
// 只收**确定不可用**的三态：
//   - `suspended`：管理员主动停用（可恢复，重新启用即可）
//   - `retired` / `discarded`：终态，不会再回来
//
// 同一张表在网关 `invoke` 侧也有一份，两处字面值必须一致；
// 对不齐的表现是「工作台拒绝、网关放行」。
var blockedAgentStates = map[string]string{
	"suspended": "这个 Agent 已被管理员停用，需要重新启用后才能请教。",
	"retired":   "这个 Agent 已退役，不能再请教。",
	"discarded": "这个 Agent 已被放弃，不能再请教。",
}

// ---------- Ask ----------

// Ask 发起一次请教。
func (s *Service) Ask(ctx context.Context, req contract.AskRequest) (contract.AskResult, error) {
	started := s.now()
	if err := s.requireSubject(ctx, req.Subject, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, err
	}
	req.Normalize()
	if err := req.Validate(); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, err
	}
	if s.store == nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "工作台存储未装配", nil)
	}

	if err := s.gateIsolation(ctx, req.Subject, req.TenantID, req.AgentID, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionExecute, req.Subject, req.AgentID, req.TenantID, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, err
	}
	if _, err := s.requireAgent(ctx, req.AgentID, req.TenantID, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, err
	}

	if s.backend == nil {
		s.count(contract.MetricErrorTotal)
		return contract.AskResult{}, s.recovery(ctx,
			errors.Wrap(contract.ErrGatewayUnavailable.Code, "后端出口（C16）未装配", nil),
			"WBP-503-007", req.Locale, req.Surface, "后端服务暂不可用，请稍后重试。")
	}

	taskID := s.idF()
	rec := contract.NewTaskRecord(taskID, req, s.now())
	res, err := s.backend.Invoke(ctx, contract.BackendRequest{
		AgentID:  req.AgentID,
		Input:    map[string]any{"question": req.Question},
		TraceID:  rec.TraceID,
		TenantID: req.TenantID,
		Subject:  req.Subject,
	})
	if err != nil {
		s.count(contract.MetricErrorTotal)
		// 下游**拒绝**不等于下游**没响应**。C14/C17 对「节点缺必填配置」
		// 「流程不成图」给的是 4xx 语义的拒绝：改配置能解决，重试不会。
		// 原样包成 503「稍后重试」，用户就会在一个只能靠改装配解决的问题上
		// 等一个永远不会来的重试（实测：界面只剩 `RTM-422-002`）。
		if refusal, code, fallback := backendRefusal(err); refusal != nil {
			return contract.AskResult{}, s.recovery(ctx, refusal, code, req.Locale, req.Surface, fallback)
		}
		return contract.AskResult{}, s.recovery(ctx,
			errors.Wrap(contract.ErrBackendUnavailable.Code, "发起执行失败："+err.Error(), err),
			"WBP-503-004", req.Locale, req.Surface, "后端暂时没有响应，请稍后重试；问题内容已保留。")
	}

	rec.RunID = res.RunID
	rec.Task.State = res.State
	rec.Task.Error = res.Error
	// 流程来路原样带进句柄：后端说了这一份是装出来的还是
	// 开发态临时那份，界面就得如实转述——**本组件不猜、也不替它归因**
	rec.Task.FlowID = res.FlowID
	rec.Task.FlowRef = res.FlowRef
	rec.Task.FlowSource = res.FlowSource
	// 回答正文由执行引擎带出；本组件只搬运，不改写、不缩写。
	rec.Task.Answer = res.Answer
	rec.Task.UpdatedAt = s.now()
	if err := s.store.PutTask(ctx, rec); err != nil {
		// 执行已经真的发出去了：这里失败只告警，**绝不回滚**——
		// 删掉台账等于让一次已发生的执行变成没人知道的孤儿
		s.warn(ctx, "任务 "+taskID+" 已发起但台账写不进去："+err.Error())
	}

	s.count(contract.MetricAskTotal)
	s.observe(contract.MetricLatencyMS, float64(s.now().Sub(started).Milliseconds()))
	return contract.AskResult{Task: rec.Task}, nil
}

// backendRefusal 把「下游拒绝」（改装配能解决）从「下游没响应」里分出来。
//
// 只认 400 / 422 两类：它们是**调用侧可修**的拒绝（流程不成图、节点缺必填项）。
// 其余一律留给 503 分支——把不认识的错误也归成「去改配置」，等于把真正的
// 依赖故障说成用户的错；反过来把可修的拒绝归成 503，用户会一直等重试。
// 两个方向都错，所以这里**只放行明确认得的两种**，其余不猜。
//
// 多认一种：**模型不存在**（`MDL-404-002`）。它既不是「装配缺
// 必填项」也不是「后端没响应」——模型被从 `models.json` 里删掉了，而实例的
// 装配事实仍指着它。
func backendRefusal(err error) (*errors.Error, string, string) {
	down, ok := errors.As(err)
	if !ok {
		return nil, "", ""
	}
	if string(down.Code) == "MDL-404-002" {
		out := errors.Wrap(contract.ErrAgentModelMissing.Code,
			"这个 Agent 绑定的模型已经不在本机配置里："+down.Message, err).
			WithDetail("downstream_code", string(down.Code))
		return out, "WBP-422-021",
			"它装配时用的模型被从模型配置里删掉了。把那个模型加回 config/models.json " +
				"（或换一个还在的模型后重建这个 Agent）再试；重试不会让它变好。"
	}
	switch down.Code.Category() {
	case errors.BadRequest, errors.Unprocessable:
		out := errors.Wrap(contract.ErrAgentNotConfigured.Code,
			"这个 Agent 的装配还没完成，跑不起来："+down.Message, err).
			WithDetail("downstream_code", string(down.Code))
		return out, "WBP-422-020",
			"这个 Agent 的装配里还有必填配置没填完，请管理员补齐后再试；重试不会让它变好。"
	}
	return nil, "", ""
}

// gateOwnership 台账归属判定。
//
// **不能用请求里带的主体去顶**：那等于让调用方自己声明自己是谁。
// 判定只能拿台账里记的那一次发起者去比。
func (s *Service) gateOwnership(ctx context.Context, rec contract.TaskRecord, subject, tenantID, locale string, surface contract.Surface) error {
	if rec.Subject != subject {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrForbidden.Code, "该任务不是本次主体发起的", nil),
			"WBP-403-002", locale, surface, "只能查看自己发起的任务。")
	}
	if rec.TenantID != tenantID {
		return s.recovery(ctx,
			errors.Wrap(contract.ErrForbidden.Code, "该任务不属于当前租户", nil),
			"WBP-403-002", locale, surface, "只能查看本租户内的任务。")
	}
	return nil
}

// ---------- GetTask ----------

// GetTask 查一次任务的状态。
func (s *Service) GetTask(ctx context.Context, req contract.GetTaskRequest) (contract.TaskHandle, error) {
	if err := s.requireSubject(ctx, req.Subject, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, err
	}
	req.Normalize()
	if err := req.Validate(); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, err
	}
	if s.store == nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "工作台存储未装配", nil)
	}
	rec, ok, err := s.store.GetTask(ctx, req.TaskID)
	if err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "任务台账读不出来："+err.Error(), err)
	}
	if !ok {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, errors.Wrap(contract.ErrNotFound.Code, "任务 "+req.TaskID+" 不存在", nil)
	}
	if err := s.gateOwnership(ctx, rec, req.Subject, req.TenantID, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, err
	}
	if err := s.gateAuthorize(ctx, iam.ActionRead, req.Subject, rec.Task.AgentID, req.TenantID, req.Locale, req.Surface); err != nil {
		s.count(contract.MetricErrorTotal)
		return contract.TaskHandle{}, err
	}

	// 未到终态时向后端刷一次最新状态。
	//
	// **刷不出来不报错**：台账里的状态是可用的事实，只是可能不是最新的。
	// 为了「最新」而把一次可用的查询变成错误，正是「空白页」的另一种写法。
	if !rec.Task.State.Terminal() && rec.RunID != "" && s.backend != nil {
		if tr, err := s.backend.Trace(ctx, rec.RunID); err != nil {
			s.warn(ctx, "任务 "+req.TaskID+" 的状态刷新失败："+err.Error())
		} else {
			rec.Task.State = tr.State
			rec.Task.Error = tr.Error
			rec.Task.Answer = tr.Answer
			rec.Task.UpdatedAt = s.now()
			rec.Task.Paused = pauseViewOf(tr)
			if err := s.store.PutTask(ctx, rec); err != nil {
				s.warn(ctx, "任务 "+req.TaskID+" 状态回写失败："+err.Error())
			}
		}
	}
	return rec.Task, nil
}

// pauseViewOf 把后端轨迹里的挂起事实翻成句柄上那一小块。
//
// 只在 paused 时给：不是挂起态却挂着一个「挂起节点」，界面会把一次正常执行
// 画成等人处理。节点为空时同样不给——**说不清停在哪，就别假装知道**。
func pauseViewOf(tr contract.BackendTrace) *contract.PauseView {
	if tr.State != contract.StatePaused || tr.Node == "" {
		return nil
	}
	return &contract.PauseView{Node: tr.Node, Since: tr.Since}
}

// ---------- 健康 ----------

// Health 三态健康检查（**逐项点名**，不说一句笼统的「依赖未装配」）。
func (s *Service) Health() health.Report {
	checks := []health.Check{}
	add := func(name, detail string, st health.Status, kind ...health.Kind) {
		c := health.Check{Name: name, Status: st, Detail: detail}
		if len(kind) > 0 {
			c.Kind = kind[0]
		}
		checks = append(checks, c)
	}

	if s.store == nil {
		add("store", "工作台存储未装配", health.Down)
	} else {
		add("store", "工作台存储已装配", health.Healthy)
	}
	if s.backend == nil {
		add("backend", "后端出口（C16）未装配", health.Down)
	} else {
		add("backend", "后端出口已装配", s.backend.Health().Status)
	}
	if s.isolator == nil {
		add("isolator", "实例与租户隔离器（C22）未装配", health.Down)
	} else {
		add("isolator", "隔离器已装配", health.Healthy)
	}
	if s.authorizer == nil {
		add("authorizer", "授权服务（C26）未装配", health.Down)
	} else {
		add("authorizer", "授权服务已装配", health.Healthy)
	}
	// Agent 台账只影响「Agent 存不存在」这一条判定。
	if s.agents == nil {
		add("agents", "Agent 台账（C14）未装配，存在性判定不可用", health.Degraded, health.KindCapability)
	} else {
		add("agents", "Agent 台账已装配", health.Healthy)
	}
	// 本地化只影响文案措辞。
	if s.localizer == nil {
		add("localizer", "本地化服务（C29）未装配，提示用兜底文本", health.Degraded, health.KindCapability)
	} else {
		add("localizer", "本地化服务已装配", health.Healthy)
	}

	s.mu.Lock()
	last := s.lastErr
	s.mu.Unlock()
	if last != "" {
		add("last_error", last, health.Degraded)
	}
	return health.Aggregate(contract.Component, checks...)
}

// 编译期断言：本实现满足对外契约。
var _ contract.Service = (*Service)(nil)
