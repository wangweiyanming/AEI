// Package engine 实现 C17 智能体执行引擎（Lite 版）。
//
// Lite 只有 LLM 与 Expertise 两个模块，因此引擎只执行 `llm`（C01）与
// `expertise`（C07）两类节点；tool / skill / validate / dispatch / branch /
// parallel 节点及其端口（旧C26 / 旧C28 / 旧C30—旧C33 / 旧C34 / 旧C36 / 旧C51 / 旧C54）均已删除。
//
// 三条取舍：
//
//  1. **同步执行到终态或挂起才返回**（`Run` 的工程口径）。
//  2. **每个节点都留轨迹，跳过的也留**。
//  3. **无外部副作用节点**：Lite 不产生外部动作，因此不再有补偿清单与幂等键。
package engine

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Service 是 C17 的实现。
type Service struct {
	mu   sync.Mutex
	runs map[string]*runState

	gateway     contract.Gateway
	expertise   contract.Expertise
	checkpoints contract.Checkpoints
	chain       contract.ChainSink
	alerter     contract.Alerter
	// safety 内容安全过滤器（C06，安全强制）：llm 节点的生成侧即时过滤。
	safety contract.SafetyFilter
	// chainNilAlerted 决策链缺失的告警只发一次。
	chainNilAlerted bool

	// snapshots 执行快照的落点；nil 表示未装配（`Capture` / `Replay` 报 503-004）。
	snapshots contract.SnapshotStore
	// chainReader 决策链的读取口（回放核对用）；nil 时回放**不给出通过结论**。
	chainReader contract.ChainReader
	// snapshotKeep 保留最近多少次执行的快照。
	snapshotKeep int

	runTotal      metrics.Counter
	nodeFail      metrics.Counter
	checkpoint    metrics.Counter
	snapshotTotal metrics.Counter
	replayTotal   metrics.Counter
	duration      metrics.Gauge
	active        metrics.Gauge
	lastErr       string
	lastDuration  int64

	now func() time.Time
}

// runState 一次 run 的全部内部状态。
type runState struct {
	runID   string
	flow    contract.Flow
	input   contract.Input
	version string
	// snapshotAfter 这些节点跑完之后各截一份执行快照。
	snapshotAfter map[string]bool

	state   contract.RunState
	current string
	errMsg  string

	steps       []contract.Step
	checkpoints []contract.Checkpoint

	env        contract.Env
	seq        int
	startedAt  time.Time
	finishedAt time.Time
}

// Option 装配选项。
type Option func(*Service)

// WithGateway 模型网关（C01）。
func WithGateway(g contract.Gateway) Option { return func(s *Service) { s.gateway = g } }

// WithExpertise 专业技能包检索（C07）。
func WithExpertise(e contract.Expertise) Option { return func(s *Service) { s.expertise = e } }

// WithCheckpoints 续跑点存储（C24）。
func WithCheckpoints(c contract.Checkpoints) Option { return func(s *Service) { s.checkpoints = c } }

// WithSnapshots 执行快照的落点。
func WithSnapshots(st contract.SnapshotStore) Option { return func(s *Service) { s.snapshots = st } }

// WithChainReader 决策链的读取口（C19）；回放核对要用。
func WithChainReader(r contract.ChainReader) Option { return func(s *Service) { s.chainReader = r } }

// WithSnapshotRetention 保留最近多少次执行的快照（<=0 取默认值）。
func WithSnapshotRetention(runs int) Option {
	return func(s *Service) {
		if runs >= 0 {
			s.snapshotKeep = runs
		}
	}
}

// WithChain 决策链（C19）。
func WithChain(c contract.ChainSink) Option { return func(s *Service) { s.chain = c } }

// WithSafety 内容安全过滤器（C06，安全强制）：接在 llm 节点的收口。
// 未装配时 llm 节点报 `RTM-503-004`。
func WithSafety(x contract.SafetyFilter) Option { return func(s *Service) { s.safety = x } }

// WithAlerter 告警通道。
func WithAlerter(a contract.Alerter) Option { return func(s *Service) { s.alerter = a } }

// WithMetrics 指标注册表。
func WithMetrics(reg metrics.Registry) Option { return func(s *Service) { s.bindMetrics(reg) } }

// WithClock 时钟（测试注入）。
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

func (s *Service) bindMetrics(reg metrics.Registry) {
	if reg == nil {
		return
	}
	s.runTotal = reg.Counter(contract.MetricRunTotal)
	s.nodeFail = reg.Counter(contract.MetricNodeFailTotal)
	s.checkpoint = reg.Counter(contract.MetricCheckpointTotal)
	s.snapshotTotal = reg.Counter(contract.MetricSnapshotTotal)
	s.replayTotal = reg.Counter(contract.MetricReplayTotal)
	s.duration = reg.Gauge(contract.MetricDurationMS)
	s.active = reg.Gauge(contract.MetricActiveRuns)
}

// New 构造 C17。
//
// 至少要有一种执行端口（C01 或 C07）。
func New(opts ...Option) (*Service, error) {
	s := &Service{runs: make(map[string]*runState), now: time.Now,
		snapshotKeep: contract.DefaultSnapshotRuns}
	for _, o := range opts {
		o(s)
	}
	if s.runTotal == nil {
		s.bindMetrics(metrics.NewMem())
	}
	if s.gateway == nil && s.expertise == nil {
		return nil, errors.Wrap(contract.ErrDependency.Code,
			"没有任何执行端口（C01 / C07 都未装配）：执行引擎无事可做", nil)
	}
	return s, nil
}

// ---------- 对外入口 ----------

// Run 启动一次执行。
func (s *Service) Run(ctx context.Context, req contract.RunRequest) (contract.RunHandle, error) {
	if err := req.Flow.Validate(); err != nil {
		return contract.RunHandle{}, err
	}
	if err := validateInput(req.Input); err != nil {
		return contract.RunHandle{}, err
	}
	after, err := validateSnapshotAfter(req, s.snapshots)
	if err != nil {
		return contract.RunHandle{}, err
	}
	runID := req.RunID
	if runID == "" {
		runID = ids.NewV7().String()
	}
	if len(runID) > contract.MaxRunIDLen {
		return contract.RunHandle{}, errors.Wrap(contract.ErrBadFlow.Code, "run_id 超长", nil)
	}

	s.mu.Lock()
	if old, ok := s.runs[runID]; ok && !old.state.Terminal() {
		s.mu.Unlock()
		return contract.RunHandle{RunID: runID, State: old.state, CurrentNode: old.current},
			errors.Wrap(contract.ErrConcurrent.Code,
				"该 run 已存在且未到终态（"+string(old.state)+"）：续跑请用 Resume", nil)
	}
	st := &runState{
		runID:     runID,
		flow:      req.Flow,
		input:     req.Input,
		version:   req.Flow.VersionOrDefault(),
		state:     contract.StateQueued,
		startedAt: s.now().UTC(),
		env: contract.Env{
			"input": inputEnv(req.Input.Payload, req.Input.TaskID),
			"run":   runEnv(req.Input, runID),
		},
		snapshotAfter: after,
	}
	s.runs[runID] = st
	s.mu.Unlock()

	s.runTotal.Inc()
	return s.execute(ctx, st)
}

// Resume 自 checkpoint 续跑（不重跑已完成节点）。
func (s *Service) Resume(ctx context.Context, req contract.ResumeRequest) (contract.RunHandle, error) {
	if req.RunID == "" {
		return contract.RunHandle{}, errors.Wrap(contract.ErrBadFlow.Code, "run_id 不能为空", nil)
	}
	s.mu.Lock()
	st, ok := s.runs[req.RunID]
	if !ok {
		s.mu.Unlock()
		return contract.RunHandle{}, errors.Wrap(contract.ErrRunNotFound.Code,
			"没有这个 run："+req.RunID, nil)
	}
	state := st.state
	s.mu.Unlock()

	switch {
	case state == contract.StateRunning || state == contract.StateQueued:
		return contract.RunHandle{RunID: st.runID, State: state, CurrentNode: st.current},
			errors.Wrap(contract.ErrConcurrent.Code, "该 run 正在执行，不能同时续跑", nil)
	case state.Terminal():
		return contract.RunHandle{RunID: st.runID, State: state, CurrentNode: st.current},
			errors.New(contract.ErrBadState.Code,
				"该 run 已到终态（"+string(state)+"），续跑没有意义")
	}
	node, ok := st.lastPausedNode()
	if !ok {
		return contract.RunHandle{RunID: st.runID, State: state, CurrentNode: st.current},
			errors.New(contract.ErrBadState.Code, "该 run 没有挂起节点，无需续跑")
	}
	s.mu.Lock()
	st.transit(contract.StateRunning)
	s.mu.Unlock()
	return s.runFrom(ctx, st, node)
}

// Abort 中止一次执行。
func (s *Service) Abort(ctx context.Context, req contract.AbortRequest) (contract.RunHandle, error) {
	if req.Reason == "" {
		return contract.RunHandle{}, errors.Wrap(contract.ErrNodeConfig.Code,
			"中止必须写明原因", nil)
	}
	s.mu.Lock()
	st, ok := s.runs[req.RunID]
	if !ok {
		s.mu.Unlock()
		return contract.RunHandle{}, errors.Wrap(contract.ErrRunNotFound.Code,
			"没有这个 run："+req.RunID, nil)
	}
	if st.state.Terminal() {
		cur := st.state
		s.mu.Unlock()
		return contract.RunHandle{RunID: st.runID, State: cur, CurrentNode: st.current},
			errors.Wrap(contract.ErrBadState.Code,
				"该 run 已到终态（"+string(cur)+"），无法中止", nil)
	}
	if !contract.CanTransit(st.state, contract.StateAborted) {
		cur := st.state
		s.mu.Unlock()
		return contract.RunHandle{RunID: st.runID, State: cur, CurrentNode: st.current},
			errors.Wrap(contract.ErrBadState.Code,
				"当前状态（"+string(cur)+"）不允许中止", nil)
	}
	st.transit(contract.StateAborted)
	st.errMsg = req.Reason
	runID, cur := st.runID, st.current
	s.mu.Unlock()

	s.recordChain(ctx, st, "abort", req.Reason)
	s.finishMetrics(st)
	return contract.RunHandle{RunID: runID, State: contract.StateAborted,
		CurrentNode: cur, Error: req.Reason}, nil
}

// Trace 查一次执行的完整轨迹。
func (s *Service) Trace(ctx context.Context, runID string) (contract.RunTrace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.runs[runID]
	if !ok {
		return contract.RunTrace{}, errors.Wrap(contract.ErrRunNotFound.Code,
			"没有这个 run："+runID, nil)
	}
	return contract.RunTrace{
		RunID:       st.runID,
		State:       st.state,
		Steps:       append([]contract.Step(nil), st.steps...),
		Checkpoints: append([]contract.Checkpoint(nil), st.checkpoints...),
		Answer:      answerOf(st),
	}, nil
}

// Resolve 由装配事实解析流程。
func (s *Service) Resolve(ctx context.Context, req contract.ResolveRequest) (contract.Resolved, error) {
	return contract.ResolveFlow(req.Spec, req.ExpectedFingerprint)
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	active := 0
	for _, st := range s.runs {
		if !st.state.Terminal() {
			active++
		}
	}
	lastErr := s.lastErr
	s.mu.Unlock()

	checks := []health.Check{
		{Name: "runs", Status: health.Healthy,
			Detail: "未到终态的 run：" + itoa(active)},
	}
	if missing := s.missingPorts(); len(missing) > 0 {
		checks = append(checks, health.Check{Name: "ports", Status: health.Healthy,
			Detail: "缺执行端口：" + strings.Join(missing, "、") + "；对应节点类型报 RTM-503-004"})
	}
	if lastErr != "" {
		checks = append(checks, health.Check{
			Name: "last_error", Status: health.Degraded, Detail: lastErr,
		})
	}
	checks = append(checks, health.Check{
		Name: "replay_only", Status: health.Healthy,
		Detail: "replay_only=true：可由执行快照重建轨迹并与决策链逐条核对；" +
			"**不支持从快照继续执行**（续跑只走 Resume + C24 检查点）",
	})
	if s.snapshots == nil {
		checks = append(checks, health.Check{Name: "snapshots", Status: health.Healthy,
			Detail: "执行快照存储未装配：Capture / Replay 报 RTM-503-004"})
	} else {
		checks = append(checks, health.Check{Name: "snapshots", Status: health.Healthy,
			Detail: "保留最近 " + itoa(s.snapshotKeep) + " 次执行的快照（淘汰只删快照，不碰决策链）"})
	}
	if s.chainReader == nil {
		checks = append(checks, health.Check{Name: "chain_reader", Status: health.Healthy,
			Detail: "决策链读取口未装配：Replay 不给出通过结论（报 RTM-503-004）"})
	}
	return health.Aggregate(contract.Component, checks...)
}

// missingPorts 列出未装配的执行端口（只服务健康态的可读性）。
func (s *Service) missingPorts() []string {
	var out []string
	if s.gateway == nil {
		out = append(out, "C01（llm）")
	}
	if s.expertise == nil {
		out = append(out, "C07（expertise）")
	}
	if s.safety == nil {
		out = append(out, "C06（过滤）")
	}
	if s.chain == nil {
		out = append(out, "C19（决策链）")
	}
	return out
}

// ---------- 执行 ----------

// execute 自入口节点执行一条流程。
func (s *Service) execute(ctx context.Context, st *runState) (contract.RunHandle, error) {
	entry, err := st.flow.Entry()
	if err != nil {
		return contract.RunHandle{RunID: st.runID, State: st.state}, err
	}
	s.mu.Lock()
	st.transit(contract.StateRunning)
	st.current = entry
	s.mu.Unlock()
	return s.runFrom(ctx, st, entry)
}

// runFrom 自指定节点开始跑到终态或挂起。
func (s *Service) runFrom(ctx context.Context, st *runState, start string) (contract.RunHandle, error) {
	if st.flow.Timeout.TotalMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx,
			time.Duration(st.flow.Timeout.TotalMS)*time.Millisecond)
		defer cancel()
	}
	cur := start
	for {
		if err := ctx.Err(); err != nil {
			return s.finishFailed(ctx, st, errors.Wrap(contract.ErrDependency.Code,
				"流程级超时（"+itoa(int(st.flow.Timeout.TotalMS))+"ms）", err))
		}
		node, ok := st.flow.Node(cur)
		if !ok {
			return s.finishFailed(ctx, st, errors.Wrap(contract.ErrBadFlow.Code,
				"节点不存在："+cur, nil))
		}
		res := s.runNode(ctx, st, node)
		s.appendStep(st, node.ID, res)
		s.mu.Lock()
		st.current = node.ID
		s.mu.Unlock()
		if st.snapshotAfter[node.ID] {
			s.autoCapture(ctx, st, node.ID)
		}

		switch res.status {
		case contract.StepPaused:
			s.mu.Lock()
			st.transit(contract.StatePaused)
			h := st.handle()
			s.mu.Unlock()
			return h, nil
		case contract.StepFailed:
			if res.countFail {
				s.nodeFail.Inc()
			}
			next, ok := st.flow.NextWith(node.ID,
				st.flow.EdgeCandidates(contract.StepFailed, res.byError)...)
			if !ok {
				return s.finishFailed(ctx, st, s.failureCause(ctx, st, res.err))
			}
			s.markSkippedBetween(st, node.ID, next)
			cur = next
		default:
			next, ok := st.flow.NextWith(node.ID,
				st.flow.EdgeCandidates(contract.StepPassed, false)...)
			if !ok {
				return s.finishOK(ctx, st)
			}
			s.markSkippedBetween(st, node.ID, next)
			cur = next
		}
	}
}

// failureCause 判定本次失败的真实原因：**流程到点优先于节点自己的报错**。
func (s *Service) failureCause(ctx context.Context, st *runState, nodeErr error) error {
	if ctx.Err() != nil && st.flow.Timeout.TotalMS > 0 {
		return errors.Wrap(contract.ErrDependency.Code,
			"流程级超时（"+itoa(int(st.flow.Timeout.TotalMS))+"ms）", ctx.Err())
	}
	return nodeErr
}

// finishOK 走到终态成功。
func (s *Service) finishOK(ctx context.Context, st *runState) (contract.RunHandle, error) {
	s.mu.Lock()
	if !contract.CanTransit(st.state, contract.StateSucceeded) {
		cur := st.handle()
		s.mu.Unlock()
		return cur, errors.New(contract.ErrBadState.Code,
			"当前状态（"+string(cur.State)+"）不能转为 succeeded")
	}
	st.transit(contract.StateSucceeded)
	h := st.handle()
	s.mu.Unlock()

	s.finishMetrics(st)
	s.recordChain(ctx, st, "run_succeeded", "")
	s.dropCheckpoint(ctx, st.runID)
	return h, nil
}

// finishFailed 走到终态失败。
func (s *Service) finishFailed(ctx context.Context, st *runState, cause error) (contract.RunHandle, error) {
	reason := "执行失败"
	if cause != nil {
		reason = cause.Error()
	}
	s.mu.Lock()
	if contract.CanTransit(st.state, contract.StateFailed) {
		st.transit(contract.StateFailed)
	}
	st.errMsg = reason
	h := st.handle()
	s.mu.Unlock()

	s.finishMetrics(st)
	s.recordChain(ctx, st, "run_failed", reason)
	s.dropCheckpoint(ctx, st.runID)
	if cause != nil {
		return h, cause
	}
	return h, errors.Wrap(contract.ErrDependency.Code, reason, nil)
}

// markSkippedBetween 记一条 `skipped` 轨迹（跳过的节点也要留痕）。
func (s *Service) markSkippedBetween(st *runState, from, chosen string) {
	executed := make(map[string]bool, len(st.steps))
	for _, x := range st.steps {
		executed[x.NodeID] = true
	}
	for _, e := range st.flow.Edges {
		if e.From != from || e.To == chosen || executed[e.To] {
			continue
		}
		if _, ok := st.flow.Node(e.To); !ok {
			continue
		}
		s.appendStep(st, e.To, nodeResult{status: contract.StepSkipped})
	}
}

// appendStep 追加一条轨迹并落 checkpoint。
func (s *Service) appendStep(st *runState, nodeID string, res nodeResult) {
	now := s.now().UTC()
	ended := now
	step := contract.Step{
		NodeID:    nodeID,
		Seq:       st.seq + 1,
		StartedAt: res.startedAt,
		EndedAt:   ended,
		Status:    res.status,
		Attempts:  res.attempts,
		IORefs:    res.ioRefs,
		Error:     res.errText,
	}
	if res.startedAt.IsZero() {
		step.StartedAt = now
	}
	s.mu.Lock()
	st.seq++
	st.steps = append(st.steps, step)
	if len(st.steps) > contract.MaxSteps {
		st.steps = st.steps[len(st.steps)-contract.MaxSteps:]
		s.mu.Unlock()
		s.alert(context.Background(), "warn", "执行轨迹超过上限（"+itoa(contract.MaxSteps)+"），已截断最早的步")
		s.mu.Lock()
	}
	s.mu.Unlock()

	if res.status == contract.StepSkipped {
		return
	}
	s.saveCheckpoint(context.Background(), st, step)
}

// saveCheckpoint 落续跑点。
func (s *Service) saveCheckpoint(ctx context.Context, st *runState, step contract.Step) {
	cp := contract.Checkpoint{
		NodeID: step.NodeID, Seq: step.Seq, Status: step.Status,
		At: step.EndedAt, Ref: checkpointRef(st.runID, step.NodeID, step.Seq),
	}
	s.mu.Lock()
	st.checkpoints = append(st.checkpoints, cp)
	if len(st.checkpoints) > contract.MaxCheckpoints {
		st.checkpoints = st.checkpoints[len(st.checkpoints)-contract.MaxCheckpoints:]
	}
	s.mu.Unlock()
	s.checkpoint.Inc()

	if s.checkpoints == nil {
		return
	}
	if err := s.checkpoints.Save(ctx, st.runID, cp); err != nil {
		s.noteErr("续跑点写入失败：" + err.Error())
		s.alert(ctx, "warn", "续跑点写入失败（"+st.runID+"）："+err.Error())
	}
}

// dropCheckpoint 终态后清理续跑点。
func (s *Service) dropCheckpoint(ctx context.Context, runID string) {
	if s.checkpoints == nil {
		return
	}
	if err := s.checkpoints.Delete(ctx, runID); err != nil {
		s.alert(ctx, "warn", "续跑点清理失败（"+runID+"）："+err.Error())
	}
}

// recordChain 落一条决策链（C19 未装配则点名，不静默跳过）。
func (s *Service) recordChain(ctx context.Context, st *runState, action, reason string) {
	if s.chain == nil {
		s.noteErr("决策链（C19）未装配：run " + st.runID + " 的流程级结论无留痕")
		s.mu.Lock()
		first := !s.chainNilAlerted
		s.chainNilAlerted = true
		s.mu.Unlock()
		if first {
			s.alert(ctx, "error", "决策链（C19）未装配：run "+st.runID+" 起的流程级结论均无留痕")
		}
		return
	}
	ev := chainEvent(st, action, reason)
	if _, err := s.chain.Record(ctx, ev); err != nil {
		s.noteErr("决策链写入失败：" + err.Error())
		s.alert(ctx, "warn", "决策链写入失败（"+st.runID+"）："+err.Error())
	}
}

// finishMetrics 收尾计时与活跃数。
func (s *Service) finishMetrics(st *runState) {
	s.mu.Lock()
	if st.finishedAt.IsZero() {
		st.finishedAt = s.now().UTC()
	}
	used := st.finishedAt.Sub(st.startedAt).Milliseconds()
	active := 0
	for _, x := range s.runs {
		if !x.state.Terminal() {
			active++
		}
	}
	s.lastDuration = used
	s.mu.Unlock()
	if used < 0 {
		used = 0
	}
	s.duration.Set(float64(used))
	s.active.Set(float64(active))
}

// noteErr 记录最近一次错误。
func (s *Service) noteErr(msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
}

// alert 发告警（未装配则静默）。
func (s *Service) alert(ctx context.Context, level, message string) {
	if s.alerter == nil {
		return
	}
	s.alerter.Alert(ctx, level, message)
}

// ---------- runState 上的小工具 ----------

func (st *runState) transit(to contract.RunState) { st.state = to }

func (st *runState) handle() contract.RunHandle {
	return contract.RunHandle{
		RunID: st.runID, State: st.state, CurrentNode: st.current, Error: st.errMsg,
		Answer: answerOf(st),
	}
}

// answerOf 从引用环境里取本次执行的最终回答文本。
//
// 不按固定节点号猜：沿轨迹倒着找最后一个成功节点，读它的输出。
// 节点输出是 map（llm 节点给 text/summary/conclusion）或裸字符串，
// 两种都认；没跑出可用文本就空着，不拿错误或状态冒充回答。
func answerOf(st *runState) string {
	for i := len(st.steps) - 1; i >= 0; i-- {
		if st.steps[i].Status != contract.StepPassed {
			continue
		}
		if s := answerText(st.env[st.steps[i].NodeID]); s != "" {
			return s
		}
	}
	return ""
}

// answerText 从一个节点输出里取出可读文本。
func answerText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		for _, k := range []string{"text", "content", "value"} {
			if s, ok := x[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// lastPausedNode 最近一个挂起节点（续跑起点）。
func (st *runState) lastPausedNode() (string, bool) {
	for i := len(st.steps) - 1; i >= 0; i-- {
		if st.steps[i].Status == contract.StepPaused {
			return st.steps[i].NodeID, true
		}
	}
	return "", false
}

// validateInput 入口数据的必填项校验。
func validateInput(in contract.Input) error {
	if in.TaskID == "" {
		return errors.Wrap(contract.ErrNodeConfig.Code, "input.task_id 为空", nil)
	}
	if in.TraceID == "" {
		return errors.Wrap(contract.ErrNodeConfig.Code, "input.trace_id 为空", nil)
	}
	return nil
}

// inputEnv 入口数据在引用环境里的形状。
func inputEnv(payload any, taskID string) map[string]any {
	out := map[string]any{"task_id": taskID}
	switch v := payload.(type) {
	case nil:
	case map[string]any:
		for k, item := range v {
			out[k] = item
		}
	default:
		out["value"] = v
	}
	return out
}

// runEnv 本次运行的身份，放在保留键 `run` 下。
func runEnv(in contract.Input, runID string) map[string]any {
	return map[string]any{
		"id":        runID,
		"trace_id":  in.TraceID,
		"agent_id":  in.AgentID,
		"task_id":   in.TaskID,
		"tenant_id": in.TenantID,
	}
}

// checkpointRef 续跑点引用（C24 的键）。
func checkpointRef(runID, nodeID string, seq int) string {
	return "aei:runtime:cp:" + runID + ":" + nodeID + ":" + itoa(seq)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
