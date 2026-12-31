package adminconsole

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// Confirm 为高危动作签发单次确认令牌。
//
// 令牌绑动作、目标、参数指纹与主体，五分钟有效、一次即毁；
// 本体只在本次响应里出现一次，自有 Store 只存散列。
// 签发本身也是管理动作：过角色门槛与动作级授权，并留痕。
func (s *Service) Confirm(ctx context.Context, req contract.ConfirmRequest) (contract.ConfirmGrant, error) {
	if err := req.Validate(); err != nil {
		return contract.ConfirmGrant{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ConfirmGrant{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ConfirmGrant{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:"+string(req.Action)); err != nil {
		return contract.ConfirmGrant{}, err
	}
	if s.store == nil {
		return contract.ConfirmGrant{}, missing("store")
	}
	raw, err := s.newToken()
	if err != nil {
		return contract.ConfirmGrant{}, unavailable("store")
	}
	grant := contract.ConfirmGrant{
		Token: raw, Action: req.Action, Target: strings.TrimSpace(req.Target),
		ExpiresAt: s.now().Add(contract.ConfirmTokenTTL),
	}
	if err := s.store.PutConfirmToken(ctx, contract.ConfirmToken{
		Hash: contract.Fingerprint(raw), Action: req.Action, Target: grant.Target,
		Fingerprint: contract.ParamsFingerprint(req.Params),
		Subject:     sess.Subject, TenantID: sess.TenantID,
		ExpiresAt: grant.ExpiresAt, CreatedAt: s.now(),
	}); err != nil {
		return contract.ConfirmGrant{}, unavailable("store")
	}
	s.emit(ctx, sess, "confirm", actionLine(string(req.Action), grant.Target), auditcontract.ResultSuccess, map[string]any{
		"action": string(req.Action),
	})
	return grant, nil
}

// Act 执行管理动作。
//
// 顺序：校验 → 会话 → 角色门槛 → 动作级授权 → 高危核销令牌 → 幂等占用 →
// 委派下游 → 完成幂等 → 留痕。管理动作不自动重试：失败原样回给操作者，
// 由人决定是否再发起；幂等占用保证「再发起」与「重放」分得开。
// actionLine 审计里「动作 + 对象」那一行。
//
// target 只对按它定位的动作必填（contract.TargetPrefix），创建/导入/回滚类
// 的 req.Target 合法地是空的——直接拼会留下一个尾随空格，
// 审计里看起来像「对象名没记下来」。
func actionLine(op, target string) string {
	if t := strings.TrimSpace(target); t != "" {
		return op + " " + t
	}
	return op
}

func (s *Service) Act(ctx context.Context, req contract.ActRequest) (contract.ActResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ActResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ActResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ActResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:"+string(req.Action)); err != nil {
		return contract.ActResult{}, err
	}
	if req.Action.HighRisk() {
		if err := s.consumeConfirm(ctx, sess, req); err != nil {
			return contract.ActResult{}, err
		}
	}
	op := string(req.Action)
	fingerprint := contract.Fingerprint(op, strings.TrimSpace(req.Target), contract.ParamsFingerprint(req.Params))
	rec, replay, err := s.claim(ctx, sess, op, req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.ActResult{}, err
	}
	if replay {
		return contract.ActResult{
			Action: req.Action, Target: strings.TrimSpace(req.Target), Outcome: "replayed",
			JobID: rec.RefID, Message: "同一提交已完成，未重复执行", At: s.now(),
		}, nil
	}
	result, refID, err := s.execute(ctx, sess, req)
	if err != nil {
		s.release(ctx, sess, op, req.IdempotencyKey)
		s.emit(ctx, sess, "act", actionLine(op, req.Target), auditcontract.ResultError, map[string]any{
			"action": op,
		})
		return contract.ActResult{}, err
	}
	if err := s.complete(ctx, sess, op, req.IdempotencyKey, refID); err != nil {
		return contract.ActResult{}, err
	}
	s.meter.Counter(contract.MetricActionTotal).Inc()
	s.emit(ctx, sess, "act", actionLine(op, result.Target), auditcontract.ResultSuccess, map[string]any{
		"action": op,
	})
	return result, nil
}

// execute 按动作目录分发。每个执行器只做翻译与委派：
// 生命周期判在 C31，租户判在 C27，导入判在 旧C70，回滚判在 旧C38——
// 本站不持有第二套判定。
func (s *Service) execute(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	switch req.Action {
	case contract.ActionTenantCreate:
		return s.actTenantCreate(ctx, sess, req)
	case contract.ActionTenantDelete:
		return s.actTenantDelete(ctx, sess, req)
	case contract.ActionMemberAdd:
		return s.actMemberAdd(ctx, sess, req)
	case contract.ActionMemberRole:
		return s.actMemberRole(ctx, sess, req)
	case contract.ActionAgentRetire:
		return s.actAgentRetire(ctx, sess, req)
	case contract.ActionAgentTransit:
		return s.actAgentTransit(ctx, sess, req)
	case contract.ActionConfigRollback:
		return s.actConfigRollback(ctx, sess, req)
	}
	return contract.ActResult{}, "", contract.ErrBadRequest.Clone().WithDetail("field", "action")
}

func (s *Service) actTenantCreate(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.tenants == nil {
		return contract.ActResult{}, "", missing("tenants")
	}
	op, err := adminRoleOf(sess)
	if err != nil {
		return contract.ActResult{}, "", err
	}
	view, err := s.tenants.CreateTenant(ctx, tenantcontract.Tenant{
		Name: strings.TrimSpace(req.Params["name"]), IdempotencyKey: strings.TrimSpace(req.IdempotencyKey) + ":c64",
	}, op)
	if err != nil {
		return contract.ActResult{}, "", downstream("tenants", err)
	}
	return contract.ActResult{
		Action: req.Action, Target: view.ID, Outcome: "tenant_created",
		Message: view.Name, At: s.now(),
	}, view.ID, nil
}

func (s *Service) actTenantDelete(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.tenants == nil {
		return contract.ActResult{}, "", missing("tenants")
	}
	id, err := targetID(req.Target, "tenant")
	if err != nil {
		return contract.ActResult{}, "", err
	}
	mode := tenantcontract.DeleteMode(strings.ToLower(strings.TrimSpace(req.Params["mode"])))
	if mode != tenantcontract.DeleteSoft && mode != tenantcontract.DeleteHard {
		return contract.ActResult{}, "", contract.ErrBadRequest.Clone().WithDetail("field", "params.mode").
			WithDetail("why", "删除模式只接受 soft 或 hard")
	}
	op, err := adminRoleOf(sess)
	if err != nil {
		return contract.ActResult{}, "", err
	}
	res, err := s.tenants.DeleteTenant(ctx, id, tenantcontract.DeleteRequest{
		Mode: mode, IdempotencyKey: strings.TrimSpace(req.IdempotencyKey) + ":c64",
	}, op)
	if err != nil {
		return contract.ActResult{}, "", downstream("tenants", err)
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "tenant_deleted",
		Message: "模式 " + string(mode), At: s.now(),
	}, res.TenantID, nil
}

func (s *Service) actMemberAdd(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.tenants == nil {
		return contract.ActResult{}, "", missing("tenants")
	}
	id, err := targetID(req.Target, "tenant")
	if err != nil {
		return contract.ActResult{}, "", err
	}
	op, err := adminRoleOf(sess)
	if err != nil {
		return contract.ActResult{}, "", err
	}
	view, err := s.tenants.AddMember(ctx, id, tenantcontract.Member{
		UserID: strings.TrimSpace(req.Params["user_id"]),
		Roles:  []string{strings.TrimSpace(req.Params["role"])},
	}, op)
	if err != nil {
		return contract.ActResult{}, "", downstream("tenants", err)
	}
	// 成员关系落 C27 之后，角色还必须落到**会话读的那一处**（C26）。
	// 只写 C27 的话，站点上 200、留痕也有，被授权的人重登仍是 operator。
	if err := s.bindRole(ctx, view.UserID, strings.TrimSpace(req.Params["role"]), view.ID); err != nil {
		return contract.ActResult{}, "", err
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "member_added",
		Message: view.UserID, At: s.now(),
	}, view.ID, nil
}

func (s *Service) actMemberRole(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.tenants == nil {
		return contract.ActResult{}, "", missing("tenants")
	}
	id, err := targetID(req.Target, "tenant")
	if err != nil {
		return contract.ActResult{}, "", err
	}
	userID := strings.TrimSpace(req.Params["user_id"])
	op, err := adminRoleOf(sess)
	if err != nil {
		return contract.ActResult{}, "", err
	}
	if err := s.tenants.GrantRole(ctx, id, userID, strings.TrimSpace(req.Params["role"]), op); err != nil {
		return contract.ActResult{}, "", downstream("tenants", err)
	}
	// 同上——C27 只回答「谁属于这个租户」，会话里的 Roles 来自 C26。
	if err := s.bindRole(ctx, userID, strings.TrimSpace(req.Params["role"]), id); err != nil {
		return contract.ActResult{}, "", err
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "role_granted",
		Message: userID, At: s.now(),
	}, id + "/" + userID, nil
}

// bindRole 把角色写到会话真正读的地方（C26）。
//
// 失败时**不吞**：C27 那一半已经写进去了，回执必须说清「成员关系在、角色没到
// 会话」——否则用户重登后发现还是没权限，而系统刚跟他说过 200。
func (s *Service) bindRole(ctx context.Context, subject, role, tenantID string) error {
	if strings.TrimSpace(role) == "" {
		return contract.ErrBadRequest.Clone().WithDetail("field", "role").
			WithDetail("why", "角色不能为空：成员关系与角色是两笔账，空角色只写了前一笔")
	}
	if s.roles == nil {
		return missing("iam")
	}
	if err := s.roles.GrantRole(ctx, subject, role); err != nil {
		// 不吞：C27 那一半已经写进去了。回执要能让操作者看出「成员关系在、
		// 角色没到会话」，而不是一条 200 + 重登后照旧 403。
		return contract.ErrDependencyUnavailable.Clone().
			WithDetail("port", "iam").
			WithDetail("by_tenant", tenantID).
			WithDetail("why", "租户成员关系已写入，但角色没写到会话读的那一处；重新登录不会生效").
			WithDetail("cause", err.Error())
	}
	return nil
}

// actAgentRetire 委派 C31。
//
// C31 的退役令牌绑「实例 + 当前装配版本 + 是否清数据」，版本只能从
// C31 的详情读到——先取详情再派生令牌。控制台自己的 confirm_token
// 回答「管理员确认过」，C31 的令牌回答「确认的就是这一版」，
// 两道确认各管一件事，谁也不替谁。
func (s *Service) actAgentRetire(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.agents == nil {
		return contract.ActResult{}, "", missing("agents")
	}
	id, err := targetID(req.Target, "agent")
	if err != nil {
		return contract.ActResult{}, "", err
	}
	detail, err := s.agents.Get(ctx, agm.GetRequest{
		AgentID: id, Actor: sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return contract.ActResult{}, "", downstream("agents", err)
	}
	purge := strings.EqualFold(strings.TrimSpace(req.Params["purge_data"]), "true")
	res, err := s.agents.Retire(ctx, agm.RetireRequest{
		AgentID: id, ConfirmToken: agm.ConfirmToken(id, detail.Version, purge),
		PurgeData: purge, Reason: strings.TrimSpace(req.Params["reason"]),
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey) + ":c31",
		Operator:       sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return contract.ActResult{}, "", downstream("agents", err)
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "agent_retired",
		JobID: res.JobID, Message: res.Reason, At: s.now(),
	}, jobRef(res.JobID, "agent:"+id), nil
}

func (s *Service) actAgentTransit(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.agents == nil {
		return contract.ActResult{}, "", missing("agents")
	}
	id, err := targetID(req.Target, "agent")
	if err != nil {
		return contract.ActResult{}, "", err
	}
	to := cre.AgentState(strings.ToLower(strings.TrimSpace(req.Params["to"])))
	if !to.Valid() || to == cre.StateDraft {
		return contract.ActResult{}, "", contract.ErrBadRequest.Clone().WithDetail("field", "params.to").
			WithDetail("value", req.Params["to"]).WithDetail("why", "只接受生命周期八态之一（不含 draft）")
	}
	// `ready` 由**试跑门禁**进入（4.7：ready 的进入条件是 4.6 清单第 7 项通过）。
	//
	// 控制台没有代跑试跑的入口，也不接受调用方自报「试跑通过」——那等于让
	// 请求方自己给自己发证。放给下游拒的后果是操作者看到 C14 的错误码，
	// 而那句话真正的意思是「这一步不该由这里发起」，不是「哪里坏了」。
	if to == cre.StateReady {
		return contract.ActResult{}, "", contract.ErrBadRequest.Clone().WithDetail("field", "params.to").
			WithDetail("value", req.Params["to"]).
			WithDetail("why", "ready 只能由试跑门禁进入（4.7）；控制台不代跑试跑，请走试跑门禁后由 C14 推进")
	}
	res, err := s.agents.Transit(ctx, agm.TransitRequest{
		AgentID: id, To: to, Reason: strings.TrimSpace(req.Params["reason"]),
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey) + ":c31",
		Operator:       sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return contract.ActResult{}, "", downstream("agents", err)
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "agent_transited",
		JobID: res.JobID, Message: string(res.State), At: s.now(),
	}, jobRef(res.JobID, "agent:"+id), nil
}

// jobRef 幂等完成记录的对象标识：异步动作用下游任务号，
// 同步动作用稳定的对象标识——完成记录绝不留空引用。
func jobRef(jobID, fallback string) string {
	if strings.TrimSpace(jobID) != "" {
		return jobID
	}
	return fallback
}

func (s *Service) actConfigRollback(ctx context.Context, sess iam.Session, req contract.ActRequest) (contract.ActResult, string, error) {
	if s.config == nil {
		return contract.ActResult{}, "", missing("config")
	}
	receipt, err := s.config.Rollback(ctx,
		strings.TrimSpace(req.Params["target_version"]), strings.TrimSpace(req.Params["reason"]),
		sess.Subject, sess.TenantID, strings.TrimSpace(req.IdempotencyKey)+":c38")
	if err != nil {
		return contract.ActResult{}, "", downstream("config", err)
	}
	return contract.ActResult{
		Action: req.Action, Target: req.Target, Outcome: "config_rolled_back",
		Message: receipt.Version, At: s.now(),
	}, receipt.Version, nil
}

// adminRoleOf 取会话里那个过门槛的管理员角色。
//
// C27 的 operator 参数比的是**管理员角色标识**（tenant.AdminRoles），不是主体：
// 传主体过去，每一次写操作都会被判「非管理员」，真实系统里
// 控制台就永远建不了租户、加不了成员——而两侧的单测都绿，因为 C32 的替身
// 直接忽略了这一位。主体本身不会丢：C32 自己以主体为 actor 记 C21 审计。
func adminRoleOf(sess iam.Session) (string, error) {
	for _, r := range sess.Roles {
		if contract.IsAdminRole(r) {
			return r, nil
		}
	}
	return "", contract.ErrDenied.Clone().WithDetail("why", "会话中没有管理员角色")
}
