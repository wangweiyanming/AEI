package boot

import (
	"context"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
	wbpmem "github.com/aei/aei/internal/interaction/workbench/impl/memstore"
	"github.com/aei/aei/internal/interaction/workbench/impl/portal"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Workbench 工作台与门户（C15）。
type Workbench struct {
	Service *portal.Service
}

// wireWorkbench 装配工作台与门户。
//
// 排在 Agent 创建代理（C14）之后，是 **B7 的第二段**。
// 顺序不是排班而是依赖：C15 要问「这个 Agent 存不存在、属于谁」，
// 而 Agent 台账只有一份，就在 C14 里——排在它前面就没有得可问。
//
// 端口（Lite）：
//
//   - **C22 实例与租户隔离**（`sys.Isolation`）：直连。跨主体访问一律拒绝
//   - **C26 授权**（`sys.IAM`）：直连。发起请教是 `execute`、查任务是 `read`；
//     不可用即 fail-closed
//   - **C29 本地化**（`sys.Localization`）：直连。界面文案经它取词——
//     「界面术语与文档一致」这条验收标准唯一能成立的做法就是文案不硬编码
//   - **C14 Agent 台账**：**延迟适配器**（`portalAgents`，只持 `*System`）。
//     两者同为 L5，同层编译期不得互赖，由装配期抹平。
//     **不复制一份台账**：复制之后「Agent 已退役」要两边同步，
//     而不同步的那一天，界面会继续让人向一个不存在的 Agent 提问
//   - **C16 后端出口**：**尚未落地**（B7 第四段）。开发态用 `portalBackend`
//     把同一形状的调用落到 C17 执行引擎上，**不新增字段、不绕过鉴权**——
//     鉴权与隔离在 C15 侧已经做完，适配器只负责把请求送进去
//   - **告警 / 指标**：与其余组件同一对适配器
//
// 生产替换点：`wbpmem`（接 C23）、`portalBackend`（接真 C16）。
func (s *System) wireWorkbench() (*Workbench, error) {
	// C15 台账持久化：任务此前只存进程内——
	// 重启后任务整路消失。库随进程消亡的演练态保持 wbpmem；
	// portal.Service 无内部缓存，适配器即存储本体，不需要启动 Load。
	var wbStore wbp.Store = wbpmem.New()
	if ls := wireWorkbenchStore(s.storage, s.RDBMS); ls.db != nil {
		wbStore = ls
	}
	opts := []portal.Option{
		portal.WithStore(wbStore),
		portal.WithIsolator(s.Isolation),                    // C22
		portal.WithAuthorizer(portalAuthorizer{svc: s.IAM}), // C26
		portal.WithAlerter(portalAlerter{emit: s.alerts.emit}),
		portal.WithMetrics(s.Registry),
		portal.WithAgents(portalAgents{sys: s}), // C14（延迟适配器）
	}
	if s.Localization != nil {
		opts = append(opts, portal.WithLocalizer(s.Localization)) // C29
	}
	if s.Runtime != nil && s.Runtime.Engine != nil {
		opts = append(opts, portal.WithBackend(portalBackend{sys: s, eng: s.Runtime.Engine})) // C16 → C17（开发态）
	}
	return &Workbench{Service: portal.New(opts...)}, nil
}

// Health 健康报告。
func (w *Workbench) Health() health.Report {
	if w == nil || w.Service == nil {
		return health.Aggregate(wbp.Component, health.Check{
			Name: "service", Status: health.Down, Detail: "工作台与门户（C15）未装配",
		})
	}
	return w.Service.Health()
}

func (w *Workbench) healthReports() []health.Report {
	return []health.Report{w.Health()}
}

// ---------- 适配器 ----------

// portalAgents 是 C14 的延迟适配器（**只持 `*System`**）。
//
// 为什么不直接 `Service` 而要走 `*System`：C14 与本组件同为 L5，
// 直接持有会把两个 L5 组件拖进同一个编译单元，而装配期才能确定谁先谁后。
type portalAgents struct {
	sys *System
}

func (a portalAgents) Exists(ctx context.Context, agentID string) (wbp.AgentRef, bool, error) {
	svc := a.creator()
	if svc == nil {
		return wbp.AgentRef{}, false, errors.Wrap(wbp.ErrBackendUnavailable.Code,
			"Agent 台账（C14）未装配：判不了这个 Agent 存不存在", nil)
	}
	inst, err := svc.GetAgent(ctx, agentID)
	if err != nil {
		// 「不存在」与「查不了」必须分开：查不了要报 503 让界面说
		// 「暂时确认不了」，而不是说「没有这个 Agent」——
		// 后者会让用户以为自己记错了名字
		if e, ok := errors.As(err); ok && string(e.Code) == string(cre.ErrAgentNotFound.Code) {
			return wbp.AgentRef{}, false, nil
		}
		return wbp.AgentRef{}, false, err
	}
	return wbp.AgentRef{
		AgentID:  inst.AgentID,
		TenantID: inst.TenantID,
		OwnerID:  inst.OwnerID,
		Status:   string(inst.Status),
	}, true, nil
}

func (a portalAgents) creator() interface {
	GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, error)
} {
	if a.sys == nil || a.sys.Creator == nil || a.sys.Creator.Service == nil {
		return nil
	}
	return a.sys.Creator.Service
}

// portalAuthorizer 授权适配器。
type portalAuthorizer struct {
	svc interface {
		Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
	}
}

func (a portalAuthorizer) Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	if a.svc == nil {
		return iam.Decision{}, errors.Wrap(wbp.ErrAuthorizerUnavailable.Code, "授权服务（C26）未装配", nil)
	}
	return a.svc.Authorize(ctx, req)
}

// portalAlerter 告警适配器。
type portalAlerter struct {
	emit func(level string, message string)
}

func (a portalAlerter) Alert(_ context.Context, level, message string) {
	if a.emit != nil {
		a.emit(level, message)
	}
}

// portalBackend 后端出口的**开发态**实现：把 C15 的后端调用落到 C17 上。
//
// 它是开发态而不是生产实现，理由有两条：
//  1. 契约卡写的出口是 **C16 开放接口网关**（「统一后端出口」＝界面走的也是
//     对外那一套）。C16 未落地之前没有真的出口可接，而这个适配器让接线
//     与端到端测试先跑起来
//  2. 它**不新增任何字段**、也不绕过鉴权：鉴权与隔离在 C15 侧做完了，
//     适配器只负责把同一形状的请求送进引擎
//
// 生产替换点：`WithBackend` 换成真 C16 的客户端适配器。
type portalBackend struct {
	// sys 用来取「这个 Agent 该跑哪一份流程」。
	//
	// 持 `*System` 而不是只持引擎：流程来路要问 C14 的台账（L5），
	// 而 C15 也在 L5——两个 L5 组件只能经装配层相见
	sys *System
	eng interface {
		Run(ctx context.Context, req rtm.RunRequest) (rtm.RunHandle, error)
		Trace(ctx context.Context, runID string) (rtm.RunTrace, error)
		Health() health.Report
	}
}

// askFlow 开发态最小流程：一个 llm 节点，把提问原样交给模型。
//
// **它是降级路径，不是正常路径**：正常路径按装配事实生成
// （`flowOfAgent` → C17 的 `Resolve`）。这一份只在没有装配事实时顶上，
// 且**必须自报 `flow_source=dev`**——降级伪装成正常，正是 5.10.3 点名的那个缺口。
func askFlow() rtm.Flow {
	return rtm.Flow{
		ID:      "portal-ask",
		Version: "1.0",
		Nodes: []rtm.Node{{
			ID:   "answer",
			Type: rtm.NodeLLM,
			Config: map[string]any{
				"model_ref": DevModelEcho,
				"prompt":    "${input.question}",
			},
		}},
	}
}

// askInput 把界面的提问并进流程的入口约定。
//
// 流程侧（含装配生成的那一份，见 `rtm.DefaultPrompt`）引用 `${input.value}`：
// `value` 是「本次要处理的内容」在流程里的名字。界面这一侧它叫 `question`，
// 两个名字都留着——由配置给的业务提示词引用的仍是 `question`，
// **只补不改**：入参里已经有的键一个都不动。
//
// 只做这一处映射，是因为只有本组件知道「提问」在界面语言里叫什么；
// 网关（C16）的入参形状由调用方决定，装配层不替它编键。
func askInput(in any) any {
	m, ok := in.(map[string]any)
	if !ok {
		return in
	}
	if _, has := m["value"]; has {
		return in
	}
	q, has := m["question"]
	if !has {
		return in
	}
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out["value"] = q
	return out
}

func (b portalBackend) Invoke(ctx context.Context, req wbp.BackendRequest) (wbp.BackendResult, error) {
	if b.eng == nil {
		return wbp.BackendResult{}, errors.Wrap(wbp.ErrBackendUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	origin, err := b.sys.flowOfAgent(ctx, flowAsk{
		AgentID:  req.AgentID,
		TenantID: req.TenantID,
		Subject:  req.Subject,
		Entry:    "C15",
		Dev:      askFlow(),
	})
	if err != nil {
		return wbp.BackendResult{}, err
	}
	h, err := b.eng.Run(ctx, rtm.RunRequest{
		Flow: origin.Flow,
		Input: rtm.Input{
			TaskID:   ids.NewV7().String(),
			Payload:  askInput(req.Input),
			TraceID:  req.TraceID,
			AgentID:  req.AgentID,
			TenantID: req.TenantID,
		},
	})
	if err != nil {
		return wbp.BackendResult{}, err
	}
	return wbp.BackendResult{
		RunID: h.RunID, State: wbp.TaskState(h.State), Error: h.Error,
		FlowID: origin.ID, FlowRef: origin.Ref, FlowSource: origin.Source,
		Answer: h.Answer,
	}, nil
}

func (b portalBackend) Trace(ctx context.Context, runID string) (wbp.BackendTrace, error) {
	if b.eng == nil {
		return wbp.BackendTrace{}, errors.Wrap(wbp.ErrBackendUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	tr, err := b.eng.Trace(ctx, runID)
	if err != nil {
		return wbp.BackendTrace{}, err
	}
	out := wbp.BackendTrace{
		RunID:  runID,
		State:  wbp.TaskState(tr.State),
		Answer: tr.Answer,
	}
	// 挂起节点取自轨迹里**状态为 paused 的那一步**。
	// 找不到就让它空着：拿「最后一个节点」当挂起点是替引擎猜，猜错的那一天
	// 界面会指着一个已经做完的环节让人去等。
	if node, since, ok := pausedStepOf(tr); ok {
		out.Node = node
		out.Since = since
	}
	return out, nil
}

// pausedStepOf 在轨迹里找挂起的那一步。
func pausedStepOf(tr rtm.RunTrace) (string, time.Time, bool) {
	for i := range tr.Steps {
		if tr.Steps[i].Status == rtm.StepPaused {
			return tr.Steps[i].NodeID, tr.Steps[i].StartedAt, true
		}
	}
	return "", time.Time{}, false
}

func (b portalBackend) Health() health.Report {
	if b.eng == nil {
		return health.Aggregate(wbp.Component, health.Check{
			Name: "backend", Status: health.Down, Detail: "执行引擎（C17）未装配",
		})
	}
	return b.eng.Health()
}

// ---------- 对外入口 ----------

func (s *System) workbenchOrErr() (*portal.Service, error) {
	if s.Workbench == nil || s.Workbench.Service == nil {
		return nil, errors.Wrap(wbp.ErrBackendUnavailable.Code, "工作台与门户（C15）未装配", nil)
	}
	return s.Workbench.Service, nil
}

// WorkbenchAsk 发起一次请教。
func (s *System) WorkbenchAsk(ctx context.Context, req wbp.AskRequest) (wbp.AskResult, error) {
	svc, err := s.workbenchOrErr()
	if err != nil {
		return wbp.AskResult{}, err
	}
	return svc.Ask(ctx, req)
}

// WorkbenchGetTask 查一次任务的状态。
func (s *System) WorkbenchGetTask(ctx context.Context, req wbp.GetTaskRequest) (wbp.TaskHandle, error) {
	svc, err := s.workbenchOrErr()
	if err != nil {
		return wbp.TaskHandle{}, err
	}
	return svc.GetTask(ctx, req)
}

// 编译期断言：装配层适配器满足契约端口。
var (
	_ wbp.Agents     = portalAgents{}
	_ wbp.Authorizer = portalAuthorizer{}
	_ wbp.Alerter    = portalAlerter{}
	_ wbp.Backend    = portalBackend{}
)
