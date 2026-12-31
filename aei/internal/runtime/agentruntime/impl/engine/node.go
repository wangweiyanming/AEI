package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	mgrc "github.com/aei/aei/internal/expertise/manager/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	gw "github.com/aei/aei/internal/llm/gateway/contract"
	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// nodeResult 一次节点执行的落点。
type nodeResult struct {
	status    contract.StepStatus
	byError   bool
	err       error
	errText   string
	attempts  int
	startedAt time.Time
	ioRefs    []string
	countFail bool
	output    any
	envKey    string
}

// runNode 执行一个节点（含重试）。
func (s *Service) runNode(ctx context.Context, st *runState, n contract.Node) nodeResult {
	retries := contract.MaxRetries
	if n.Retry != nil {
		retries = *n.Retry
	}
	nodeCtx := ctx
	if n.TimeoutMS > 0 {
		var cancel context.CancelFunc
		nodeCtx, cancel = context.WithTimeout(ctx, time.Duration(n.TimeoutMS)*time.Millisecond)
		defer cancel()
	} else if st.flow.Timeout.NodeDefaultMS > 0 {
		var cancel context.CancelFunc
		nodeCtx, cancel = context.WithTimeout(nodeCtx,
			time.Duration(st.flow.Timeout.NodeDefaultMS)*time.Millisecond)
		defer cancel()
	}

	res := nodeResult{startedAt: s.now().UTC()}
	for attempt := 1; ; attempt++ {
		res.attempts = attempt
		out, refs, err := s.execNode(nodeCtx, st, n)
		if err == nil {
			res.status = contract.StepPassed
			res.ioRefs = refs
			res.output = out
			res.envKey = n.ID
			res.countFail = false
			s.recordOutput(st, n.ID, out)
			return res
		}
		res.err = err
		res.errText = err.Error()
		res.ioRefs = refs
		// `RTM-422-002` 是配置问题（引用解不出来 / 缺必填项），不重试。
		if !errors.IsRetryable(err) || attempt > retries || nodeCtx.Err() != nil ||
			isBadConfig(err) {
			res.status = contract.StepFailed
			res.byError = true
			res.countFail = true
			return res
		}
		if !s.sleepCtx(nodeCtx, backoff(attempt)) {
			res.status = contract.StepFailed
			res.byError = true
			res.countFail = true
			return res
		}
	}
}

// isBadConfig 判定一个错误是否属于"配置错"（不重试）。
func isBadConfig(err error) bool {
	if e, ok := errors.As(err); ok {
		return string(e.Code) == string(contract.ErrNodeConfig.Code) ||
			string(e.Code) == string(contract.ErrBadFlow.Code)
	}
	return false
}

// backoff 指数退避：200ms、400ms、800ms…（上限 2s）。
func backoff(attempt int) time.Duration {
	d := contract.RetryBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= 2*time.Second {
			return 2 * time.Second
		}
	}
	return d
}

// execNode 按节点类型执行一次（不含重试）。
//
// Lite 只有两类节点：`llm`（C01）与 `expertise`（C07）。
func (s *Service) execNode(ctx context.Context, st *runState, n contract.Node) (
	any, []string, error) {
	cfg, err := s.resolveConfig(st, n)
	if err != nil {
		return nil, nil, err
	}
	switch n.Type {
	case contract.NodeLLM:
		return s.execLLM(ctx, st, n, cfg)
	case contract.NodeExpertise:
		return s.execExpertise(ctx, st, n, cfg)
	}
	return nil, nil, errors.Wrap(contract.ErrBadFlow.Code,
		"节点类型非法："+string(n.Type), nil)
}

// resolveConfig 解析节点配置里的 `${...}` 引用。
func (s *Service) resolveConfig(st *runState, n contract.Node) (map[string]any, error) {
	s.mu.Lock()
	env := make(contract.Env, len(st.env))
	for k, v := range st.env {
		env[k] = v
	}
	s.mu.Unlock()

	out := make(map[string]any, len(n.Config))
	keys := make([]string, 0, len(n.Config))
	for k := range n.Config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		got, err := contract.ResolveRefs(n.Config[k], env)
		if err != nil {
			return nil, errors.Wrap(contract.ErrNodeConfig.Code,
				"节点 "+n.ID+" 的配置项 "+k+" 解析失败："+errText(err), nil)
		}
		out[k] = got
	}
	return out, nil
}

// ---------- 各类型节点 ----------

// execLLM 调通用大模型（C01）。
func (s *Service) execLLM(ctx context.Context, st *runState, n contract.Node,
	cfg map[string]any) (any, []string, error) {
	if s.gateway == nil {
		return nil, nil, errors.Wrap(contract.ErrDependency.Code,
			"节点 "+n.ID+" 是 llm 类型，但模型网关（C01）未装配", nil)
	}
	model, _ := cfg["model_ref"].(string)
	prompt := text(cfg["prompt"])
	if prompt == "" {
		prompt = text(cfg["instruction"])
	}
	if prompt == "" {
		if v, ok := st.env["input"].(map[string]any); ok {
			prompt = text(v["value"])
		}
	}
	if prompt == "" {
		return nil, nil, errors.Wrap(contract.ErrNodeConfig.Code,
			"节点 "+n.ID+" 没有可用的提示词（prompt / instruction / input.value 都为空）", nil)
	}
	got, err := s.gateway.Chat(ctx, gw.ChatRequest{
		Model:    model,
		Messages: []gw.Message{{Role: gw.RoleUser, Content: prompt}},
		Metadata: gw.Metadata{TraceID: st.input.TraceID, AgentID: st.input.AgentID},
	})
	if err != nil {
		return nil, nil, err
	}
	if got.Empty() {
		return nil, nil, errors.Wrap(contract.ErrDependency.Code,
			"节点 "+n.ID+" 的模型输出为空", nil)
	}
	content := got.Choices[0].Message.Content
	// 生成侧即时过滤（C06，安全强制）：模型输出先过过滤，再进轨迹与下游。
	content, err = s.filterOutput(ctx, st, n, content)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{
		"text":       content,
		"model":      got.Model,
		"provider":   got.Provider,
		"title":      reportTitle(content),
		"summary":    content,
		"conclusion": content,
	}
	return out, []string{"llm:" + got.ID}, nil
}

// reportTitle 报告类生成的文档惯例：首个非空行即标题（截到 80 字）。
func reportTitle(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > 80 {
			return string(r[:80])
		}
		return line
	}
	flat := strings.Join(strings.Fields(content), " ")
	if r := []rune(flat); len(r) > 80 {
		return string(r[:80])
	}
	return flat
}

// execExpertise 检索经验条目（C07）。
func (s *Service) execExpertise(ctx context.Context, st *runState, n contract.Node,
	cfg map[string]any) (any, []string, error) {
	if s.expertise == nil {
		return nil, nil, errors.Wrap(contract.ErrDependency.Code,
			"节点 "+n.ID+" 是 expertise 类型，但 Expertise 管理器（C07）未装配", nil)
	}
	pkg, _ := cfg["package_ref"].(string)
	req := mgrc.MatchRequest{
		TraceID:  st.input.TraceID,
		AgentID:  st.input.AgentID,
		TenantID: st.input.TenantID,
	}
	if pkg = strings.TrimSpace(pkg); pkg != "" {
		req.Packages = []string{pkg}
	}
	if t := text(cfg["query"]); t != "" {
		req.Context.Text = t
	} else if v, ok := st.env["input"].(map[string]any); ok {
		req.Context.Text = text(v["value"])
	}
	if limit, ok := asInt(cfg["limit"]); ok && limit > 0 {
		req.Limit = limit
	}
	entries, err := s.expertise.Match(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	refs := make([]string, 0, len(entries))
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		refs = append(refs, e.ID)
		ids = append(ids, e.ID)
	}
	return map[string]any{"count": len(entries), "entry_ids": ids}, refs, nil
}

// filterOutput 生成侧即时过滤（C06，安全强制）。
func (s *Service) filterOutput(ctx context.Context, st *runState, n contract.Node, content string) (string, error) {
	if s.safety == nil {
		return "", errors.Wrap(contract.ErrDependency.Code,
			"节点 "+n.ID+" 的模型输出要过内容安全过滤（C06，安全强制），但过滤器未装配", nil)
	}
	res, err := s.safety.Filter(ctx, saf.FilterRequest{
		Content:     content,
		Policy:      saf.Policy{LexiconRef: saf.BaselineLexiconRef},
		ActionOnHit: saf.ActionBlock,
		TraceID:     st.input.TraceID,
		AgentID:     st.input.AgentID,
	})
	if err != nil {
		return "", err
	}
	if res.Degraded && res.RulesApplied == 0 {
		return "", errors.Wrap(contract.ErrDependency.Code,
			"节点 "+n.ID+" 的模型输出未能过滤：C06 策略库不可用且没有任何规则生效（"+res.DegradedReason+
				"）——不过滤的输出不得放行", nil)
	}
	if !res.Passed {
		return "", errors.Wrap(contract.ErrRejected.Code,
			"节点 "+n.ID+" 的模型输出被内容安全过滤拦下", nil)
	}
	if res.MaskedContent != "" {
		return res.MaskedContent, nil
	}
	return content, nil
}

// recordOutput 把节点输出写回引用环境。
func (s *Service) recordOutput(st *runState, nodeID string, out any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.env[nodeID] = asEnvMap(out)
}

// asEnvMap 把节点输出收成引用环境里的形状（取字段用 `${node.field}`）。
func asEnvMap(out any) map[string]any {
	if m, ok := out.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": out}
}

// idemKey 派生幂等键（`run_id + node_id + trace_id`），用于执行快照记录。
func idemKey(runID, nodeID, traceID string) string {
	sum := sha256.Sum256([]byte(runID + "\x00" + nodeID + "\x00" + traceID))
	return hex.EncodeToString(sum[:])
}

// chainEvent 组装一条流程级决策链记录。
func chainEvent(st *runState, action, reason string) dc.DecisionEvent {
	return dc.DecisionEvent{
		TraceID:  st.input.TraceID,
		AgentID:  st.input.AgentID,
		Step:     dc.StepLifecycle,
		Actor:    contract.Component,
		Ts:       st.finishedAt,
		TenantID: st.input.TenantID,
		Payload: map[string]any{
			"run_id": st.runID, "flow_id": st.flow.ID, "flow_version": st.version,
			"input_task_id": st.input.TaskID, "nodes": len(st.steps),
			"result": action, "reason": reason,
		},
	}
}

// ---------- 小工具 ----------

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func text(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// sleepCtx 可被取消的退避等待。
func (s *Service) sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// 编译期断言：本实现满足对外契约。
var _ contract.Runtime = (*Service)(nil)
