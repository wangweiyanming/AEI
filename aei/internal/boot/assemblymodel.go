package boot

// 装配绑定与运行解析的**同一份**模型规则。
//
// 症状：`config/models.json` 里登记了真的对话模型，用户提问与归档正文
// 却仍是 dev 原文回显。根因不在模型配置上——`DeploymentBindings` 把
// `model_ref` 写死成 `dev-echo`，于是装配出来的每个流程都指名回显替身，
// 配置再正确也没有一个节点会去找真厂商。
//
// 为什么不能只在装配侧改：`FlowSpec` 一旦落库就是**装配事实**，运行期由
// `flowOfAgent` 按它重算并要求引用一致（不一致即 `ErrFlowDrift`）。
// 升级前建的实例里钉着 `dev-echo`，改装配侧只能让**新建**的实例用上真模型，
// 老实例照样哑——而症状与完全不修一模一样。
//
// 所以规则只有一个实现（`chatModelForAssembly`），两个调用点：
//
//	装配侧：新建实例时把当前的对话模型写进 `Bindings.Model`（事实如实）；
//	运行侧：流程里钉着 `dev-echo` 占位时，在网关边界解析成当前的对话模型。
//
// 两处各写一遍判断的结果是「装配说 A、运行跑 B」，而两边都不报错。

import (
	"context"

	gw "github.com/aei/aei/internal/llm/gateway/contract"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// chatModelForAssembly 本机现在跑对话该用哪个模型。
//
// 没有配置就返回 `dev-echo`：单机开箱形态靠它可跑，而它是**占位**而不是
// 配置——这一句是下面 `assemblyGateway` 敢做解析的依据。
func (s *System) chatModelForAssembly() string {
	if m, ok := pickChatModel(s.ModelConfig()); ok {
		return m
	}
	return devModelEcho
}

// distillModelForRun 本机现在做萃取该用哪个模型。
//
// 与对话**同一条选择规则**（`pickChatModel`），只有回落不同：萃取没有配置时
// 回落到 `dev-distill`（它产出结构化 JSON，与「回显原文」的 `dev-echo` 是
// 两种替身，混用会让 C05 永远解析失败）。
//
// 为什么必须与对话同源：改之前装配期写死 `dev-distill`、热重载却按「第一个
// 对话模型」重设——同一份配置，重启后与保存一次配置后跑的是**不同模型**。
// 那正是「间歇性 503」的根：行为取决于这台机器上次有没有人点过保存。
func (s *System) distillModelForRun() string {
	if m, ok := pickChatModel(s.ModelConfig()); ok {
		return m
	}
	return devModelDistill
}

// pickChatModel 取「本机现在该用哪个对话模型」：配置里第一个对话模型。
//
// **选择规则只有这一处**：装配侧（`chatModelForAssembly`）、
// 萃取侧（`distillModelForRun`）、热重载（`ReloadModelConfig`）都从这里取，
// 各自只决定「没有配置时回落到哪个替身」。
//
// 取第一个而不是让运维再声明一次：`models.json` 的模型列表就是「这台机器能用
// 哪些模型」的完整声明，对话模型是其中最普通的一类；再开一个
// `default_chat_model` 字段等于让同一件事有两个写法，而其中一个必然被忘掉。
//
// `Provider` 为空的对话模型跳过：配置校验本就要求它非空（对话/向量化模型
// 必须指定厂商），能走到这里说明有人在绕过校验——这种条目绑上去只会在
// 第一次调用时报「不知道发给谁」。
func pickChatModel(f *ModelConfig) (string, bool) {
	ids := configuredChatModels(f)
	if len(ids) == 0 {
		return "", false
	}
	return ids[0], true
}

// configuredChatModels 列出「能当本机对话模型用」的那些 id（顺序即配置顺序）。
//
// 判据与 `pickChatModel` 共用这一份：要数「配了几个对话模型」来决定
// 共享词表说不说得清给谁用，如果这里另写一遍 `Kind==chat && Provider!=""`，
// 两处迟早会在某次改动后对不上——那时「词表给谁用」的判断就建在一个
// 与「模型选哪个」不同的集合上。
func configuredChatModels(f *ModelConfig) []string {
	if f == nil {
		return nil
	}
	var out []string
	for _, m := range f.Models {
		if m.Kind == ModelKindChat && m.Provider != "" {
			out = append(out, m.ID)
		}
	}
	return out
}

// assemblyModelID 装配在用的对话模型 id；用的是占位时返回空串。
//
// 为什么把占位折成空：`dev-echo` 不是一份真模型，给它找
// `tokenizers/dev-echo.json` 只会让人以为「配了就会生效」。
func (s *System) assemblyModelID() string {
	if id := s.chatModelForAssembly(); id != devModelEcho {
		return id
	}
	return ""
}

// assemblyGateway 在网关边界把 dev 回显占位解析成本机配置的对话模型。
//
// 为什么这一层可以做、而不算「悄悄换模型」：
//
//   - `dev-echo` 的含义是「没有配置对话模型」，不是「我就要回显」。
//     它由 `devProviderSpecs` 与 `DevModelEcho` 一起定义，出厂时唯一存在的
//     模型就是它；一旦配置了真对话模型，占位就该让位。
//   - 换成了什么**看得见**：`execLLM` 把 `model` / `provider` 写进节点输出，
//     回执与轨迹里都是真厂商的标识；这里不伪造、不改写返回内容。
//   - 反向不做：真模型失败时**不降级**到回显，本层只在入口处解析占位，
//     请求发出去之后的一切行为仍归 C01。
//
// 解析只认「正是 dev 回显」这一种值：其他任何模型标识（包括空的）原样下去，
// 由 C01 按它自己的规则处理——在这一层猜「空等于默认」会把 C01 的口径复制一份。
type assemblyGateway struct {
	next rtm.Gateway
	sys  *System
}

func (g assemblyGateway) Chat(ctx context.Context, req gw.ChatRequest) (gw.Completion, error) {
	if req.Model == devModelEcho {
		req.Model = g.sys.chatModelForAssembly()
	}
	return g.next.Chat(ctx, req)
}
