package adminconsole

// 异步动作的进度查询。
//
// 两个下游、两套状态机、两种计数口径，本站只做三件事：
// 路由到对的下游、把会话身份交给它、把回执**原样**投影出来。
// 不缓存（任务本体在下游）、不合并状态词（编一套共同词表就是在本站造第三个
// 状态机）、不替下游判断「这算完成了吗」。

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// Progress 查询一次异步动作的进度。
func (s *Service) Progress(ctx context.Context, req contract.ProgressRequest) (contract.ProgressView, error) {
	start := s.now()
	defer func() {
		s.meter.Histogram(contract.MetricViewLatencyMS).Observe(float64(s.now().Sub(start).Milliseconds()))
	}()
	if err := req.Validate(); err != nil {
		return contract.ProgressView{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ProgressView{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ProgressView{}, err
	}
	// 与看态势、查审计同一条口径：只读视图逐次问 C26，不因为「已经是管理员」就免检。
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:progress"); err != nil {
		return contract.ProgressView{}, err
	}
	jobID := strings.TrimSpace(req.JobID)
	switch req.Source {
	case contract.TaskSourceAgent:
		if s.agents == nil {
			return contract.ProgressView{}, missing("agents")
		}
		// 归属由 C31 判：把会话主体与租户交过去，本站不自报一个「我是管理员」的身份。
		p, err := s.agents.Progress(ctx, agm.JobRequest{
			JobID: jobID, Actor: sess.Subject, TenantID: sess.TenantID,
		})
		if err != nil {
			return contract.ProgressView{}, downstream("agents", err)
		}
		return contract.ProgressView{
			Source: contract.TaskSourceAgent, JobID: p.JobID, Op: p.Op,
			State: string(p.State), Step: p.Step,
			Terminal: p.State.Terminal(),
			AgentID:  p.AgentID, NewAgentID: p.NewAgentID,
			Message: p.Message, UpdatedAt: p.UpdatedAt,
		}, nil
	}
	return contract.ProgressView{}, contract.ErrBadRequest.Clone().
		WithDetail("field", "source").WithDetail("value", string(req.Source))
}
