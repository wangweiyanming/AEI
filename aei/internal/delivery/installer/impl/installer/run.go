package installer

import (
	"context"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// run 是一轮操作的执行上下文：按计划逐步执行、记录每一步、维护进度。
//
// 为什么要有这一层而不是每个入口各写一遍：三步以上的流程里，
// "哪一步失败了"是排障唯一有用的信息。散在四个入口里之后，
// 必然有一处的 `Step` 忘了记、或者把失败记成了跳过
type run struct {
	s      *Service
	ctx    context.Context
	op     contract.Op
	taskID string
	total  int
	idx    int
	steps  []contract.Step
}

// startRun 登记一轮操作并返回执行上下文。
func (s *Service) startRun(ctx context.Context, op contract.Op, plan []contract.StepName) *run {
	rctx, cancel := context.WithCancel(ctx)
	taskID := s.newID("task")
	s.tasks.start(taskID, op, len(plan), s.now(), cancel)
	return &run{s: s, ctx: rctx, op: op, taskID: taskID, total: len(plan)}
}

// stepsDone 返回已记录的步骤（拷贝，调用方改不动内部状态）。
func (r *run) stepsDone() []contract.Step {
	out := make([]contract.Step, len(r.steps))
	copy(out, r.steps)
	return out
}

// mark 记录一个**已经判过**的步骤（预检、实例判定这类前置动作）。
//
// 前置动作也要有一步：否则报告里会从 `init-dirs` 直接开始，
// 读的人无从知道"预检到底跑没跑、结论是什么"
func (r *run) mark(name contract.StepName, st contract.StepStatus, detail string) {
	r.idx++
	r.steps = append(r.steps, contract.Step{
		Name:   name,
		Status: st,
		Detail: redact(detail),
	})
	r.s.tasks.step(r.taskID, name, r.idx, detail, r.s.now())
}

// step 执行一个步骤并记录结果。
//
// 失败即停：安装器不自动重试，继续往下走只会在一个已知坏掉的基础上
// 叠加更多写入，而回滚要处理的东西也就更多
func (r *run) step(name contract.StepName, fn func(ctx context.Context) (string, error)) error {
	if err := r.ctx.Err(); err != nil {
		r.mark(name, contract.StepFailed, "已取消，未执行")
		return contract.ErrBadTarget.Clone().WithDetail("why", "操作已取消").WithDetail("step", string(name))
	}
	r.idx++
	started := r.s.now()
	r.steps = append(r.steps, contract.Step{Name: name, Status: contract.StepRunning, StartedAt: started})
	r.s.tasks.step(r.taskID, name, r.idx, string(name), started)

	detail, err := fn(r.ctx)
	ended := r.s.now()
	cur := &r.steps[len(r.steps)-1]
	cur.EndedAt = ended

	// 每步耗时单独打点：总耗时 900s 说明不了任何问题，
	// 而"卡在 fetch-assets 上 400s"能直接指出是网络还是磁盘
	r.s.histogram(MetricStepDurationMs).Observe(elapsedMs(started, ended))

	if err != nil {
		cur.Status = contract.StepFailed
		cur.Err = redact(err.Error())
		if detail != "" {
			cur.Detail = redact(detail)
		}
		r.s.tasks.step(r.taskID, name, r.idx, cur.Err, ended)
		return err
	}
	cur.Status = contract.StepSucceeded
	cur.Detail = redact(detail)
	r.s.tasks.step(r.taskID, name, r.idx, cur.Detail, ended)
	return nil
}

// skip 记录一个被跳过的步骤。
//
// **跳过不是成功**：`fetch-assets` 在离线模式下被跳过，与"下载完了"
// 是两件事。合成一个状态之后，报告里就再也看不出这次安装
// 到底带了哪些资产
func (r *run) skip(name contract.StepName, detail string) {
	r.idx++
	r.steps = append(r.steps, contract.Step{
		Name:   name,
		Status: contract.StepSkipped,
		Detail: redact(detail),
	})
	r.s.tasks.step(r.taskID, name, r.idx, detail, r.s.now())
}

// finish 收尾：置终态。
func (r *run) finish(err error) {
	state := contract.TaskSucceeded
	if err != nil {
		state = contract.TaskFailed
		if r.ctx.Err() != nil {
			state = contract.TaskCancelled
		}
	}
	r.s.tasks.finish(r.taskID, state, r.s.now())
}
