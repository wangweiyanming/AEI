package boot_test

import (
	"context"
	"testing"

	"github.com/aei/aei/internal/boot"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
)

// 凭据读取接 C26 主体授权的端到端判据。
//
// 在**真装配**（boot.New + 真 IAM + 真 C20 + C21 审计）上验三条：
//
//   1. 无 credential_runtime 角色的主体读凭据被拒，
//      且 C21 留痕带**真主体**——不是 C20 自己
//   2. 运行时组件主体（C01，装配期已授角色）能真解析出明文，
//      且成功留痕也带组件编号与租户
//   3. 装配不因授角色死在未迁移的库上（结构性角色只写内存）——
//      这条由 TestBootOnUnmigratedFileDB / TestPersistWritesRejected
//      OnUnmigratedDB 既有判据承担，这里不重复铺
//
// 「适配器传真组件编号而不是假名」的判据不在这里断言（boot_test 摸不到
// 装配内部形状），由 rv 注入在 TestExternalModelEndToEnd 的真链路上红。

// storeVaultSecret 在真装配的 C20 里存一条凭据并放行 C01 的路径 ACL。
func storeVaultSecret(t *testing.T, sys *boot.System) {
	t.Helper()
	if _, err := sys.Vault.Store(context.Background(), vaultcontract.StoreRequest{
		Ref: "vault://llm/e2e", Value: []byte("sk-e2e"), IdempotencyKey: "e2e-k"}); err != nil {
		t.Fatal(err)
	}
	sys.Vault.Grant("llm/", mgw.Component)
}

// TestVaultReadDeniedForUngrantedSubjectEndToEnd 判据 1：无角色主体被拒且留痕。
func TestVaultReadDeniedForUngrantedSubjectEndToEnd(t *testing.T) {
	sys := newSystem(t)
	ctx := context.Background()
	storeVaultSecret(t, sys)

	// 有名字、有 ACL 里的 Caller、但没有 credential_runtime 角色：
	// 判据必须红在**主体授权**这一维，不被 401（缺主体）或 403-002（ACL）顶替。
	_, err := sys.Vault.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref: "vault://llm/e2e", Caller: mgw.Component, Subject: "u-1", TenantID: "platform"})
	if err == nil {
		t.Fatal("无角色的主体读凭据必须被拒")
	}
	wantCode(t, err, "VLT-403-005")
	// 留痕带真主体：审计要能回答「谁试图读凭据、被谁拦下」。
	evs, err := sys.Audit.Search(ctx, auditcontract.SearchQuery{Actor: "u-1"})
	if err != nil {
		t.Fatalf("审计检索失败：%v", err)
	}
	found := false
	for _, ev := range evs.Items {
		if ev.Action == auditcontract.ActionCredentialAccess && ev.Result == auditcontract.ResultDenied &&
			ev.Object == "vault://llm/e2e" {
			found = true
		}
	}
	if !found {
		t.Fatalf("审计里必须有主体=u-1、对象=vault://llm/e2e 的凭据拒绝留痕，实得 %+v", evs.Items)
	}
}

// TestRuntimeComponentResolvesCredentialEndToEnd 判据 2：组件主体真放行。
//
// C01 在装配期被授了 credential_runtime（结构性角色）：这一条钉住
// 「角色真的授了、且够用」——删掉 grantRuntimeCredentialRoles 里的
// mgw.Component，本用例红在 VLT-403-005。
func TestRuntimeComponentResolvesCredentialEndToEnd(t *testing.T) {
	sys := newSystem(t)
	ctx := context.Background()
	storeVaultSecret(t, sys)

	h, err := sys.Vault.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref: "vault://llm/e2e", Caller: mgw.Component, Subject: mgw.Component,
		TenantID: "platform"})
	if err != nil {
		t.Fatalf("运行时组件（C01）读部署资产凭据应放行：%v", err)
	}
	if string(h.Reveal()) != "sk-e2e" {
		t.Fatal("解析出的明文不符")
	}
	// 成功留痕也带组件编号与租户：不能只在拒绝时才想起记主体。
	evs, err := sys.Audit.Search(ctx, auditcontract.SearchQuery{Actor: mgw.Component})
	if err != nil {
		t.Fatalf("审计检索失败：%v", err)
	}
	found := false
	for _, ev := range evs.Items {
		if ev.Action == auditcontract.ActionCredentialAccess && ev.Result == auditcontract.ResultSuccess &&
			ev.Actor == mgw.Component && ev.TenantID == "platform" {
			found = true
		}
	}
	if !found {
		t.Fatalf("审计里必须有主体=C01、租户=platform 的凭据读取留痕，实得 %+v", evs.Items)
	}
}

// TestHumanSubjectDeniedEvenWithAdminRolesEndToEnd 判据 3：**人不因别的
// 角色顺带获得读凭据明文的资格**——operator / tenant_admin 只放行它们
// 各自的动作，read + vault:// 仍必须显式拒。人要管凭据走 C32 configure。
func TestHumanSubjectDeniedEvenWithAdminRolesEndToEnd(t *testing.T) {
	sys := newSystem(t)
	ctx := context.Background()
	storeVaultSecret(t, sys)
	// 给一个真人主体 operator 角色（通道派发够用的那种）。
	if err := sys.IAM.GrantRole(ctx, "op-1", "operator"); err != nil {
		t.Fatal(err)
	}

	_, err := sys.Vault.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref: "vault://llm/e2e", Caller: mgw.Component, Subject: "op-1", TenantID: "platform"})
	if err == nil {
		t.Fatal("operator 角色不含读凭据资格，必须仍被拒")
	}
	wantCode(t, err, "VLT-403-005")
}
