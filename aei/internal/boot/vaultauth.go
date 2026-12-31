package boot

import (
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	gwx "github.com/aei/aei/internal/interaction/gateway/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
)

// runtimeCredentialSubjects 需要读部署资产凭据的运行时组件主体全集（Lite 版）。
//
// Lite 只保留两个读凭据的运行时组件：
//   - C01（LLM 网关）— vaultAdapter：模型 API key 解析
//   - C16（API 网关）— gatewaySecrets：回调 HMAC 密钥解析
var runtimeCredentialSubjects = []string{
	mgw.Component, // C01
	gwx.Component, // C16
}

// grantRuntimeCredentialRoles 给运行时组件主体授 `credential_runtime` 角色。
// 每次装配都重授（结构性事实，不走写穿持久化）。
func grantRuntimeCredentialRoles(svc *iamlocal.Service) {
	for _, subject := range runtimeCredentialSubjects {
		svc.GrantStructuralRole(subject, iamlocal.RoleCredentialRuntime)
	}
}
