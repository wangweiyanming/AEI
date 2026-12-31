package boot

import (
	"context"
	"strings"
	"sync"

	cre "github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/platform/errors"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// 流程来路的两个取值。
const (
	// FlowSourceSpec 按装配事实生成的那一份（`AgentInstance.flow_spec` → C17 的 `Resolve`）。
	FlowSourceSpec = "spec"
	// FlowSourceDev 开发态那个最小流程（显式降级，**必须自报**）。
	FlowSourceDev = "dev"
)

// flowOrigin 一次「按 Agent 取流程」的结果。
//
// 三个字段同进同出：`ID` 与 `Ref` 是 7.3 第 5 项的判据（三条入口必须拿到同一个
// `flow_id` 与同一个指纹），`Source` 是「这一份是不是装出来的那一份」。
// 只回 `Flow` 的话，调用方拿到的是一份**看起来对**的流程：
// 它跑得动、也有结论，但没人知道它是不是这个 Agent 该跑的那一份。
type flowOrigin struct {
	// Flow 这次真正要跑的流程定义。
	Flow rtm.Flow
	// ID 流程标识（同一 Agent 的三条入口必须拿到同一个）。
	ID string
	// Ref 流程引用（`flow://<生成器版本>/<指纹>`）；降级时为空。
	//
	// **降级时留空而不是编一个**：编出来的引用能被核对、却对不上任何一份装配
	// 事实——那比空着更糟，空着至少一眼看出「这份没有来路」。
	Ref string
	// Source `spec` 或 `dev`。
	Source string
}

// flowAsk 一次取流程的输入（三条入口把自己的身份带进来，审计与降级留痕才有主语）。
type flowAsk struct {
	// AgentID 目标 Agent；为空表示这次调用没有指名 Agent。
	AgentID string
	// TenantID 租户（审计与告警的隔离维度）。
	TenantID string
	// Subject 发起主体（写进降级留痕，说明是谁这一路降的级）。
	Subject string
	// Entry 调用入口（`C15` / `C16` / `旧C52`）：降级留痕要说清是哪条入口。
	Entry string
	// Dev 降级时用的最小流程；**由调用方给**——三条入口的入参形状各不相同
	// （提问是 `question`、触发载荷是 `value`），最小流程只能由知道入参的那一侧给。
	Dev rtm.Flow
}

// flowOfAgent 按 Agent 取流程——C15 / C16 / 旧C52 三条运行入口的**唯一来路**。
//
// 为什么要有这一层：三条入口原来各自拼一份最小流程，于是同一个 Agent 在界面上、
// 接口上、定时触发里跑的是三份不同的东西。**"看起来都能跑"是这件事最难被发现的地方**
// ——三份流程都出结论，没有一个环节会报错。
//
// 判定顺序固定：
//
//	有没有台账可问 → 有没有指名 Agent → Agent 在不在 → 有没有装配事实
//	→ 按事实重算 → 与装配时记下的引用比对
//
// 前四步任何一步不成立都**降级并自报**；第五、六步不成立是**报错不退**：
// 装配事实在却算不出流程、算出来的与当初那一份不一致，都说明装配这一侧出了问题，
// 换个流程跑只会把问题藏起来。
func (s *System) flowOfAgent(ctx context.Context, ask flowAsk) (flowOrigin, error) {
	dev := flowOrigin{Flow: ask.Dev, ID: ask.Dev.ID, Source: FlowSourceDev}

	svc := s.creatorService()
	if svc == nil {
		s.noteDevFlow(ask, "Agent 台账（C14）未装配")
		return dev, nil
	}
	if ask.AgentID == "" {
		s.noteDevFlow(ask, "请求未指名 Agent")
		return dev, nil
	}
	inst, err := svc.GetAgent(ctx, ask.AgentID)
	if err != nil {
		if e, ok := errors.As(err); ok && string(e.Code) == string(cre.ErrAgentNotFound.Code) {
			// 台账里没有这个实例。「没有装配事实」与「台账查不了」必须分开：
			// 后者是本组件故障（报错），前者本来就只能降级
			s.noteDevFlow(ask, "台账里没有这个 Agent："+ask.AgentID)
			return dev, nil
		}
		return flowOrigin{}, err
	}
	if inst.FlowSpec == nil {
		s.noteDevFlow(ask, "实例没有装配事实（早于带装配事实的版本，或回滚到没有事实的那一版）")
		return dev, nil
	}
	if s.Runtime == nil || s.Runtime.Engine == nil {
		// **不降级**：事实在，说明这个 Agent 本该按装配跑；引擎没装是装配缺口，
		// 换一份最小流程跑出来的是另一件事
		return flowOrigin{}, errors.Wrap(rtm.ErrDependency.Code,
			"执行引擎（C17）未装配：装配事实在，但算不出流程", nil)
	}
	res, err := s.Runtime.Engine.Resolve(ctx, rtm.ResolveRequest{Spec: *inst.FlowSpec})
	if err != nil {
		return flowOrigin{}, err
	}
	if want := inst.FlowRef; want != "" && want != res.Ref {
		// 生成规则换代 vs 装配事实被改：**同一个比对，两种含义**。
		//
		// `FlowRef` 的形态是 `flow://<生成器版本>/<指纹>`，版本位存在的理由
		// 就是「换一版生成规则算出来的就是另一份流程」（见 FlowRef 注释）。
		// 但此前这里只比整串，于是**任何一次生成规则升级**都会让存量实例
		// 全部 `ErrFlowDrift`：装配事实一个字没变，却因为规则换代跑不了。
		// 把检出接进 llm 提示词正好撞上这一条（config 进指纹）。
		//
		// 分开判：版本不同 = 规则换代 ⇒ 放行，按新规则重建（留一条可观测
		// 记录）；版本相同而指纹不同 = 装配事实真变了 ⇒ 照旧报错。
		// 后一半不能放宽——那正是 5.10.3 要防的事。
		if !flowRefSuperseded(want, res.Ref) {
			return flowOrigin{}, errors.Wrap(rtm.ErrFlowDrift.Code,
				"流程引用与装配记录不一致：装配记录 "+want+"，本次重算 "+res.Ref+
					"（同一生成器版本内指纹变了 = 装配事实被改过，这一份从未跑过）", nil)
		}
		s.noteFlowRebuilt(ask.AgentID, want, res.Ref)
	}
	return flowOrigin{Flow: res.Flow, ID: res.Flow.ID, Ref: res.Ref, Source: FlowSourceSpec}, nil
}

// flowRefSuperseded 判断「重算出来的引用」是不是**新一代生成规则**的产物。
//
// 任一侧解析不出就退回「不是换代」：解析不出时宁可报 drift，也不要把一份
// 来路不明的引用当成可放行——那等于把 5.10.3 的校验悄悄关掉。
func flowRefSuperseded(want, got string) bool {
	w, ok1 := flowRefVersion(want)
	g, ok2 := flowRefVersion(got)
	if !ok1 || !ok2 {
		return false
	}
	return w != g
}

// flowRefVersion 取 `flow://<ver>/<fp>` 里的版本段。
func flowRefVersion(ref string) (string, bool) {
	const prefix = "flow://"
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	rest := ref[len(prefix):]
	i := strings.Index(rest, "/")
	if i <= 0 || i == len(rest)-1 {
		return "", false
	}
	return rest[:i], true
}

// noteFlowRebuilt 记一次「按新生成规则重建」（同一 Agent 的同一对引用只记一次）。
//
// 不静默：换代时「这一份从未跑过」依然成立——新流程确实从没跑过。
// 区别只在它**不是错误**，而是升级的必然结果。每个请求记一条会把日志淹掉，
// 所以按「Agent + 这一对引用」去重。
func (s *System) noteFlowRebuilt(agentID, was, now string) {
	if s == nil {
		return
	}
	if _, loaded := s.flowRebuilds.LoadOrStore(agentID+"|"+was+"|"+now, struct{}{}); loaded {
		return
	}
	if s.alerts != nil {
		s.alerts.emit("info", "流程按新生成规则重建（Agent "+agentID+"）："+was+" → "+now)
	}
}

// creatorService 取 Agent 台账（C14）；未装配返回 nil。
//
// 返回最小接口而不是 `*creator.Service`：装配层只要 `GetAgent`，多要一个方法
// 就把两条路径绑在一起了。
func (s *System) creatorService() interface {
	GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, error)
} {
	if s == nil || s.Creator == nil || s.Creator.Service == nil {
		return nil
	}
	return s.Creator.Service
}

// noteDevFlow 记一次开发态降级（**显式、带原因、同一 Agent 只告警一次**）。
//
// 三条入口每次调用都会走这里，因此不能每次都告警：一个开发态部署里每个请求都
// 降级，逐次告警会把真正该看的告警淹掉。计数每跳都加（"降了多少次"是个真问题），
// 告警只在第一次发（"从什么时候开始降"才是要看的那一条）。
func (s *System) noteDevFlow(ask flowAsk, reason string) {
	if s == nil {
		return
	}
	if s.Registry != nil {
		s.Registry.Counter("aei_flow_source_dev_total").Add(1)
	}
	key := ask.Entry + "|" + ask.AgentID
	s.devFlowOnce.mu.Lock()
	if s.devFlowOnce.seen == nil {
		s.devFlowOnce.seen = map[string]bool{}
	}
	first := !s.devFlowOnce.seen[key]
	s.devFlowOnce.seen[key] = true
	s.devFlowOnce.mu.Unlock()
	if !first || s.alerts == nil {
		return
	}
	who := ask.Subject
	if who == "" {
		who = "（未带主体）"
	}
	s.alerts.emit("warn", "流程降级为开发态 flow_source=dev："+ask.Entry+
		" 取的 Agent "+ask.AgentID+"（租户 "+ask.TenantID+"，主体 "+who+"），原因："+reason)
}

// devFlowOnce 降级告警的去重表（按「入口 + Agent」）。
type devFlowOnce struct {
	mu   sync.Mutex
	seen map[string]bool
}
