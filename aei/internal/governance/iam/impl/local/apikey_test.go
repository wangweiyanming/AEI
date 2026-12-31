// C26 的 API 密钥认证路径。
//
// 这条路径曾经是缺的：`IssueAPIKey` 把散列存下来，却没有任何入口能把它
// 换成主体——**签发出去用不了**。开放接口网关（C16）是第一个需要它的组件，
// 于是补齐并在这里钉住四条：能换出主体、错密钥一律拒、吊销后一律拒、
// 过期后一律拒。
package local

import (
	"context"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// iamCode 取错误码（不是平台错误就直接报错，避免静默通过）。
func iamCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望平台错误，实得 %v", err)
	}
	return string(e.Code)
}

func TestAPIKeyAuthenticatesIssuedSecret(t *testing.T) {
	ctx := context.Background()
	s := New(WithSigningKey([]byte("0123456789abcdef0123456789abcdef")))
	if err := s.CreateAccount(ctx, "svc", "P@ss-9", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{
		Subject: "svc", Scopes: []iam.Scope{iam.ScopeInvoke}, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("签发失败：%v", err)
	}

	sess, err := s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": key.Secret},
	})
	if err != nil {
		t.Fatalf("密钥应能换成会话：%v", err)
	}
	if sess.Subject != "svc" {
		t.Fatalf("主体：期望 svc，实得 %q", sess.Subject)
	}
	if sess.TenantID != "t1" {
		t.Fatalf("租户：期望 t1，实得 %q（网关的隔离判定要用它）", sess.TenantID)
	}
	if sess.Token == "" {
		t.Fatal("换出来的会话没有令牌")
	}
	if len(sess.Roles) == 0 || sess.Roles[0] != "viewer" {
		t.Fatalf("角色应随主体带出，实得 %v", sess.Roles)
	}

	// **密钥原文没有落库**：内部只留散列
	st := s.keys[key.KeyID]
	if st == nil {
		t.Fatal("密钥状态没落库")
	}
	if string(st.SecretHash) == key.Secret {
		t.Fatal("密钥原文被落库了")
	}
	if st.Subject != "svc" || st.TenantID != "t1" {
		t.Fatalf("签发时没把主体／租户固定在密钥上：%#v", st)
	}
}

func TestAPIKeyRejectsEveryBadCase(t *testing.T) {
	ctx := context.Background()
	s := New(WithSigningKey([]byte("0123456789abcdef0123456789abcdef")))
	if err := s.CreateAccount(ctx, "svc", "P@ss-9", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{
		Subject: "svc", Scopes: []iam.Scope{iam.ScopeInvoke}, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := string(iam.ErrBadCredential.Code)

	// 空密钥
	if got := iamCode(t, mustErr(s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{},
	}))); got != want {
		t.Fatalf("空密钥：期望 %s，实得 %s", want, got)
	}

	// 瞎编的密钥：与「不存在」同一码，不透露「这把存在但吊销了」
	if got := iamCode(t, mustErr(s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": "aei_sk_nope"},
	}))); got != want {
		t.Fatalf("错密钥：期望 %s，实得 %s", want, got)
	}

	// 吊销后：**同一把密钥立刻失效**——「签发与认账同一份账本」的意义就在这里
	if err := s.Revoke(ctx, key.KeyID); err != nil {
		t.Fatal(err)
	}
	if got := iamCode(t, mustErr(s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": key.Secret},
	}))); got != want {
		t.Fatalf("吊销后：期望 %s，实得 %s", want, got)
	}

	// 过期后：同样一律拒（不宽限）
	key2, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{
		Subject: "svc", Scopes: []iam.Scope{iam.ScopeRead}, TTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.keys[key2.KeyID].ExpiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if got := iamCode(t, mustErr(s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": key2.Secret},
	}))); got != want {
		t.Fatalf("过期后：期望 %s，实得 %s", want, got)
	}
}

// mustErr 把鉴权结果折成错误（成功时返回 nil 以便统一断言）。
func mustErr(_ iam.Session, err error) error { return err }
