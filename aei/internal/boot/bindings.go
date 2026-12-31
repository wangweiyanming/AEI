package boot

import (
	"strings"

	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// DeploymentBindings 部署形态的装配绑定（Lite 版）。
//
// Lite 只保留两条链路的生成期绑定：对话模型（C01）与专家技能包（C07）。
// 规则集（旧C26）、工具（旧C42）、派发通道（旧C30/旧C31/旧C32/旧C33）等能力均已从
// Lite 移除，对应绑定字段也不再存在。
//
// 模型由调用方传入（运行期会随配置变化，装配层走 chatModelForAssembly
// 取当前对话模型），空值回落 dev 回显占位。技能包不预填——空的 Packages
// 在 C07 表示「检索全部已加载的包」。
func DeploymentBindings(model string) rtm.Bindings {
	if strings.TrimSpace(model) == "" {
		model = DevModelEcho
	}
	return rtm.Bindings{
		Model:    model,
		Packages: map[string]string{},
	}
}
