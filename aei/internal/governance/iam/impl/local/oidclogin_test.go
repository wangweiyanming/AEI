package local

// C26 OIDC 接线判据：这里不重验验签器的判据
// （impl/oidc 的套件管那一段），只钉**接线**——
//
//   - ID Token 过 Verify 后按 SubjectMap 落到本地账号、签发**该账号**的会话
//     （主体/租户/角色取自本地账号，绝不信 token 里的任何声明）；
//   - 映射缺失 / 账号不存在 → IAM-401-006；
//   - 映射指向的账号已停用 → IAM-409-003（与口令登录同一口径）；
//   - 签发的会话走 ValidateSession / Authorize 与口令登录完全同构。

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

type localIDP struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newLocalIDP(t *testing.T) *localIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	st := &localIDP{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": st.srv.URL, "jwks_uri": st.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k1", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func (st *localIDP) token(sub string) string {
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	now := time.Now().Unix()
	payload, _ := json.Marshal(map[string]any{
		"iss": st.srv.URL, "sub": sub, "aud": "aei",
		"exp": now + 600, "nbf": now - 10, "iat": now,
	})
	signingInput := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, st.key, crypto.SHA256, digest[:])
	return signingInput + "." + b64(sig)
}

func newOIDCService(t *testing.T) (*Service, *localIDP) {
	t.Helper()
	st := newLocalIDP(t)
	ver, err := oidc.New(oidc.Config{Issuer: st.srv.URL, ClientID: "aei",
		SubjectMap: map[string]string{"ext-alice": "alice", "ext-ghost": "nosuch", "ext-dis": "disabled"}})
	if err != nil {
		t.Fatal(err)
	}
	return New(WithOIDC(ver)), st
}

func TestAuthOIDCFullFlowMintsLocalAccountSession(t *testing.T) {
	ctx := context.Background()
	s, st := newOIDCService(t)
	if err := s.CreateAccount(ctx, "alice", "P@ss-9", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC,
		Payload: map[string]string{"id_token": st.token("ext-alice")}})
	if err != nil {
		t.Fatalf("映射内的合法 token 应换得会话：%v", err)
	}
	// 主体/租户/角色必须取自**本地账号**，不是 token 声明——
	// token 说自己是谁不重要，映射与本地账号说他是谁才算数。
	if sess.Subject != "alice" || sess.TenantID != "t1" || len(sess.Roles) != 1 || sess.Roles[0] != "operator" {
		t.Fatalf("会话应落在本地账号 alice 上：%+v", sess)
	}
	// 会话与口令登录完全同构：ValidateSession 与 Authorize 都认。
	got, err := s.ValidateSession(ctx, sess.Token)
	if err != nil || got.Subject != "alice" {
		t.Fatalf("OIDC 签发的会话应可校验：%+v err=%v", got, err)
	}
	d, err := s.Authorize(ctx, iam.AuthorizeRequest{Subject: "alice", Action: iam.ActionRead,
		Resource: "doc://x", Ctx: iam.AuthzCtx{TenantID: "t1"}})
	if err != nil || !d.Allowed {
		t.Fatalf("OIDC 会话的授权面应与口令登录同构：%+v err=%v", d, err)
	}
}

func TestAuthOIDCRejectionPaths(t *testing.T) {
	ctx := context.Background()
	s, st := newOIDCService(t)
	if err := s.CreateAccount(ctx, "alice", "P@ss-9", "t1", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAccount(ctx, "disabled", "P@ss-9", "t1", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Disable(ctx, "disabled"); err != nil {
		t.Fatal(err)
	}

	// sub 不在映射里：没人批过这个外部身份 → IAM-401-006。
	_, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC,
		Payload: map[string]string{"id_token": st.token("ext-nobody")}})
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("未映射的 sub 应报 IAM-401-006，实际 %v", err)
	}
	// 映射指向不存在的账号 → IAM-401-006。
	_, err = s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC,
		Payload: map[string]string{"id_token": st.token("ext-ghost")}})
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("映射指向的账号不存在应报 IAM-401-006，实际 %v", err)
	}
	// 映射指向已停用账号 → IAM-409-003（与口令登录同一口径）。
	_, err = s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC,
		Payload: map[string]string{"id_token": st.token("ext-dis")}})
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrDisabled.Code {
		t.Fatalf("映射指向已停用账号应报 IAM-409-003，实际 %v", err)
	}
	// 缺 id_token → IAM-401-006。
	_, err = s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC, Payload: map[string]string{}})
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("缺 id_token 应报 IAM-401-006，实际 %v", err)
	}
	// 签名不对（另一把钥匙签的）→ 验签层拒绝，接线层透传。
	foreignKey, kerr := rsa.GenerateKey(rand.Reader, 2048)
	if kerr != nil {
		t.Fatal(kerr)
	}
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	now := time.Now().Unix()
	payload, _ := json.Marshal(map[string]any{
		"iss": st.srv.URL, "sub": "ext-alice", "aud": "aei", "exp": now + 600})
	b64 := base64.RawURLEncoding.EncodeToString
	signingInput := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, foreignKey, crypto.SHA256, digest[:])
	_, err = s.Authenticate(ctx, iam.Credential{Type: iam.CredOIDC,
		Payload: map[string]string{"id_token": signingInput + "." + b64(sig)}})
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("外钥匙签名应报 IAM-401-006，实际 %v", err)
	}
}

func TestWithOIDCOptionWiring(t *testing.T) {
	// 选项真的落到字段上——「装配在位 ≠ 链路在位」由上面两条全流程管，
	// 这里只防最廉价的失配：Option 收了参数却没接进 Service。
	st := newLocalIDP(t)
	ver, err := oidc.New(oidc.Config{Issuer: st.srv.URL, ClientID: "aei",
		SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	if New(WithOIDC(ver)).oidcVer != ver {
		t.Fatal("WithOIDC 未注入验证器")
	}
	if New().oidcVer != nil {
		t.Fatal("未注入时验证器应为 nil（未配置）")
	}
}
