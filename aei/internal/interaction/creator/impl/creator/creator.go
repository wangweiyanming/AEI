// Package creator 是 **C14 Agent 创建代理**的实现。
//
// 六件本组件必须保证的事，实现逐条对应：
//  1. **对话式创建是唯一创建方式**——没有任何一个入口接受一份装配描述。
//     结构上是这样，实现上也钉住：`Commit` 要求会话里至少有一轮用户话语，
//     一轮都没有的会话不是一次对话（2.4 与 5.18 的红线）
//  2. **绝不产出半成品 Agent**——授权、依赖健康、隔离边界任何一关不过，
//     实例不落、装配记录留着、会话保留可续
//  3. **用户未确认不落实例**——`confirmed=false` 一律报错，绝不静默返回
//  4. **每一步对话有可回溯的装配记录**——澄清、收敛、预览、授权、装配、
//     落定各记一行，事后「这个 Agent 为什么装成这样」有据可查
//  5. **状态转换一律留痕**——含操作人、时间与原因；非法转换绝不改变实例状态
//  6. **留痕失败不回滚**——已经发生的创建或转换不会假装没发生过，
//     改为告警并点名（回滚一个已建好的 Agent 是静默删除，比留痕失败更危险）
package creator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iso "github.com/aei/aei/internal/governance/isolation/contract"
	"github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Service 是 C14 的实现。
type Service struct {
	store      contract.Store
	interp     contract.Interpreter
	isolator   contract.Isolator
	runtime    contract.Runtime
	authorizer contract.Authorizer
	chain      contract.ChainSink
	audit      contract.Auditor
	alert      contract.Alerter
	reg        metrics.Registry

	// resolveFlow 流程解析。
	//
	// 正常情况下留空、走 C17 的纯函数；留这个位是为了让测试能造出
	// "生成失败"这一条分支——原样回话的实现永远走不到它，而这条分支
	// 恰恰是「算不出一张能跑的图时不许落库」的唯一守卫。
	resolveFlow func(spec rtm.FlowSpec, expected string) (rtm.Resolved, error)

	mu      sync.Mutex
	lastErr string
}

// resolve 解析流程；未替换时走 C17 的纯函数。
func (s *Service) resolve(spec rtm.FlowSpec, expected string) (rtm.Resolved, error) {
	if s.resolveFlow != nil {
		return s.resolveFlow(spec, expected)
	}
	return rtm.ResolveFlow(spec, expected)
}

// Option 装配选项。
type Option func(*Service)

// WithStore 注入存储（**不可缺**）。
func WithStore(s contract.Store) Option { return func(v *Service) { v.store = s } }

// WithInterpreter 注入意图理解（C01 侧，**不可缺**）。
func WithInterpreter(i contract.Interpreter) Option { return func(v *Service) { v.interp = i } }

// WithIsolator 注入实例与租户隔离器（C22 侧，**不可缺**）。
func WithIsolator(i contract.Isolator) Option { return func(v *Service) { v.isolator = i } }

// WithRuntime 注入执行引擎健康端口（C17 侧）。
//
// 缺失时装配会失败，因此健康态判 `down` 并点名
func WithRuntime(r contract.Runtime) Option { return func(v *Service) { v.runtime = r } }

// WithAuthorizer 注入授权（C26 侧，**不可缺**）。
func WithAuthorizer(a contract.Authorizer) Option { return func(v *Service) { v.authorizer = a } }

// WithChain 注入决策链（C19 侧）。
//
// 缺失时留痕这一步走不通，健康态判 `degraded` 并点名——
// 留痕失败不阻断创建，但必须被看见
func WithChain(c contract.ChainSink) Option { return func(v *Service) { v.chain = c } }

// WithAudit 注入审计（C21 侧）。
func WithAudit(a contract.Auditor) Option { return func(v *Service) { v.audit = a } }

// WithAlerter 注入告警（可为 nil）。
func WithAlerter(a contract.Alerter) Option { return func(v *Service) { v.alert = a } }

// WithMetrics 注入指标注册表。
func WithMetrics(r metrics.Registry) Option { return func(v *Service) { v.reg = r } }

// New 建立服务。
func New(opts ...Option) *Service {
	s := &Service{reg: metrics.NewMem()}
	for _, o := range opts {
		o(s)
	}
	return s
}

// ---------- 指标与告警 ----------

func (s *Service) count(name string) {
	if s.reg == nil {
		return
	}
	s.reg.Counter(name).Inc()
}

func (s *Service) observe(name string, ms float64) {
	if s.reg == nil {
		return
	}
	s.reg.Histogram(name).Observe(ms)
}

func (s *Service) warn(ctx context.Context, msg string) {
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	if s.alert != nil {
		s.alert.Warn(ctx, msg)
	}
}

// ---------- Start ----------

// Start 开一次创建会话并返回第一个提问。
func (s *Service) Start(ctx context.Context, req contract.StartRequest) (contract.Session, contract.Question, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.Session{}, contract.Question{}, err
	}
	if s.store == nil {
		return contract.Session{}, contract.Question{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}

	now := time.Now()
	sid := ids.NewV7().String()
	sess := contract.NewSession(sid, req, now)
	sess.TraceID = req.TraceID

	// 给了意图就当第一轮话语：用户在「开始创建」的那一刻已经说了一句话，
	// 让他再重复一遍是纯粹的摩擦
	if strings.TrimSpace(req.Intent) != "" {
		if err := s.advance(ctx, &sess, req.Intent, now); err != nil {
			// 第一轮就理解失败也要把会话留下——「开了一个会话但一句话都没说」
			// 与「开了会话、说了话、系统没听懂」是不同的事实，后者要能续
			_ = s.store.PutSession(ctx, sess)
			return sess, contract.Question{}, err
		}
	}

	q := nextQuestion(sess, questionSeqOf(sess))
	markQuestionAsked(&sess, &q)
	if err := s.store.PutSession(ctx, sess); err != nil {
		return sess, contract.Question{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "创建会话写不进去："+err.Error(), err)
	}
	s.count(contract.MetricSessionTotal)
	return sess, q, nil
}

// ---------- Answer ----------

// Answer 回答一轮，返回下一个提问或一份装配预览。
func (s *Service) Answer(ctx context.Context, req contract.AnswerRequest) (contract.AnswerResult, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.AnswerResult{}, err
	}
	if s.store == nil {
		return contract.AnswerResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}

	sess, err := s.loadSession(ctx, req.SessionID)
	if err != nil {
		return contract.AnswerResult{}, err
	}
	now := time.Now()

	if sess.Seq >= contract.MaxTurns {
		// 轮次耗尽仍然没收敛：这就是「意图无法收敛」的实证，
		// 再问下去只会让会话永远不结束
		sess.Append(contract.StepClarified, "对话轮次已达上限仍未收敛", "", now)
		_ = s.store.PutSession(ctx, sess)
		return contract.AnswerResult{}, errors.Wrap(contract.ErrNoModuleCombo.Code,
			fmt.Sprintf("对话轮次已达上限（%d 轮）仍未收敛", contract.MaxTurns), nil)
	}

	if err := s.advance(ctx, &sess, req.Utterance, now); err != nil {
		_ = s.store.PutSession(ctx, sess)
		return contract.AnswerResult{}, err
	}

	// 槽位齐全即产出预览。
	if p := sess.PreviewOf(); p != nil {
		sess.Preview = p
		// 判定结果在预览产出的那一刻写进会话：
		// `Session.Modules` 是「已判定的模块组合」的正主，Commit 的实例
		// 从它派生、不另算一遍——旧代码没人写这个字段，instanceFrom 只能
		// 兜底 BaseModules，用户确认的预览（含 ml/input）落不下去，
		// 黑盒实测「预览 6 模块 70 组件 vs 落库 58 组件、无 input 与 ml」
		sess.Modules = p.ModulesEnabled
		sess.ModulesOrder = p.ModulesOrder
		sess.Append(contract.StepPreviewed, fmt.Sprintf("装配预览已产出：%d 个模块、%d 个组件", len(p.ModulesEnabled), len(p.Components)), "", now)
		if err := s.store.PutSession(ctx, sess); err != nil {
			return contract.AnswerResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "创建会话写不进去："+err.Error(), err)
		}
		return contract.AnswerResult{Preview: p}, nil
	}

	q := nextQuestion(sess, questionSeqOf(sess))
	markQuestionAsked(&sess, &q)
	if err := s.store.PutSession(ctx, sess); err != nil {
		return contract.AnswerResult{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "创建会话写不进去："+err.Error(), err)
	}
	return contract.AnswerResult{Question: &q}, nil
}

// advance 推进一轮：理解 → 并入 → 记进展 → 判收敛。
func (s *Service) advance(ctx context.Context, sess *contract.Session, utterance string, now time.Time) error {
	if s.interp == nil {
		return errors.Wrap(contract.ErrInterpreterUnavailable.Code, "意图理解服务未装配：收敛不了意图时默认动作正是随便挑一套模块", nil)
	}

	sess.Seq++
	sess.Turns++

	missing := contract.MissingSlots(sess.Filled)
	// 本轮问的是哪一槽，由**同一个** `askingSlot` 给出（提问也用它）
	asking := askingSlot(*sess)
	ureq := contract.UnderstandRequest{
		Utterance: utterance,
		Locale:    sess.Locale,
		Filled:    sess.Filled,
		Missing:   missing,
		Asking:    asking,
		TraceID:   sess.TraceID,
		TimeoutMS: int(contract.TimeoutTurn.Milliseconds()),
	}
	u, err := s.interp.Understand(ctx, ureq)
	if err != nil {
		if e, ok := errors.As(err); ok {
			return e
		}
		return errors.Wrap(contract.ErrInterpreterUnavailable.Code, "意图理解失败："+err.Error(), err)
	}

	sess.Merge(u, now)
	if strings.TrimSpace(u.Scenario) != "" {
		sess.Append(contract.StepConverged, "收敛出场景："+strings.TrimSpace(u.Scenario), "C01", now)
	} else {
		sess.Append(contract.StepClarified, "第 "+itoa(sess.Seq)+" 轮澄清", "C01", now)
	}

	if u.Productive() {
		sess.Unproductive = 0
	} else {
		sess.Unproductive++
		if sess.Unproductive >= contract.MaxUnproductiveTurns {
			// **不改状态、会话保留可续**：连续几轮没听懂是「这次没谈拢」，
			// 不是「这个用户不该创建 Agent」
			sess.Append(contract.StepClarified, "连续 "+itoa(sess.Unproductive)+" 轮毫无进展", "", now)
			return errors.Wrap(contract.ErrNoModuleCombo.Code,
				"连续 "+itoa(sess.Unproductive)+" 轮对话都没有推进，无法收敛出模块组合", nil)
		}
	}
	return nil
}

// loadSession 取回会话（不存在／已过期／已结束分码）。
func (s *Service) loadSession(ctx context.Context, id string) (contract.Session, error) {
	sess, ok, err := s.store.GetSession(ctx, id)
	if err != nil {
		return contract.Session{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "创建会话读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.Session{}, errors.Wrap(contract.ErrSessionNotFound.Code, "创建会话 "+id+" 不存在", nil)
	}
	now := time.Now()
	if sess.Expired(now) {
		return contract.Session{}, errors.Wrap(contract.ErrSessionExpired.Code, "创建会话 "+id+" 已过期", nil)
	}
	if sess.Status != contract.StateDraft {
		return contract.Session{}, errors.Wrap(contract.ErrSessionClosed.Code, "创建会话 "+id+" 已结束（已提交或已放弃）", nil)
	}
	return sess, nil
}

// questionSeqOf 下一问的题号。
//
// 题号的语义是「这是第几道题」，不是「这是第几轮话」：给了意图的那一轮
// 不是一道题（不出题），跳过算一道题（题目展示过、用户点了跳）。
// 话语轮次（`Turns`）数不出这两个差别，所以 `Session.Questions` 单独
// 数「已出题数」，题号由它派生——两处编号（Start / Answer）都走这里，
// 与 askingSlot 同一纪律：两处各算一遍，迟早错位
func questionSeqOf(sess contract.Session) int {
	return sess.Questions + 1
}

// markQuestionAsked 出题即计数（题号的唯一写口，与 questionSeqOf 成对）。
//
// 「信息已齐全」的收尾句不是一道题，不计数
func markQuestionAsked(sess *contract.Session, q *contract.Question) {
	if q.Slot != "" {
		sess.Questions = q.Seq
	}
}

// nextQuestion 给出下一个提问（**三必填，一次只问一个**）。
func nextQuestion(sess contract.Session, seq int) contract.Question {
	slot := askingSlot(sess)
	if slot == "" {
		return contract.Question{Seq: seq, Text: "信息已齐全，可以预览装配结果了"}
	}
	return contract.Question{
		Seq:  seq,
		Text: slotPrompt(slot),
		Slot: slot,
	}
}

// askingSlot 给出当前该问的那一槽（空即已问完）。
func askingSlot(sess contract.Session) contract.Slot {
	if miss := contract.MissingSlots(sess.Filled); len(miss) > 0 {
		return miss[0]
	}
	return ""
}

// slotPrompt 槽位提问文本（**开发态内置**）。
func slotPrompt(slot contract.Slot) string {
	switch slot {
	case contract.SlotScenario:
		return "你想让这个 Agent 帮你做什么？用一句话说说场景就行"
	case contract.SlotMaterials:
		return "你手上有什么资料或经验可以给它？（文档、记录、样例都算）"
	case contract.SlotOutput:
		return "你希望它最后产出什么？（比如一份报告、一条结论、一张表）"
	}
	return "还有什么要补充的？"
}

// ---------- Commit ----------

// Commit 提交创建。
func (s *Service) Commit(ctx context.Context, req contract.CommitRequest) (contract.AgentInstance, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.AgentInstance{}, err
	}
	if s.store == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}

	// 1. 取会话。
	sess, err := s.loadSession(ctx, req.SessionID)
	if err != nil {
		return contract.AgentInstance{}, err
	}

	// 2. 编程式创建闸门。
	if sess.Turns == 0 {
		s.count(contract.MetricProgrammaticRejects)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrProgrammatic.Code,
			"会话里没有任何一轮用户话语：对话式创建是唯一创建方式，不接受直接提交一份装配描述", nil)
	}

	// 3. 必须有预览。
	if sess.Preview == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrNotPreviewed.Code, "还没有装配预览，无法提交", nil)
	}

	// 5. 必须已确认。
	if !req.Confirmed {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrNotConfirmed.Code, "用户未确认，不落实例", nil)
	}

	// 6. 槽位必须齐全。
	if miss := contract.MissingSlots(sess.Filled); len(miss) > 0 {
		names := make([]string, 0, len(miss))
		for _, m := range miss {
			names = append(names, string(m))
		}
		sort.Strings(names)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrMissingInfo.Code,
			"必填业务信息缺失："+strings.Join(names, "、"), nil)
	}

	// 7. 授权。
	if err := s.authorize(ctx, iam.ActionCreate, req.Operator, sess.TenantID, "", string(contract.Component)); err != nil {
		return contract.AgentInstance{}, err
	}

	// 8. 装配依赖健康。
	if s.runtime == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrRuntimeUnavailable.Code, "执行引擎（C17）未装配", nil)
	}
	if rep := s.runtime.Health(); rep.Status != health.Healthy {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrRuntimeUnavailable.Code, "执行引擎（C17）不健康："+string(rep.Status), nil)
	}

	// 9. 隔离器在位（第 11 步的登记与作用域都要用它）。
	if s.isolator == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrIsolatorUnavailable.Code, "实例与租户隔离器（C22）未装配", nil)
	}

	now := time.Now()
	agentID := ids.NewV7().String()
	inst := instanceFrom(sess, agentID, 1, now)
	inst.OwnerID = sess.UserID
	inst.TenantID = sess.TenantID
	inst.AssemblyLogRef = "creator:log:" + sess.SessionID

	// 10. 装配事实 → 流程。
	//
	// **排在建立任何外部副作用之前**：算不出一张能跑的图时，这个实例根本不该存在，
	// 而隔离边界一旦登记，C22 眼里就多了一个"有人在用"的实例。
	// 这也是"通过才落库"的第一道闸——生成不过，后面的一律不做。
	//
	// 落的是**引用与指纹**而不是流程本体：流程由装配事实重算得到，
	// 落一份快照等于承认"库里这份和跑的那份可能不是同一份"。
	spec := flowSpecOf(inst, req)
	// **装配事实跟着实例落库**：运行入口（C15 / C16 / 旧C52）手上只有 agentID，
	// 没有这份事实就只能各自拼一份开发态流程——同一个 Agent 在界面上与
	// 接口上跑出两种结果，正是 5.10.3 第 4 件要消灭的东西。
	// 落的是**输入**不是流程：流程由这份输入重算，永远只有一份。
	inst.FlowSpec = &spec
	resolved, err := s.resolve(spec, "")
	if err != nil {
		s.count(contract.MetricAssemblyFails)
		// **按类别分两路**：装配输入缺东西是 422（改请求就能好），
		// 生成器自身出错才是 503（要修服务）。合成一个码之后，
		// "你没给模型引用"会被报成"流程服务不可用"，处置的人会去查服务。
		if errors.CategoryOf(err) == errors.Unprocessable ||
			errors.CategoryOf(err) == errors.BadRequest {
			return contract.AgentInstance{}, errors.Wrap(contract.ErrMissingInfo.Code,
				"装配输入不全，生成不出可执行的流程："+err.Error(), err)
		}
		return contract.AgentInstance{}, errors.Wrap(contract.ErrFlowUnavailable.Code,
			"流程生成失败："+err.Error(), err)
	}
	inst.FlowRef = resolved.Ref

	// 11. 流程自检：**本地、零成本，先做**。
	//
	// 放在试跑之前，顺序不能反：`Validate` 判的是"这张图成不成立"，
	// 试跑判的是"这张图真跑起来会不会出事"。反过来的话，一张不成图的流程
	// 会先被送去试跑，失败时报的是"跑不通"——而真正的原因是"图错了"，
	// 处置的人会去查引擎，查一整天才发现该改的是装配。
	if err := resolved.Flow.Validate(); err != nil {
		s.count(contract.MetricAssemblyFails)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrFlowUnavailable.Code,
			"生成的流程没过校验："+err.Error(), err)
	}

	// 13. 隔离边界。
	//
	// **先登记归属，再问作用域**：`Scope` 读的就是这一条登记（租户 + 数据边界），
	// 登记在前，问出来的边界才是真的。反过来的话 Scope 拿到的是「未登记」的
	// 默认值——装配记录照样写「隔离边界已建出」，而 C22 根本不认识这个实例。
	if err := s.isolator.Register(ctx, agentID, sess.TenantID, ""); err != nil {
		s.count(contract.MetricAssemblyFails)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrIsolatorUnavailable.Code, "实例归属登记不进去："+err.Error(), err)
	}
	if _, err := s.isolator.Scope(ctx, iso.Context{Subject: req.Operator, TenantID: sess.TenantID, AgentID: agentID}); err != nil {
		s.count(contract.MetricAssemblyFails)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrIsolatorUnavailable.Code, "隔离边界建不出来："+err.Error(), err)
	}

	inst.Status = contract.StateConfiguring
	inst.Fingerprint = contract.InstanceFingerprintOf(inst)

	sess.Append(contract.StepAuthorized, "创建授权已通过", contract.Component, now)
	sess.Append(contract.StepProvisioned, "实例归属已登记，隔离边界已建出："+sess.TenantID, "C22", now)
	sess.Append(contract.StepCommitted, "实例已落定："+agentID, "", now)

	// Lite 装配全部为简单型：确认即启用。
	inst.Status = contract.StateActive
	inst.UpdatedAt = now
	sess.Append(contract.StepActivated, "装配完成，已启用", "", now)

	// 14. 业务规约。
	//
	// **只写当时真有的那些值**：没问过的槽位不出现、不补默认值。
	// 编一份"看起来很完整"的规约，三个月后按它重建就会把系统的沉默
	// 当成用户的决定——那比字段空着危险得多。
	//
	// 写在落实例**之前**：引用一旦落进实例就必须可解析。反过来（先落实例
	// 再写规约）在写失败时留下的是一个指向空处的 `spec_ref`，
	// 而"空"与"指向空处"在回看时是两件事。
	//
	// **写不成只告警、不拦创建**：规约是回看材料，不参与任何判定；
	// 为它把一次装配退掉，等于让一份备忘录拥有否决权
	if spec := contract.BusinessSpecOf(inst, sess.Hints); !spec.Empty() {
		ref := "creator:spec:" + agentID + ":v" + itoa(inst.Version)
		if err := s.store.PutSpec(ctx, ref, spec, sess.TenantID); err != nil {
			s.warn(ctx, "业务规约没落成（spec_ref 留空）："+err.Error())
		} else {
			inst.SpecRef = ref
		}
	}

	// 15. 落库。
	if err := s.store.PutAgent(ctx, inst); err != nil {
		s.count(contract.MetricAssemblyFails)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例写不进去："+err.Error(), err)
	}
	snap := contract.Snapshot{
		Ref:          "creator:snap:" + agentID + ":v" + itoa(inst.Version),
		AgentID:      agentID,
		Version:      inst.Version,
		Modules:      inst.Modules,
		ModulesOrder: inst.ModulesOrder,
		Components:   inst.Components,
		Fingerprint:  inst.Fingerprint,
		// 快照要能说清自己属于谁：旧C70 导出按资产身上的租户判归属
		TenantID: sess.TenantID,
		// 快照要能替代实例把"跑的是哪一份"说清楚：回滚只还原组件清单的话，
		// 运行入口会按新清单重算出一张图，而当事人以为回滚到了旧版本
		FlowRef:   inst.FlowRef,
		FlowSpec:  inst.FlowSpec,
		CreatedAt: now,
	}
	if err := s.store.PutSnapshot(ctx, snap); err != nil {
		s.count(contract.MetricAssemblyFails)
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "装配版本快照写不进去："+err.Error(), err)
	}
	inst.SnapshotRef = snap.Ref
	if err := s.store.PutAgent(ctx, inst); err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例回写失败："+err.Error(), err)
	}

	sess.Status = contract.StateConfiguring
	sess.AgentID = agentID
	if err := s.store.PutSession(ctx, sess); err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话回写失败："+err.Error(), err)
	}

	// 16. 留痕（**失败只告警，绝不回滚**）。
	s.trace(ctx, inst, dc.StepAssembly, req.Operator, map[string]any{
		"op":      "create",
		"session": sess.SessionID,
		"modules": moduleStrings(inst.Modules),
	})
	s.emit(ctx, auditcontract.ActionAssemblyChange, agentID, req.Operator, sess.TenantID, auditcontract.ResultSuccess, "", map[string]any{
		"op":         "create",
		"session_id": sess.SessionID,
		"components": len(inst.Components),
		"flow_ref":   inst.FlowRef,
		// 业务规约的坐标：回看时从审计直取，不必先翻实例——
		// 而实例可能已经被改动过，规约不会
		"spec_ref": inst.SpecRef,
	})

	s.count(contract.MetricCommitTotal)
	s.observe(contract.MetricTimeToAgent, float64(now.Sub(sess.CreatedAt).Milliseconds()))
	return inst, nil
}

// flowSpecOf 把实例的装配事实翻译成流程生成的输入。
//
// **翻译只发生在这一侧**：C17 在 L4、本组件在 L5，L4 不得 import L5，
// 所以 C17 的入口只吃"装配事实"，由本组件把实例翻成事实。
// 判定（谁承载、怎么排、指纹怎么算）全部留在 C17 那一侧——
// 本组件不持有第二套判定，否则"同一份事实算出的流程"就会有两份。
func flowSpecOf(inst contract.AgentInstance, req contract.CommitRequest) rtm.FlowSpec {
	return rtm.FlowSpec{
		// 模块**顺序**（不是集合）：主干次序由它决定。
		Modules:    moduleStrings(inst.ModulesOrder),
		Components: append([]string(nil), inst.Components...),
		// 绑定是**装配输入**（模型、技能包），不是可推导的事实
		Bindings: cloneBindings(req.Bindings),
	}
}

// cloneBindings 复制一份绑定（切片与映射都另起一份）。
//
// 不共享底层结构：流程是按这份绑定算出来的，调用方事后改自己那份不该改到
// 流程里去——那会让"同一份装配事实"在一次运行内变出两份流程，而两份都自称
// 是按同一份事实算的。
func cloneBindings(b rtm.Bindings) rtm.Bindings {
	out := rtm.Bindings{Model: b.Model}
	if b.Packages != nil {
		out.Packages = make(map[string]string, len(b.Packages))
		for k, v := range b.Packages {
			out.Packages[k] = v
		}
	}
	return out
}

// traceOf 追踪标识；调用方没给时回落到 agentID。
//
// 回落是必要的：C19 的 `Record` 要求 `TraceID` 非空，空串会让
// "这次装配"在决策链上无处挂靠，而装配恰恰是最该被追溯的动作之一。
func traceOf(traceID, agentID string) string {
	if t := strings.TrimSpace(traceID); t != "" {
		return t
	}
	return agentID
}

// instanceFrom 由会话与标识构造实例（**状态由调用方定**）。
func instanceFrom(sess contract.Session, agentID string, version int, now time.Time) contract.AgentInstance {
	mods := sess.Modules
	if len(mods) == 0 {
		mods = contract.BaseModules()
	}
	order := sess.ModulesOrder
	if len(order) == 0 {
		order = contract.InDefaultOrder(mods)
	}
	filled := map[string]string{}
	for k, v := range sess.Filled {
		filled[k] = v
	}
	return contract.AgentInstance{
		AgentID:        agentID,
		Version:        version,
		Modules:        mods,
		ModulesOrder:   order,
		Components:     contract.ComponentsOf(mods),
		Status:         contract.StateConfiguring,
		CreatedAt:      now,
		UpdatedAt:      now,
		AssemblyLogRef: "creator:log:" + sess.SessionID,
		Scenario:       sess.Scenario,
		TenantID:       sess.TenantID,
		Filled:         filled,
	}
}

// ---------- Transit ----------

// Transit 一次生命周期状态转换。
func (s *Service) Transit(ctx context.Context, req contract.TransitRequest) (contract.AgentInstance, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.AgentInstance{}, err
	}
	if s.store == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}

	inst, ok, err := s.store.GetAgent(ctx, req.AgentID)
	if err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrAgentNotFound.Code, "Agent "+req.AgentID+" 不存在", nil)
	}

	from := inst.Status
	if !contract.CanTransit(from, req.To) {
		allowed := make([]string, 0, 4)
		for _, a := range contract.AllowedTargets(from) {
			allowed = append(allowed, string(a))
		}
		e := errors.Wrap(contract.ErrIllegalTransition.Code,
			fmt.Sprintf("不允许从 %s 转到 %s", from, req.To), nil).
			WithDetail("current", string(from)).
			WithDetail("allowed", strings.Join(allowed, "、"))
		return contract.AgentInstance{}, e
	}

	if err := s.authorize(ctx, iam.ActionWrite, req.Operator, inst.TenantID, inst.AgentID, string(contract.Component)); err != nil {
		return contract.AgentInstance{}, err
	}

	now := time.Now()
	inst.Status = req.To
	inst.UpdatedAt = now

	// 终态清理由 C22 负责（4.7：retired 与 discarded 的数据清理必须彻底）。
	if req.To.Terminal() && s.isolator != nil {
		if _, err := s.isolator.Purge(ctx, inst.AgentID); err != nil {
			// 清理失败不回滚状态：已经退役的实例不该因为清理没跑完
			// 又变回「在用」——那比「退役了但残留没清干净」危险得多
			s.warn(ctx, "Agent "+inst.AgentID+" 已转 "+string(req.To)+"，但清理未跑完："+err.Error())
		}
	}

	if err := s.store.PutAgent(ctx, inst); err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例写不进去："+err.Error(), err)
	}
	s.trace(ctx, inst, dc.StepLifecycle, req.Operator, map[string]any{
		"op":     "transit",
		"from":   string(from),
		"to":     string(req.To),
		"reason": req.Reason,
	})
	s.emit(ctx, auditcontract.ActionLifecycleChange, inst.AgentID, req.Operator, inst.TenantID, auditcontract.ResultSuccess, req.Reason, map[string]any{
		"op":   "transit",
		"from": string(from),
		"to":   string(req.To),
	})

	s.count(contract.MetricTransitTotal)
	return inst, nil
}

// ---------- Abandon ----------

// Abandon 放弃一次创建会话。
func (s *Service) Abandon(ctx context.Context, req contract.AbandonRequest) (contract.Session, error) {
	req.Normalize()
	if err := req.Validate(); err != nil {
		return contract.Session{}, err
	}
	if s.store == nil {
		return contract.Session{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	sess, err := s.loadSession(ctx, req.SessionID)
	if err != nil {
		return contract.Session{}, err
	}
	now := time.Now()
	sess.Status = contract.StateDiscarded
	sess.Append(contract.StepPurged, "会话已放弃："+req.Reason, "", now)
	if sess.AgentID != "" {
		sess.AgentID = "" // 放弃的是会话，已落定的实例不由这里清理
	}
	if err := s.store.PutSession(ctx, sess); err != nil {
		return contract.Session{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话写不进去："+err.Error(), err)
	}
	s.emit(ctx, auditcontract.ActionLifecycleChange, req.SessionID, req.Operator, sess.TenantID, auditcontract.ResultSuccess, req.Reason, map[string]any{
		"op":   "abandon",
		"from": string(contract.StateDraft),
		"to":   string(contract.StateDiscarded),
	})
	s.count(contract.MetricAbandonTotal)
	return sess, nil
}

// ---------- 快照 ----------

// Snapshot 生成装配版本快照。
func (s *Service) Snapshot(ctx context.Context, agentID string) (contract.Snapshot, error) {
	if s.store == nil {
		return contract.Snapshot{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	inst, ok, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return contract.Snapshot{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.Snapshot{}, errors.Wrap(contract.ErrAgentNotFound.Code, "Agent "+agentID+" 不存在", nil)
	}
	snap := contract.Snapshot{
		Ref:          "creator:snap:" + agentID + ":v" + itoa(inst.Version),
		AgentID:      agentID,
		Version:      inst.Version,
		Modules:      inst.Modules,
		ModulesOrder: inst.ModulesOrder,
		Components:   inst.Components,
		Fingerprint:  inst.Fingerprint,
		TenantID:     inst.TenantID,
		FlowRef:      inst.FlowRef,
		FlowSpec:     inst.FlowSpec,
		CreatedAt:    time.Now(),
	}
	if err := s.store.PutSnapshot(ctx, snap); err != nil {
		return contract.Snapshot{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "快照写不进去："+err.Error(), err)
	}
	return snap, nil
}

// Restore 按快照回滚装配（**不改身份**）。
func (s *Service) Restore(ctx context.Context, ref string, operator string) (contract.AgentInstance, error) {
	if s.store == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	snap, ok, err := s.store.GetSnapshot(ctx, ref)
	if err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "快照读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrSnapshotNotFound.Code, "装配版本快照 "+ref+" 不存在", nil)
	}
	inst, ok, err := s.store.GetAgent(ctx, snap.AgentID)
	if err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrAgentNotFound.Code, "Agent "+snap.AgentID+" 不存在", nil)
	}

	now := time.Now()
	inst.Modules = snap.Modules
	inst.ModulesOrder = snap.ModulesOrder
	inst.Components = snap.Components
	// 流程引用与装配事实一起回滚：只还原组件清单，运行入口会按新清单
	// 重算出一张图，而"我回滚到了旧版本"这句话就不再成立了
	if snap.FlowRef != "" {
		inst.FlowRef = snap.FlowRef
	}
	if snap.FlowSpec != nil {
		inst.FlowSpec = snap.FlowSpec
	}
	inst.Version++
	inst.UpdatedAt = now
	inst.SnapshotRef = snap.Ref
	inst.Fingerprint = contract.InstanceFingerprintOf(inst)
	if err := s.store.PutAgent(ctx, inst); err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例写不进去："+err.Error(), err)
	}
	s.emit(ctx, auditcontract.ActionAssemblyChange, inst.AgentID, operator, inst.TenantID, auditcontract.ResultSuccess, "回滚到 "+ref, map[string]any{
		"op":       "restore",
		"snapshot": ref,
		"version":  inst.Version,
	})
	return inst, nil
}

// ---------- 查询 ----------

// GetSession 取回创建会话。
func (s *Service) GetSession(ctx context.Context, sessionID string) (contract.Session, error) {
	if s.store == nil {
		return contract.Session{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	sess, ok, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return contract.Session{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.Session{}, errors.Wrap(contract.ErrSessionNotFound.Code, "创建会话 "+sessionID+" 不存在", nil)
	}
	return sess, nil
}

// GetAgent 取回 Agent 实例。
func (s *Service) GetAgent(ctx context.Context, agentID string) (contract.AgentInstance, error) {
	if s.store == nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	inst, ok, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.AgentInstance{}, errors.Wrap(contract.ErrAgentNotFound.Code, "Agent "+agentID+" 不存在", nil)
	}
	return inst, nil
}

// GetSpec 按引用取回业务规约。
//
// 与 `GetAgent` 分工：实例答的是"装成了什么"（会被状态转换不断改写），
// 规约答的是"当初谈的是什么"（一次写成、再不修改）。
func (s *Service) GetSpec(ctx context.Context, ref string) (contract.BusinessSpec, error) {
	if s.store == nil {
		return contract.BusinessSpec{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	spec, ok, err := s.store.GetSpec(ctx, ref)
	if err != nil {
		return contract.BusinessSpec{}, errors.Wrap(contract.ErrStoreUnavailable.Code, "业务规约读不出来："+err.Error(), err)
	}
	if !ok {
		return contract.BusinessSpec{}, errors.Wrap(contract.ErrSpecNotFound.Code, "业务规约 "+ref+" 不存在", nil)
	}
	return spec, nil
}

// ListAgents 列出某主体的 Agent 实例。
func (s *Service) ListAgents(ctx context.Context, req contract.ListRequest) ([]contract.AgentInstance, error) {
	if s.store == nil {
		return nil, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	out, err := s.store.ListAgents(ctx, req.UserID, contract.LimitOr(req.Limit))
	if err != nil {
		return nil, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例列不出来："+err.Error(), err)
	}
	return out, nil
}

// ListAgentsByTenant 列出某租户的 Agent 实例。
//
// 空租户**不落到"全列"**：`ListAgents` 的空 `userID` 在存储侧表示"没有过滤"，
// 这里若照抄那个约定，管理员视图少传一个参数就会跨租户列——而它看起来
// 只是"多显示了几条"。因此空租户按坏请求拒（`CRE-400-*`），不做兜底。
func (s *Service) ListAgentsByTenant(ctx context.Context, req contract.ListTenantRequest) ([]contract.AgentInstance, error) {
	if s.store == nil {
		return nil, errors.Wrap(contract.ErrStoreUnavailable.Code, "会话存储未装配", nil)
	}
	if strings.TrimSpace(req.TenantID) == "" {
		return nil, errors.Wrap(contract.ErrBadRequest.Code, "按租户列实例必须指明租户", nil)
	}
	out, err := s.store.ListAgentsByTenant(ctx, req.TenantID, contract.LimitOr(req.Limit))
	if err != nil {
		return nil, errors.Wrap(contract.ErrStoreUnavailable.Code, "实例列不出来："+err.Error(), err)
	}
	return out, nil
}

// ---------- 留痕 ----------

// authorize 统一走 C26。
func (s *Service) authorize(ctx context.Context, action iam.Action, subject string, tenantID string, agentID string, actor string) error {
	if s.authorizer == nil {
		return errors.Wrap(contract.ErrAuthorizerUnavailable.Code, "授权服务（C26）未装配", nil)
	}
	dec, err := s.authorizer.Authorize(ctx, iam.AuthorizeRequest{
		Subject:  subject,
		Action:   action,
		Resource: string(action),
		Ctx:      iam.AuthzCtx{TenantID: tenantID, AgentID: agentID},
	})
	if err != nil {
		return errors.Wrap(contract.ErrAuthorizerUnavailable.Code, "授权判定失败："+err.Error(), err)
	}
	if !dec.Allowed {
		e := errors.Wrap(contract.ErrNotAuthorized.Code, "未通过授权："+dec.Reason, nil)
		if dec.PolicyID != "" {
			e = e.WithDetail("policy_id", dec.PolicyID)
		}
		return e
	}
	return nil
}

// trace 写决策链（**失败只告警**）。
func (s *Service) trace(ctx context.Context, inst contract.AgentInstance, step dc.Step, actor string, payload map[string]any) {
	if s.chain == nil {
		s.warn(ctx, "决策链（C19）未装配，Agent "+inst.AgentID+" 的"+string(step)+"这一步没有上链")
		return
	}
	ev := dc.DecisionEvent{
		TraceID:           contract.TraceKeyOf("agent", inst.AgentID),
		AgentID:           inst.AgentID,
		Step:              step,
		Actor:             actor,
		Payload:           payload,
		ConfigFingerprint: inst.Fingerprint,
		Ts:                time.Now(),
		TenantID:          inst.TenantID,
	}
	if _, err := s.chain.Record(ctx, ev); err != nil {
		s.warn(ctx, "决策链写入失败（Agent "+inst.AgentID+"）："+err.Error())
	}
}

// emit 写审计（**失败只告警**）。
func (s *Service) emit(ctx context.Context, action auditcontract.Action, object string, actor string, tenantID string, result auditcontract.Result, reason string, details map[string]any) {
	if s.audit == nil {
		s.warn(ctx, "审计（C21）未装配，"+string(action)+" 这一步没有留痕")
		return
	}
	if err := s.audit.Emit(ctx, auditcontract.Event{
		Ts:       time.Now(),
		Actor:    actor,
		Action:   action,
		Object:   object,
		Result:   result,
		Reason:   reason,
		TenantID: tenantID,
		Details:  details,
	}); err != nil {
		s.warn(ctx, "审计写入失败（"+string(action)+"）："+err.Error())
	}
}

// ---------- 健康 ----------

// Health 三态健康检查。
//
// **逐项点名**：一个端口缺了，运维要看到的是缺哪一个，
// 而不是一句「创建代理不可用」——后者无法指引任何处置动作
func (s *Service) Health() health.Report {
	var checks []health.Check
	add := func(name string, ok bool, missing bool, detail string) {
		st := health.Healthy
		if missing {
			st = health.Down
		} else if !ok {
			st = health.Degraded
		}
		checks = append(checks, health.Check{Name: name, Status: st, Detail: detail})
	}

	nonNil := func(v any) bool { return v != nil }
	add("store", nonNil(s.store), s.store == nil, "创建会话与实例存储")
	add("interpreter", nonNil(s.interp), s.interp == nil, "意图理解（C01）")
	add("isolator", nonNil(s.isolator), s.isolator == nil, "实例与租户隔离（C22）")
	add("authorizer", nonNil(s.authorizer), s.authorizer == nil, "授权（C26）")

	// 装配依赖：缺失即 down（装配必然失败），在位但不健康即 degraded。
	if s.runtime == nil {
		checks = append(checks, health.Check{Name: "runtime", Status: health.Down, Detail: "执行引擎（C17）未装配，创建必然失败"})
	} else if rep := s.runtime.Health(); rep.Status != health.Healthy {
		checks = append(checks, health.Check{Name: "runtime", Status: health.Degraded, Detail: "执行引擎（C17）不健康：" + string(rep.Status)})
	} else {
		checks = append(checks, health.Check{Name: "runtime", Status: health.Healthy, Detail: "执行引擎（C17）"})
	}
	// 留痕：缺失只降级——留痕失败不阻断创建，但必须被看见。
	add("chain", nonNil(s.chain), false, "决策链（C19）")
	add("audit", nonNil(s.audit), false, "审计（C21）")

	s.mu.Lock()
	last := s.lastErr
	s.mu.Unlock()
	if last != "" {
		checks = append(checks, health.Check{Name: "last_error", Status: health.Degraded, Detail: last})
	}
	return health.Aggregate(contract.Component, checks...)
}

// ---------- 小工具 ----------

func itoa(n int) string { return fmt.Sprintf("%d", n) }

func moduleStrings(ms []contract.Module) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, string(m))
	}
	return out
}

// compile-time 断言。
var _ contract.Service = (*Service)(nil)
