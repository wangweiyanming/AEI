package boot

// OIDC 装配的端到端判据：
//
//   - 装配在位 = 链路在位（教训 1）：oidc.json 写进数据目录后，
//     boot.New 装配出的系统里站点登录真的能用 OIDC token 换会话；
//   - fail-closed：oidc.json 存在但非法 → boot.New 直接失败；
//     维护态例外（doctor 要能跑完，配置问题由 doctor 单独一行报）；
//   - 未配置是合法形态：没有 oidc.json 的系统照常本地口令登录。
//
// 桩是协议真实的（discovery + JWKS + 真私钥签 token）——「替身接过的
// 动作等于没测」（教训 3），这里连 C26 的验签一起打穿。

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
)

type oidcE2EIDP struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newOIDCE2EIDP(t *testing.T) *oidcE2EIDP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	st := &oidcE2EIDP{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": st.srv.URL, "jwks_uri": st.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func (st *oidcE2EIDP) token(sub string) string {
	b64 := base64.RawURLEncoding.EncodeToString
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	now := time.Now().Unix()
	payload, _ := json.Marshal(map[string]any{
		"iss": st.srv.URL, "sub": sub, "aud": "aei",
		"exp": now + 600, "nbf": now - 10, "iat": now, "preferred_username": sub,
	})
	signingInput := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, st.key, crypto.SHA256, digest[:])
	return signingInput + "." + b64(sig)
}

func writeOIDCConfig(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, OIDCConfigRel), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func oidcE2ERegister(t *testing.T, sys *System, username string) {
	t.Helper()
	if _, err := sys.UserPortal.Service.Register(context.Background(), usp.RegisterRequest{
		Username: username, Password: "portal-password-12", TenantID: "t-1",
		IdempotencyKey: "register-" + username,
	}); err != nil {
		t.Fatalf("建号失败：%v", err)
	}
}

func TestOIDCSiteLoginEndToEnd(t *testing.T) {
	st := newOIDCE2EIDP(t)
	dir := t.TempDir()
	writeOIDCConfig(t, dir, fmt.Sprintf(`{
		"issuer": %q,
		"client_id": "aei",
		"subject_map": {"ext-alice": "alice"}
	}`, st.srv.URL))

	sys, err := New(Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("合法 OIDC 配置不应阻断装配：%v", err)
	}
	defer sys.Close()

	// 本地账号先行：映射指向的账号必须已存在（预配，不自动建号）。
	oidcE2ERegister(t, sys, "alice")
	// 站点登录：OIDC token 换会话，主体落在本地账号上。
	sess, err := sys.UserPortal.Service.Login(context.Background(), usp.LoginRequest{OIDCToken: st.token("ext-alice")})
	if err != nil {
		t.Fatalf("OIDC 站点登录应成功：%v", err)
	}
	if sess.Subject != "alice" {
		t.Fatalf("会话主体应为映射的本地账号 alice，实际 %q", sess.Subject)
	}
	// 拒绝路径：未映射的 sub → 站点口径 USP-401-009（凭据无效）。
	_, err = sys.UserPortal.Service.Login(context.Background(), usp.LoginRequest{OIDCToken: st.token("ext-nobody")})
	if err == nil || !strings.Contains(err.Error(), "USP-401-009") {
		t.Fatalf("未映射的 sub 应按凭据无效拒绝，实际 %v", err)
	}
	// 篡改的 token → 同一口径拒绝。
	tok := st.token("ext-alice")
	if _, err := sys.UserPortal.Service.Login(context.Background(),
		usp.LoginRequest{OIDCToken: tok[:len(tok)-4] + "AAAA"}); err == nil {
		t.Fatal("被篡改的签名应拒绝")
	}
}

func TestOIDCBadConfigBlocksBoot(t *testing.T) {
	cases := map[string]string{
		"不是 JSON":      `{"issuer":`,
		"issuer 末尾斜杠":  `{"issuer":"https://idp.example.com/","client_id":"aei","subject_map":{"a":"b"}}`,
		"client_id 为空": `{"issuer":"https://idp.example.com","client_id":"","subject_map":{"a":"b"}}`,
		"映射为空":         `{"issuer":"https://idp.example.com","client_id":"aei","subject_map":{}}`,
		"映射含空键":        `{"issuer":"https://idp.example.com","client_id":"aei","subject_map":{"":"bob"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeOIDCConfig(t, dir, body)
			if sys, err := New(Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
				sys.Close()
				t.Fatalf("oidc.json 存在但非法必须装配失败（fail-closed）：%s", body)
			}
		})
	}
	// 维护态例外：doctor 要能在配坏的现场跑完。
	dir := t.TempDir()
	writeOIDCConfig(t, dir, `{"issuer":`)
	sys, err := New(Config{DataDir: dir, SQLitePath: ":memory:", Maintenance: true})
	if err != nil {
		t.Fatalf("维护态不应因 OIDC 配置失败：%v", err)
	}
	defer sys.Close()
}

func TestOIDCAbsentConfigKeepsLocalLogin(t *testing.T) {
	// 没有 oidc.json：本地口令登录照常——「未配置」不是错误。
	dir := t.TempDir()
	sys, err := New(Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer sys.Close()
	oidcE2ERegister(t, sys, "alice")
	sess, err := sys.UserPortal.Service.Login(context.Background(),
		usp.LoginRequest{Username: "alice", Password: "portal-password-12", TenantID: "t-1"})
	if err != nil || sess.Subject != "alice" {
		t.Fatalf("未配置 OIDC 时本地登录应照常：%+v err=%v", sess, err)
	}
	// 此形态下 OIDC token 一律拒绝（C26 报未配置，站点翻成凭据无效）。
	_, err = sys.UserPortal.Service.Login(context.Background(), usp.LoginRequest{OIDCToken: "whatever"})
	if err == nil || !strings.Contains(err.Error(), "USP-401-009") {
		t.Fatalf("未配置时 OIDC 登录应按凭据无效拒绝，实际 %v", err)
	}
}
