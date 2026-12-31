package engine

// 执行快照与回放。
//
// 三件事在这里定死，后面不会再改口：
//
//  1. **截快照是只读的**。`buildSnapshot` 只读 `runState`、只复制、不回写：
//     一份"调试材料"如果会改执行状态，那它就是执行的一部分，
//     而它偏偏是最不该有权改状态的东西（谁都能截一份）。
//  2. **回放一次派发都不发**。`Replay` 里没有一处调用 `s.channels` / `s.tools` /
//     `s.skills`，重建轨迹走的是纯函数 `contract.RebuildSteps`——"不发"这件事
//     靠的是**手上没有可调用的东西**，不是靠自觉。
//  3. **回放不写决策链**。写链会让"被核对的证据"本身被改动一次，
//     那不叫审计，那叫自证；回放只读链、只写指标。
//
// 还有一个易被忽略的分寸：**截快照失败不判流程失败**。快照是调试材料，
// 材料没存下来不该让一次跑通的业务失败；但也不能静默——记 `last_error` 并发告警。

import (
	"context"
	"strconv"
	"strings"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Capture 截一份执行中的快照（**只读**，不回写执行状态）。
func (s *Service) Capture(ctx context.Context, req contract.CaptureRequest) (contract.ExecutionSnapshot, error) {
	if req.RunID == "" {
		return contract.ExecutionSnapshot{},
			errors.Wrap(contract.ErrBadFlow.Code, "截快照必须点名 run_id", nil)
	}
	if s.snapshots == nil {
		// 要求快照却没装落点：**报依赖不可用，不静默略过**。
		// 静默略过的后果是调用方以为"截到了"，复盘时才发现一份都没有。
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrDependency.Code,
			"执行快照存储未装配（C23 / C25 / 本地）：截不了快照", nil)
	}
	snap, err := s.buildSnapshot(ctx, req.RunID, req.AfterNode)
	if err != nil {
		return contract.ExecutionSnapshot{}, err
	}
	if err := s.storeSnapshot(ctx, snap); err != nil {
		return contract.ExecutionSnapshot{}, err
	}
	return snap, nil
}

// GetExecutionSnapshot 按标识读回一份执行快照。
func (s *Service) GetExecutionSnapshot(ctx context.Context, snapshotID string) (contract.ExecutionSnapshot, error) {
	if snapshotID == "" {
		return contract.ExecutionSnapshot{},
			errors.Wrap(contract.ErrSnapshotBad.Code, "快照标识不能为空", nil)
	}
	if s.snapshots == nil {
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrDependency.Code,
			"执行快照存储未装配（C23 / C25 / 本地）", nil)
	}
	snap, ok, err := s.snapshots.Get(ctx, snapshotID)
	if err != nil {
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrDependency.Code,
			"执行快照读取失败", err)
	}
	if !ok {
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrSnapshotNotFound.Code,
			"没有这份执行快照："+snapshotID+"（注意它与装配快照的 creator:snap: 不是同一个域）", nil)
	}
	return snap, nil
}

// Replay 由快照重建轨迹并与决策链逐条核对（**只读，一次派发都不发**）。
func (s *Service) Replay(ctx context.Context, req contract.ReplayRequest) (contract.ReplayResult, error) {
	var snap contract.ExecutionSnapshot
	switch {
	case req.Snapshot != nil:
		// 允许直接给一份快照内容：运维从别处导出的那一份在本机不一定存过。
		snap = *req.Snapshot
	case req.SnapshotID != "":
		got, err := s.GetExecutionSnapshot(ctx, req.SnapshotID)
		if err != nil {
			return contract.ReplayResult{}, err
		}
		snap = got
	default:
		return contract.ReplayResult{}, errors.Wrap(contract.ErrSnapshotBad.Code,
			"回放要么给快照标识、要么给快照内容", nil)
	}
	if req.TraceID != "" && req.TraceID != snap.TraceID {
		// 拿一次执行的快照去核对另一次执行的链，只会得到一堆"对不上"。
		return contract.ReplayResult{}, errors.Wrap(contract.ErrSnapshotBad.Code,
			"指定的 trace 与快照自带的不是同一条（快照 "+snap.TraceID+"，请求 "+req.TraceID+"）", nil)
	}

	// 重建：纯函数，不碰存储、不碰任何执行端口。
	steps, err := contract.RebuildSteps(snap, req.UptoSeq)
	if err != nil {
		return contract.ReplayResult{}, err
	}
	planned := contract.PlannedSteps(snap)
	res := contract.ReplayResult{
		SnapshotID: snap.SnapshotID,
		RunID:      snap.RunID,
		UptoSeq:    len(steps),
		Steps:      steps,
		Planned:    planned,
		// `would_execute` 与 `Planned` 分开给一份：判据要能一眼数出
		// "回放里出现了几个本该动外面的动作"，不必再筛一遍。
		WouldExecute: contract.WouldExecuteNodes(snap),
		ReplayOnly:   true,
	}
	s.replayTotal.Inc()

	if s.chainReader == nil {
		// 没有链读取口时**不给出"看起来通过了"的结果**：批次 G 第 2 项要的就是
		// "与决策链逐条对得上"，核对不了就不能说对得上。
		return res, errors.Wrap(contract.ErrDependency.Code,
			"决策链读取口未装配（C19）：回放无法与决策链核对，因此不给出通过结论", nil)
	}

	events, err := s.chainEvents(ctx, snap.TraceID)
	if err != nil {
		return res, err
	}
	res.ChainChecked = true
	for _, ev := range events {
		if ev.Actor != contract.Component {
			continue
		}
		if rid, _ := ev.Payload["run_id"].(string); rid == snap.RunID {
			res.ChainEvents++
		}
	}
	res.Mismatches = contract.ReplayChainCheck(snap, steps, events)
	if len(res.Mismatches) > 0 {
		// **对不上即失败**：轨迹与决策链不一致，说明其中一处记错了。
		// 降级成告警等于承认这两份记录只是参考——而它们正是复盘时的唯一依据。
		return res, errors.Wrap(contract.ErrReplayMismatch.Code,
			"回放与决策链不一致："+strings.Join(res.Mismatches, "；"), nil)
	}
	return res, nil
}

// chainEvents 取回一条 trace 上的全部链环节（分页取完）。
//
// 上限 20 页（4000 条）：一条 trace 上的环节正常是几条到几十条；
// 真取到 4000 条还没完，更该看的是"这条 trace 是不是被复用了"，
// 而不是继续翻页把内存翻满。
func (s *Service) chainEvents(ctx context.Context, traceID string) ([]dc.DecisionEvent, error) {
	q := dc.Query{TraceID: traceID, Limit: dc.MaxLimit}
	var out []dc.DecisionEvent
	for i := 0; i < 20; i++ {
		got, err := s.chainReader.Query(ctx, q)
		if err != nil {
			return nil, errors.Wrap(contract.ErrDependency.Code, "决策链查询失败", err)
		}
		out = append(out, got.Items...)
		if got.NextCursor == "" {
			return out, nil
		}
		q.Cursor = got.NextCursor
	}
	return out, nil
}

// buildSnapshot 组装一份快照（**只读**：不改 `runState` 的任何字段）。
func (s *Service) buildSnapshot(ctx context.Context, runID, afterNode string) (contract.ExecutionSnapshot, error) {
	// 序号要在锁外先算：它来自**另一个组件**（存储），持自己的锁去调别人的代码
	// 是死锁最常见的形状。同一 run 的份数不会因为并发而混乱——
	// 取的是"最大序号 + 1"，两次并发截取最多得到两个连号。
	seq := 1
	if s.snapshots != nil {
		if list, err := s.snapshots.List(ctx, runID); err == nil {
			for _, x := range list {
				if x.Seq >= seq {
					seq = x.Seq + 1
				}
			}
		}
	}

	s.mu.Lock()
	st, ok := s.runs[runID]
	if !ok {
		s.mu.Unlock()
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrRunNotFound.Code,
			"没有这个 run："+runID, nil)
	}
	// 逐项复制出来再放锁：`st.steps` 与 `st.env` 都在别的 goroutine 里被追加/覆写，
	// 拿着指针出锁等于把竞态留给下一次运行才暴露。
	steps := append([]contract.Step(nil), st.steps...)
	state, cur, errMsg := st.state, st.current, st.errMsg
	flow, in := st.flow, st.input
	env := make(map[string]any, len(st.env))
	for k, v := range st.env {
		env[k] = v
	}
	s.mu.Unlock()

	keys := make(map[string]string, len(flow.Nodes))
	for _, n := range flow.Nodes {
		keys[n.ID] = idemKey(runID, n.ID, in.TraceID)
	}
	done := make(map[string]bool, len(steps))
	completed := make([]contract.SnapshotNode, 0, len(steps))
	for _, sp := range steps {
		done[sp.NodeID] = true
		n, _ := flow.Node(sp.NodeID)
		completed = append(completed, contract.SnapshotNode{
			NodeID:   sp.NodeID,
			Seq:      sp.Seq,
			Type:     n.Type,
			Status:   sp.Status,
			Attempts: sp.Attempts,
			// 没有输出（跳过/失败/挂起的节点）时摘要落在 null 上，
			// 而不是留空：留空会让 Validate 判"缺摘要"，而空输出是正常情形。
			Digest:  contract.OutputDigest(env[sp.NodeID]),
			IORefs:  append([]string(nil), sp.IORefs...),
			EndedAt: sp.EndedAt,
		})
	}

	snap := contract.ExecutionSnapshot{
		SnapshotID:      contract.SnapshotRefFor(runID, seq),
		Seq:             seq,
		RunID:           runID,
		At:              s.now().UTC(),
		State:           state,
		Current:         cur,
		Error:           errMsg,
		TaskID:          in.TaskID,
		TraceID:         in.TraceID,
		AgentID:         in.AgentID,
		TenantID:        in.TenantID,
		FlowID:          flow.ID,
		FlowVersion:     flow.VersionOrDefault(),
		FlowFingerprint: contract.FlowFingerprint(flow),
		// 根键用 `*` 占节点位：它是"本次执行"的键，不是"某个节点"的键，
		// 与逐节点键放在同一族里，一眼能看出谁是谁。
		IdempotencyKey: idemKey(runID, "*", in.TraceID),
		NodeKeys:       keys,
		Completed:      completed,
		Pending:        pendingFrom(flow, done, cur),
		ReplayOnly:     true,
	}
	snap.Digest = contract.SnapshotDigest(snap)

	if afterNode != "" && afterNode != snap.Current {
		// "在第 N 个节点之后截"与实际所在节点对不上：说明调用方拿的是一份陈旧的认知。
		// 不纠正、直接报——截一份标错了位置的快照，比没截更误导。
		return contract.ExecutionSnapshot{}, errors.Wrap(contract.ErrSnapshotBad.Code,
			"要求在节点 "+afterNode+" 之后截取，但当前停在 "+snap.Current, nil)
	}
	return snap, nil
}

// storeSnapshot 落快照并按保留策略淘汰。
func (s *Service) storeSnapshot(ctx context.Context, snap contract.ExecutionSnapshot) error {
	if err := s.snapshots.Save(ctx, snap); err != nil {
		s.noteErr("执行快照写入失败：" + err.Error())
		s.alert(ctx, "warn", "执行快照写入失败（run "+snap.RunID+"）："+err.Error())
		return errors.Wrap(contract.ErrDependency.Code, "执行快照写入失败", err)
	}
	s.snapshotTotal.Inc()
	evicted, err := s.snapshots.Trim(ctx, s.snapshotKeep)
	if err != nil {
		// 淘汰失败不致命（只是材料多留一会儿），但必须看得见。
		s.noteErr("执行快照淘汰失败：" + err.Error())
		s.alert(ctx, "warn", "执行快照淘汰失败："+err.Error())
		return nil
	}
	if len(evicted) > 0 {
		// 淘汰要出声：材料被删是正常运维，但"什么时候删了谁"要留在告警里，
		// 否则事后问"那次执行的快照呢"就没有答案。
		s.alert(ctx, "info", "执行快照淘汰了 "+strconv.Itoa(len(evicted))+
			" 次执行的材料（保留最近 "+strconv.Itoa(s.snapshotKeep)+" 次）；决策链不受影响")
	}
	return nil
}

// autoCapture 执行中按 `RunRequest.SnapshotAfter` 自动截取。
//
// **截失败不判流程失败**：快照是调试材料，材料没存下来不该让一次跑通的业务
// 变成失败；但也不能静默——`last_error` 与告警都要留下痕迹。
func (s *Service) autoCapture(ctx context.Context, st *runState, nodeID string) {
	snap, err := s.buildSnapshot(ctx, st.runID, nodeID)
	if err != nil {
		s.noteErr("执行快照截取失败：" + err.Error())
		s.alert(ctx, "warn", "执行快照截取失败（run "+st.runID+"，节点 "+nodeID+"）："+err.Error())
		return
	}
	if err := s.storeSnapshot(ctx, snap); err != nil {
		return // storeSnapshot 已记痕并告警
	}
}

// validateSnapshotAfter 校验并展开 `RunRequest.SnapshotAfter`。
//
// 三件事都必须在跑之前判：**要求快照却没装落点**、点名了流程里没有的节点、
// 点名了空节点号。放到跑起来之后判，就会变成"跑完了才发现材料没存"。
func validateSnapshotAfter(req contract.RunRequest, store contract.SnapshotStore) (map[string]bool, error) {
	if len(req.SnapshotAfter) == 0 {
		return nil, nil
	}
	if store == nil {
		return nil, errors.Wrap(contract.ErrDependency.Code,
			"要求按节点截执行快照，但快照存储未装配（C23 / C25 / 本地）", nil)
	}
	out := make(map[string]bool, len(req.SnapshotAfter))
	for _, id := range req.SnapshotAfter {
		if strings.TrimSpace(id) == "" {
			return nil, errors.Wrap(contract.ErrBadFlow.Code, "snapshot_after 里有空的节点号", nil)
		}
		if _, ok := req.Flow.Node(id); !ok {
			return nil, errors.Wrap(contract.ErrBadFlow.Code,
				"snapshot_after 点名了流程里没有的节点："+id, nil)
		}
		out[id] = true
	}
	return out, nil
}

// pendingFrom 从当前位置出发、按流程节点顺序列出**还走得到**且尚未出现的节点。
//
// 按可达性算的理由：分支未命中的那几条边永远不会到，把它们列成"待执行"
// 会让"还剩几步"这个数没有意义——而复盘时问的正是这个数。
func pendingFrom(f contract.Flow, done map[string]bool, from string) []contract.PendingNode {
	start := from
	if start == "" {
		if e, err := f.Entry(); err == nil {
			start = e
		}
	}
	reachable := map[string]bool{}
	queue := []string{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if reachable[cur] {
			continue
		}
		reachable[cur] = true
		for _, e := range f.Edges {
			if e.From == cur {
				queue = append(queue, e.To)
			}
		}
	}

	// 按 `flow.Nodes` 的顺序输出：同一份流程、同一个位置，永远得到同一个清单。
	var out []contract.PendingNode
	for _, n := range f.Nodes {
		if done[n.ID] || !reachable[n.ID] {
			continue
		}
		out = append(out, contract.PendingNode{
			NodeID: n.ID, Type: n.Type, WouldExecute: n.Type.External(),
		})
	}
	return out
}
