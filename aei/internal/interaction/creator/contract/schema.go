package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
)

// fingerprint 内容指纹（规范化字节 + SHA-256）。
func fingerprint(v any) string {
	b, err := canonical.Bytes(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ---------- 模块与顺序 ----------

// BaseModules 恒启用的模块（**Lite：两模块**：LLM + Expertise）。
func BaseModules() []Module {
	return []Module{ModuleLLM, ModuleExpertise}
}

// DefaultModuleOrder 默认模块顺序（**Lite：expertise → llm**）。
//
// 先由专家技能检索出与本次上下文相关的经验，再交给大模型生成。
func DefaultModuleOrder() []Module {
	return []Module{ModuleExpertise, ModuleLLM}
}

// InDefaultOrder 按默认顺序排列给定的模块（**去重且保序**）。
func InDefaultOrder(ms []Module) []Module {
	seen := map[Module]bool{}
	out := make([]Module, 0, len(ms))
	for _, want := range DefaultModuleOrder() {
		for _, m := range ms {
			if m == want && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	for _, m := range ms {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// ModulesOf 给出固定模块集合与默认顺序（Lite：恒为 Expertise + LLM）。
func ModulesOf(hints []string) (modules []Module, order []Module, ok bool) {
	all := BaseModules()
	return all, InDefaultOrder(all), len(trimNonEmpty(hints)) > 0
}

// trimNonEmpty 去掉空白线索（**空线索不算线索**）。
func trimNonEmpty(hints []string) []string {
	out := make([]string, 0, len(hints))
	for _, h := range hints {
		if strings.TrimSpace(h) != "" {
			out = append(out, strings.TrimSpace(h))
		}
	}
	return out
}

// ---------- 组件清单 ----------

// baseComponents 所有 Agent 都必装的组件（**Lite 口径，2026-12-16 拍板**）。
//
// 只保留 LLM（C01—C06）、Expertise（C07—C13）与最小系统运行集（20 项）：
// C14/C15/C16/C17/C18/C19—C22/C23—C27/C28—C31/C32/C33，共 33 项。
func baseComponents() []string {
	return []string{
		// 大语言模型 LLM（C01—C06）
		"C01", "C02", "C03", "C04", "C05", "C06",
		// 专家技能 Expertise（C07—C13）
		"C07", "C08", "C09", "C10", "C11", "C12", "C13",
		// 最小系统运行集
		"C14", "C15", "C16", "C17", "C18",
		"C19", "C20", "C21", "C22",
		"C23", "C24", "C25", "C26", "C27",
		"C28", "C29", "C30", "C31", "C32", "C33",
	}
}

// ComponentsFor 给出一次装配的组件清单（**去重且按编号排序**）。
func ComponentsFor(_ []Module) []string {
	return appendCodes(baseComponents())
}

// ComponentsOf 由模块集合算出组件清单（**唯一入口**）。
func ComponentsOf(modules []Module) []string {
	return ComponentsFor(modules)
}

// appendCodes 把两组组件编号并起来（去重、按编号数值排序）。
func appendCodes(base []string, extra ...string) []string {
	seen := map[string]bool{}
	nums := make([]int, 0, len(base)+len(extra))
	add := func(c string) {
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		var n int
		if _, err := fmt.Sscanf(c, "C%d", &n); err != nil {
			return
		}
		nums = append(nums, n)
	}
	for _, c := range base {
		add(c)
	}
	for _, c := range extra {
		add(c)
	}
	sort.Ints(nums)
	out := make([]string, 0, len(nums))
	for _, n := range nums {
		out = append(out, fmt.Sprintf("C%02d", n))
	}
	return out
}

// ---------- 生命周期状态机（4.7，冻结） ----------

// transitionTable 状态转换表（**与 4.7 的表逐行一致**）。
var transitionTable = map[AgentState][]AgentState{
	StateDraft:       {StateConfiguring, StateDiscarded},
	StateConfiguring: {StateActive, StatePendingTech, StateSuspended, StateDiscarded},
	StatePendingTech: {StateConfiguring, StateReady, StateDiscarded},
	StateReady:       {StateActive, StateSuspended},
	StateActive:      {StateSuspended, StateRetired},
	StateSuspended:   {StateActive, StateRetired},
	StateRetired:     {},
	StateDiscarded:   {},
}

// AllowedTargets 给出某状态允许的目标状态。
func AllowedTargets(from AgentState) []AgentState {
	if !from.Valid() {
		return []AgentState{}
	}
	out := make([]AgentState, 0, len(transitionTable[from]))
	out = append(out, transitionTable[from]...)
	return out
}

// CanTransit 报告一次转换是否成立。
func CanTransit(from, to AgentState) bool {
	if !from.Valid() || !to.Valid() {
		return false
	}
	if from.Terminal() {
		return false
	}
	for _, v := range transitionTable[from] {
		if v == to {
			return true
		}
	}
	return false
}

// TransitTargets `Transit` 允许的目标状态（**不含 `draft`**）。
func TransitTargets() []AgentState {
	out := make([]AgentState, 0, len(States()))
	for _, s := range States() {
		if s == StateDraft {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ---------- 槽位 ----------

// MissingSlots 给出还没填的**必填**槽位（**顺序即 `Slots()` 的顺序**）。
//
// 「填了」的判据是**去空白后非空**。
func MissingSlots(filled map[string]string) []Slot {
	out := make([]Slot, 0, len(Slots()))
	for _, s := range Slots() {
		if strings.TrimSpace(filled[string(s)]) == "" {
			out = append(out, s)
		}
	}
	return out
}

// ---------- 指纹 ----------

// PreviewFingerprintOf 一份装配预览的内容指纹。
func PreviewFingerprintOf(p Preview) string {
	mods := make([]string, 0, len(p.ModulesEnabled))
	for _, m := range p.ModulesEnabled {
		mods = append(mods, string(m))
	}
	sort.Strings(mods)
	order := make([]string, 0, len(p.ModulesOrder))
	for _, m := range p.ModulesOrder {
		order = append(order, string(m))
	}
	comps := append([]string(nil), p.Components...)
	sort.Strings(comps)
	return fingerprint(struct {
		Modules []string
		Order   []string
		Comps   []string
	}{mods, order, comps})
}

// InstanceFingerprintOf 一个实例的内容指纹。
func InstanceFingerprintOf(a AgentInstance) string {
	mods := make([]string, 0, len(a.Modules))
	for _, m := range a.Modules {
		mods = append(mods, string(m))
	}
	order := make([]string, 0, len(a.ModulesOrder))
	for _, m := range a.ModulesOrder {
		order = append(order, string(m))
	}
	comps := append([]string(nil), a.Components...)
	sort.Strings(comps)
	keys := make([]string, 0, len(a.Filled))
	for k := range a.Filled {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	filled := make([]string, 0, len(keys))
	for _, k := range keys {
		filled = append(filled, k+"="+a.Filled[k])
	}
	return fingerprint(struct {
		Modules  []string
		Order    []string
		Comps    []string
		Scenario string
		Filled   []string
	}{mods, order, comps, a.Scenario, filled})
}

// BusinessSpecOf 由实例与会话线索算出一份业务规约（**只写当时真有的值**）。
func BusinessSpecOf(a AgentInstance, hints []string) BusinessSpec {
	spec := BusinessSpec{AssembledAt: a.CreatedAt}
	if s := strings.TrimSpace(a.Scenario); s != "" {
		spec.Scenario = s
	}
	for k, v := range a.Filled {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if spec.Slots == nil {
			spec.Slots = map[string]string{}
		}
		spec.Slots[k] = strings.TrimSpace(v)
	}
	if hs := dedupeHints(trimNonEmpty(hints)); len(hs) > 0 {
		spec.Hints = hs
	}
	if len(a.Modules) > 0 {
		spec.Modules = append([]Module(nil), a.Modules...)
	}
	if len(a.ModulesOrder) > 0 {
		spec.ModulesOrder = append([]Module(nil), a.ModulesOrder...)
	}
	if len(a.Components) > 0 {
		spec.Components = append([]string(nil), a.Components...)
	}
	return spec
}

// Empty 报告这份规约是不是什么都没记下。
func (s BusinessSpec) Empty() bool {
	return s.Scenario == "" && len(s.Slots) == 0 && len(s.Hints) == 0 &&
		len(s.Modules) == 0 && len(s.Components) == 0
}

// dedupeHints 去重并保序（首次出现的顺序即用户说过的顺序）。
func dedupeHints(hints []string) []string {
	seen := make(map[string]bool, len(hints))
	out := make([]string, 0, len(hints))
	for _, h := range hints {
		if seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// ---------- 校验与归一化 ----------

// Normalize 归一化一次开会话请求。
func (r *StartRequest) Normalize() {
	r.UserID = strings.TrimSpace(r.UserID)
	r.Locale = strings.TrimSpace(r.Locale)
	r.Intent = strings.TrimSpace(r.Intent)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验一次开会话请求（**逐项点名**）。
func (r StartRequest) Validate() error {
	var miss []string
	if strings.TrimSpace(r.UserID) == "" {
		miss = append(miss, "user_id")
	}
	if len(r.Intent) > MaxUtteranceLen {
		miss = append(miss, "intent 超长")
	}
	if len(miss) > 0 {
		return errors.Wrap(ErrBadRequest.Code, "请求非法："+strings.Join(miss, "、"), nil)
	}
	return nil
}

// Normalize 归一化一轮回答请求。
func (r *AnswerRequest) Normalize() {
	r.SessionID = strings.TrimSpace(r.SessionID)
	r.Utterance = strings.TrimSpace(r.Utterance)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验一轮回答请求（**逐项点名**）。
func (r AnswerRequest) Validate() error {
	var miss []string
	if strings.TrimSpace(r.SessionID) == "" {
		miss = append(miss, "session_id")
	}
	if strings.TrimSpace(r.Utterance) == "" {
		miss = append(miss, "utterance")
	}
	if len(r.Utterance) > MaxUtteranceLen {
		miss = append(miss, "utterance 超长")
	}
	if len(miss) > 0 {
		return errors.Wrap(ErrBadRequest.Code, "请求非法："+strings.Join(miss, "、"), nil)
	}
	return nil
}

// Normalize 归一化一次提交请求。
func (r *CommitRequest) Normalize() {
	r.SessionID = strings.TrimSpace(r.SessionID)
	r.Operator = strings.TrimSpace(r.Operator)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验一次提交请求（**逐项点名**）。
//
// **不在这里判 `Confirmed`**：未确认是 `CRE-422-012` 的语义。
func (r CommitRequest) Validate() error {
	var miss []string
	if strings.TrimSpace(r.SessionID) == "" {
		miss = append(miss, "session_id")
	}
	if strings.TrimSpace(r.Operator) == "" {
		miss = append(miss, "operator")
	}
	if len(miss) > 0 {
		return errors.Wrap(ErrBadRequest.Code, "请求非法："+strings.Join(miss, "、"), nil)
	}
	return nil
}

// Normalize 归一化一次状态转换请求。
func (r *TransitRequest) Normalize() {
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.To = AgentState(strings.TrimSpace(string(r.To)))
	r.Reason = strings.TrimSpace(r.Reason)
	r.Operator = strings.TrimSpace(r.Operator)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验一次状态转换请求（**逐项点名**）。
func (r TransitRequest) Validate() error {
	var miss []string
	if strings.TrimSpace(r.AgentID) == "" {
		miss = append(miss, "agent_id")
	}
	if !r.To.Valid() {
		miss = append(miss, "to 不是八态之一")
	} else if r.To == StateDraft {
		miss = append(miss, "to 不可为 draft（draft 由创建会话进入，不是转换目标）")
	}
	if strings.TrimSpace(r.Reason) == "" {
		miss = append(miss, "reason")
	}
	if strings.TrimSpace(r.Operator) == "" {
		miss = append(miss, "operator")
	}
	if len(miss) > 0 {
		return errors.Wrap(ErrBadRequest.Code, "请求非法："+strings.Join(miss, "、"), nil)
	}
	return nil
}

// Normalize 归一化一次放弃请求。
func (r *AbandonRequest) Normalize() {
	r.SessionID = strings.TrimSpace(r.SessionID)
	r.Reason = strings.TrimSpace(r.Reason)
	r.Operator = strings.TrimSpace(r.Operator)
	r.TraceID = strings.TrimSpace(r.TraceID)
}

// Validate 校验一次放弃请求（**逐项点名**）。
func (r AbandonRequest) Validate() error {
	var miss []string
	if strings.TrimSpace(r.SessionID) == "" {
		miss = append(miss, "session_id")
	}
	if strings.TrimSpace(r.Reason) == "" {
		miss = append(miss, "reason")
	}
	if strings.TrimSpace(r.Operator) == "" {
		miss = append(miss, "operator")
	}
	if len(miss) > 0 {
		return errors.Wrap(ErrBadRequest.Code, "请求非法："+strings.Join(miss, "、"), nil)
	}
	return nil
}

// ---------- 会话 ----------

// NewSession 建立一次创建会话（初始状态恒为 `draft`）。
func NewSession(sessionID string, req StartRequest, now time.Time) Session {
	s := Session{
		SessionID: sessionID,
		UserID:    req.UserID,
		Locale:    req.Locale,
		Intent:    req.Intent,
		Status:    StateDraft,
		Filled:    map[string]string{},
		TenantID:  req.TenantID,
		TraceID:   req.TraceID,
		CreatedAt: now,
		UpdatedAt: now,
		ExpiresAt: now.Add(SessionTTL),
	}
	s.Log = append(s.Log, AssemblyStep{
		Seq:    1,
		At:     now,
		Step:   StepCreated,
		Detail: "创建会话已建立",
	})
	return s
}

// Expired 报告该会话是否已过期。
func (s Session) Expired(now time.Time) bool {
	return !s.ExpiresAt.IsZero() && now.After(s.ExpiresAt)
}

// Merge 把一轮理解结果并入会话（**只补不覆盖非空值**）。
func (s *Session) Merge(u Understanding, now time.Time) {
	for k, v := range u.Filled {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if s.Filled == nil {
			s.Filled = map[string]string{}
		}
		if strings.TrimSpace(s.Filled[k]) == "" {
			s.Filled[k] = strings.TrimSpace(v)
		}
	}
	if strings.TrimSpace(u.Scenario) != "" && strings.TrimSpace(s.Scenario) == "" {
		s.Scenario = strings.TrimSpace(u.Scenario)
	}
	// 线索**累积**而不是覆盖：去重保序、到上限即停
	for _, h := range trimNonEmpty(u.Hints) {
		if len(s.Hints) >= MaxHints {
			break
		}
		if hasHint(s.Hints, h) {
			continue
		}
		s.Hints = append(s.Hints, h)
	}
	s.UpdatedAt = now
}

// hasHint 报告线索是否已经在列表里。
func hasHint(hints []string, h string) bool {
	for _, v := range hints {
		if v == h {
			return true
		}
	}
	return false
}

// Productive 报告这一轮理解是否算「有进展」。
func (u Understanding) Productive() bool {
	for _, v := range u.Filled {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	if strings.TrimSpace(u.Scenario) != "" {
		return true
	}
	return len(trimNonEmpty(u.Hints)) > 0
}

// Append 追加一行装配记录（**序号自增，时刻取参数**）。
func (s *Session) Append(step string, detail string, component string, now time.Time) {
	seq := 1
	if n := len(s.Log); n > 0 {
		seq = s.Log[n-1].Seq + 1
	}
	s.Log = append(s.Log, AssemblyStep{Seq: seq, At: now, Step: step, Detail: detail, Component: component})
	s.UpdatedAt = now
}

// PreviewOf 由会话当前状态算出一份装配预览。
//
// **闸门**：三必填齐全（`MissingSlots`）才返回预览，缺必填返回 nil。
func (s Session) PreviewOf() *Preview {
	if len(MissingSlots(s.Filled)) > 0 {
		return nil
	}
	mods, _, ok := ModulesOf(trimNonEmpty([]string{s.Scenario, s.Filled[string(SlotScenario)]}))
	if !ok {
		return nil
	}
	return &Preview{
		ModulesEnabled: mods,
		ModulesOrder:   InDefaultOrder(mods),
		Components:     ComponentsOf(mods),
	}
}

// ---------- 共用小工具 ----------

// LimitOr 给出列表条数（缺省与上限裁剪）。
func LimitOr(n int) int {
	if n <= 0 {
		return DefaultListLimit
	}
	if n > MaxListLimit {
		return MaxListLimit
	}
	return n
}

// TraceKeyOf 给出一次创建流程的串链键（**非任务态的缺省串链键**）。
func TraceKeyOf(kind string, id string) string {
	return "creator:" + kind + ":" + id
}
