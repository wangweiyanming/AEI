// Package boot：智能体执行引擎装配（C17）。
//
// C17 是 3.7 那条执行链的总控：一次请求进来，它按 Agent 的流程定义
// 逐节点跑——模型、工具、技能、经验、校验、派发、分支、并行。
// 它自己**不产生任何业务判断**，也不直接对外部世界动手：
// 每个动作都落到一个下游组件，本组件负责的是"按什么顺序、按什么条件、
// 失败之后怎么办、以及全程留下轨迹"。
//
// 装配顺序上放在最后：它是 L4 的第一个组件，向上没有依赖者，
// 而它需要的下游（C01 / C07 / 旧C26 / C24 / C19）分别在 L2 与 L3 里先行就位。
package boot

import (
	"context"
	"encoding/json"
	"time"

	dchash "github.com/aei/aei/internal/governance/decisionchain/impl/hashchain"
	"github.com/aei/aei/internal/llm/safety/impl/rulescan"
	"github.com/aei/aei/internal/platform/health"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
	"github.com/aei/aei/internal/runtime/agentruntime/impl/engine"
	"github.com/aei/aei/internal/runtime/agentruntime/impl/memstore"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
)

// rtCheckpointTTL 续跑点的存活时间。
//
// 24h 与 旧C49 向导状态的 TTL 同量级：一条流程停在这里等人工回执，
// 隔天再回来续跑是常态；再久就不该指望它还在——半年前的续跑点
// 拿回来接着跑，用的是半年前的上下文，那比重跑一遍更危险。
const rtCheckpointTTL = 24 * time.Hour

// Runtime 是装配后的智能体执行链（**L4 的第一个组件**）。
type Runtime struct {
	Engine *engine.Service // C17
	// Snapshots 执行快照的落点（批次 G）。
	//
	// 单机形态落**进程内本地**：单机形态的硬约束是零外部依赖，而"复盘材料"
	// 不该成为第一条外部依赖。规模化形态把这里换成 C23 / C25 的适配器即可，
	// C17 一行不动（换的是端口，不是实现）。
	Snapshots *memstore.Store
}

// wireRuntime 装配智能体执行引擎。
//
// 八个端口现在就接得上：
//   - `Gateway`   → C01（llm 节点）
//   - `Expertise` → C07（expertise 节点）
//   - `Validator` → 旧C26（validate 节点）
//   - `Clamper`   → 旧C28（dispatch 前的限幅）
//   - `Tools`     → 旧C51（tool 节点，经 `rtTools` 抹平形状）
//   - `Skills`    → 旧C54（skill 节点，经 旧C51 调用）
//   - `Channels`  → 旧C30—旧C33（dispatch 节点）
//   - `Checkpoints` → C24（续跑点）
//   - `Chain`     → C19（流程级结论）
//   - `Signoff`   → 旧C36（dispatch 前的签发，**安全强制**）
//   - `Safety`    → C06（llm 收口的生成侧即时过滤，**安全强制**）
//
// 两个安全强制端口（旧C36 / C06）未装配时，对应节点类型报 `RTM-503-004`
// 并点名——「这个节点跑过了」和「防线不在但看起来跑过了」是两回事。
func (s *System) wireRuntime() (*Runtime, error) {
	snaps := memstore.New()
	svc, err := engine.New(
		// 网关外面套一层「占位解析」：升级前建的实例
		// 在 `FlowSpec` 里钉着 `dev-echo`，而装配事实不可变（改了就是另一份，
		// `flowOfAgent` 会按引用不一致拒绝）。解析放在这一层，占位的含义与
		// 实际发出的模型都能在节点输出里读到，见 `assemblymodel.go`。
		engine.WithGateway(assemblyGateway{next: s.L2.Gateway, sys: s}),
		engine.WithExpertise(s.Expertise.Manager),
		engine.WithCheckpoints(rtCheckpoints{cache: s.Cache, ttl: rtCheckpointTTL}),
		engine.WithChain(s.DecisionChain),
		// 读链口与写链口是同一个对象（C19 的记录器两件事都做），
		// 但**端口分开声明**：回放只需要读，别让只写不读的调用方被迫实现 Query。
		engine.WithChainReader(s.DecisionChain),
		// 过滤（C06）接在 **llm 收口**（安全强制项）。
		engine.WithSafety(s.L2.Safety),
		engine.WithSnapshots(snaps),
		engine.WithSnapshotRetention(rtm.DefaultSnapshotRuns),
		engine.WithAlerter(alertAdapter{emit: s.alerts.emit}),
		engine.WithMetrics(s.Registry),
	)
	if err != nil {
		return nil, err
	}
	return &Runtime{Engine: svc, Snapshots: snaps}, nil
}

// Health 执行链的健康态。
//
// **不在这里 Merge**：本链只有一个组件，合并会把逐项检查（runs / ports / last_error）
// 压成一行，现场就看不到"为什么降级"了。整机汇总时才由 `System.Health` 统一合并。
func (r *Runtime) Health() health.Report {
	if r == nil {
		return health.Aggregate("runtime")
	}
	return r.Engine.Health()
}

// healthReports 返回未合并的逐组件报告（用途见 L2.healthReports 的注释）。
func (r *Runtime) healthReports() []health.Report {
	if r == nil {
		return []health.Report{health.Aggregate("runtime")}
	}
	return []health.Report{r.Engine.Health()}
}

// ---------- C17 对外入口 ----------

// RunAgentFlow 按流程定义启动一次执行（C17）。
//
// **同步执行到终态或挂起才返回**（见 C17 契约的工程口径）：
// 单机形态下不在内部起线程，规模化形态由宿主投递队列，
// 调用方拿到的都是同一个句柄。
func (s *System) RunAgentFlow(ctx context.Context, req rtm.RunRequest) (rtm.RunHandle, error) {
	if req.Input.TenantID == "" {
		req.Input.TenantID = l2Tenant
	}
	return s.Runtime.Engine.Run(ctx, req)
}

// ResumeAgentRun 自最近续跑点继续一次执行（C17）。
func (s *System) ResumeAgentRun(ctx context.Context, req rtm.ResumeRequest) (rtm.RunHandle, error) {
	return s.Runtime.Engine.Resume(ctx, req)
}

// AbortAgentRun 中止一次执行；已派发出去的副作用经 旧C34 补偿（C17）。
func (s *System) AbortAgentRun(ctx context.Context, req rtm.AbortRequest) (rtm.RunHandle, error) {
	return s.Runtime.Engine.Abort(ctx, req)
}

// TraceAgentRun 查一次执行的完整轨迹（C17）。
func (s *System) TraceAgentRun(ctx context.Context, runID string) (rtm.RunTrace, error) {
	return s.Runtime.Engine.Trace(ctx, runID)
}

// CaptureExecutionSnapshot 截一份执行中的快照（C17，批次 G）。
//
// 名字里带上 `Execution`：与本系统已有的 `Snapshot` / `Restore`（C14 装配版本快照）
// 分开。两件事共用一个动词的那天起，就一定会有人拿错。
func (s *System) CaptureExecutionSnapshot(ctx context.Context, req rtm.CaptureRequest) (rtm.ExecutionSnapshot, error) {
	return s.Runtime.Engine.Capture(ctx, req)
}

// GetExecutionSnapshot 按标识读回一份执行快照（C17）。
func (s *System) GetExecutionSnapshot(ctx context.Context, snapshotID string) (rtm.ExecutionSnapshot, error) {
	return s.Runtime.Engine.GetExecutionSnapshot(ctx, snapshotID)
}

// ReplayExecution 由快照重建轨迹并与决策链逐条核对（C17，只读）。
//
// **它不是 `Restore`**：回放不写任何执行状态、不发任何派发，也不支持
// "从快照继续执行"（那件事由 `Resume` + C24 检查点负责）。
func (s *System) ReplayExecution(ctx context.Context, req rtm.ReplayRequest) (rtm.ReplayResult, error) {
	return s.Runtime.Engine.Replay(ctx, req)
}

// ---------- C24 → C17 适配器 ----------

// rtCheckpoints 把 C24 适配成 C17 的续跑点存储。
//
// 存储里放的是 checkpoint 的 JSON：C17 的 `Checkpoint` 是它自己的类型
// （同层投影不跨界复用），由本适配器负责翻译——换 C23 时只改这一处。
type rtCheckpoints struct {
	cache cachecontract.Cache
	ttl   time.Duration
}

// rtKeyPrefix 续跑点的键前缀（C24 要求键以 `aei:` 开头）。
const rtKeyPrefix = "aei:runtime:cp:"

func rtKey(runID string) string { return rtKeyPrefix + runID }

func (a rtCheckpoints) Save(ctx context.Context, runID string, cp rtm.Checkpoint) error {
	if a.cache == nil {
		return nil
	}
	body, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return a.cache.Set(ctx, cachecontract.SetRequest{
		Key: rtKey(runID), Value: body, TTL: a.ttl,
	})
}

func (a rtCheckpoints) Load(ctx context.Context, runID string) (rtm.Checkpoint, bool, error) {
	if a.cache == nil {
		return rtm.Checkpoint{}, false, nil
	}
	got, err := a.cache.Get(ctx, cachecontract.GetRequest{Key: rtKey(runID)})
	if err != nil {
		return rtm.Checkpoint{}, false, err
	}
	if !got.Hit {
		return rtm.Checkpoint{}, false, nil
	}
	var cp rtm.Checkpoint
	if err := json.Unmarshal(got.Value, &cp); err != nil {
		return rtm.Checkpoint{}, false, err
	}
	return cp, true, nil
}

func (a rtCheckpoints) Delete(ctx context.Context, runID string) error {
	if a.cache == nil {
		return nil
	}
	return a.cache.Delete(ctx, rtKey(runID))
}

// 编译期断言：适配器必须满足两侧契约。
var _ rtm.Checkpoints = rtCheckpoints{}

// 编译期断言：C19 的记录器直接满足 C17 的链端口（形状一致，不需要适配器）。
var _ rtm.ChainSink = (*dchash.Recorder)(nil)

// 编译期断言：同一个对象也满足回放的**读链**口（回放只读，不写链）。
var _ rtm.ChainReader = (*dchash.Recorder)(nil)

// 编译期断言：C06 的实现直接满足 C17 的安全过滤端口。
var _ rtm.SafetyFilter = (*rulescan.Service)(nil)
