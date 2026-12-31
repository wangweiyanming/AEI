package contract

// 装配到运行（Lite 版）：把「组件清单 + 模块顺序」变成一份可执行的流程。
//
// Lite 只有 LLM 与 Expertise 两个模块：流程恒为两节点——
// `C07`（专家技能检索，understand 阶段）→ `C01`（通用大模型生成，generate 阶段）。
// 旁路组件（C06/C18/C19/C21/C28）挂在节点上，不进 `nodes`；
// 其余系统组件都是宿主 / 治理 / 基础设施，不进流程。
//
// 生成是**纯函数**：同一 `FlowSpec` 必得同一份 `Flow` 与同一指纹。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/platform/errors"
)

// GeneratorVersion 生成器版本。
//
// **改生成规则就必须改这个值**：流程不落库、运行期按同一条构造式重算。
const GeneratorVersion = "10.0-lite"

// Stage 流程阶段——**五段冻结**，对应 5.10.1 R1 的主干。
type Stage string

// 五个阶段，次序即执行次序。
const (
	// StageFetch 取数阶段。
	StageFetch Stage = "fetch"
	// StageUnderstand 理解：专家经验检索。
	StageUnderstand Stage = "understand"
	// StageGenerate 生成：大模型产出结论。
	StageGenerate Stage = "generate"
	// StageValidate 校验阶段。
	StageValidate Stage = "validate"
	// StageOutput 输出与执行阶段。
	StageOutput Stage = "output"
	// StageAll 不区分阶段：跨切面的旁路组件挂在每一步上。
	StageAll Stage = "*"
)

// stageOrder 阶段次序（**保序表，不用排序函数**）。
var stageOrder = []Stage{StageFetch, StageUnderstand, StageGenerate, StageValidate, StageOutput}

// stageRank 阶段序号；未知阶段排到最后。
func stageRank(s Stage) int {
	for i, v := range stageOrder {
		if v == s {
			return i
		}
	}
	return len(stageOrder)
}

// CarrierKind 一个组件在流程里的承载方式——**三值冻结**。
type CarrierKind string

// 三种承载方式。
const (
	// CarrierNode 承载于一个节点：一次执行里它真的被调用一次。
	CarrierNode CarrierKind = "node"
	// CarrierBypass 旁路：挂在它守护的那一步上，**不进 nodes**。
	CarrierBypass CarrierKind = "bypass"
	// CarrierNone 不进流程（理由必须写清，见 Carrier.Reason）。
	CarrierNone CarrierKind = "none"
)

// 不承载的理由——**四值冻结**。
const (
	// ReasonHost 宿主与界面。
	ReasonHost = "host"
	// ReasonGovernance 构建期与治理。
	ReasonGovernance = "governance"
	// ReasonInfra 基础设施：存储、缓存、身份、凭据、隔离、多语言、执行引擎自身。
	ReasonInfra = "infra"
	// ReasonSelf 本组件自身：C17 是执行者，不是被执行的一步。
	ReasonSelf = "self"
)

// Carrier 一个组件在流程中的承载描述。
type Carrier struct {
	// Component 组件编号（`C01`…`C33`）。
	Component string
	// Kind 承载方式。
	Kind CarrierKind
	// Stage 所处阶段；`CarrierBypass` 可用 StageAll 表示"每一步"。
	Stage Stage
	// Type 节点类型；仅 `CarrierNode` 有意义。
	Type NodeType
	// Module 所属模块（Lite：`llm` / `expertise`；系统组件为空）。
	Module string
	// Reason 不承载的理由；仅 `CarrierNone` 必填。
	Reason string
	// Why 一句话说明（给人看的，不参与判定）。
	Why string
}

// carrierTable 承载表——**Lite 保留的 33 个组件一个一个定，没有默认值**。
//
// 节点只有两个：C07（专家技能检索）与 C01（通用大模型生成）。
var carrierTable = map[string]Carrier{
	// ---------- L2 基础能力：LLM ----------
	"C01": {Component: "C01", Kind: CarrierNode, Stage: StageGenerate, Type: NodeLLM, Module: "llm",
		Why: "生成环节的唯一节点；C02—C06 在它内部依次生效"},
	"C02": {Component: "C02", Kind: CarrierNone, Reason: ReasonInfra, Module: "llm",
		Why: "路由发生在 llm 节点内部（选哪个模型），不是独立一步"},
	"C03": {Component: "C03", Kind: CarrierNone, Reason: ReasonInfra, Module: "llm",
		Why: "上下文装配发生在 llm 节点内部"},
	"C04": {Component: "C04", Kind: CarrierNone, Reason: ReasonInfra, Module: "llm",
		Why: "提示词装配发生在 llm 节点内部"},
	"C05": {Component: "C05", Kind: CarrierNone, Reason: ReasonInfra, Module: "llm",
		Why: "输出解析发生在 llm 节点内部"},
	"C06": {Component: "C06", Kind: CarrierBypass, Stage: StageGenerate, Module: "llm",
		Why: "生成侧即时过滤：挂在生成这一步上，不成节点"},

	// ---------- L2/L3：专家技能 ----------
	"C07": {Component: "C07", Kind: CarrierNode, Stage: StageUnderstand, Type: NodeExpertise, Module: "expertise",
		Why: "理解环节的节点：检索专业技能包的经验条目"},
	"C08": {Component: "C08", Kind: CarrierNone, Reason: ReasonGovernance, Module: "expertise",
		Why: "原始经验存档是构建期动作"},
	"C09": {Component: "C09", Kind: CarrierNone, Reason: ReasonGovernance, Module: "expertise",
		Why: "精华萃取是构建期动作"},
	"C10": {Component: "C10", Kind: CarrierNone, Reason: ReasonGovernance, Module: "expertise",
		Why: "经验评估是构建期动作"},
	"C11": {Component: "C11", Kind: CarrierNone, Reason: ReasonInfra, Module: "expertise",
		Why: "技能包仓库是存储，被 expertise 节点读取"},
	"C12": {Component: "C12", Kind: CarrierNone, Reason: ReasonInfra, Module: "expertise",
		Why: "启用判定发生在调用之前（触发侧），不是流程里的一步"},
	"C13": {Component: "C13", Kind: CarrierNone, Reason: ReasonHost, Module: "expertise",
		Why: "面向专家的编辑器是界面"},

	// ---------- L5：交互与创建（宿主面）----------
	"C14": {Component: "C14", Kind: CarrierNone, Reason: ReasonHost,
		Why: "创建 Agent 的地方，不是 Agent 跑的一步"},
	"C15": {Component: "C15", Kind: CarrierNone, Reason: ReasonHost,
		Why: "工作台是使用界面，它发起执行但不参与执行"},
	"C16": {Component: "C16", Kind: CarrierNone, Reason: ReasonHost,
		Why: "开放接口网关是把请求送进来的入口"},

	// ---------- L4：运行时与协调 ----------
	"C17": {Component: "C17", Kind: CarrierNone, Reason: ReasonSelf,
		Why: "本组件是执行者：流程由它解析与执行，它不会成为自己的一个节点"},
	"C18": {Component: "C18", Kind: CarrierBypass, Stage: StageAll,
		Why: "记忆是各步骤的读写旁路，不是一步"},

	// ---------- L1：治理与可信 ----------
	"C19": {Component: "C19", Kind: CarrierBypass, Stage: StageAll,
		Why: "决策链贯穿每一步"},
	"C20": {Component: "C20", Kind: CarrierNone, Reason: ReasonInfra,
		Why: "凭据库被 llm 节点内部调用"},
	"C21": {Component: "C21", Kind: CarrierBypass, Stage: StageAll,
		Why: "审计贯穿每一步"},
	"C22": {Component: "C22", Kind: CarrierNone, Reason: ReasonInfra,
		Why: "隔离边界在入口与存储两侧判定，不在步骤里"},
	"C23": {Component: "C23", Kind: CarrierNone, Reason: ReasonInfra, Why: "结构化存储"},
	"C24": {Component: "C24", Kind: CarrierNone, Reason: ReasonInfra, Why: "缓存与会话存储"},
	"C25": {Component: "C25", Kind: CarrierNone, Reason: ReasonInfra, Why: "对象存储"},
	"C26": {Component: "C26", Kind: CarrierNone, Reason: ReasonInfra,
		Why: "身份与授权的判定在入口，不在步骤里"},
	"C27": {Component: "C27", Kind: CarrierNone, Reason: ReasonGovernance, Why: "租户与组织是治理面"},
	"C28": {Component: "C28", Kind: CarrierBypass, Stage: StageAll,
		Why: "脱敏在每一步的进出两侧生效"},
	"C29": {Component: "C29", Kind: CarrierNone, Reason: ReasonInfra, Why: "多语言取词被各界面与错误构造调用"},

	// ---------- L5：交付与资产管理（宿主面）----------
	"C30": {Component: "C30", Kind: CarrierNone, Reason: ReasonHost, Why: "安装器与运行期无关"},
	"C31": {Component: "C31", Kind: CarrierNone, Reason: ReasonHost, Why: "Agent 管理器管的是清单与生命周期"},
	"C32": {Component: "C32", Kind: CarrierNone, Reason: ReasonHost, Why: "管理控制台是界面"},
	"C33": {Component: "C33", Kind: CarrierNone, Reason: ReasonHost, Why: "用户站点是界面"},
}

// ---------- 对外入口 ----------

// Carriers 承载表（**按编号数值序**，供文档核对与门禁比对）。
func Carriers() []Carrier {
	out := make([]Carrier, 0, len(carrierTable))
	for _, c := range carrierTable {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return componentNum(out[i].Component) < componentNum(out[j].Component)
	})
	return out
}

// CarrierOf 取某组件的承载描述。
func CarrierOf(component string) (Carrier, bool) {
	c, ok := carrierTable[component]
	return c, ok
}

// componentNum 取 `C07` 里的 12；取不出来返回一个极大值（排在最后而不是最前）。
func componentNum(c string) int {
	if !strings.HasPrefix(c, "C") {
		return 1 << 20
	}
	n, err := strconv.Atoi(c[1:])
	if err != nil {
		return 1 << 20
	}
	return n
}

// Bindings 装配期给定的真值绑定。
type Bindings struct {
	// Model llm 节点使用的模型标识（交给 C01 的模型网关）。
	Model string `json:"model,omitempty"`
	// Packages expertise 节点使用的技能包：**组件编号 → C07 的包引用**。
	//
	// **可以不给**：空的 `Packages` 在 C07 那边是「检索全部已加载的包」。
	Packages map[string]string `json:"packages,omitempty"`
}

// PackageOf 取某组件的技能包引用（没绑定返回空串）。
func (b Bindings) PackageOf(component string) string { return strings.TrimSpace(b.Packages[component]) }

// normalize 去掉绑定值两端的空白与空项。
func (b *Bindings) normalize() {
	b.Model = strings.TrimSpace(b.Model)
	b.Packages = trimMap(b.Packages)
}

// trimMap 复制一份映射并丢掉空键空值（nil 安全）。
func trimMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		out[k] = v
	}
	return out
}

type FlowSpec struct {
	// Modules 模块顺序（装配判定的结果，**保序**）。
	Modules []string `json:"modules"`
	// Components 组件清单（已去重、已按编号数值序）。
	Components []string `json:"components"`
	// Bindings 本次装配的绑定（模型与技能包）。
	Bindings Bindings `json:"bindings,omitempty"`
	// GeneratorVersion 生成器版本；空则取 `GeneratorVersion`。
	GeneratorVersion string `json:"generator_version,omitempty"`
}

// GenVersionOrDefault 生成器版本；未声明取当前常量。
func (s FlowSpec) GenVersionOrDefault() string {
	if s.GeneratorVersion == "" {
		return GeneratorVersion
	}
	return s.GeneratorVersion
}

// Carried 一次生成之后，每个组件落在哪一类（**三者互斥且并起来等于清单**）。
type Plan struct {
	// Flow 生成结果。
	Flow Flow `json:"flow"`
	// Fingerprint 流程指纹。
	Fingerprint string `json:"fingerprint"`
	// Nodes 承载于节点的组件（按执行次序）。
	Nodes []string `json:"nodes"`
	// Bypassed 旁路组件。
	Bypassed []string `json:"bypassed"`
	// NotCarried 不进流程的组件与理由。
	NotCarried []NotCarried `json:"not_carried"`
}

// NotCarried 一个不承载的组件。
type NotCarried struct {
	// Component 组件编号。
	Component string `json:"component"`
	// Reason 理由（静态四值 `host` / `governance` / `infra` / `self`；
	// 实例相关一值 `module_absent`）。
	Reason string `json:"reason"`
}

// ReasonModuleAbsent 该组件所属模块本次未启用。
const ReasonModuleAbsent = "module_absent"

// nodeIDOf 组件对应的节点标识（**一组件一节点**）。
func nodeIDOf(component string) string {
	return strings.ToLower(component)
}

// DefaultPrompt llm 节点的缺省提示词来源。
const DefaultPrompt = "${input.value}"

// GenerateFlow 由装配结果生成一份可执行的流程。
func GenerateFlow(spec FlowSpec) (Plan, error) {
	if err := spec.normalize(); err != nil {
		return Plan{}, err
	}
	// 清单里每个组件都必须在承载表里——**未登记就直接拒**。
	for _, c := range spec.Components {
		if _, ok := carrierTable[c]; !ok {
			return Plan{}, errors.Wrap(ErrBadFlow.Code, "组件未登记承载方式："+c, nil)
		}
	}
	moduleIdx := make(map[string]int, len(spec.Modules))
	for i, m := range spec.Modules {
		moduleIdx[m] = i
	}

	// 挑出本次真的承载的节点。
	var carried []Carrier
	for _, c := range spec.Components {
		carr := carrierTable[c]
		if carr.Kind != CarrierNode {
			continue
		}
		if carr.Module != "" {
			if _, ok := moduleIdx[carr.Module]; !ok {
				continue
			}
		}
		carried = append(carried, carr)
	}
	if len(carried) == 0 {
		return Plan{}, errors.Wrap(ErrBadFlow.Code, "清单里没有任何可承载组件，无法生成流程", nil)
	}

	// 排序：阶段 → 模块顺序 → 编号数值。
	moduleRank := func(m string) int {
		if i, ok := moduleIdx[m]; ok {
			return i
		}
		return len(moduleIdx)
	}
	sort.SliceStable(carried, func(i, j int) bool {
		a, b := carried[i], carried[j]
		if ra, rb := stageRank(a.Stage), stageRank(b.Stage); ra != rb {
			return ra < rb
		}
		if ia, ib := moduleRank(a.Module), moduleRank(b.Module); ia != ib {
			return ia < ib
		}
		return componentNum(a.Component) < componentNum(b.Component)
	})

	// 核对绑定。
	if err := spec.checkBindings(carried); err != nil {
		return Plan{}, err
	}

	// 建节点。
	nodes := make([]Node, 0, len(carried))
	ids := make([]string, 0, len(carried))
	for _, carr := range carried {
		id := nodeIDOf(carr.Component)
		ids = append(ids, id)
		cfg := map[string]any{
			"component": carr.Component,
			"stage":     string(carr.Stage),
		}
		switch carr.Type {
		case NodeLLM:
			cfg["model_ref"] = spec.Bindings.Model
			cfg["prompt"] = DefaultPrompt
		case NodeExpertise:
			cfg["package_ref"] = spec.Bindings.PackageOf(carr.Component)
		}
		if bp := bypassOn(carr.Stage); len(bp) > 0 {
			cfg["bypass"] = bp
		}
		nodes = append(nodes, Node{ID: id, Type: carr.Type, Config: cfg})
	}

	// 连边：主链按次序连 `always` 边。
	edges := make([]Edge, 0, len(nodes))
	for i := 0; i+1 < len(nodes); i++ {
		edges = append(edges, Edge{From: ids[i], To: ids[i+1], When: WhenAlways})
	}

	flow := Flow{
		ID:      "flow:" + specKey(spec),
		Version: spec.GenVersionOrDefault(),
		Nodes:   nodes,
		Edges:   edges,
	}
	if err := flow.Validate(); err != nil {
		return Plan{}, err
	}

	// 归类清单里每个组件。
	plan := Plan{Flow: flow, Fingerprint: FlowFingerprint(flow)}
	for _, carr := range carried {
		plan.Nodes = append(plan.Nodes, carr.Component)
	}
	for _, c := range spec.Components {
		carr := carrierTable[c]
		switch carr.Kind {
		case CarrierNode:
			if carr.Module != "" {
				if _, ok := moduleIdx[carr.Module]; !ok {
					plan.NotCarried = append(plan.NotCarried, NotCarried{c, ReasonModuleAbsent})
				}
			}
		case CarrierBypass:
			plan.Bypassed = append(plan.Bypassed, c)
		default:
			plan.NotCarried = append(plan.NotCarried, NotCarried{c, carr.Reason})
		}
	}
	return plan, nil
}

// normalize 输入校验与规整（**去重保序，不排序**）。
func (s *FlowSpec) normalize() error {
	if len(s.Components) == 0 {
		return errors.Wrap(ErrBadFlow.Code, "组件清单为空", nil)
	}
	if len(s.Modules) == 0 {
		return errors.Wrap(ErrBadFlow.Code, "模块顺序为空：无法确定主干次序", nil)
	}
	seen := make(map[string]bool, len(s.Components))
	out := s.Components[:0]
	for _, c := range s.Components {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	s.Components = out
	s.Bindings.normalize()
	return nil
}

// checkBindings 逐类核对绑定——**只按本次真承载了哪类节点要求**。
func (s FlowSpec) checkBindings(carried []Carrier) error {
	for _, carr := range carried {
		switch carr.Type {
		case NodeLLM:
			if s.Bindings.Model == "" {
				return errors.Wrap(ErrNodeConfig.Code,
					"装配输入缺模型引用：节点 "+nodeIDOf(carr.Component)+"（组件 "+carr.Component+
						"）需要它，而 `model` 只有装配侧说得清这个 Agent 用哪个模型", nil)
			}
		case NodeExpertise:
			// **不强制**：`Packages` 为空 = 检索全部已加载的包，是合法取值。
		}
	}
	return nil
}

// BypassExecutors 旁路组件 → 真正的执行者（`bypass` 字段是**声明**，不是驱动）。
var BypassExecutors = map[string]string{
	"C06": "引擎 llm 生成收口（SafetyFilter 端口）",
	"C18": "C03 上下文管理与 C15 工作台（记忆组件的读写在会话侧）",
	"C19": "引擎 ChainSink 写生命周期事件",
	"C21": "各组件自身 emit（引擎不直连审计服务）",
	"C28": "展示侧脱敏（引擎不持有脱敏端口）",
}

// bypassOn 挂在这一阶段的旁路组件（按编号数值序；`StageAll` 的挂到每一阶段）。
func bypassOn(stage Stage) []string {
	var out []string
	for _, c := range Carriers() {
		if c.Kind != CarrierBypass {
			continue
		}
		if c.Stage == StageAll || c.Stage == stage {
			out = append(out, c.Component)
		}
	}
	return out
}

// specKey 装配输入的规范键（流程标识的一部分）。
func specKey(spec FlowSpec) string {
	raw, _ := json.Marshal(struct {
		Modules    []string `json:"m"`
		Components []string `json:"c"`
		Bindings   Bindings `json:"b"`
		Generator  string   `json:"g"`
	}{spec.Modules, spec.Components, spec.Bindings, spec.GenVersionOrDefault()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// FlowFingerprint 流程指纹（**按语义内容算，不含 ID 与版本**）。
func FlowFingerprint(f Flow) string {
	raw, _ := json.Marshal(struct {
		Nodes []Node `json:"n"`
		Edges []Edge `json:"e"`
	}{f.Nodes, f.Edges})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CarrierSummary 承载表的分类统计（供文档核对与门禁比对）。
func CarrierSummary() (nodes, bypass, host, governance, infra, self int) {
	for _, c := range carrierTable {
		switch c.Kind {
		case CarrierNode:
			nodes++
		case CarrierBypass:
			bypass++
		default:
			switch c.Reason {
			case ReasonHost:
				host++
			case ReasonGovernance:
				governance++
			case ReasonSelf:
				self++
			default:
				infra++
			}
		}
	}
	return
}

// String 一个可读的承载描述（日志与报错用）。
func (c Carrier) String() string {
	switch c.Kind {
	case CarrierNode:
		return fmt.Sprintf("%s node/%s@%s", c.Component, c.Type, c.Stage)
	case CarrierBypass:
		return fmt.Sprintf("%s bypass@%s", c.Component, c.Stage)
	default:
		return fmt.Sprintf("%s none/%s", c.Component, c.Reason)
	}
}
