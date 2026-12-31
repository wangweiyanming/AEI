package boot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	vaultenv "github.com/aei/aei/internal/governance/vault/impl/envelope"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	gwx "github.com/aei/aei/internal/interaction/gateway/contract"
	"github.com/aei/aei/internal/interaction/gateway/impl/gateway"
	gwmem "github.com/aei/aei/internal/interaction/gateway/impl/memstore"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
)

// Gateway 开放接口网关（C16）。
type Gateway struct {
	Service *gateway.Service
}

// wireGateway 装配开放接口网关。
//
// 排在配置向导（旧C49）之后，是 **B7 的第四段（末位）**：它是 L5 里唯一
// 面向**系统外部**的入口，前面那些组件装完之后，它才有一整套可被调用的
// 目标（Agent 台账 C14、配置 旧C37、执行 C17）。
//
// 八个端口，其中四个是 fail-closed，缺一个就不开：
//
//   - **C17 执行引擎**（`sys.Runtime.Engine`）：直连。网关自己没有执行能力，
//     引擎不在位时它编不出一个「看起来跑过了」的结果
//   - **C26 身份与访问**（`sys.IAM`）：直连，**两个方法都要**。
//     `Authenticate` 把 API 密钥换成主体（主体只能由它给出），
//     `Authorize` 判 `execute`（四类必检操作之一，泛化授权放行不了）
//   - **C22 隔离**（`sys.Isolation`）：直连，跨租户调用一律拒绝
//   - **C24 配额**（`sys.Cache`）：只取 `Incr` 这一个行为。
//     不做成组件内部计数器：进程内计数在多副本部署下等于把配额翻 N 倍
//
// 四个软端口：
//
//   - **C20 凭据**（`sys.Vault`）：回调签名要用密钥，而**密钥原文不得离开 C20**。
//     只授予 `cb/` 前缀——订阅上的 `secret_ref` 必须落在这个前缀下
//   - **C29 本地化**（`sys.Localization`）与 **C21 审计**（`sys.Audit`）：
//     与其余组件同一对适配器。审计尤其不能少：**被拒的请求根本没进执行层**，
//     C17 那边看不到，「谁从外面调了哪个 Agent、被拒了没有」只有网关记得下来
//   - **回调投递出口**：本版接一个真实的 HTTP 投递器（见 `gatewayDispatcher`）
//
// 两处如实留空，并在健康态里点名：
//
//   - **流式通道**：C17 单机形态没有流，因此不装配。要了流的请求一律
//     `OAG-503-018`，不给一个连不上的假端点
//   - **结果载荷**：C17 的 `RunHandle` / `RunTrace` 都不带节点输出（只带
//     `io_refs`），所以这一层把 `ExecutionResult.Result` 如实留空——
//     不去轨迹里拼一个「看起来像结果」的字符串
//
// 生产替换点：`gwmem`（接 C23）。
func (s *System) wireGateway() (*Gateway, error) {
	// 五个 fail-closed 端口缺一个就不开：装一个「只会回 503 的网关」，
	// 只是把故障点往后挪一层——外面看到的仍然是「网关不能用」，
	// 而排障的人要多查一个组件才知道真正缺的是谁
	if s.IAM == nil {
		return nil, errors.Wrap(gwx.ErrAuthorizerUnavailable.Code,
			"身份与访问（C26）未装配：开放接口网关（C16）不开", nil)
	}
	if s.Isolation == nil {
		return nil, errors.Wrap(gwx.ErrIsolatorUnavailable.Code,
			"实例与租户隔离器（C22）未装配：开放接口网关（C16）不开", nil)
	}
	if s.Runtime == nil || s.Runtime.Engine == nil {
		return nil, errors.Wrap(gwx.ErrExecutorUnavailable.Code,
			"执行引擎（C17）未装配：开放接口网关（C16）不开", nil)
	}

	opts := []gateway.Option{
		gateway.WithStore(gwmem.New()),                                       // 台账（生产替换点 C23）
		gateway.WithExecutor(gatewayExecutor{sys: s, eng: s.Runtime.Engine}), // C17
		gateway.WithAuthorizer(gatewayAuthorizer{svc: s.IAM}),                // C26
		gateway.WithIsolator(s.Isolation),                                    // C22
		gateway.WithDispatcher(newGatewayDispatcher()),                       // 回调出口
		gateway.WithAuditor(ruleAudit{sink: s.auditOut()}),                   // C21
		gateway.WithAlerter(alertAdapter{emit: s.alerts.emit}),
		gateway.WithMetrics(s.Registry),
	}
	if s.Cache != nil {
		opts = append(opts, gateway.WithQuota(gatewayQuota{cache: s.Cache})) // C24
	}
	// C14 是**软**端口：缺了退化为「不判目标是否存在」（健康态点名），
	// 而不是把所有调用都拒掉。它不是安全边界——安全由鉴权与隔离守
	if s.Creator != nil && s.Creator.Service != nil {
		opts = append(opts, gateway.WithAgents(gatewayAgents{creator: s.Creator.Service}))
	}
	if s.Vault != nil {
		s.Vault.Grant("cb/", gwx.Component) // C20：只给回调密钥这一条路径
		opts = append(opts, gateway.WithSecrets(gatewaySecrets{v: s.Vault}))
	}
	if s.Localization != nil {
		opts = append(opts, gateway.WithLocalizer(s.Localization)) // C29
	}
	return &Gateway{Service: gateway.New(opts...)}, nil
}

// Health 健康报告。
func (g *Gateway) Health() health.Report {
	if g == nil || g.Service == nil {
		return health.Aggregate(gwx.Component, health.Check{
			Name: "service", Status: health.Down, Detail: "开放接口网关（C16）未装配",
		})
	}
	return g.Service.Health()
}

func (g *Gateway) healthReports() []health.Report {
	return []health.Report{g.Health()}
}

// ---------- 适配器 ----------

// gatewayAuthorizer 身份与访问适配器（C26）。
//
// 把 API 密钥原样交给 C26 去换主体：**网关不认密钥**，也不自己去查一份
// 密钥表。密钥的签发与认账落在同一个组件里，吊销才是立刻生效的。
type gatewayAuthorizer struct {
	svc interface {
		Authenticate(ctx context.Context, c iam.Credential) (iam.Session, error)
		Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
	}
}

func (a gatewayAuthorizer) Authenticate(ctx context.Context, c iam.Credential) (iam.Session, error) {
	if a.svc == nil {
		return iam.Session{}, errors.Wrap(gwx.ErrAuthorizerUnavailable.Code, "身份与访问（C26）未装配", nil)
	}
	return a.svc.Authenticate(ctx, c)
}

func (a gatewayAuthorizer) Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	if a.svc == nil {
		return iam.Decision{}, errors.Wrap(gwx.ErrAuthorizerUnavailable.Code, "身份与访问（C26）未装配", nil)
	}
	return a.svc.Authorize(ctx, req)
}

// gatewayExecutor 执行引擎适配器（C17）。
//
// **不编流程**：跑哪一份由 `flowOfAgent`
// 问 C14 的装配事实得出，本适配器只负责把同一份流程送到 C17。
// 网关自己拼一份 flow 去跑，跑出来的与真正生效的那份不是同一份——
// 这正是「同一个 Agent 在界面上与接口上跑出两种结果」的来源。
// 没有装配事实时降级到 `askFlow` 那份最小流程，并由 `flow_source=dev` 自报。
type gatewayExecutor struct {
	// sys 用来取「这个 Agent 该跑哪一份流程」（`flowOfAgent`）。
	// 网关与 C17 同处一端、与 C14 一个在 L5 一个在 L4，流程来路只能经装配层问
	sys *System
	eng interface {
		Run(ctx context.Context, req rtm.RunRequest) (rtm.RunHandle, error)
		Abort(ctx context.Context, req rtm.AbortRequest) (rtm.RunHandle, error)
		Trace(ctx context.Context, runID string) (rtm.RunTrace, error)
		Health() health.Report
	}
}

func (e gatewayExecutor) InvokeAgent(ctx context.Context, req gwx.ExecutionRequest) (gwx.ExecutionResult, error) {
	if e.eng == nil {
		return gwx.ExecutionResult{}, errors.Wrap(gwx.ErrExecutorUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	origin, err := e.sys.flowOfAgent(ctx, flowAsk{
		AgentID:  req.AgentID,
		TenantID: req.TenantID,
		Subject:  req.Subject,
		Entry:    "C16",
		Dev:      askFlow(),
	})
	if err != nil {
		return gwx.ExecutionResult{}, err
	}
	taskID := ids.NewV7().String()
	h, err := e.eng.Run(ctx, rtm.RunRequest{
		Flow: origin.Flow,
		Input: rtm.Input{
			TaskID: taskID,
			// 入参原样透传：网关的 `input` 是调用方的接口体，
			// 里面该有哪些键由流程的入口约定决定，装配层**不替它编**
			Payload:  req.Input,
			TraceID:  req.TraceID,
			AgentID:  req.AgentID,
			TenantID: req.TenantID,
		},
	})
	if err != nil {
		return gwx.ExecutionResult{}, err
	}
	return gwx.ExecutionResult{
		TaskID: h.RunID,
		State:  gwx.TaskState(h.State),
		Error:  h.Error,
		FlowID: origin.ID, FlowRef: origin.Ref, FlowSource: origin.Source,
	}, nil
}

func (e gatewayExecutor) TraceTask(ctx context.Context, taskID string) (gwx.ExecutionTrace, error) {
	if e.eng == nil {
		return gwx.ExecutionTrace{}, errors.Wrap(gwx.ErrExecutorUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	tr, err := e.eng.Trace(ctx, taskID)
	if err != nil {
		return gwx.ExecutionTrace{}, err
	}
	// `config_fingerprint` 空着：C17 的轨迹里没有这一项。
	// 编一个出来之后，「这次跑的是不是确认过的那份配置」就只剩一句话在守
	return gwx.ExecutionTrace{
		TaskID: tr.RunID,
		State:  gwx.TaskState(tr.State),
	}, nil
}

func (e gatewayExecutor) AbortTask(ctx context.Context, taskID, reason string) (gwx.ExecutionResult, error) {
	if e.eng == nil {
		return gwx.ExecutionResult{}, errors.Wrap(gwx.ErrExecutorUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	h, err := e.eng.Abort(ctx, rtm.AbortRequest{RunID: taskID, Reason: reason})
	if err != nil {
		return gwx.ExecutionResult{}, err
	}
	return gwx.ExecutionResult{
		TaskID: h.RunID,
		State:  gwx.TaskState(h.State),
		Error:  h.Error,
	}, nil
}

func (e gatewayExecutor) Health() health.Report {
	if e.eng == nil {
		return health.Aggregate(gwx.Component, health.Check{
			Name: "executor", Status: health.Down, Detail: "执行引擎（C17）未装配",
		})
	}
	return e.eng.Health()
}

// gatewayAgents Agent 台账适配器（C14）。
//
// 「这个 Agent 在不在」只问一次、只问唯一的台账：网关不自己记一份。
// 记了一份之后，「Agent 已退役」要两边同步，而不同步的那天，
// 外部系统的调用会一直打到一个已经不在的目标上，而且每次都得到「成功了」。
type gatewayAgents struct {
	creator interface {
		GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, error)
	}
}

func (a gatewayAgents) Exists(ctx context.Context, agentID string) (gwx.AgentRef, bool, error) {
	if a.creator == nil {
		return gwx.AgentRef{}, false, errors.Wrap(gwx.ErrAgentsUnavailable.Code, "Agent 台账（C14）未装配", nil)
	}
	inst, err := a.creator.GetAgent(ctx, agentID)
	if err != nil {
		// 「不存在」与「查不了」必须分开（与 C15 同一口径）：
		// 判成不存在会让调用方以为自己的 Agent 被删了，进而去重建一个
		if e, ok := errors.As(err); ok && string(e.Code) == string(cre.ErrAgentNotFound.Code) {
			return gwx.AgentRef{}, false, nil
		}
		return gwx.AgentRef{}, false, err
	}
	return gwx.AgentRef{
		AgentID:  inst.AgentID,
		TenantID: inst.TenantID,
		OwnerID:  inst.OwnerID,
		Status:   string(inst.Status),
	}, true, nil
}

// gatewayQuota 配额适配器（C24）。
//
// 只取 `Incr` 这一个行为：网关要的是「这一次算不算超配额」，
// 而不是一份完整的缓存接口。端口开得越大，替换点就越难对齐
type gatewayQuota struct {
	cache cachecontract.Cache
}

func (q gatewayQuota) Incr(ctx context.Context, req cachecontract.IncrRequest) (cachecontract.IncrResult, error) {
	if q.cache == nil {
		// 判不了就按限流处理：在一个出故障的配额后面敞开执行层，
		// 比让调用方稍后再来一次要糟得多（与 C16 内部同一口径）
		return cachecontract.IncrResult{Limited: true}, nil
	}
	return q.cache.Incr(ctx, req)
}

// gatewaySecrets 凭据适配器（C20）。
//
// 只把引用换成明文，取完即用、不落任何结构：密钥原文离开 C20 之后
// 唯一该去的地方就是 HMAC 计算。
type gatewaySecrets struct {
	v *vaultenv.Vault
}

func (a gatewaySecrets) Resolve(ctx context.Context, ref string) ([]byte, error) {
	if a.v == nil {
		return nil, errors.Wrap(gwx.ErrSignatureInvalid.Code, "凭据解析（C20）未装配", nil)
	}
	h, err := a.v.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref: ref, Caller: gwx.Component, Subject: gwx.Component,
		TenantID: "platform", // C16 读回调密钥，按平台租户过 C26
	})
	if err != nil {
		return nil, err
	}
	return h.Reveal(), nil
}

// gatewayDispatcher 回调投递出口（真实 HTTP 投递）。
//
// 两处细节是这一层唯一的价值所在：
//
//  1. **不跟随重定向**（`ErrUseLastResponse`）。订阅时判的是原始地址，
//     而一个 302 到 `127.0.0.1` 的对端会让那三条 SSRF 判据当场作废——
//     拦截点必须落在「真正发出去的那一跳」上
//  2. **失败用结果表达而不是错误**：`ok=false` 表示没送到、可重试，
//     由 C16 去累计预算并置 `dead`。这里报一个 error 上来，
//     C16 会把它当成「出口本身坏了」，而这两种情况的处置完全不同
type gatewayDispatcher struct {
	client *http.Client
}

func newGatewayDispatcher() gatewayDispatcher {
	return gatewayDispatcher{client: &http.Client{
		Timeout: gwx.TimeoutCallback,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// 不跟随：见上面第 1 条
			return http.ErrUseLastResponse
		},
	}}
}

func (d gatewayDispatcher) Send(ctx context.Context, req gwx.DispatchRequest) (gwx.DispatchOutcome, error) {
	if d.client == nil {
		return gwx.DispatchOutcome{}, errors.Wrap(gwx.ErrDeliveryDead.Code, "回调投递出口未初始化", nil)
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = gwx.TimeoutCallback
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(req.Envelope)
	if err != nil {
		return gwx.DispatchOutcome{}, errors.Wrap(gwx.ErrDeliveryDead.Code, "回调信封序列化失败", err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(body))
	if err != nil {
		return gwx.DispatchOutcome{}, errors.Wrap(gwx.ErrCallbackURLInvalid.Code, "回调地址无法构造请求", err)
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(gwx.HeaderSignature, req.Envelope.Signature)
	hr.Header.Set(gwx.HeaderTimestamp, strconv.FormatInt(req.Envelope.Ts.Unix(), 10))

	resp, err := d.client.Do(hr)
	if err != nil {
		// 没连上：值得重试（对端可能只是这一刻不在）
		return gwx.DispatchOutcome{OK: false, Error: err.Error(), Retryable: true}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	out := gwx.DispatchOutcome{OK: ok, Status: resp.Status}
	if !ok {
		out.Error = "对端返回 " + resp.Status
		// 4xx 是「这份请求对端不认」，重发一百次也是同一个结果；
		// 5xx 与 429 才是「这一刻不行」
		out.Retryable = resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
	}
	return out, nil
}

// 编译期断言：装配层适配器满足契约端口。
var (
	_ gwx.Executor   = gatewayExecutor{}
	_ gwx.Authorizer = gatewayAuthorizer{}
	_ gwx.Agents     = gatewayAgents{}
	_ gwx.Quota      = gatewayQuota{}
	_ gwx.Secrets    = gatewaySecrets{}
	_ gwx.Dispatcher = gatewayDispatcher{}
)
