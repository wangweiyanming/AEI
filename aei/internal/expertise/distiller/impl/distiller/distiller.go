// Package distiller 是 C09 精华萃取器的默认实现。
//
// 它只做三件事：把原始经验读回来交给模型萃取、把模型产出收敛成**可追源的条目**、
// 以及把"专家确认了哪些条目"交给固化目标。
//
// 最重要的一条：**萃取结果绝不自动写入**。
// `Distill` 只产草稿，包内容一个字节都不动；唯一的写入发生在 `Confirm`，
// 而 `Confirm` 的第一道门就是"专家对这条目的决定是什么"。
// 3.3.4 写的"经专家确认后才可写入"，在代码里就是这一处岔路。
package distiller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/distiller/contract"
	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// 指标名（契约卡）：aei_distill_*。
var (
	metricDraft     = metrics.Name("distill", "draft_total")
	metricConflict  = metrics.Name("distill", "conflict_total")
	metricConfirmed = metrics.Name("distill", "confirmed_total")
)

// Service C09 服务。
type Service struct {
	raw      contract.RawArchive
	content  contract.RawContent
	model    contract.Model
	parser   contract.Parser
	target   contract.Target
	eval     contract.Evaluator
	authz    contract.Authorizer
	audit    contract.Auditor
	alerter  contract.Alerter
	store    contract.Store
	reg      metrics.Registry
	now      func() time.Time
	tenant   string
	defModel string

	tot       metrics.Counter
	conflicts metrics.Counter
	confirmed metrics.Counter

	mu       sync.Mutex
	seen     map[string]contract.ConfirmResult // 幂等键 → 上次确认结果
	lastFail string
}

// Option 装配选项。
type Option func(*Service)

// WithRawArchive 装配原始经验库（C08 投影）。
func WithRawArchive(r contract.RawArchive) Option { return func(v *Service) { v.raw = r } }

// WithRawContent 装配原始内容存储（C25 投影）。
func WithRawContent(c contract.RawContent) Option { return func(v *Service) { v.content = c } }

// WithModel 装配模型网关（C01 投影）。
func WithModel(m contract.Model) Option { return func(v *Service) { v.model = m } }

// WithParser 装配输出解析器（C05 投影）。
func WithParser(p contract.Parser) Option { return func(v *Service) { v.parser = p } }

// WithTarget 装配固化目标（C07 投影）。
func WithTarget(t contract.Target) Option { return func(v *Service) { v.target = t } }

// WithEvaluator 装配经验评估器（C10 投影，可选）。
func WithEvaluator(e contract.Evaluator) Option { return func(v *Service) { v.eval = e } }

// WithAuthorizer 装配确认权判定（C26 投影，可选）。
func WithAuthorizer(a contract.Authorizer) Option { return func(v *Service) { v.authz = a } }

// WithAudit 装配审计（C21 投影）。
func WithAudit(a contract.Auditor) Option { return func(v *Service) { v.audit = a } }

// WithAlerter 装配告警端口。
func WithAlerter(a contract.Alerter) Option { return func(v *Service) { v.alerter = a } }

// WithStore 装配草稿存储（C23 投影）。
func WithStore(s contract.Store) Option { return func(v *Service) { v.store = s } }

// WithMetrics 装配指标注册中心。
func WithMetrics(r metrics.Registry) Option { return func(v *Service) { v.reg = r } }

// WithClock 注入时钟（测试用）。
func WithClock(now func() time.Time) Option { return func(v *Service) { v.now = now } }

// WithTenant 设置默认租户。
func WithTenant(t string) Option { return func(v *Service) { v.tenant = t } }

// WithDefaultModel 设置默认模型。
func WithDefaultModel(m string) Option { return func(v *Service) { v.defModel = m } }

// SetDefaultModel 运行期改默认模型。
//
// 缺这一条的后果不是「重载慢一点」：装配层把默认模型钉在 `dev-distill`，
// 部署方接入真实对话模型之后，萃取仍然走开发态替身——替身只认「类型: 内容」
// 这种写法，普通散文一律萃不出条目，报的是 EXT-422-006（模型输出不可用）。
// 用户看到的是「模型也接了、配置也保存了，萃取还是失败」。
func (s *Service) SetDefaultModel(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defModel = m
}

// DefaultModel 当前默认模型（给装配层核验热重载结果用）。
func (s *Service) DefaultModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.defModel
}

// New 构造精华萃取器。
func New(opts ...Option) *Service {
	s := &Service{
		now:  time.Now,
		seen: map[string]contract.ConfirmResult{},
	}
	for _, o := range opts {
		o(s)
	}
	if s.reg != nil {
		s.tot = s.reg.Counter(metricDraft)
		s.conflicts = s.reg.Counter(metricConflict)
		s.confirmed = s.reg.Counter(metricConfirmed)
	}
	return s
}

// ---------- 对外接口 ----------

// Distill 从原始经验中萃取条目，产出**待确认**的草稿。
//
// 顺序固定：**入参 → 指纹（可重放）→ 读原料 → 模型萃取 → 解析 → 收敛校验 → 去重 → 落盘**。
// 指纹在最前，是因为契约卡要求"同一批输入重复萃取结果一致"——
// 这条只能靠"认出这是同一批输入"来实现，靠模型自觉是不够的。
func (s *Service) Distill(ctx context.Context, req contract.DistillRequest) (contract.Draft, error) {
	if err := req.Validate(); err != nil {
		s.note(err)
		return contract.Draft{}, err
	}
	if s.raw == nil || s.model == nil || s.parser == nil {
		err := errors.Wrap(contract.ErrUnavailable.Code, "萃取依赖未装配（原料、模型或解析器）", nil)
		s.note(err)
		return contract.Draft{}, err
	}
	tenant := req.TenantID
	if tenant == "" {
		tenant = s.tenant
	}
	model := req.Model
	if model == "" {
		model = s.DefaultModel()
	}
	fp, err := fingerprint(req, model)
	if err != nil {
		s.note(err)
		return contract.Draft{}, err
	}
	// 确定性可重放：同一批输入 + 同一目标包 + 同一选项，返回同一份草稿。
	if cached, ok, _ := s.byFingerprint(ctx, fp); ok {
		cached.Replayed = true
		return cached, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, contract.DistillTimeout)
	defer cancel()

	materials := make([]contract.RawMaterial, 0, len(req.RawIDs))
	for _, id := range req.RawIDs {
		m, gerr := s.raw.Get(runCtx, id)
		if gerr != nil {
			s.note(gerr)
			return contract.Draft{}, translateRawMissing(gerr, id)
		}
		m, err := s.withText(runCtx, m)
		if err != nil {
			s.note(err)
			return contract.Draft{}, err
		}
		if len(m.Text) > contract.MaxRawBytes {
			err := errors.Wrap(contract.ErrBadInput.Code, "原料文本超过上限："+id, nil)
			s.note(err)
			return contract.Draft{}, err
		}
		materials = append(materials, m)
	}

	existing := []contract.ExistingEntry{}
	if req.Options.ConflictCheck && s.target != nil {
		list, lerr := s.target.Load(runCtx, req.TargetPackage)
		if lerr != nil {
			// 冲突检测做不了不等于萃取做不了，但**必须说清楚这是降级**：
			// 草稿照出，冲突信息缺失要告警，绝不假装"检测过、没冲突"。
			s.warn("读取已有条目失败，本次未做冲突检测：" + req.TargetPackage)
		} else {
			existing = list
		}
	}

	reply, err := s.model.Chat(runCtx, contract.ModelRequest{
		Model:       model,
		System:      systemPrompt(),
		User:        userPrompt(materials, existing, req),
		Temperature: 0, // 确定性可重放：同一批输入必须得到同一份产出
		TraceID:     req.TraceID,
	})
	if err != nil {
		s.note(err)
		return contract.Draft{}, errors.Wrap(contract.ErrUnavailable.Code, "模型调用失败", err)
	}
	if strings.TrimSpace(reply.Text) == "" {
		err := errors.Wrap(contract.ErrModelOutput.Code, "模型返回空输出", nil)
		s.note(err)
		return contract.Draft{}, err
	}

	data, perr := s.parser.Parse(runCtx, reply.Text, contract.MaxRepair)
	if perr != nil {
		s.note(perr)
		return contract.Draft{}, errors.Wrap(contract.ErrModelOutput.Code, "模型输出无法解析为萃取结果", perr)
	}

	entries, err := collect(data, req, existing)
	if err != nil {
		s.note(err)
		return contract.Draft{}, err
	}
	if req.Options.Dedupe {
		entries = dedupe(entries)
	}
	if len(entries) == 0 {
		err := errors.Wrap(contract.ErrModelOutput.Code, "本次未萃取出任何条目", nil)
		s.note(err)
		return contract.Draft{}, err
	}

	draft := contract.Draft{
		ID:            ids.NewV7().String(),
		TargetPackage: req.TargetPackage,
		RawIDs:        append([]string{}, req.RawIDs...),
		Entries:       entries,
		Model:         model,
		Options:       req.Options,
		CreatedAt:     s.now().UTC(),
		Status:        contract.StatusDraft,
		Fingerprint:   fp,
		Actor:         req.Actor,
		TenantID:      tenant,
	}
	if s.store != nil {
		if err := s.store.Put(runCtx, draft); err != nil {
			s.note(err)
			return contract.Draft{}, errors.Wrap(contract.ErrUnavailable.Code, "草稿落盘失败", err)
		}
	}
	s.countDraft()
	s.countConflict(draft.PendingConflicts())
	s.emit(runCtx, contract.ActionDistill, req.Actor, "draft:"+draft.ID,
		"原料 "+strconv.Itoa(len(draft.RawIDs))+" 条｜条目 "+strconv.Itoa(len(draft.Entries))+
			" 条｜冲突 "+strconv.Itoa(draft.PendingConflicts())+" 处｜模型 "+model, tenant, req.TraceID)
	s.note(nil)
	return draft, nil
}

// GetDraft 取一份草稿。
func (s *Service) GetDraft(ctx context.Context, id string) (contract.Draft, error) {
	if strings.TrimSpace(id) == "" {
		return contract.Draft{}, errors.Wrap(contract.ErrBadInput.Code, "缺少 draft_id", nil)
	}
	if s.store == nil {
		return contract.Draft{}, errors.Wrap(contract.ErrUnavailable.Code, "草稿存储未装配", nil)
	}
	d, err := s.store.Get(ctx, id)
	if err != nil {
		return contract.Draft{}, translateDraftMissing(err, id)
	}
	return d, nil
}

// applyDecision 把一条决定落到条目上，返回**将要固化的形态**。
//
// 抽成纯函数，是因为「改写即作废」这条规则埋在 Confirm 的循环里时，
// 只能靠装配整套依赖的端到端用例才碰得到，而它恰恰是最容易被后来人
// 「顺手改回去」的那一种。规则本身三条：
//
//  1. 改过正文之后，模型原先拆出的条件与结论不再对应新的表述——与其留着
//     一对已经对不上的 condition/conclusion，不如清空：固化侧据此把它落到
//     提示词而不是经验规则。
//  2. `Conflict` 说的是「这条与包内某条重复／矛盾」，针对的是**模型原来那条
//     表述**。专家改写之后要固化的已经不是那条，旧冲突继续挂着就等于声称
//     「新正文与旧条目冲突」，而这句话没有人验证过。契约卡的「要么 reject
//     要么 modify」也正指着这里：只堵 accept（原样收下），不堵改写——
//     两样都堵，专家想留一个改过的版本就只剩「扔掉」一条路。
//  3. **读不成结构的冲突一并作废**：它与 `Conflict` 是同一件事的
//     两种形状。只清前者，改写之后依旧过不了 HasConflict——专家按提示改完了，
//     系统还说「有冲突」，那就成了新的、更难解释的死路。
func applyDecision(entry contract.Entry, d contract.Decision) contract.Entry {
	if d.Action != contract.ActionModify {
		return entry
	}
	entry.Content = d.Content
	entry.Condition = ""
	entry.Conclusion = ""
	entry.Conflicts = nil
	entry.UnparsedConflicts = nil
	return entry
}

// conflictBlocked 组装「冲突未解决」的拒绝错误。
//
// 抽成函数是因为**报文本身是判据的一部分**：专家在屏幕上只看到这一句与
// `details.why`，两者缺一就成了「系统拦了我，但不说为什么」——而 6.60 那一批
// 修的正是这种形状（报错指向一个界面上不存在的位置）。
//
// 两种冲突分开说：结构化的冲突说「与包内哪条重复」，读不成结构的说「模型给的
// 那条读不出来，改写或驳回即可」。合成一句话会让人以为两者都能靠改写解决。
func conflictBlocked(entry contract.Entry, entryID string) *errors.Error {
	if n := len(entry.UnparsedConflicts); n > 0 {
		return errors.Wrap(contract.ErrConflict.Code,
			"条目仍有未解决的冲突（模型给过 "+strconv.Itoa(n)+
				" 条读不成结构的冲突）："+entryID, nil).
			WithDetail("entry_id", entryID).
			WithDetail("unparsed_conflicts", strings.Join(entry.UnparsedConflicts, "；")).
			// 界面（ErrorView）只渲染 `why` / `problems` 两处，所以给人读的
			// 那句话必须放在 why 里；`unparsed_conflicts` 留给调用方与判据。
			// 与 `details.why` 同一口径（教训 119）：只有类目话术的
			// 错误，用户看完仍然不知道该改哪里。
			WithDetail("why", "这条带着模型给过、但读不成结构的冲突。改写正文或驳回这条即可固化；模型原文在草稿的冲突列里。")
	}
	return errors.Wrap(contract.ErrConflict.Code,
		"条目仍有未解决冲突："+entryID, nil).WithDetail("entry_id", entryID)
}

// Confirm 专家确认后固化。
//
// 顺序固定：**入参 → 幂等 → 取草稿 → 状态 → 授权 → 逐条判决定 → 冲突阻断 → 评估 → 固化 → 留痕**。
// 授权排在冲突之前，是因为"没权确认的人"根本不该看到这批条目的冲突细节；
// 冲突排在评估之前，是因为"带冲突的条目"连评估的资格都没有。
func (s *Service) Confirm(ctx context.Context, req contract.ConfirmRequest) (contract.ConfirmResult, error) {
	if err := req.Validate(); err != nil {
		s.note(err)
		return contract.ConfirmResult{}, err
	}
	if s.store == nil || s.target == nil {
		err := errors.Wrap(contract.ErrUnavailable.Code, "固化依赖未装配（草稿存储或固化目标）", nil)
		s.note(err)
		return contract.ConfirmResult{}, err
	}
	if res, ok := s.replay(req.IdempotencyKey); ok {
		res.Replayed = true
		return res, nil
	}

	runCtx, cancel := context.WithTimeout(ctx, contract.ConfirmTimeout)
	defer cancel()

	draft, err := s.store.Get(runCtx, req.DraftID)
	if err != nil {
		s.note(err)
		return contract.ConfirmResult{}, translateDraftMissing(err, req.DraftID)
	}
	if draft.Status == contract.StatusConfirmed {
		err := errors.Wrap(contract.ErrAlreadyConfirmed.Code, "草稿已被确认："+req.DraftID, nil)
		s.note(err)
		s.emit(runCtx, contract.ActionBlocked, req.Actor, "draft:"+req.DraftID, "重复确认", draft.TenantID, req.TraceID)
		return contract.ConfirmResult{}, err
	}

	tenant := req.TenantID
	if tenant == "" {
		tenant = draft.TenantID
	}
	if err := s.requireConfirm(runCtx, req.Actor, draft, tenant); err != nil {
		s.note(err)
		s.emit(runCtx, contract.ActionBlocked, req.Actor, "draft:"+req.DraftID, err.Error(), tenant, req.TraceID)
		return contract.ConfirmResult{}, err
	}

	byID := map[string]contract.Entry{}
	for _, e := range draft.Entries {
		byID[e.ID] = e
	}
	commit := make([]contract.CommitEntry, 0, len(req.Decisions))
	idsOut := make([]string, 0, len(req.Decisions))
	for _, d := range req.Decisions {
		entry, ok := byID[d.EntryID]
		if !ok {
			err := errors.Wrap(contract.ErrBadInput.Code, "决定项引用了草稿中不存在的条目："+d.EntryID, nil)
			s.note(err)
			return contract.ConfirmResult{}, err
		}
		switch d.Action {
		case contract.ActionReject:
			continue
		case contract.ActionModify:
			entry = applyDecision(entry, d)
		}
		if entry.HasConflict() {
			// **冲突没解决就要照原样收下，这是被阻断的那一种**。
			// 「读不成结构的冲突」也走这条闸（`HasConflict` 认它），
			// 报文分开说——见 conflictBlocked。
			err := conflictBlocked(entry, d.EntryID)
			s.note(err)
			s.emit(runCtx, contract.ActionBlocked, req.Actor, "draft:"+req.DraftID,
				"冲突未解决："+d.EntryID, tenant, req.TraceID)
			return contract.ConfirmResult{}, err
		}
		commit = append(commit, contract.CommitEntry{
			ID:         entry.ID,
			Type:       entry.Type,
			Content:    entry.Content,
			Condition:  entry.Condition,
			Conclusion: entry.Conclusion,
			Confidence: entry.Confidence,
			SourceRefs: entry.SourceRefs,
		})
		idsOut = append(idsOut, entry.ID)
	}
	if len(commit) == 0 {
		err := errors.Wrap(contract.ErrBadInput.Code, "全部条目被驳回，无可固化内容", nil)
		s.note(err)
		return contract.ConfirmResult{}, err
	}

	// evaluated 记录"这批条目是否真的被评估过"。
	//
	// 只有评估器自己说"跑过用例集"才算——**没配用例集的包是"没评估"，
	// 不是"评估通过"**，二者在草稿上的标记必须不同（见 EvaluateReport.Evaluated）。
	evaluated := false
	if s.eval != nil {
		rep, eerr := s.eval.Evaluate(runCtx, contract.EvaluateRequest{
			PackageRef: draft.TargetPackage, EntryIDs: idsOut,
			TraceID: req.TraceID, TenantID: tenant,
		})
		if eerr != nil {
			// 评估做不了就不得沉淀：3.3.4 的"未通过不沉淀"里，
			// "评不了"与"没通过"是同一类——都不能放行。
			err := errors.Wrap(contract.ErrEvalBlocked.Code, "经验评估不可用，不得固化", eerr)
			s.note(err)
			s.emit(runCtx, contract.ActionBlocked, req.Actor, "draft:"+req.DraftID, err.Error(), tenant, req.TraceID)
			return contract.ConfirmResult{}, err
		}
		if !rep.Passed {
			err := errors.Wrap(contract.ErrEvalBlocked.Code, "经验评估未通过："+rep.Reason, nil)
			s.note(err)
			s.emit(runCtx, contract.ActionBlocked, req.Actor, "draft:"+req.DraftID, rep.Reason, tenant, req.TraceID)
			return contract.ConfirmResult{}, err
		}
		evaluated = rep.Evaluated
	}

	res, err := s.target.Commit(runCtx, contract.CommitRequest{
		PackageRef:     draft.TargetPackage,
		Entries:        commit,
		Actor:          req.Actor,
		IdempotencyKey: req.IdempotencyKey,
		TraceID:        req.TraceID,
		TenantID:       tenant,
	})
	if err != nil {
		s.note(err)
		return contract.ConfirmResult{}, errors.Wrap(contract.ErrUnavailable.Code, "固化失败", err)
	}

	draft.Status = contract.StatusConfirmed
	draft.ConfirmedAt = s.now().UTC()
	draft.ConfirmedBy = req.Actor
	draft.Evaluated = evaluated
	draft.EntryIDs = idsOut
	draft.PackageVersion = res.PackageVersion
	draft.PreviousVersion = res.PreviousVersion
	if perr := s.store.Put(runCtx, draft); perr != nil {
		// 包已经写了，草稿状态没写回去——**不回滚已固化的内容**（那是专家确认过的结果），
		// 只告警：状态不一致会让"这份草稿确认过没有"变得可查但不可信。
		s.warn("固化成功但草稿状态回写失败：" + draft.ID)
	}
	out := contract.ConfirmResult{
		EntryIDs:        idsOut,
		PackageVersion:  res.PackageVersion,
		PreviousVersion: res.PreviousVersion,
	}
	s.remember(req.IdempotencyKey, out)
	s.countConfirmed(len(idsOut))
	s.emit(runCtx, contract.ActionConfirm, req.Actor, "package:"+draft.TargetPackage,
		"条目 "+strconv.Itoa(len(idsOut))+" 条｜版本 "+res.PreviousVersion+" → "+res.PackageVersion, tenant, req.TraceID)
	s.note(nil)
	return out, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	fail := s.lastFail
	s.mu.Unlock()
	if s.raw == nil || s.model == nil || s.parser == nil || s.store == nil {
		// 没有模型就没有萃取，没有草稿存储就留不下待确认的结果——整体停摆。
		return report(health.Down, "萃取依赖未装配（原料、模型、解析器或草稿存储）")
	}
	if hs := s.store.Health(); hs.Status == health.Down {
		return report(health.Down, "草稿存储不可用："+hs.Reason)
	}
	if fail != "" {
		return report(health.Degraded, "最近一次萃取或确认失败："+fail)
	}
	return report(health.Healthy, "")
}

// ---------- 提示词 ----------

// systemPrompt 萃取指令。
//
// **提示词是本组件的知识，不是可配模板**：换个写法就换了一批条目质量，
// 因此它随组件版本演进，不暴露成调用方参数。
func systemPrompt() string {
	return "你是经验萃取助手。阅读专家留下的原始经验输入，识别其中可复用的经验要素，" +
		"按给定结构输出 JSON，不要输出解释性文字。\n" +
		"要素分五类：\n" +
		"- logic：判断逻辑（如何由现象推出结论）\n" +
		"- threshold：阈值与指标（具体数值界限与判据）\n" +
		"- path：典型处置路径（遇到某类情况按什么步骤处理）\n" +
		"- pitfall：常见误区（容易搞错的地方）\n" +
		"- exception：例外情形（前四类不适用的情形）\n" +
		"要求：\n" +
		"1. `source_refs` 必须给出该条依据来自哪几条原料，只填原料编号；\n" +
		"2. `content` 是该条要素的可读正文，每条必填、不能为空；\n" +
		"3. logic 与 threshold 两类必须同时给出 `condition` 与 `conclusion`；\n" +
		"4. `confidence` 是 0—1 的置信度，判断不了就填 0；\n" +
		"5. 与已有条目矛盾或重复时，填入 `conflicts`，`existing_entry_id` 必须是已有条目的标识；\n" +
		"6. 没有识别出任何要素时，`entries` 给空数组，不要编造。"
}

// userPrompt 用户提示：原料 + 已有条目 + 目标包。
func userPrompt(materials []contract.RawMaterial, existing []contract.ExistingEntry, req contract.DistillRequest) string {
	var b strings.Builder
	b.WriteString("目标专业技能包：" + req.TargetPackage + "\n\n")
	b.WriteString("原始经验输入：\n")
	for _, m := range materials {
		b.WriteString("- 编号 " + m.ID + "（" + m.Source + "，来自 " + m.Author + "）：\n")
		b.WriteString(m.Text + "\n")
	}
	if len(existing) > 0 {
		b.WriteString("\n包内已有条目：\n")
		for _, e := range existing {
			b.WriteString("- " + e.ID + "（" + string(e.Type) + "）：" + e.Content + "\n")
		}
		b.WriteString("\n请对与上述已有条目重复或矛盾的内容给出 conflicts。\n")
	}
	return b.String()
}

// ---------- 模型产出的收敛 ----------

// collect 把模型解析结果收敛成条目：类型、正文、来源、冲突逐项校验。
//
// **这里是"绝不返回半成品"真正落地的那一处**：任何一条不满足，整批失败。
// 挑出"看起来还行"的几条凑数，会让专家以为系统看懂了，实际没有。
//
// 唯一的例外是**冲突的形状**：条目本身（类型／正文／来源）不合格仍然
// 整批失败——那说明模型根本没萃取出可用的东西；而冲突读不成结构只说明
// 「模型没说清跟谁冲突」，条目本身是好的。把这一种也作废，等于让一个 JSON
// 形状决定专家能不能录入经验。例外只开在冲突上：原文留在条目上、确认阶段
// 照样拦（`HasConflict`），见 conflicts 与 applyDecision 的注释。
func collect(data map[string]any, req contract.DistillRequest, existing []contract.ExistingEntry) ([]contract.Entry, error) {
	rawList, ok := data["entries"].([]any)
	if !ok {
		return nil, errors.Wrap(contract.ErrModelOutput.Code, "模型输出缺少 entries 数组", nil)
	}
	if len(rawList) > contract.MaxEntries {
		return nil, errors.Wrap(contract.ErrModelOutput.Code,
			"条目数超过上限："+strconv.Itoa(len(rawList)), nil)
	}
	allowed := map[string]bool{}
	for _, id := range req.RawIDs {
		allowed[id] = true
	}
	known := map[string]bool{}
	for _, e := range existing {
		known[e.ID] = true
	}
	// 只有一条原料且模型没标来源时，来源是唯一可能的那一条——
	// 这不是编造，是唯一解；多条原料时来源不可判，一律失败。
	sole := ""
	if len(req.RawIDs) == 1 {
		sole = req.RawIDs[0]
	}
	out := make([]contract.Entry, 0, len(rawList))
	for i, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errors.Wrap(contract.ErrModelOutput.Code, "entries["+strconv.Itoa(i)+"] 不是对象", nil)
		}
		typ := contract.EntryType(strings.TrimSpace(stringOf(m["type"])))
		if !contract.IsValidEntryType(typ) {
			return nil, errors.Wrap(contract.ErrModelOutput.Code,
				"entries["+strconv.Itoa(i)+"].type 非法："+string(typ), nil)
		}
		content := strings.TrimSpace(stringOf(m["content"]))
		if content == "" {
			return nil, errors.Wrap(contract.ErrModelOutput.Code,
				"entries["+strconv.Itoa(i)+"].content 为空", nil)
		}
		if len([]rune(content)) > contract.MaxContentLen {
			return nil, errors.Wrap(contract.ErrModelOutput.Code,
				"entries["+strconv.Itoa(i)+"].content 超过正文上限", nil)
		}
		cond := strings.TrimSpace(stringOf(m["condition"]))
		concl := strings.TrimSpace(stringOf(m["conclusion"]))
		entry := contract.Entry{
			ID:         ids.NewV7().String(),
			Type:       typ,
			Content:    content,
			Condition:  cond,
			Conclusion: concl,
			Confidence: clamp01(numberOf(m["confidence"])),
			SourceRefs: []string{},
		}
		refs, rerr := sourceRefs(m["source_refs"], allowed, sole, i)
		if rerr != nil {
			return nil, rerr
		}
		entry.SourceRefs = refs
		// 形状不对的冲突**不再整批失败**：原文留在条目上，
		// 由 `HasConflict` 在确认阶段拦住；语义错的照旧整批失败——见 conflicts 的注释。
		conf, unparsed, cerr := conflicts(m["conflicts"], known, i)
		if cerr != nil {
			return nil, cerr
		}
		entry.Conflicts, entry.UnparsedConflicts = conf, unparsed
		out = append(out, entry)
	}
	return out, nil
}

// sourceRefs 收敛来源：**必须是本次原料的子集**。
func sourceRefs(v any, allowed map[string]bool, sole string, idx int) ([]string, error) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		if sole != "" {
			return []string{sole}, nil
		}
		return nil, errors.Wrap(contract.ErrModelOutput.Code,
			"entries["+strconv.Itoa(idx)+"].source_refs 缺失，且本次有多条原料无法推断来源", nil)
	}
	if len(list) > contract.MaxSourceRefs {
		return nil, errors.Wrap(contract.ErrModelOutput.Code,
			"entries["+strconv.Itoa(idx)+"].source_refs 超过上限", nil)
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		ref := strings.TrimSpace(stringOf(item))
		if ref == "" {
			continue
		}
		if !allowed[ref] {
			return nil, errors.Wrap(contract.ErrModelOutput.Code,
				"entries["+strconv.Itoa(idx)+"].source_refs 引用了本次之外的原料："+ref, nil)
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	if len(out) == 0 {
		if sole != "" {
			return []string{sole}, nil
		}
		return nil, errors.Wrap(contract.ErrModelOutput.Code,
			"entries["+strconv.Itoa(idx)+"].source_refs 为空", nil)
	}
	return out, nil
}

// conflicts 收敛冲突：**引用的已有条目必须真实存在**。
//
// 读不成结构的冲突**不再让整批失败**。原先是 fail-closed：
// 真实模型把 `conflicts` 写成字符串数组（「与条目 X 重复」）——这是很常见的形状——
// 一个元素不是对象，整份草稿就作废，报错指向
// `entries[0].conflicts[0]`，而界面上根本没有能改这个位置的地方。后果是
// 「同领域继续积累经验」这条主路径整路不通：只要有历史固化条目就再也录不进去。
//
// 但**直接丢掉更坏**：冲突没被高亮，专家点「采纳」就是原样覆盖包内已有条目，
// 那正是 C09 明写不许的那件事。所以走第三条路——读不出来的原文留在
// `Entry.UnparsedConflicts` 上（给人读的摘要，带位置），`HasConflict` 认它，
// 确认阶段于是被同一条闸拦下：改写即作废、驳回即放行，而**草稿照出**。
//
// 第二个返回值是这类摘要；`nil` 表示没有读不成结构的冲突。
//
// **边界只到「形状」**：元素不是对象、`conflicts` 根本不是数组——这两种能容忍
// （内容可能是对的，只是写法不对）。而缺 `existing_entry_id`、引用了包里不存在的
// 条目、缺 `reason` 仍然返回错误、整批失败：那三种是模型对包内容判断错了，
// 当成可容忍的写法问题，等于让一条凭空造出来的冲突一路走到草稿里
func conflicts(v any, known map[string]bool, idx int) ([]contract.Conflict, []string, error) {
	if v == nil {
		return nil, nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		// 不是数组也不能当没看见。早先这里 `!ok` 直接返回 nil，
		// 模型给一个单对象或一句话时冲突被**静默吃掉**——与主动丢冲突同罪，
		// 而且更难查：屏幕上连一句「冲突」都不会出现。
		return nil, capUnparsed([]string{
			"entries[" + strconv.Itoa(idx) + "].conflicts 不是数组：" + excerpt(v),
		}), nil
	}
	if len(list) == 0 {
		return nil, nil, nil
	}
	out := make([]contract.Conflict, 0, len(list))
	var unparsed []string
	for j, item := range list {
		at := "entries[" + strconv.Itoa(idx) + "].conflicts[" + strconv.Itoa(j) + "]"
		m, ok := item.(map[string]any)
		if !ok {
			unparsed = append(unparsed, at+" 不是对象："+excerpt(item))
			continue
		}
		eid := strings.TrimSpace(stringOf(m["existing_entry_id"]))
		if eid == "" {
			return nil, nil, errors.Wrap(contract.ErrModelOutput.Code,
				at+" 缺少 existing_entry_id", nil)
		}
		if !known[eid] {
			// 引用一个不存在的已有条目，等于凭空造了一条冲突——
			// 那会让专家去处理一个并不存在的矛盾。这一条**不在容忍范围**里：
			// 形状错是写法问题，指到一个不存在的东西是判断错了。
			return nil, nil, errors.Wrap(contract.ErrModelOutput.Code,
				at+" 引用了不存在的条目："+eid, nil)
		}
		reason := strings.TrimSpace(stringOf(m["reason"]))
		if reason == "" {
			return nil, nil, errors.Wrap(contract.ErrModelOutput.Code,
				at+" 缺少 reason", nil)
		}
		if len([]rune(reason)) > contract.MaxReasonLen {
			reason = string([]rune(reason)[:contract.MaxReasonLen])
		}
		sim := numberOf(m["similarity"])
		out = append(out, contract.Conflict{
			ExistingEntryID: eid,
			Reason:          reason,
			Similarity:      clamp01(sim),
			Estimated:       m["similarity"] == nil,
		})
	}
	return out, capUnparsed(unparsed), nil
}

// excerpt 把模型给的那一段原样摘出来给人看（**不改写、不解释**）。
//
// 专家要判断的是「模型到底说了什么」，所以这里只做两件事：序列化成一行、
// 截到看得清的长度。超过上限的部分用省略号收掉并注明——半截 JSON 比一句
// 「格式错误」有用得多，但也不能把一整个 4KB 对象贴进界面。
func excerpt(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "（无法序列化：" + err.Error() + "）"
	}
	s := strings.TrimSpace(string(raw))
	const max = 160
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// capUnparsed 只留前 MaxUnparsedConflicts 条，其余并成一句计数。
//
// 并成一句而不是直接截断：**条数本身是信息**——「另有 7 条」说明模型在成批
// 吐冲突，那和只有一条的性质不一样，处理方式也不一样。
func capUnparsed(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	if len(in) <= contract.MaxUnparsedConflicts {
		return in
	}
	keep := make([]string, 0, contract.MaxUnparsedConflicts+1)
	keep = append(keep, in[:contract.MaxUnparsedConflicts]...)
	rest := len(in) - contract.MaxUnparsedConflicts
	return append(keep, "另有 "+strconv.Itoa(rest)+" 条读不成结构的冲突未列出")
}

// dedupe 同批内去重：保留最先出现的，被合并者的来源并入（**绝不丢来源**）。
func dedupe(in []contract.Entry) []contract.Entry {
	out := make([]contract.Entry, 0, len(in))
	index := map[string]int{}
	for _, e := range in {
		key := e.Key()
		if at, ok := index[key]; ok {
			out[at].SourceRefs = mergeRefs(out[at].SourceRefs, e.SourceRefs)
			continue
		}
		index[key] = len(out)
		out = append(out, e)
	}
	for i := range out {
		out[i].SourceRefs = mergeRefs(out[i].SourceRefs, nil)
	}
	return out
}

func mergeRefs(a, b []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(a)+len(b))
	for _, s := range append(append([]string{}, a...), b...) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// withText 补齐可萃取文本。
//
// 顺序：转写文本 →（仅文本类）按引用读回原文 → 判定不可萃取。
//
// **只有 `text` 类原料才去读原文**：语音与文件类的本体是音频或附件，
// 没有转写就说明它还没变成文字，把字节当文本送模型是让它猜。
func (s *Service) withText(ctx context.Context, m contract.RawMaterial) (contract.RawMaterial, error) {
	if strings.TrimSpace(m.Text) != "" {
		return m, nil
	}
	if m.Source != "text" || strings.TrimSpace(m.SourceRef) == "" {
		err := errors.Wrap(contract.ErrRawMissing.Code, "原料无可萃取文本："+m.ID, nil)
		return m, err
	}
	if s.content == nil {
		err := errors.Wrap(contract.ErrUnavailable.Code, "原始内容存储未装配，无法读回原料原文："+m.ID, nil)
		return m, err
	}
	body, err := s.content.Get(ctx, m.SourceRef)
	if err != nil {
		return m, errors.Wrap(contract.ErrUnavailable.Code, "原料原文读取失败："+m.ID, err)
	}
	m.Text = string(body)
	if strings.TrimSpace(m.Text) == "" {
		return m, errors.Wrap(contract.ErrRawMissing.Code, "原料原文为空："+m.ID, nil)
	}
	return m, nil
}

// ---------- 授权 ----------

// requireConfirm 确认权判定。
//
// **取不到判定按"不允许"处理**：权限系统挂了的时候放行，
// 等于临时把"谁能改专业技能包"这件事交给任何人。
func (s *Service) requireConfirm(ctx context.Context, actor string, d contract.Draft, tenant string) error {
	if s.authz == nil {
		return nil
	}
	domain := domainOf(d.TargetPackage)
	ok, reason, err := s.authz.CanConfirm(ctx, actor, domain, tenant)
	if err != nil {
		return errors.Wrap(contract.ErrForbidden.Code, "确认权判定不可用，按不允许处理", err)
	}
	if !ok {
		if reason == "" {
			reason = "无 " + domain + " 领域的经验确认权"
		}
		return errors.Wrap(contract.ErrForbidden.Code, reason, nil)
	}
	return nil
}

func domainOf(pkg string) string {
	pkg = strings.TrimSpace(pkg)
	if i := strings.Index(pkg, "/"); i > 0 {
		return pkg[:i]
	}
	return pkg
}

// ---------- 幂等、重放与旁路 ----------

func (s *Service) replay(key string) (contract.ConfirmResult, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, ok := s.seen[key]
	return res, ok
}

func (s *Service) remember(key string, res contract.ConfirmResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[key] = res
}

func (s *Service) byFingerprint(ctx context.Context, fp string) (contract.Draft, bool, error) {
	if s.store == nil {
		return contract.Draft{}, false, nil
	}
	return s.store.ByFingerprint(ctx, fp)
}

func (s *Service) emit(ctx context.Context, action, actor, target, detail, tenant, trace string) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Emit(ctx, contract.AuditEvent{
		Action: action, Actor: actor, Target: target,
		Detail: detail, TenantID: tenant, TraceID: trace,
	}); err != nil {
		s.warn("萃取审计留痕失败：" + target)
	}
}

func (s *Service) countDraft() {
	if s.tot != nil {
		s.tot.Inc()
	}
}

func (s *Service) countConflict(n int) {
	if s.conflicts == nil {
		return
	}
	for i := 0; i < n; i++ {
		s.conflicts.Inc()
	}
}

func (s *Service) countConfirmed(n int) {
	if s.confirmed == nil {
		return
	}
	for i := 0; i < n; i++ {
		s.confirmed.Inc()
	}
}

func (s *Service) warn(msg string) {
	if s.alerter != nil {
		s.alerter.Alert(context.Background(), "warn", msg)
	}
}

func (s *Service) note(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.lastFail = ""
		return
	}
	if e, ok := errors.As(err); ok {
		s.lastFail = string(e.Code) + " " + e.Message
		return
	}
	s.lastFail = err.Error()
}

// ---------- 辅助 ----------

// fingerprint 萃取请求指纹：**只纳入影响产出的内容**。
//
// 原料集合排序后参与计算（顺序不该影响产出），
// 操作者与追踪标识不参与（换个人萃同一批原料应当得到同一份草稿）。
func fingerprint(req contract.DistillRequest, model string) (string, error) {
	raws := append([]string{}, req.RawIDs...)
	sort.Strings(raws)
	raw, err := canonical.Bytes(map[string]any{
		"raw_ids":        raws,
		"target_package": strings.TrimSpace(req.TargetPackage),
		"dedupe":         req.Options.Dedupe,
		"conflict_check": req.Options.ConflictCheck,
		"model":          model,
		"version":        contract.ManagerVersion,
	})
	if err != nil {
		return "", errors.Wrap(contract.ErrBadInput.Code, "萃取请求无法规范化", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// translateRawMissing 把原料侧的"不存在"翻译成契约卡的 `EXT-400-001`。
//
// 存储实现各有各的错误码，但对外只认契约卡的那一组——
// 否则"原料不存在"会有 N 种写法，调用方没法判。
func translateRawMissing(err error, id string) error {
	if e, ok := errors.As(err); ok {
		if e.Code == contract.ErrRawMissing.Code {
			return err // 原料侧已经按契约卡报过了，不再包一层
		}
		if e.Code.Category() == errors.NotFound {
			return errors.Wrap(contract.ErrRawMissing.Code, "萃取原料不存在："+id, err)
		}
	}
	return errors.Wrap(contract.ErrUnavailable.Code, "原料读取失败："+id, err)
}

// translateDraftMissing 把草稿侧的"不存在"翻译成 `EXT-404-005`。
func translateDraftMissing(err error, id string) error {
	if e, ok := errors.As(err); ok {
		if e.Code == contract.ErrNoDraft.Code {
			return err
		}
		if e.Code.Category() == errors.NotFound {
			return errors.Wrap(contract.ErrNoDraft.Code, "草稿不存在："+id, err)
		}
	}
	return errors.Wrap(contract.ErrUnavailable.Code, "草稿读取失败："+id, err)
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func numberOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := strconv.ParseFloat(n.String(), 64)
		return f
	}
	return 0
}

func clamp01(v float64) float64 {
	if v < 0 || v != v { // NaN 也归零
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func report(st health.Status, reason string) health.Report {
	return health.Report{
		Component: contract.Component,
		Status:    st,
		Reason:    reason,
		CheckedAt: time.Now().UTC(),
	}
}
