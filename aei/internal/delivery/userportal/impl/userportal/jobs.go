package userportal

import (
	"context"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// JobStatus 先查本站归属，再问权威任务源（C31）。下游没有 owner/tenant 字段，顺序不能反。
func (s *Service) JobStatus(ctx context.Context, req contract.JobRequest) (contract.JobRef, error) {
	if err := req.Validate(); err != nil {
		return contract.JobRef{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.JobRef{}, err
	}
	if s.store == nil {
		return contract.JobRef{}, missing("store")
	}
	binding, ok, err := s.store.GetJob(ctx, req.JobID)
	if err != nil {
		return contract.JobRef{}, unavailable("store")
	}
	if !ok {
		return contract.JobRef{}, contract.ErrNotFound.Clone().WithDetail("job_id", req.JobID)
	}
	if binding.UserID != sess.Subject || binding.TenantID != sess.TenantID {
		s.emit(ctx, sess, "job_status", "job:"+req.JobID, auditcontract.ResultDenied, nil)
		return contract.JobRef{}, contract.ErrDenied.Clone().WithDetail("job_id", req.JobID)
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "portal:job:"+req.JobID); err != nil {
		return contract.JobRef{}, err
	}
	switch binding.Source {
	case contract.JobSourceAgentMgr:
		if s.agents == nil {
			return contract.JobRef{}, missing("agents")
		}
		p, err := s.agents.Progress(ctx, agm.JobRequest{
			JobID: req.JobID, Actor: sess.Subject, TenantID: sess.TenantID,
		})
		if err != nil {
			return contract.JobRef{}, downstream("agents", err)
		}
		return contract.JobRef{
			JobID: p.JobID, Status: agentJobState(p.State), Op: p.Op,
			Message: p.Message, UpdatedAt: p.UpdatedAt,
		}, nil
	}
	return contract.JobRef{}, unavailable("store")
}

func agentJobState(state agm.JobState) contract.JobState {
	switch state {
	case agm.JobRunning:
		return contract.JobRunning
	case agm.JobSucceeded:
		return contract.JobSucceeded
	case agm.JobFailed:
		return contract.JobFailed
	}
	return contract.JobFailed
}
