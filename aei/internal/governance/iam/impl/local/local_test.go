package local

import (
	"context"
	"strings"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func TestIAMAuthorizeAllowPath(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "root", "P@ss-1", "t1", []string{"tenant_admin"}); err != nil {
		t.Fatal(err)
	}
	// 管理员有 allow 策略，非必检操作应放行。
	d, err := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "root", Action: iam.ActionWrite,
		Resource: "doc://x", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("管理员写操作应放行：%#v err=%v", d, err)
	}
	// 凭据读取（vault://）属必检项，管理员有策略放行。
	d, err = s.Authorize(ctx, iam.AuthorizeRequest{Subject: "root", Action: iam.ActionRead,
		Resource: "vault://db/main", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("管理员读取凭据应放行：%#v err=%v", d, err)
	}
	// 缺 resource 的授权请求 → 拒绝。
	if d, _ := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "root", Action: iam.ActionRead,
		Ctx: iam.AuthzCtx{TenantID: "t1"}}); d.Allowed {
		t.Fatal("缺 resource 应拒绝")
	}
	// 通道属性不匹配 → 不匹配该策略。
	if err := s.CreateAccount(ctx, "op", "P@ss-2", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	d, _ = s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionExecute,
		Resource: "device://p1", Ctx: iam.AuthzCtx{TenantID: "t1", Channel: "device"}})
	if d.Allowed {
		t.Fatal("通道派发属必检项，operator 无显式授权应拒绝")
	}
}

func TestIAMTokenAndKeys(t *testing.T) {
	ctx := context.Background()
	s := New(WithSigningKey([]byte("0123456789abcdef0123456789abcdef")))
	if err := s.CreateAccount(ctx, "u", "P@ss-3", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal,
		Payload: map[string]string{"username": "u", "password": "P@ss-3"}})
	if err != nil {
		t.Fatalf("认证失败：%v", err)
	}
	// 令牌可被验签还原。
	st, ok := s.verifyToken(sess.Token)
	if !ok || st.Subject != "u" || st.TenantID != "t1" {
		t.Fatalf("令牌校验失败：%#v ok=%v", st, ok)
	}
	if _, ok := s.verifyToken("garbage"); ok {
		t.Fatal("非法令牌不应通过")
	}
	if _, ok := s.verifyToken(sess.Token + "x"); ok {
		t.Fatal("被篡改的令牌不应通过")
	}
	// 缺用户名/口令 → 拒绝。
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal, Payload: map[string]string{}}); err == nil {
		t.Fatal("缺凭证应拒绝")
	}
	// 未知认证方式 → 拒绝。
	if _, err := s.Authenticate(ctx, iam.Credential{Type: "kerberos"}); err == nil {
		t.Fatal("未知认证方式应拒绝")
	}
	// SAML/LDAP 未接入给出明确提示；OIDC 未配置同样拒绝。
	for _, tp := range []iam.CredentialType{iam.CredSAML, iam.CredLDAP} {
		if _, err := s.Authenticate(ctx, iam.Credential{Type: tp}); err == nil ||
			!strings.Contains(err.Error(), "尚未接入") {
			t.Fatalf("%s 应给出未接入提示，实际 %v", tp, err)
		}
	}
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC}); err == nil ||
		!strings.Contains(err.Error(), "OIDC 未配置") {
		t.Fatalf("未配置的 OIDC 应拒绝并说明原因，实际 %v", err)
	} else if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("未配置的 OIDC 应报 IAM-401-006，实际 %v", err)
	}
	// API 密钥缺参数 → 拒绝。
	if _, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{}); err == nil {
		t.Fatal("缺 subject 或 scopes 应拒绝")
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Subject: "u",
		Scopes: []iam.Scope{iam.ScopeInvoke}, TTL: time.Hour})
	if err != nil || !strings.HasPrefix(key.Secret, "aei_sk_") {
		t.Fatalf("签发失败：%#v err=%v", key, err)
	}
	if err := s.Revoke(ctx, key.KeyID); err != nil {
		t.Fatalf("吊销失败：%v", err)
	}
	// 停用后不可认证。
	s.Disable(ctx, "u")
	if _, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal,
		Payload: map[string]string{"username": "u", "password": "P@ss-3"}}); err == nil {
		t.Fatal("停用主体应报 IAM-409-003")
	} else if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrDisabled.Code {
		t.Fatalf("错误码应为 IAM-409-003，实际 %v", err)
	}
}

func TestIAMHealthAndHelpers(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "", "x", "t1", nil); err == nil {
		t.Fatal("空用户名/口令/租户应拒绝")
	}
	rep := s.Health()
	if rep.Component != "C26" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	s.IdPFailure = true
	rep = s.Health()
	if rep.Status != "degraded" || !strings.Contains(rep.Reason, "身份提供方不可用") {
		t.Fatalf("IdP 不可用应为 degraded 并说明原因：%#v", rep)
	}
	s.IdPFailure = false
	// Argon2id 散列与校验。
	h, err := hashPassword("P@ss-4")
	if err != nil || !strings.HasPrefix(h, "argon2id$") {
		t.Fatalf("散列格式错误：%s err=%v", h, err)
	}
	if !verifyPassword(h, "P@ss-4") {
		t.Fatal("正确口令应通过校验")
	}
	if verifyPassword(h, "wrong") || verifyPassword("bogus", "x") {
		t.Fatal("错误口令或非法散列不应通过")
	}
	if atoi("123") != 123 || atoi("1a") != 0 || itoa(9) != "9" || itoa(0) != "0" {
		t.Fatal("数值转换异常")
	}
	if ErrNoSigningKey == nil {
		t.Fatal("ErrNoSigningKey 应存在")
	}
	// 重复角色不重复追加。
	if got := appendUnique([]string{"a"}, "a"); len(got) != 1 {
		t.Fatalf("appendUnique 异常：%#v", got)
	}
	// 策略匹配：资源前缀不匹配即不命中。
	p := Policy{ID: "p", ResourcePrefix: "vault://", Actions: []iam.Action{iam.ActionRead}}
	if matchPolicy(p, iam.AuthorizeRequest{Resource: "doc://x"}, nil) {
		t.Fatal("资源前缀不匹配不应命中")
	}
	if matchPolicy(Policy{Channel: "device"}, iam.AuthorizeRequest{}, nil) {
		t.Fatal("通道不匹配不应命中")
	}
	if !containsAction([]iam.Action{iam.ActionRead}, iam.ActionRead) {
		t.Fatal("containsAction 异常")
	}
	// 必检项判定：read 只在 vault:// 上算必检。
	if isMustCheck(iam.AuthorizeRequest{Action: iam.ActionRead, Resource: "doc://x"}) {
		t.Fatal("普通读取不算必检")
	}
	if !isMustCheck(iam.AuthorizeRequest{Action: iam.ActionExport}) {
		t.Fatal("导出算必检")
	}
}

// TestOperatorExpertiseConfigureBaseline 钉住策略基线：
// operator 对 expertise: 前缀的 configure 是**显式授权**（过必检），
// 其余 configure 与 viewer 的 expertise: 判定不变。
//
// 这条策略的存在理由：萃取确认（C09，expertise:<domain>）与技能包编辑
// （C13，expertise:<domain/name>）都是 configure 必检项，而站点注册的
// 唯一角色是 operator——没有它，经验链对目标用户就是断的。
// 它必须同时满足两件事：放行的只有 expertise: 前缀，其余 configure 仍拒绝。
func TestOperatorExpertiseConfigureBaseline(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "op", "P@ss-4", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAccount(ctx, "vw", "P@ss-5", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	// operator 可确认本领域经验条目（C09 的确认权判定形状）。
	d, err := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionConfigure,
		Resource: "expertise:maintenance", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("operator 确认 expertise: 条目应放行：%#v err=%v", d, err)
	}
	if d.PolicyID != "iam:operator-expertise" {
		t.Fatalf("命中策略 = %q，期望 iam:operator-expertise（显式授权要可点名）", d.PolicyID)
	}
	// operator 可编辑技能包（C13 的判定形状，资源带包引用）。
	d, err = s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionConfigure,
		Resource: "expertise:maintenance/experience", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("operator 编辑 expertise: 包应放行：%#v err=%v", d, err)
	}
	// 其余 configure 仍是必检拒绝——前缀之外一寸都不多放。
	if d, _ := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionConfigure,
		Resource: "config:audit_level", Ctx: iam.AuthzCtx{TenantID: "t1"}}); d.Allowed {
		t.Fatal("operator 对 expertise: 之外的 configure 必须仍被拒绝")
	}
	// viewer 对 expertise: 也不得放行——这条基线只授 operator。
	if d, _ := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "vw", Action: iam.ActionConfigure,
		Resource: "expertise:maintenance", Ctx: iam.AuthzCtx{TenantID: "t1"}}); d.Allowed {
		t.Fatal("viewer 对 expertise: 的 configure 必须拒绝")
	}
}

// operator 的 agent: 生命周期操作基线：放行 agent: 前缀的
// configure（C31 Transit / UseVersion 都用这个资源形状），前缀之外
// 一寸不多放；viewer 不沾。归属不在这里判——「只能动自己的」由
// C31 的存在性与归属判定把守（与本策略各答各的问题）。
func TestOperatorAgentConfigureBaseline(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "op", "P@ss-4", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAccount(ctx, "vw", "P@ss-5", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	// operator 可启停自己的 Agent（C31 Transit 的判定形状）。
	d, err := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionConfigure,
		Resource: "agent:ag-1", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("operator 启停 agent: 应放行：%#v err=%v", d, err)
	}
	if d.PolicyID != "iam:operator-agent" {
		t.Fatalf("命中策略 = %q，期望 iam:operator-agent（显式授权要可点名）", d.PolicyID)
	}
	// agent: 之外的 configure 仍是必检拒绝。
	if d, _ := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "op", Action: iam.ActionConfigure,
		Resource: "config:audit_level", Ctx: iam.AuthzCtx{TenantID: "t1"}}); d.Allowed {
		t.Fatal("operator 对 agent: 之外的 configure 必须仍被拒绝")
	}
	// viewer 对 agent: 也不得放行——这条基线只授 operator。
	if d, _ := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "vw", Action: iam.ActionConfigure,
		Resource: "agent:ag-1", Ctx: iam.AuthzCtx{TenantID: "t1"}}); d.Allowed {
		t.Fatal("viewer 对 agent: 的 configure 必须拒绝")
	}
}
