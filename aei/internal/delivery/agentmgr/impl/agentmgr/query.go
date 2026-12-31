package agentmgr

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
)

// StartCreate 发起一次对话式创建，**只产出一个会话标识**。
//
// 判定顺序：**请求校验（装配键 → 参数）→ 授权（create）→ 委派 `C14.Start`
// → 组装会话引用**。
//
// **本组件不落任何 Profile**：此刻还没有 `agent_id`。等会话走完、`C14.Commit`
// 产出实例之后，用户第一次在清单里给它起名时才有 Profile——所以一个刚建好的
// Agent 会以"未命名"出现在清单里，这不是缺陷，而是"名字是后加的"这件事的
// 如实表达。
//
// **不记审计**：本入口什么都没创建，它只转交了一次会话发起。
// C14 自己会为新会话留痕（`aei_creator_session_total` + 对话记录），
// 在这里再记一条"发起了创建"只会在审计里多出一条与被创建物无关的记录。
func (s *Service) StartCreate(ctx context.Context, req contract.StartCreateRequest) (contract.SessionRef, error) {
	if err := req.Validate(); err != nil {
		return contract.SessionRef{}, err
	}
	if err := s.authorize(ctx, contract.OpStartCreate, req.UserID, contract.AgentResource(req.UserID), req.TenantID); err != nil {
		return contract.SessionRef{}, err
	}
	if s.creators == nil {
		return contract.SessionRef{}, missing("creators")
	}
	sess, q, err := s.creators.Start(ctx, cre.StartRequest{
		UserID:   req.UserID,
		Locale:   req.Locale,
		Intent:   req.Intent,
		TenantID: req.TenantID,
		TraceID:  req.TraceID,
	})
	if err != nil {
		return contract.SessionRef{}, err
	}
	out := contract.SessionRef{
		SessionID: sess.SessionID,
		UserID:    sess.UserID,
		Locale:    sess.Locale,
		Seq:       sess.Seq,
		TenantID:  req.TenantID,
	}
	// 第一问原样带出去：C14 已经把它给出来了，丢掉它等于要调用方再问一次
	// （而多问一次就会多一次 `Answer` 调用，那是一次会改变会话轮次的写操作）。
	if strings.TrimSpace(q.Text) != "" || q.Seq > 0 {
		out.Question = &q
	}
	if strings.TrimSpace(out.Locale) == "" {
		out.Locale = req.Locale
	}
	return out, nil
}

// List 列出主体持有的 Agent。
//
// 判定顺序：**过滤条件校验 → 授权（read）→ 读 C14 清单 → 合并 Profile
// → 过滤 → 截断**。
//
// **一次取 `MaxListLimit` 条再过滤**（而不是按 `Limit` 取）：按 `Limit` 取会让
// "过滤后不足一页"看起来像"没有更多数据"——调用方据此停止翻页，于是永远
// 看不到第 51 条之后那个真正匹配的。
func (s *Service) List(ctx context.Context, f contract.Filter) ([]contract.AgentSummary, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	subject := strings.TrimSpace(f.Actor)
	if subject == "" {
		subject = f.UserID
	}
	// 清单的授权对象是**主体命名空间**（`agent:<user_id>`），不是某个实例：
	// 请求里没有实例，编一个出来判的就不是同一件事了。
	if err := s.authorize(ctx, contract.OpList, subject, contract.AgentResource(f.UserID), f.TenantID); err != nil {
		return nil, err
	}
	if s.instances == nil {
		return nil, missing("instances")
	}
	insts, err := s.instances.ListAgents(ctx, f.UserID, contract.MaxListLimit)
	if err != nil {
		return nil, err
	}
	return s.summarize(ctx, insts, f.EffectiveLimit(), f.Matches), nil
}

// ListTenant 列出某租户里的全部 Agent。
//
// 判定顺序与 `List` 同形：**条件校验 → 授权（read）→ 读 C14 的租户清单
// → 合并 Profile → 过滤 → 截断**。差别只有两处，都写在这里而不是散在
// 注释里：授权资源是 `tenant:<id>`（不是 `agent:<user_id>`），清单来源是
// C14 的租户查询（不是主体查询）。
//
// **不审计**：这是一次只读查询。管理台的其他动作各有留痕，而"某人看了
// 一眼清单"进审计的结果是真正的动作被稀释在翻页记录里。
func (s *Service) ListTenant(ctx context.Context, f contract.TenantFilter) ([]contract.AgentSummary, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, contract.OpListTenant, f.Actor,
		contract.TenantResource(f.TenantID), f.TenantID); err != nil {
		return nil, err
	}
	if s.instances == nil {
		return nil, missing("instances")
	}
	insts, err := s.instances.ListAgentsByTenant(ctx, f.TenantID, contract.MaxListLimit)
	if err != nil {
		return nil, err
	}
	return s.summarize(ctx, insts, f.EffectiveLimit(), f.Matches), nil
}

// summarize 把实例清单变成摘要清单（`List` / `ListTenant` **共用这一份**）。
//
// 抽出来不是为了少几行：摘要的形状、Profile 缺失的处置、过滤与截断的顺序，
// 两处各写一遍之后就会漂——“同一个 Agent 在用户站点和管理台显示成两样”
// 这种缺陷没有报错、没有日志，只有人肉比对两个页面才会发现。
//
// `match` 传的是契约层的 `Matches`（不许实现层另写一份过滤规则）。
func (s *Service) summarize(ctx context.Context, insts []cre.AgentInstance,
	limit int, match func(contract.AgentSummary) bool) []contract.AgentSummary {
	out := make([]contract.AgentSummary, 0, len(insts))
	for _, inst := range insts {
		sum := summaryOf(inst)
		if s.store != nil {
			// Profile 读失败不跳过这一条：名字丢了，但这个 Agent 仍然存在。
			// 把一个存在的 Agent 从清单里悄悄去掉，比显示一个未命名的更难查
			if p, ok, err := s.store.GetProfile(ctx, inst.AgentID); err == nil && ok {
				sum.Name, sum.Named = p.Name, p.Name != ""
			}
		}
		if !match(sum) {
			continue
		}
		out = append(out, sum)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// Get 取详情。
//
// 判定顺序：**请求校验 → 授权（read）→ 取实例（404）→ 归属（404）
// → 可见性（404）→ 合并 Profile**。
func (s *Service) Get(ctx context.Context, req contract.GetRequest) (contract.AgentDetail, error) {
	if err := req.Validate(); err != nil {
		return contract.AgentDetail{}, err
	}
	if err := s.authorize(ctx, contract.OpGet, req.Actor, contract.AgentResource(req.AgentID), req.TenantID); err != nil {
		return contract.AgentDetail{}, err
	}
	t, err := s.load(ctx, req.AgentID, req.Actor, req.TenantID, contract.OpGet)
	if err != nil {
		return contract.AgentDetail{}, err
	}
	return detailOf(t), nil
}

// Progress 查异步任务进度。
//
// 判定顺序：**请求校验 → 取任务（404）→ 按任务上的实例授权（read）**。
//
// 这是全组件唯一一处"先取后判"。理由是资源标识只能从任务记录里读到——
// 而这不构成泄漏：`job_id` 是 uuidv7，猜不出来；调用方能读到它，
// 说明它已经持有它了。
func (s *Service) Progress(ctx context.Context, req contract.JobRequest) (contract.Progress, error) {
	if err := req.Validate(); err != nil {
		return contract.Progress{}, err
	}
	if s.store == nil {
		return contract.Progress{}, missing("store")
	}
	p, ok, err := s.store.GetJob(ctx, req.JobID)
	if err != nil {
		return contract.Progress{}, err
	}
	if !ok {
		return contract.Progress{}, contract.ErrJobNotFound.Clone().WithDetail("job_id", req.JobID)
	}
	if p.AgentID != "" {
		// 授权失败时**照常返回任务**还是报 403？报 403。
		// 任务内容里有 `NewAgentID`——那是另一个实例的标识，
		// 读到了就等于确认了"那个实例存在"。
		if err := s.authorize(ctx, contract.OpGet, req.Actor, contract.AgentResource(p.AgentID), req.TenantID); err != nil {
			return contract.Progress{}, err
		}
	}
	return p, nil
}

// summaryOf 由 C14 的实例派生摘要（**只读，不复制**）。
func summaryOf(inst cre.AgentInstance) contract.AgentSummary {
	s := contract.AgentSummary{
		AgentID:     inst.AgentID,
		State:       inst.Status,
		Version:     inst.Version,
		CreatedAt:   inst.CreatedAt,
		UpdatedAt:   inst.UpdatedAt,
		Fingerprint: inst.Fingerprint,
		TenantID:    inst.TenantID,
		OwnerID:     inst.OwnerID,
	}
	return s
}

// detailOf 组装详情：C14 给装配视图，本组件给名字与描述。
func detailOf(t target) contract.AgentDetail {
	d := contract.AgentDetail{
		AgentSummary:   summaryOf(t.inst),
		Modules:        t.inst.Modules,
		ModulesOrder:   t.inst.ModulesOrder,
		SnapshotRef:    t.inst.SnapshotRef,
		AssemblyLogRef: t.inst.AssemblyLogRef,
		Description:    t.prof.Description,
	}
	if t.hasProf {
		d.Name, d.Named = t.prof.Name, t.prof.Name != ""
	}
	if len(t.inst.Components) > 0 {
		d.Components = make([]contract.ComponentRef, 0, len(t.inst.Components))
		for _, c := range t.inst.Components {
			// C14 的组件清单是"编号"或"编号@版本"两种写法，这里拆成两列。
			// **不猜第三种写法**：带了两个 `@` 就原样留在 `Code` 里——
			// 猜错的话，详情里会显示一个不存在的版本号
			code, ver := c, ""
			if i := strings.Index(c, "@"); i > 0 && strings.Count(c, "@") == 1 {
				code, ver = c[:i], c[i+1:]
			}
			d.Components = append(d.Components, contract.ComponentRef{Code: code, Version: ver})
		}
	}
	return d
}
