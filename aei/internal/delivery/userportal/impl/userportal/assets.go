package userportal

import (
	"context"
	"time"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/delivery/userportal/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// ListAssets 实时组合 C31 与 C08；C11 的不可按主体列包边界明确呈现在返回值里。
func (s *Service) ListAssets(ctx context.Context, req contract.AssetsRequest) (contract.Assets, error) {
	if err := req.Validate(); err != nil {
		return contract.Assets{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.Assets{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "portal:assets"); err != nil {
		s.emit(ctx, sess, "list_assets", "portal:assets", auditcontract.ResultDenied, nil)
		return contract.Assets{}, err
	}
	if s.agents == nil {
		return contract.Assets{}, missing("agents")
	}
	if s.records == nil {
		return contract.Assets{}, missing("records")
	}
	limit := contract.EffectiveLimit(req.Limit)

	// Agent 清单：limit+1 探测「还有没有更多」。
	//
	// 顶到 C31 的读取上限时探测不可达——下游把 201 截成 200，给不出
	// 第 limit+1 条，这时 has_more 留 nil：写 false 是编一个「没有了」。
	// Agent 清单不做翻页：排序键（UpdatedAt 降序）可变，键集游标做不到
	// 不丢不重；这里只回答「按当前 limit 还有没有」。
	agentsProbe := limit + 1
	agentsProbeOK := agentsProbe <= agm.MaxListLimit
	if !agentsProbeOK {
		agentsProbe = agm.MaxListLimit
	}
	agents, err := s.agents.List(ctx, agm.Filter{
		UserID: sess.Subject, TenantID: sess.TenantID, Limit: agentsProbe,
		Actor: sess.Subject, TraceID: req.TraceID,
	})
	if err != nil {
		return contract.Assets{}, downstream("agents", err)
	}
	var agentsMore *bool
	if agentsProbeOK {
		more := len(agents) > limit
		agentsMore = &more
		if more {
			agents = agents[:limit]
		}
	}

	// 原始资料：游标页读满可见窗口、再按键集过滤。
	//
	// C08 不支持游标，但它的排序键 (CreatedAt, ID) 稳定且清单 append-only，
	// 在本站过滤即可不丢不重。读满有界（MaxExportRecords=10000 是 C08 自己
	// 的硬上限，超出那部分它本来就看不见，不是这一层新造的截断）。
	fetch := limit + 1
	if req.RawCursor != "" {
		fetch = raw.MaxExportRecords
	}
	records, err := s.records.List(ctx, raw.ExportFilter{Author: sess.Subject}, sess.TenantID, fetch)
	if err != nil {
		return contract.Assets{}, downstream("records", err)
	}
	if req.RawCursor != "" {
		// Validate 已拦过认不出的游标，这里解第二遍不会失败。
		at, id, _ := contract.DecodeRawCursor(req.RawCursor)
		filtered := make([]raw.Record, 0, len(records))
		for _, r := range records {
			if r.CreatedAt.After(at) || (r.CreatedAt.Equal(at) && r.ID > id) {
				filtered = append(filtered, r)
			}
		}
		records = filtered
	}
	rawMore := len(records) > limit
	nextCursor := ""
	if rawMore {
		records = records[:limit]
		// 游标只在「确有下一页」时给出：没有下一页还发一个游标，
		// 就是编一个不存在的页。
		last := records[len(records)-1]
		nextCursor = contract.EncodeRawCursor(last.CreatedAt, last.ID)
	}

	// Agent 归属与专业范围投影：清单里一并给出，让界面能按 Agent 切换并展示标签。
	// 缺标签时用关键词兜底补一次；历史降级成 keyword 的标签则尝试自动升级为
	// 大模型归纳（带节流与短超时），避免早期句子碎片标签一直挂着不更新。
	var scopes []contract.AgentScope
	if s.store != nil {
		var err error
		scopes, err = s.store.ListAgentScopes(ctx, sess.TenantID, sess.Subject)
		if err != nil {
			return contract.Assets{}, err
		}
		for i := range scopes {
			sc := scopes[i]
			if sc.Domain == "" {
				continue
			}
			if sc.SpecialtySource == "keyword" {
				if updated, ok := s.retryKeywordScope(ctx, sess, sc); ok {
					scopes[i] = updated
					continue
				}
			}
			if len(sc.Specialties) > 0 {
				continue
			}
			materials, count, merr := s.agentMaterials(ctx, sess, sc.Domain)
			if merr != nil || len(materials) == 0 {
				continue
			}
			sc.ExperienceCount = count
			sc.Specialties = keywordSpecialties(materials, s.agentLabelForTagger(ctx, sess, sc))
			sc.SpecialtySource = "keyword"
			sc.SpecialtyUpdatedAt = s.now()
			sc.UpdatedAt = s.now()
			_ = s.store.PutAgentScope(ctx, sc)
			scopes[i] = sc
		}
	}

	// 历史列表要显示经验具体内容，而不是只显示所属领域与时间戳。
	contents := make(map[string]string, len(records))
	for _, rec := range records {
		if text := s.recordText(ctx, rec); text != "" {
			contents[rec.ID] = text
		}
	}

	return contract.Assets{
		Agents: agents, AgentScopes: scopes, RawRecords: records,
		RecordContents:    contents,
		PackagesAvailable: false, PackagesReason: contract.PackagesUnavailableReason,
		AgentsHasMore:        agentsMore,
		RawRecordsHasMore:    rawMore,
		RawRecordsNextCursor: nextCursor,
	}, nil
}

// StartCreate 只委派 C31 的对话式创建，不接受也不保存任何装配描述。
func (s *Service) StartCreate(ctx context.Context, req contract.StartCreateRequest) (agm.SessionRef, error) {
	if err := req.Validate(); err != nil {
		return agm.SessionRef{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return agm.SessionRef{}, err
	}
	if s.agents == nil {
		return agm.SessionRef{}, missing("agents")
	}
	ref, err := s.agents.StartCreate(ctx, agm.StartCreateRequest{
		UserID: sess.Subject, TenantID: sess.TenantID, Locale: req.Locale,
		Intent: req.Intent, TraceID: req.TraceID,
	})
	if err != nil {
		return agm.SessionRef{}, downstream("agents", err)
	}
	s.emit(ctx, sess, "start_create", "agent_create:"+ref.SessionID, auditcontract.ResultSuccess, nil)
	return ref, nil
}

// PrepareRetire 取当前装配版本并派生退役确认令牌。
//
// 这一步替代了旧界面上那个「当前账号口令」输入框：退役要的从来不是口令
// （会话已经证明你是谁），而是「你要退的是哪一版、清不清数据」。
func (s *Service) PrepareRetire(ctx context.Context,
	req contract.ConfirmRetireRequest) (contract.ConfirmRetireReply, error) {
	if err := req.Validate(); err != nil {
		return contract.ConfirmRetireReply{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ConfirmRetireReply{}, err
	}
	if s.agents == nil {
		return contract.ConfirmRetireReply{}, missing("agents")
	}
	detail, err := s.agents.Get(ctx, agm.GetRequest{
		AgentID: req.AgentID, Actor: sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		return contract.ConfirmRetireReply{}, downstream("agents", err)
	}
	return contract.ConfirmRetireReply{
		Token:     agm.ConfirmToken(req.AgentID, detail.Version, req.PurgeData),
		AgentID:   req.AgentID,
		Name:      detail.Name,
		Version:   detail.Version,
		PurgeData: req.PurgeData,
		ExpiresAt: s.now().Add(5 * time.Minute),
	}, nil
}

// RetireAgent 委派 C31 的高危退役，并只保存任务归属绑定。
func (s *Service) RetireAgent(ctx context.Context, req contract.RetireAgentRequest) (contract.JobRef, error) {
	if err := req.Validate(); err != nil {
		return contract.JobRef{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.JobRef{}, err
	}
	if s.agents == nil {
		return contract.JobRef{}, missing("agents")
	}
	fingerprint := contract.Fingerprint("retire", req.AgentID, req.Reason, boolString(req.PurgeData))
	rec, replay, err := s.claim(ctx, sess, "retire", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.JobRef{}, err
	}
	if replay {
		return s.JobStatus(ctx, contract.JobRequest{AuthRequest: req.AuthRequest, JobID: rec.RefID})
	}
	// 提交的令牌必须是**当前版本**该有的那个。页面如果是十分钟前
	// 打开的（其间实例升过版、或清理意图填反了），这里就拒——退役是终态，
	// "确认的就是这一版"是它唯一的凭据。
	detail, err := s.agents.Get(ctx, agm.GetRequest{
		AgentID: req.AgentID, Actor: sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		s.release(ctx, sess, "retire", req.IdempotencyKey)
		return contract.JobRef{}, downstream("agents", err)
	}
	if want := agm.ConfirmToken(req.AgentID, detail.Version, req.PurgeData); req.ConfirmToken != want {
		s.release(ctx, sess, "retire", req.IdempotencyKey)
		s.emit(ctx, sess, "retire", "agent:"+req.AgentID, auditcontract.ResultDenied, nil)
		return contract.JobRef{}, contract.ErrConfirmStale.Clone().
			WithDetail("current_version", detail.Version).
			WithDetail("why", "确认时看到的版本不是当前版本（或清理数据的选项与确认时不一致）：刷新实例页后重新确认")
	}
	committed := false
	defer func() {
		if !committed {
			s.release(ctx, sess, "retire", req.IdempotencyKey)
		}
	}()
	res, err := s.agents.Retire(ctx, agm.RetireRequest{
		AgentID: req.AgentID, ConfirmToken: req.ConfirmToken, PurgeData: req.PurgeData,
		Reason: req.Reason, IdempotencyKey: req.IdempotencyKey,
		Operator: sess.Subject, TenantID: sess.TenantID, TraceID: req.TraceID,
	})
	if err != nil {
		s.emit(ctx, sess, "retire", "agent:"+req.AgentID, auditcontract.ResultDenied, nil)
		return contract.JobRef{}, downstream("agents", err)
	}
	committed = true
	now := s.now()
	binding := contract.JobBinding{
		JobID: res.JobID, UserID: sess.Subject, TenantID: sess.TenantID,
		Source: contract.JobSourceAgentMgr, Op: agm.OpRetire, CreatedAt: now,
	}
	if err := s.store.PutJob(ctx, binding); err != nil {
		return contract.JobRef{}, unavailable("store")
	}
	if err := s.complete(ctx, sess, "retire", req.IdempotencyKey, res.JobID); err != nil {
		return contract.JobRef{}, err
	}
	s.meter.Counter(contract.MetricJobTotal).Inc()
	s.emit(ctx, sess, "retire", "agent:"+req.AgentID, auditcontract.ResultSuccess, map[string]any{
		"job_id": res.JobID, "purge_data": req.PurgeData,
	})
	return s.JobStatus(ctx, contract.JobRequest{AuthRequest: req.AuthRequest, JobID: res.JobID})
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// UpdateAgent 给 Agent 起名 / 改描述。
//
// 同步操作、无异步任务：改名不产生 JobID，幂等性由「同一值重写一遍结果不变」
// 自然成立——不为它套 claim/complete 那套异步占位，那套是给「提交后要排队
// 才有结果」的动作用的，套在这里只会让一次改名多出一个没人消费的任务号。
//
// 回 `Result`（C31 的原话：Version/State）而不是回读拼 AgentDetail：
// 「新名字生效没有」由调用方刷新清单回答，清单本来就从 C31 来。
func (s *Service) UpdateAgent(ctx context.Context, req contract.UpdateAgentRequest) (agm.Result, error) {
	if err := req.Validate(); err != nil {
		return agm.Result{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return agm.Result{}, err
	}
	if s.agents == nil {
		return agm.Result{}, missing("agents")
	}
	res, err := s.agents.Update(ctx, agm.UpdateRequest{
		AgentID: req.AgentID,
		Patch: agm.Patch{
			Name:        req.Name,
			Description: req.Description,
		},
		Reason:   req.Reason,
		Operator: sess.Subject, TenantID: sess.TenantID,
		TraceID: req.TraceID,
	})
	if err != nil {
		s.emit(ctx, sess, "update", "agent:"+req.AgentID, auditcontract.ResultDenied, map[string]any{
			"reason": req.Reason,
		})
		return agm.Result{}, downstream("agents", err)
	}
	s.emit(ctx, sess, "update", "agent:"+req.AgentID, auditcontract.ResultSuccess, map[string]any{
		"version": res.Version, "state": string(res.State),
	})
	return res, nil
}

// TransitAgent 启动 / 停用。
//
// 同步操作：C31 的 `Transit` 当场过 C14 的状态机表、当场回终值，
// 没有任务号。幂等键照收（调用方投递可能重放），交给 C31 去重。
func (s *Service) TransitAgent(ctx context.Context, req contract.TransitAgentRequest) (agm.Result, error) {
	if err := req.Validate(); err != nil {
		return agm.Result{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return agm.Result{}, err
	}
	if s.agents == nil {
		return agm.Result{}, missing("agents")
	}
	res, err := s.agents.Transit(ctx, agm.TransitRequest{
		AgentID: req.AgentID, To: cre.AgentState(req.To),
		Reason: req.Reason, IdempotencyKey: req.IdempotencyKey,
		DryRunPassed: req.DryRunPassed,
		Operator:     sess.Subject, TenantID: sess.TenantID,
		TraceID: req.TraceID,
	})
	if err != nil {
		s.emit(ctx, sess, "transit", "agent:"+req.AgentID, auditcontract.ResultDenied, map[string]any{
			"to": req.To,
		})
		return agm.Result{}, downstream("agents", err)
	}
	s.emit(ctx, sess, "transit", "agent:"+req.AgentID, auditcontract.ResultSuccess, map[string]any{
		"to": req.To, "state": string(res.State),
	})
	return res, nil
}
