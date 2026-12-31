package agentmgr

import (
	"context"
	"sort"
	"strings"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// 隔离判定的三个动作（C22 的四值里本组件用到的三个）。
//
// 写成常量而不是各处直接写 `iso.ActionRead`：`read` 与 `write` 在这一层
// 只差一个字母，而写错的方向是**用读的结论放行写**——那是一次静默的越权。
const (
	isoActionRead   = iso.ActionRead
	isoActionWrite  = iso.ActionWrite
	isoActionDelete = iso.ActionDelete
)

// Retire 退役（异步；**终态，不可恢复**）。
//
// 判定顺序：**请求校验 → 授权（write）→ 取实例（404）→ 归属与可见性（404）
// → 终态（`discarded` 按不存在；`retired` 幂等成功）→ 写操作可见性
// → 令牌核对 → 落任务（running）→ 异步：`C14.Transit(retired)`
// → 若 `purge_data` 则 `C22.Purge`（`delete` 授权）→ 删 Profile → 留痕**。
//
// 两处顺序值得说：
//
// **令牌核对排在终态之后**：一个已退役的实例，正确回应是"它已经是了"，
// 而不是"你的令牌不对"——后者会让用户去重新生成令牌，然后拿到同一个答案。
//
// **`discarded` 报 404**：那是"实例已被清理"的终态，按包注释的分工，
// 一个已清理的实例在语义上就是不存在的东西。
func (s *Service) Retire(ctx context.Context, req contract.RetireRequest) (contract.Result, error) {
	if err := req.Validate(); err != nil {
		return contract.Result{}, s.failMetric(contract.OpRetire, err)
	}
	if err := s.authorize(ctx, contract.OpRetire, req.Operator, contract.AgentResource(req.AgentID), req.TenantID); err != nil {
		return contract.Result{}, s.failMetric(contract.OpRetire, err)
	}
	t, err := s.load(ctx, req.AgentID, req.Operator, req.TenantID, contract.OpRetire)
	if err != nil {
		return contract.Result{}, s.failMetric(contract.OpRetire, err)
	}
	if t.inst.Status == cre.StateDiscarded {
		return contract.Result{}, s.failMetric(contract.OpRetire, contract.ErrNotFound.Clone().
			WithDetail("agent_id", t.inst.AgentID).
			WithDetail("why", "实例已被清理（discarded 为终态）"))
	}
	if t.inst.Status == cre.StateRetired {
		// 幂等成功：**不再清数据**。第二次退役不该把"上次没清"变成"这次要清"——
		// 要不要清数据是第一次的那个决定，而它已经用令牌确认过了
		return contract.Result{
			OK: true, Op: contract.OpRetire, AgentID: t.inst.AgentID,
			Version: t.inst.Version, State: cre.StateRetired, Reason: req.Reason,
		}, nil
	}
	if err := s.visible(ctx, t.inst, req.Operator, req.TenantID, isoActionWrite, contract.OpRetire); err != nil {
		return contract.Result{}, s.failMetric(contract.OpRetire, err)
	}
	// 令牌绑 实例 + 版本 + 是否清数据（见 `contract.ConfirmToken`）。
	// 比的是**实例上的当前版本**，而不是请求里带来的版本——带来的那个是声称
	if want := contract.ConfirmToken(t.inst.AgentID, t.inst.Version, req.PurgeData); want != req.ConfirmToken {
		return contract.Result{}, s.failMetric(contract.OpRetire, contract.ErrConfirmRequired.Clone().
			WithDetail("field", "confirm_token").
			WithDetail("version", t.inst.Version).
			WithDetail("purge_data", req.PurgeData).
			WithDetail("why", "令牌与当前实例版本或清理意图不符"))
	}
	if s.store == nil {
		return contract.Result{}, s.failMetric(contract.OpRetire, missing("store"))
	}

	jobID := s.newID("job")
	s.putJob(ctx, contract.Progress{
		JobID: jobID, Op: contract.OpRetire, State: contract.JobRunning,
		Step: "queued", AgentID: t.inst.AgentID, TenantID: t.tenant(), UpdatedAt: s.now(),
	})

	agentID, tenant, operator := t.inst.AgentID, t.tenant(), req.Operator
	purge, reason, idem, trace := req.PurgeData, req.Reason, req.IdempotencyKey, req.TraceID
	s.run(func() {
		bg := context.WithoutCancel(ctx)
		s.runRetire(bg, jobID, agentID, tenant, operator, purge, reason, idem, trace)
	})

	return contract.Result{
		OK: true, Op: contract.OpRetire, AgentID: agentID,
		Version: t.inst.Version, State: cre.StateRetired,
		JobID: jobID, Reason: reason,
	}, nil
}

// runRetire 是 `Retire` 的异步体。
//
// 三个结局分别对应三枚错误码（见契约层）：
//
//   - 转终态失败 → 原样返回 C14 的错误（实例没动，可以直接重试）
//   - 清理一步没走成 → `AGM-503-011`（补装配后可重来）
//   - 清理走了一半 → `AGM-503-012`（不可重试，须人工介入）
func (s *Service) runRetire(ctx context.Context, jobID, agentID, tenant, operator string, purge bool, reason, idem, trace string) {
	fail := func(step string, err error) {
		s.putJob(ctx, contract.Progress{
			JobID: jobID, Op: contract.OpRetire, State: contract.JobFailed,
			Step: step, AgentID: agentID, TenantID: tenant, Message: firstLine(err.Error()), UpdatedAt: s.now(),
		})
		s.emit(ctx, contract.OpRetire, agentID, tenant, operator, "error", firstLine(err.Error()), map[string]any{
			"job_id": jobID, "step": step,
		})
	}

	if s.creators == nil {
		fail("transit", missing("creators"))
		return
	}
	if _, err := s.creators.Transit(ctx, cre.TransitRequest{
		AgentID:  agentID,
		To:       cre.StateRetired,
		Reason:   reason,
		Operator: operator,
		TraceID:  trace,
	}); err != nil {
		fail("transit", err)
		return
	}
	s.counter(contract.MetricStateChangeTotal).Inc()
	s.counter(contract.MetricRetireTotal).Inc()

	res := contract.Result{OK: true, Op: contract.OpRetire, AgentID: agentID, JobID: jobID, Reason: reason}
	if purge {
		s.putJob(ctx, contract.Progress{
			JobID: jobID, Op: contract.OpRetire, State: contract.JobRunning,
			Step: "purging", AgentID: agentID, TenantID: tenant, UpdatedAt: s.now(),
			Message: s.stepText(ctx, "purging"),
		})
		cleaned, pending, err := s.purge(ctx, agentID, tenant, operator)
		if err != nil {
			fail("purge", err)
			return
		}
		res.Cleaned, res.Pending = cleaned, pending
		if len(pending) > 0 {
			// 清了一半：**实例已退役但数据没清干净**，这是最不能接受的一种
			// "看起来成功了"。任务记 `failed`，错误码不可重试
			fail("purge", contract.ErrCleanupPartial.Clone().
				WithDetail("pending", strings.Join(pending, ",")).
				WithDetail("cleaned", strings.Join(cleaned, ",")).
				WithDetail("why", "实例已退役，但清理未走完，需人工确认"))
			s.deleteProfile(ctx, agentID)
			return
		}
	}

	s.deleteProfile(ctx, agentID)
	s.putJob(ctx, contract.Progress{
		JobID: jobID, Op: contract.OpRetire, State: contract.JobSucceeded,
		Step: "succeeded", AgentID: agentID, TenantID: tenant, UpdatedAt: s.now(),
	})
	s.counter(contract.MetricAgentTotal).Inc()
	s.emit(ctx, contract.OpRetire, agentID, tenant, operator, "success", reason, map[string]any{
		"job_id":  jobID,
		"purged":  purge,
		"cleaned": strings.Join(res.Cleaned, ","),
	})
}

// purge 调 C22 清数据，先过它的 delete 授权。
//
// **清理前一定要问一次 C22 的 `delete`**：C26 判的是"能不能改这个 Agent"，
// 而删数据是另一件事——把"有权停用"当成"有权清库"，正是 5.19 卡面
// 要求把两步分开判的原因。
func (s *Service) purge(ctx context.Context, agentID, tenant, operator string) (cleaned, pending []string, err error) {
	if s.isolator == nil {
		return nil, nil, contract.ErrPurgeFailed.Clone().
			WithDetail("port", "isolator").
			WithDetail("why", "要求清数据但隔离器未装配，拒绝退役到「已清」的假象")
	}
	if err := s.visible(ctx, cre.AgentInstance{AgentID: agentID, TenantID: tenant, OwnerID: operator}, operator, tenant, isoActionDelete, contract.OpRetire); err != nil {
		return nil, nil, contract.ErrPurgeFailed.Clone().
			WithDetail("why", "清理未获隔离器许可").
			WithDetail("cause", firstLine(err.Error()))
	}
	r, err := s.isolator.Purge(ctx, agentID)
	if err != nil {
		return nil, nil, contract.ErrPurgeFailed.Clone().
			WithDetail("cause", firstLine(err.Error()))
	}
	for k := range r.DeletedCounts {
		cleaned = append(cleaned, k)
	}
	sort.Strings(cleaned)
	pending = append(pending, r.Pending...)
	sort.Strings(pending)
	return cleaned, pending, nil
}

// deleteProfile 删名字登记。失败只告警：实例已经退役，名字留着不影响任何判定。
func (s *Service) deleteProfile(ctx context.Context, agentID string) {
	if s.store == nil {
		return
	}
	if err := s.store.DeleteProfile(ctx, agentID); err != nil {
		s.warn(ctx, "退役后删除名字登记失败（不影响退役结论）")
	}
}

// stepFallbacks 是步骤 token 的内置中文说明。
//
// **token 与说明分开**：`Progress.Step` 保持机器可读的稳定值
// （`applying` 一类），人可读的那句放 `Message`。把本地化过的文案
// 填进 `Step` 的话，一个英文部署里就再也没有东西可以拿来做状态判定了
var stepFallbacks = map[string]string{
	"queued":    "已排队",
	"snapshot":  "正在读取装配快照",
	"applying":  "正在按快照落地新实例",
	"profile":   "已复制实例，正在登记名称",
	"purging":   "正在清理数据",
	"succeeded": "已完成",
}

// stepText 把步骤 token 变成人可读说明。
//
// 取词器（C29）未装配或取不到时用内置中文，**绝不返回空串**：
// 一个空的进度说明在界面上就是一行空白，用户分不清是“正在跑”还是“卡住了”
func (s *Service) stepText(ctx context.Context, step string) string {
	fallback, ok := stepFallbacks[step]
	if !ok {
		fallback = step
	}
	return s.tr(ctx, "agentmgr.step."+step, fallback)
}

// putJob 落一次任务进度。失败不阻断主流程（任务表是进度落点，不是权威记录）。
func (s *Service) putJob(ctx context.Context, p contract.Progress) {
	if s.store == nil {
		return
	}
	if err := s.store.PutJob(ctx, p); err != nil {
		s.warn(ctx, "任务进度写入失败（不影响主流程）")
	}
}
