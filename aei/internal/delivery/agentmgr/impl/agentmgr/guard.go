package agentmgr

import (
	"context"
	"fmt"
	"strings"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// target 是一次操作解析出来的上下文。
type target struct {
	inst    cre.AgentInstance
	prof    contract.Profile
	hasProf bool
}

// tenant 返回实例归属的租户（**审计与隔离判定的唯一来源**）。
func (t target) tenant() string { return t.inst.TenantID }

// owner 返回实例归属的主体。
func (t target) owner() string {
	if t.inst.OwnerID != "" {
		return t.inst.OwnerID
	}
	return t.prof.UserID
}

// name 返回展示用名称（Profile 缺失时为空，由 `Named` 表达"还没起名"）。
func (t target) name() string {
	if t.hasProf {
		return t.prof.Name
	}
	return ""
}

// authorize 调 C26 判"这个主体能不能对这个资源做这个动作"。
//
// **排在取实例之前**（理由见包注释）：未授权者对所有标识都拿到同一个 403，
// 于是 403 与 404 的差异不再是一支探针。
//
// 判定的资源标识**不需要实例存在**（它就是一个字符串），这正是它能排在前面
// 的技术原因——不是"顺便先判一下"。
func (s *Service) authorize(ctx context.Context, op, subject, resource, tenantID string) error {
	if s.authz == nil {
		return missing("authz")
	}
	act, ok := contract.ActionFor(op)
	if !ok {
		// 入口没有对应动作 = 契约层漏登记。**不能默认放行**：
		// 默认放行的后果是"新加一个入口时它天然不需要授权"。
		return contract.ErrDenied.Clone().WithDetail("why", "入口未登记授权动作").WithDetail("op", op)
	}
	d, err := s.authz.Authorize(ctx, iam.AuthorizeRequest{
		Subject:  subject,
		Action:   act,
		Resource: resource,
		Ctx:      iam.AuthzCtx{TenantID: tenantID},
	})
	if err != nil {
		// 拿不到结论即拒绝（fail-closed）。这是本组件唯一的 fail-closed 端口
		return contract.ErrDenied.Clone().WithDetail("cause", firstLine(err.Error())).WithDetail("op", op)
	}
	if !d.Allowed {
		s.deny(ctx, op, "", tenantID, subject, "授权未通过："+d.Reason)
		return contract.ErrDenied.Clone().
			WithDetail("op", op).
			WithDetail("policy", d.PolicyID).
			WithDetail("why", d.Reason)
	}
	return nil
}

// load 取实例并判「存在 / 有人认领 / 可见」。
//
// 三步都按 404 收口，但**理由各不相同**，实现必须按这个次序判：
//
//  1. 取不到 → 不存在
//  2. `OwnerID` 或 `TenantID` 为空 → **无人认领**。C22 对无人认领的资源一律拒绝，
//     但它只在 `Enforce` 里判；本组件提前一步报 404，是为了让"没有归属的实例"
//     在**读路径上也**不可见——否则一个半落地状态的实例会在清单里露出来
//  3. C22 `Enforce(read)` 拒绝 → 跨租户 / 越界 → 404
func (s *Service) load(ctx context.Context, agentID, subject, tenantID, op string) (target, error) {
	if s.instances == nil {
		return target{}, missing("instances")
	}
	inst, ok, err := s.instances.GetAgent(ctx, agentID)
	if err != nil {
		return target{}, err
	}
	if !ok {
		s.deny(ctx, op, agentID, tenantID, subject, "实例不存在")
		return target{}, contract.ErrNotFound.Clone().WithDetail("agent_id", agentID)
	}
	if strings.TrimSpace(inst.OwnerID) == "" || strings.TrimSpace(inst.TenantID) == "" {
		s.deny(ctx, op, agentID, tenantID, subject, "实例无归属")
		return target{}, contract.ErrNotFound.Clone().
			WithDetail("agent_id", agentID).
			WithDetail("why", "实例未登记归属，按无人认领处理")
	}
	if err := s.visible(ctx, inst, subject, tenantID, iso.ActionRead, op); err != nil {
		return target{}, err
	}
	t := target{inst: inst}
	// Profile 读失败**不影响主流程**：名字丢了是显示问题，不是权限问题。
	// 而"因为名字读不出来就报 404"会让一个正在用的 Agent 突然查不到。
	if s.store != nil {
		if p, ok, err := s.store.GetProfile(ctx, agentID); err == nil && ok {
			t.prof, t.hasProf = p, true
		}
	}
	return t, nil
}

// visible 调 C22 判可见性。**拒绝一律报 404**（理由见包注释）。
func (s *Service) visible(ctx context.Context, inst cre.AgentInstance, subject, tenantID string, act iso.Action, op string) error {
	if s.isolator == nil {
		return missing("isolator")
	}
	d, err := s.isolator.Enforce(ctx,
		iso.Context{Subject: subject, TenantID: tenantID, AgentID: inst.AgentID},
		contract.ResourceFor(inst),
		act,
	)
	if err != nil {
		// 拿不到结论即拒绝，且**按不存在报**：报 503 会让探测者知道
		// "这个标识是真的，只是边界服务挂了"
		s.deny(ctx, op, inst.AgentID, inst.TenantID, subject, "隔离判定不可得")
		return contract.ErrNotFound.Clone().
			WithDetail("agent_id", inst.AgentID).
			WithDetail("why", "隔离判定不可得，按不可见处理")
	}
	if !d.Allowed {
		s.deny(ctx, op, inst.AgentID, inst.TenantID, subject, "隔离判定拒绝："+d.Reason)
		return contract.ErrNotFound.Clone().
			WithDetail("agent_id", inst.AgentID).
			WithDetail("why", d.Reason)
	}
	return nil
}

// writable 判实例是否还允许被改动（终态不可改）。
//
// **只判终态**，不判"这个状态能不能转成那个状态"——后者是 C14 那张表的事
// （见包注释第一条边界）。终态之所以能在这里判，是因为 `Terminal()` 是 C14 的
// **同一个方法**，不是抄过来的一张表。
func writable(t target, op string) error {
	if t.inst.Status.Terminal() {
		return contract.ErrBadTransit.Clone().
			WithDetail("op", op).
			WithDetail("state", string(t.inst.Status)).
			WithDetail("why", "终态实例不可再变更（4.7：retired / discarded 为终态）")
	}
	return nil
}

// profileName 取"该用哪个名字做判重"：改过的用新名字，没改的用旧名字。
func profileName(userID, name string) contract.Profile {
	n := contract.NormalizeName(name)
	return contract.Profile{UserID: userID, Name: n, NameKey: contract.NameKey(userID, n)}
}

// checkNameFree 判名称在同一主体下是否已被别的实例占用。
//
// **同名不算冲突的唯一情形是它属于自己**：改名时"找到的那条就是我自己"是
// 正常情况（重复保存同一个名字），而 `FindByName` 不认人，所以必须在这里
// 比一次 `AgentID`。漏掉这一次比较，用户第二次保存同一个名字就会被报"名称冲突"
func (s *Service) checkNameFree(ctx context.Context, userID, name, selfID string) error {
	if s.store == nil {
		return nil
	}
	if contract.NormalizeName(name) == "" {
		return nil
	}
	key := contract.NameKey(userID, name)
	found, ok, err := s.store.FindByName(ctx, userID, key)
	if err != nil {
		return err
	}
	if ok && found.AgentID != selfID {
		return contract.ErrBadRequest.Clone().
			WithDetail("field", "name").
			WithDetail("why", "该名称已被同一主体下的另一个 Agent 使用").
			WithDetail("conflict_agent_id", found.AgentID)
	}
	return nil
}

// firstLine 取错误文本的第一行（进 `Details` 时避免整段堆栈）。
func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// errorCode 取错误码字符串（非平台错误返回空串）。
//
// 不直接拿 `err.Error()` 去做字符串匹配：那一步会把“码”与“消息”
// 混在一起，而消息是可以改的（即使只改一个标点也会让判定失效）。
func errorCode(err error) string {
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

// errorDetail 取错误详情里的一位（取不到返回空串、false）。
//
// **不只认字符串**：`Details` 里踏实存着 `int`（版本号）与 `bool`
// （`reverted`）。只认字符串的话，调用方会拿到一个“这位没有”的假象——
// 而 `reverted=false` 恰恰是本组件最需要被看见的一位。
func errorDetail(err error, key string) (string, bool) {
	e, ok := perrors.As(err)
	if !ok || e.Details == nil {
		return "", false
	}
	v, ok := e.Details[key]
	if !ok {
		return "", false
	}
	if sv, ok := v.(string); ok {
		return sv, true
	}
	return fmt.Sprintf("%v", v), true
}
