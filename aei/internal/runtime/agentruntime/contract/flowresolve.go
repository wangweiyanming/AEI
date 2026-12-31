package contract

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/platform/errors"
)

// ErrFlowDrift 流程指纹与装配记录不一致（工程补充）。
//
// 与 `RTM-400-001` 分开：400-001 说的是"这张图本身不成立"（图错了），
// 409-008 说的是"图成立，但不是当初那一张"（装配事实或生成规则变了）。
// 合成一句会让排障的人去改图，而真正该做的是比对两个指纹。
var ErrFlowDrift = errors.New(errors.NewCode(Domain, errors.Conflict, 8),
	"流程指纹与装配记录不一致")

// FlowSource 按装配事实取流程。
//
// **为什么不并进 `Runtime`**：`Runtime` 的五个方法（`Run` / `Resume` / `Abort` /
// `Trace` / `Health`）都围绕"一次运行"，而解析流程回答的是"这个实例该跑什么"——
// 它是 `Run` 的前置，不是 `Run` 的一部分。合在一个接口里，每个只关心运行的
// 调用方都被迫实现一份与它无关的解析。
//
// **为什么不接受 Agent 实例**：C14 在 L5、本组件在 L4，
// 本组件不得 import C14 的任何包。因此入口只吃"装配事实"（`FlowSpec`），
// 由调用方把自己的实例翻译成事实——**投影在调用方那一侧，判定只在本组件这一侧**。
// 反过来（本组件去认识 C14 的类型）会让分层表失效，也会让"同一份事实算出的流程"
// 变成两个组件各算一遍。
type FlowSource interface {
	// Resolve 由装配事实生成流程；给了期望指纹则必须与本次重算一致。
	Resolve(ctx context.Context, req ResolveRequest) (Resolved, error)
}

// ResolveRequest 一次流程解析。
type ResolveRequest struct {
	// Spec 装配事实，必填。
	Spec FlowSpec `json:"spec"`
	// ExpectedFingerprint 装配时记下的指纹；**非空则必须一致**。
	//
	// 留空只发生在"第一次生成"（装配提交的那一刻）；之后每一次取流程
	// 都必须带上它——不带就等于放弃了"跑的还是当初那一份"这个判据。
	ExpectedFingerprint string `json:"expected_fingerprint,omitempty"`
}

// Resolved 一次解析的结果。
//
// 回带的东西比 `Flow` 多，是因为调用方要能回答"这个实例的 72 个组件都去哪了"：
// 承载的进了节点、旁路的挂在节点上、不承载的带理由。只回一份 `Flow` 的话，
// 这个问题只能由调用方自己再算一遍——那正是"两份真相"的来路。
type Resolved struct {
	// Flow 生成结果。
	Flow Flow `json:"flow"`
	// Fingerprint 流程指纹。
	Fingerprint string `json:"fingerprint"`
	// Ref 流程引用（`flow://<生成器版本>/<指纹>`）。
	Ref string `json:"ref"`
	// Nodes 承载于节点的组件（按执行次序）。
	Nodes []string `json:"nodes"`
	// Bypassed 旁路组件。
	Bypassed []string `json:"bypassed"`
	// NotCarried 不进流程的组件与理由。
	NotCarried []NotCarried `json:"not_carried"`
}

// FlowRef 流程引用的构造式：`flow://<生成器版本>/<指纹>`。
//
// 与 `config://<版本>/<组件>` 同一形状：**引用可核对、内容不落地**。
// 生成器版本进引用，是因为换一版生成规则算出来的就是另一份流程——
// 不写版本的话，两次生成同一个指纹会被当成同一份，而节点其实不一样。
func FlowRef(generatorVersion, fingerprint string) string {
	if generatorVersion == "" {
		generatorVersion = GeneratorVersion
	}
	return "flow://" + generatorVersion + "/" + fingerprint
}

// ResolveFlow 生成流程并与期望指纹比对（**纯函数**）。
//
// **流程不落库**：落一份就等于承认"库里这份和跑的那份可能不是同一份"，
// 而 5.10.3 的教训恰恰是装配记录与实际运行成了两份真相。这里只算、不存；
// 存的是引用与指纹，两者都能被下一次重算核对。
//
// 指纹不符时**把两个指纹都带回去**：只报"不一致"的话，排障的人得自己再算一遍
// 才知道差在哪一步——而算的那一遍条件已经变了，未必算得出同一个结果。
func ResolveFlow(spec FlowSpec, expected string) (Resolved, error) {
	plan, err := GenerateFlow(spec)
	if err != nil {
		return Resolved{}, err
	}
	if want := strings.TrimSpace(expected); want != "" && want != plan.Fingerprint {
		return Resolved{}, errors.Wrap(ErrFlowDrift.Code,
			"流程指纹不一致：装配记录 "+want+"，本次重算 "+plan.Fingerprint+
				"（装配事实或生成规则已变，这份流程从未跑过）", nil)
	}
	return Resolved{
		Flow:        plan.Flow,
		Fingerprint: plan.Fingerprint,
		Ref:         FlowRef(spec.GenVersionOrDefault(), plan.Fingerprint),
		Nodes:       plan.Nodes,
		Bypassed:    plan.Bypassed,
		NotCarried:  plan.NotCarried,
	}, nil
}
