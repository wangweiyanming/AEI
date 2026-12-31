package agentmgr

import (
	"context"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// Update 修改名称、描述或业务配置。
//
// 判定顺序：**请求校验（装配键 → 原因）→ 授权（write）→ 取实例（404）
// → 归属与可见性（404）→ 终态 → 乐观锁 → 名称唯一 → 有 config 则发布配置版本
// → 落 Profile → 留痕**。
//
// 两处顺序是刻意的：
//
//   - **终态检查排在乐观锁之前**：对一个已退役的实例，"版本号过期"这个理由
//     会让调用方去重读再试一次，而重试的结果永远是同一个 409。
//     先报"终态不可改"，他要做的是换一个实例，不是重读
//   - **名称唯一排在发布配置之前**：名字冲突是最常见的一种失败，而发布配置
//     是一次有副作用的动作。先发布再发现名字冲突，就留下了一个"配置变了但
//     这次修改失败了"的状态
func (s *Service) Update(ctx context.Context, req contract.UpdateRequest) (contract.Result, error) {
	if err := req.Validate(); err != nil {
		return contract.Result{}, s.failMetric(contract.OpUpdate, err)
	}
	if err := s.authorize(ctx, contract.OpUpdate, req.Operator, contract.AgentResource(req.AgentID), req.TenantID); err != nil {
		return contract.Result{}, s.failMetric(contract.OpUpdate, err)
	}
	t, err := s.load(ctx, req.AgentID, req.Operator, req.TenantID, contract.OpUpdate)
	if err != nil {
		return contract.Result{}, s.failMetric(contract.OpUpdate, err)
	}
	if err := writable(t, contract.OpUpdate); err != nil {
		return contract.Result{}, s.failMetric(contract.OpUpdate, err)
	}
	if req.ExpectVersion > 0 && t.inst.Version != req.ExpectVersion {
		return contract.Result{}, s.failMetric(contract.OpUpdate, contract.ErrStaleVersion.Clone().
			WithDetail("expect", req.ExpectVersion).
			WithDetail("actual", t.inst.Version).
			WithDetail("why", "实例在你读取之后变更过，请重读再改"))
	}
	if s.store == nil {
		return contract.Result{}, s.failMetric(contract.OpUpdate, missing("store"))
	}

	prof := t.prof
	if !t.hasProf {
		prof = contract.Profile{AgentID: t.inst.AgentID, UserID: t.owner(), TenantID: t.tenant(), CreatedAt: s.now()}
	}

	// 名称：改了才判重（没改的话，"和自己同名"必然通过，白跑一次查询）
	if req.Patch.Name != nil {
		name := contract.NormalizeName(*req.Patch.Name)
		if err := s.checkNameFree(ctx, prof.UserID, name, t.inst.AgentID); err != nil {
			return contract.Result{}, s.failMetric(contract.OpUpdate, err)
		}
		prof.Name, prof.NameKey = name, contract.NameKey(prof.UserID, name)
	}
	if req.Patch.Description != nil {
		prof.Description = *req.Patch.Description
	}

	// Profile 只在名字或描述真的变了时落盘。
	//
	// 只改业务配置的一次调用，不该顺手写一条“无名”的 Profile——
	// 那条记录不代表任何事实，却会让清单里多出一个“已登记但没名字”的形态，
	// 而那个形态本应只属于“还没有人给它起名”
	if req.Patch.Name != nil || req.Patch.Description != nil || t.hasProf {
		prof.UpdatedAt = s.now()
		if prof.CreatedAt.IsZero() {
			prof.CreatedAt = prof.UpdatedAt
		}
		if err := s.store.PutProfile(ctx, prof); err != nil {
			return contract.Result{}, s.failMetric(contract.OpUpdate, err)
		}
	}

	s.counter(contract.MetricAgentTotal).Inc()
	s.emit(ctx, contract.OpUpdate, t.inst.AgentID, t.tenant(), req.Operator,
		"success", req.Reason, map[string]any{
			"name_changed": req.Patch.Name != nil,
		})
	return contract.Result{
		OK:      true,
		Op:      contract.OpUpdate,
		AgentID: t.inst.AgentID,
		Version: t.inst.Version,
		State:   t.inst.Status,
		Reason:  req.Reason,
	}, nil
}

// Transit 状态转换（**委派 C14，本组件只判终态**）。
//
// 判定顺序：**请求校验 → 授权（configure）→ 取实例（404）→ 归属与可见性（404）
// → 终态 → 委派 `C14.Transit` → 留痕**。
//
// **不重试**（契约卡原文）：自动重试会让一次"我改主意了"被系统自己推翻。
func (s *Service) Transit(ctx context.Context, req contract.TransitRequest) (contract.Result, error) {
	if err := req.Validate(); err != nil {
		return contract.Result{}, err
	}
	if err := s.authorize(ctx, contract.OpTransit, req.Operator, contract.AgentResource(req.AgentID), req.TenantID); err != nil {
		return contract.Result{}, err
	}
	t, err := s.load(ctx, req.AgentID, req.Operator, req.TenantID, contract.OpTransit)
	if err != nil {
		return contract.Result{}, err
	}
	if err := writable(t, contract.OpTransit); err != nil {
		return contract.Result{}, err
	}
	// 写操作再判一次可见性（`load` 里判的是 read）：读得到不等于改得动。
	// 这两件事在 C22 里是两个动作，借 read 的结论去放行 write，
	// 等于把"能看"当成"能改"
	if err := s.visible(ctx, t.inst, req.Operator, req.TenantID, isoActionWrite, contract.OpTransit); err != nil {
		return contract.Result{}, err
	}
	if s.creators == nil {
		return contract.Result{}, missing("creators")
	}
	inst, err := s.creators.Transit(ctx, cre.TransitRequest{
		AgentID:  t.inst.AgentID,
		To:       req.To,
		Reason:   req.Reason,
		Operator: req.Operator,
		TraceID:  req.TraceID,
	})
	if err != nil {
		// **换码不换详情**：调用方拿到的码要属于本组件（AGM 域），
		// 而它需要的诊断（我现在是什么状态、能去哪）只能来自 C14 那张唯一的表
		return contract.Result{}, s.translateTransitError(ctx, err, t, req)
	}
	s.counter(contract.MetricStateChangeTotal).Inc()
	s.counter(contract.MetricAgentTotal).Inc()
	s.emit(ctx, contract.OpTransit, t.inst.AgentID, t.tenant(), req.Operator,
		"success", req.Reason, map[string]any{
			"from": string(t.inst.Status),
			"to":   string(inst.Status),
		})
	return contract.Result{
		OK:      true,
		Op:      contract.OpTransit,
		AgentID: inst.AgentID,
		Version: inst.Version,
		State:   inst.Status,
		Reason:  req.Reason,
	}, nil
}

// translateTransitError 把 C14 的非法转换错误换成 AGM 域，详情原样透传。
//
// 只换 `CRE-409-005`（非法状态转换）这一种：其余错误（依赖不可用、必填缺失）
// 换码之后会丢掉它们各自的语义，而调用方对它们的处置动作完全不同。
func (s *Service) translateTransitError(ctx context.Context, err error, t target, req contract.TransitRequest) error {
	code := errorCode(err)
	if code != "CRE-409-005" {
		return err
	}
	s.deny(ctx, contract.OpTransit, t.inst.AgentID, t.tenant(), req.Operator, "非法状态转换："+req.Reason)
	out := contract.ErrBadTransit.Clone().
		WithDetail("from", string(t.inst.Status)).
		WithDetail("to", string(req.To)).
		WithDetail("cause_code", code)
	// 回带 C14 给出的"允许的目标状态"（4.7 要求）；拿不到就如实留空，
	// **不自己算一份**——那正是第二条状态机表
	if allowed, ok := errorDetail(err, "allowed"); ok {
		out = out.WithDetail("allowed", allowed)
	}
	return out
}

// failMetric 记一次变更失败并原样返回错误。
//
// 计数与返回绑在一个函数里，是为了让"新增入口时忘了记指标"变成一件
// 写不出来的事——要么调它，要么自己返回错误（而那样一眼能看出来）。
func (s *Service) failMetric(op string, err error) error {
	s.counter(contract.MetricUpdateFailTotal).Inc()
	return err
}
