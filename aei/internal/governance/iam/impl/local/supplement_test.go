package local

import (
	"context"
	"strings"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestIAMOptions 覆盖装配选项：WithRegistry 与 WithSigningKey 必须真正生效。
func TestIAMOptions(t *testing.T) {
	reg := metrics.NewMem()
	s := New(WithRegistry(reg), WithSigningKey([]byte("unit-test-signing-key")))
	if s.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	if string(s.signKey) != "unit-test-signing-key" {
		t.Fatal("WithSigningKey 未生效")
	}
	// 未注入签名密钥时随机生成——不得为空（否则令牌可被伪造）。
	if len(New().signKey) != 32 {
		t.Fatal("默认签名密钥应为 32 字节随机值")
	}
}

// TestIAMGrantRole 覆盖 GrantRole：重复授予不应产生重复角色项。
func TestIAMGrantRole(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.GrantRole(ctx, "u1", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := s.GrantRole(ctx, "u1", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := s.GrantRole(ctx, "u1", "operator"); err != nil {
		t.Fatal(err)
	}
	if got := s.roles["u1"]; len(got) != 2 || got[0] != "viewer" || got[1] != "operator" {
		t.Fatalf("角色清单异常：%#v", got)
	}
	// appendUnique 语义：已存在则原样返回。
	if got := appendUnique([]string{"a"}, "a"); len(got) != 1 {
		t.Fatalf("appendUnique 不应追加重复项：%#v", got)
	}
}

// TestIAMAuthorizeDenyPrecedence 覆盖授权判定的拒绝优先与必检项分支。
func TestIAMAuthorizeDenyPrecedence(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "admin", "pw", "t1", []string{"tenant_admin"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAccount(ctx, "ops", "pw", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	req := func(subject string, action iam.Action, resource string) iam.AuthorizeRequest {
		return iam.AuthorizeRequest{Subject: subject, Action: action, Resource: resource,
			Ctx: iam.AuthzCtx{TenantID: "t1"}}
	}

	// ① 缺必填项 → 拒绝。
	for _, r := range []iam.AuthorizeRequest{
		{Action: iam.ActionRead, Resource: "r", Ctx: iam.AuthzCtx{TenantID: "t1"}},
		{Subject: "ops", Resource: "r", Ctx: iam.AuthzCtx{TenantID: "t1"}},
		{Subject: "ops", Action: iam.ActionRead, Ctx: iam.AuthzCtx{TenantID: "t1"}},
	} {
		if d, err := s.Authorize(ctx, r); err == nil || d.Allowed {
			t.Fatal("缺必填项应拒绝")
		}
	}
	// ② 缺 tenant_id → 拒绝（隔离上下文必须透传）。
	if d, err := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "ops",
		Action: iam.ActionRead, Resource: "r"}); err == nil || d.Allowed {
		t.Fatal("缺 tenant_id 应拒绝")
	}
	// ③ deny 优先：即使拥有 operator，通道派发仍被硬编码过检项拒绝。
	if d, err := s.Authorize(ctx, req("ops", iam.ActionExecute, "device")); err == nil || d.Allowed {
		t.Fatal("通道派发属必检项，缺少显式授权应拒绝")
	}
	// ④ 默认拒绝：无角色主体执行普通读操作。
	if d, err := s.Authorize(ctx, req("ghost", iam.ActionRead, "doc://x")); err == nil || d.Allowed {
		t.Fatal("无角色应默认拒绝")
	}
	// ⑤ 显式 allow：operator 可读。
	d, err := s.Authorize(ctx, req("ops", iam.ActionRead, "doc://x"))
	if err != nil || !d.Allowed || d.PolicyID != "iam:operator" {
		t.Fatalf("operator 读操作应放行：%#v err=%v", d, err)
	}
	// ⑥ vault:// 前缀的读取属必检项，且 deny 优先于 allow。
	if d, err := s.Authorize(ctx, req("ops", iam.ActionRead, "vault://db/main")); err == nil || d.Allowed {
		t.Fatal("凭据读取应被硬编码过检项拒绝")
	}
	// ⑥b 专门声明的授权可以放行必检项：显式限定资源前缀或通道。
	s.policies = append(s.policies,
		Policy{ID: "iam:vault-read-ops", Roles: []string{"operator"},
			Actions: []iam.Action{iam.ActionRead}, ResourcePrefix: "vault://", Effect: "allow"},
		Policy{ID: "iam:dispatch-device", Roles: []string{"operator"},
			Actions: []iam.Action{iam.ActionExecute}, Channel: "device", Effect: "allow"},
	)
	d, err = s.Authorize(ctx, req("ops", iam.ActionRead, "vault://db/main"))
	if err != nil || !d.Allowed || d.PolicyID != "iam:vault-read-ops" {
		t.Fatalf("专门声明的凭据读取授权应放行：%#v err=%v", d, err)
	}
	d, err = s.Authorize(ctx, iam.AuthorizeRequest{Subject: "ops", Action: iam.ActionExecute,
		Resource: "device://p1", Ctx: iam.AuthzCtx{TenantID: "t1", Channel: "device"}})
	if err != nil || !d.Allowed || d.PolicyID != "iam:dispatch-device" {
		t.Fatalf("专门声明的通道派发授权应放行：%#v err=%v", d, err)
	}
	// 泛化授权不得放行必检项：还原策略集后 operator 的 vault 读取仍应被拒。
	s.policies = DefaultPolicies()
	if d, err := s.Authorize(ctx, req("ops", iam.ActionRead, "vault://db/main")); err == nil || d.Allowed {
		t.Fatal("泛化 allow 不得绕过必检项 deny 基线")
	}
	// 显式授权判据：不限动作 = 管理员级；限定动作则必须带资源前缀或通道。
	if !explicitForMustCheck(Policy{Effect: "allow"}, req("ops", iam.ActionExport, "doc://x")) {
		t.Fatal("不限动作的管理员级授权应算显式授权")
	}
	if explicitForMustCheck(Policy{Effect: "allow", Actions: []iam.Action{iam.ActionExport}},
		req("ops", iam.ActionExport, "doc://x")) {
		t.Fatal("不限资源与通道的泛化授权不应算显式授权")
	}

	// ⑦ isMustCheck：ActionRead 只在 vault:// 下算必检。
	if isMustCheck(iam.AuthorizeRequest{Action: iam.ActionRead, Resource: "doc://x"}) {
		t.Fatal("普通读不算必检项")
	}
	if !isMustCheck(iam.AuthorizeRequest{Action: iam.ActionRead, Resource: "vault://x"}) {
		t.Fatal("凭据读取应算必检项")
	}
	// ⑧ 通道限定策略：Channel 不一致时不匹配。
	p := Policy{ID: "p", Channel: "device", Actions: []iam.Action{iam.ActionExecute}, Effect: "allow"}
	if matchPolicy(p, iam.AuthorizeRequest{Action: iam.ActionExecute, Resource: "r",
		Ctx: iam.AuthzCtx{Channel: "human"}}, nil) {
		t.Fatal("通道不一致不应匹配")
	}
	if !matchPolicy(p, iam.AuthorizeRequest{Action: iam.ActionExecute, Resource: "r",
		Ctx: iam.AuthzCtx{Channel: "device"}}, nil) {
		t.Fatal("通道一致应匹配")
	}
}

// TestIAMVerifyTokenBranches 覆盖 verifyToken 的全部失败分支——判定失败一律拒绝。
func TestIAMVerifyTokenBranches(t *testing.T) {
	s := New(WithSigningKey([]byte("k")))
	good, err := s.mintToken("u1", "t1", time.Now().Add(time.Hour).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := s.verifyToken(good); !ok || st.Subject != "u1" || st.TenantID != "t1" {
		t.Fatalf("合法令牌应验证通过：%#v ok=%v", st, ok)
	}
	bad := []string{
		"no-dot",
		"!!!.sig",   // base64 非法
		good + ".x", // 结构段数不对
		strings.Split(good, ".")[0] + "." + strings.Repeat("a", 64), // 签名不符
		"eyJzdWIiOiJ1MSJ9." + strings.Split(good, ".")[1],           // 载荷不是合法 JSON
	}
	for i, tk := range bad {
		if _, ok := s.verifyToken(tk); ok {
			t.Fatalf("第 %d 个非法令牌不应通过验证：%s", i, tk)
		}
	}
	// 已过期的令牌：签名合法但 exp 已过。
	expired, err := s.mintToken("u1", "t1", time.Now().Add(-time.Hour).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.verifyToken(expired); ok {
		t.Fatal("过期令牌不应通过验证")
	}
}

// TestIAMCredentialEdges 覆盖口令散列的非法编码分支与认证方式的未接入分支。
func TestIAMCredentialEdges(t *testing.T) {
	ctx := context.Background()
	s := New()
	// 非法散列编码：一律判定失败，绝不因解析异常放行。
	for _, enc := range []string{"", "argon2id$a$b", "other$a$b$c$d$e",
		"argon2id$2$19456$1$!!!$!!!", "argon2id$2$19456$1$AAAA$!!!"} {
		if verifyPassword(enc, "pw") {
			t.Fatalf("非法散列不应通过校验：%q", enc)
		}
	}
	// Argon2id 往返。
	h, err := hashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	if !verifyPassword(h, "pw") || verifyPassword(h, "wrong") {
		t.Fatal("Argon2id 校验异常")
	}
	// 外部认证方式：SAML/LDAP 未接入、OIDC 未配置，都拒绝。
	for _, tp := range []iam.CredentialType{iam.CredSAML, iam.CredLDAP} {
		if _, err := s.Authenticate(ctx, iam.Credential{Type: tp}); err == nil {
			t.Fatalf("%s 未接入应报错", tp)
		}
	}
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC}); err == nil {
		t.Fatal("未配置的 OIDC 应报错")
	}
	// OIDC 已配置但 IdP 不可用：新认证失败（IAM-503-007），提示已有会话继续可用——契约降级第 1 条。
	ver, verr := oidc.New(oidc.Config{Issuer: "https://idp.example.com", ClientID: "aei",
		SubjectMap: map[string]string{"ext-1": "bob"}})
	if verr != nil {
		t.Fatal(verr)
	}
	s.oidcVer = ver
	s.IdPFailure = true
	_, err = s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC})
	if err == nil || !strings.Contains(err.Error(), "继续可用") {
		t.Fatalf("IdP 不可用应给出明确提示：%v", err)
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrIdPUnavailable.Code {
		t.Fatalf("IdP 不可用应报 IAM-503-007，实际 %v", err)
	}
	// 未知认证方式。
	if _, err := s.Authenticate(ctx, iam.Credential{Type: "weird"}); err == nil {
		t.Fatal("未知认证方式应报错")
	}
	// 本地认证缺字段。
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal}); err == nil {
		t.Fatal("缺用户名口令应报错")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrBadCredential.Code {
		t.Fatalf("应报 IAM-401-001，实际 %v", err)
	}
	// 创建账号的入参校验。
	if err := s.CreateAccount(ctx, "", "pw", "t1", nil); err == nil {
		t.Fatal("空用户名应报错")
	}
	// 停用后认证失败。
	if err := s.CreateAccount(ctx, "u2", "pw", "t1", nil); err != nil {
		t.Fatal(err)
	}
	s.Disable(ctx, "u2")
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal,
		Payload: map[string]string{"username": "u2", "password": "pw"}}); err == nil {
		t.Fatal("停用账号不应通过认证")
	}
	// 健康态：IdP 不可用为 degraded。
	if rep := s.Health(); rep.Status != "degraded" {
		t.Fatalf("IdP 不可用应为 degraded，实际 %s", rep.Status)
	}
}

// TestIAMAPIKeyAndRevoke 覆盖 API 密钥签发的入参校验与吊销路径。
func TestIAMAPIKeyAndRevoke(t *testing.T) {
	ctx := context.Background()
	s := New()
	if _, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Subject: "u1"}); err == nil {
		t.Fatal("缺 scopes 应报错")
	}
	if _, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Scopes: []iam.Scope{iam.ScopeRead}}); err == nil {
		t.Fatal("缺 subject 应报错")
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Subject: "u1",
		Scopes: []iam.Scope{iam.ScopeRead}, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key.Secret, "aei_sk_") {
		t.Fatalf("密钥格式异常：%s", key.Secret)
	}
	if err := s.Revoke(ctx, key.KeyID); err != nil {
		t.Fatal(err)
	}
	if !s.keys[key.KeyID].Revoked {
		t.Fatal("密钥应被标记吊销")
	}
	// 刷新不存在的令牌。
	if _, err := s.Refresh(ctx, "nope"); err == nil {
		t.Fatal("刷新不存在的令牌应报错")
	}
}
