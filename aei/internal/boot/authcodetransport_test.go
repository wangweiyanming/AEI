package boot

// 授权码流「装配 → 传输层」错误映射与装配 fail-closed 判据。
//
// 反证锚点：
//   - 把 authCodeStatus 的 ErrAuthToken 分支并进 default ⇒ 验签失败判据红
//   - 把 ErrAuthExchange 并进 503 ⇒ IdP 故障判据红（又吞成同一个 503）
//   - 摘掉 loadAuthCodeFlow 的 AuthCodeEnabled 判定 ⇒ 未开启判据红
//   - 摘掉 LoadConfig 的 err 上抛 ⇒ 半截配置判据红（配了不生效）

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// ---------- 替身 ----------

// authVerifierStub 只实现 TokenVerifier：错误分类的真源是 oidc 的哨兵，
// 传输层判据不需要真 JWKS，但**必须真走一次 Verify**（不是替身恒真）。
type authVerifierStub struct {
	claims oidc.Claims
	err    error
}

func (v *authVerifierStub) Verify(context.Context, string) (oidc.Claims, error) {
	return v.claims, v.err
}

type authTokenServer struct {
	srv    *httptest.Server
	token  string
	status int
}

func newAuthTokenServer(t *testing.T) *authTokenServer {
	t.Helper()
	a := &authTokenServer{token: "tok-1", status: http.StatusOK}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if a.status/100 != 2 {
			w.WriteHeader(a.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporarily_unavailable"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": a.token, "token_type": "Bearer"})
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *authTokenServer) tokenURL() string { return a.srv.URL + "/token" }

func newAuthHTTP(t *testing.T, idp *authTokenServer, ver oidc.TokenVerifier) *AuthCodeHTTP {
	t.Helper()
	cfg := oidc.Config{
		Issuer:          "https://idp.example",
		ClientID:        "aei",
		SubjectMap:      map[string]string{"ext-1": "bob"},
		AuthCodeEnabled: true,
		AuthURL:         "https://idp.example/authorize",
		TokenURL:        idp.tokenURL(),
		RedirectURI:     "https://aei.example/oauth2/callback",
	}
	flow, err := oidc.NewAuthCodeFlow(cfg, ver, oidc.NewMemoryAuthRequestStore())
	if err != nil {
		t.Fatalf("构造授权码流：%v", err)
	}
	return NewAuthCodeHTTP(flow)
}

func authAuthorize(t *testing.T, h *AuthCodeHTTP) (state, nonce string) {
	t.Helper()
	target, status, why := h.Authorize(context.Background(), "")
	if status != 0 {
		t.Fatalf("authorize 应成功，实得 status=%d why=%q", status, why)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatalf("跳转 URL 不可解析：%v", err)
	}
	return u.Query().Get("state"), u.Query().Get("nonce")
}

// ---------- 判据 ----------

// TestAuthCodeHTTPHappyPath 完整链路在传输层投影上是 status=0，
// 且换回的是验过的 ID Token 原值。
func TestAuthCodeHTTPHappyPath(t *testing.T) {
	idp := newAuthTokenServer(t)
	ver := &authVerifierStub{}
	h := newAuthHTTP(t, idp, ver)
	state, nonce := authAuthorize(t, h)
	ver.claims = oidc.Claims{Nonce: nonce}
	got, status, why := h.Exchange(context.Background(), "code-1", state)
	if status != 0 {
		t.Fatalf("兑换应成功，实得 status=%d why=%q", status, why)
	}
	if got != "tok-1" {
		t.Errorf("应原样返回验过的 ID Token，实得 %q", got)
	}
}

// TestAuthCodeHTTPRedirectRejectedIs400 白名单拒绝是客户端错误 400，
// 不是 302 也不是「IdP 说不上话」的 502。
func TestAuthCodeHTTPRedirectRejectedIs400(t *testing.T) {
	idp := newAuthTokenServer(t)
	h := newAuthHTTP(t, idp, &authVerifierStub{})
	_, status, why := h.Authorize(context.Background(), "https://evil.example/oauth2/callback")
	if status != http.StatusBadRequest || why != "回调地址不在白名单" {
		t.Fatalf("白名单拒绝应 400，实得 status=%d why=%q", status, why)
	}
}

// TestAuthCodeHTTPEmptyCodeAndReplayAre400 空 code 与 state 重放都归
// 「登录请求无效」，且不混进 IdP 故障那一类。
func TestAuthCodeHTTPEmptyCodeAndReplayAre400(t *testing.T) {
	idp := newAuthTokenServer(t)
	ver := &authVerifierStub{}
	h := newAuthHTTP(t, idp, ver)
	state, nonce := authAuthorize(t, h)
	if _, status, _ := h.Exchange(context.Background(), "", state); status != http.StatusBadRequest {
		t.Errorf("空 code 应 400，实得 %d", status)
	}
	ver.claims = oidc.Claims{Nonce: nonce}
	if _, status, _ := h.Exchange(context.Background(), "code-1", state); status != 0 {
		t.Fatalf("首次兑换应成功，实得 %d", status)
	}
	if _, status, why := h.Exchange(context.Background(), "code-1", state); status != http.StatusBadRequest || why != "登录请求无效或已过期" {
		t.Errorf("state 重放应 400，实得 status=%d why=%q", status, why)
	}
}

// TestAuthCodeHTTPNonceMismatchIs400 换回的 token 绑的是别的登录会话，
// 必须拒，且这条不能与验签失败混成 401。
func TestAuthCodeHTTPNonceMismatchIs400(t *testing.T) {
	idp := newAuthTokenServer(t)
	h := newAuthHTTP(t, idp, &authVerifierStub{claims: oidc.Claims{Nonce: "another-login"}})
	state, _ := authAuthorize(t, h)
	if _, status, why := h.Exchange(context.Background(), "code-1", state); status != http.StatusBadRequest || why != "身份令牌与本次登录不匹配" {
		t.Fatalf("nonce 不符应 400，实得 status=%d why=%q", status, why)
	}
}

// TestAuthCodeHTTPBadSignatureIs401 「从 IdP 换回来的」不等于可信：
// 验签不过单独归 401，不吞成 400 也不吞成 502。
func TestAuthCodeHTTPBadSignatureIs401(t *testing.T) {
	idp := newAuthTokenServer(t)
	h := newAuthHTTP(t, idp, &authVerifierStub{err: errors.New("signature mismatch")})
	state, _ := authAuthorize(t, h)
	if _, status, why := h.Exchange(context.Background(), "code-1", state); status != http.StatusUnauthorized || why != "身份令牌未通过验证" {
		t.Fatalf("验签不过应 401，实得 status=%d why=%q", status, why)
	}
}

// TestAuthCodeHTTPIdpDownIs502 token_endpoint 说不上话是 IdP 那台机器
// 的事，归 502；别把下游拒绝吞成 503（教训 2）。
func TestAuthCodeHTTPIdpDownIs502(t *testing.T) {
	idp := newAuthTokenServer(t)
	idp.status = http.StatusServiceUnavailable
	h := newAuthHTTP(t, idp, &authVerifierStub{})
	state, _ := authAuthorize(t, h)
	if _, status, why := h.Exchange(context.Background(), "code-1", state); status != http.StatusBadGateway || why != "身份提供方暂不可用" {
		t.Fatalf("token_endpoint 503 应映射 502，实得 status=%d why=%q", status, why)
	}
}

// TestAuthCodeHTTPConfigAndUnknownErrors 配置没配齐是本机运维的事（503），
// 未分类内部故障如实 500，不冒充 IdP 故障也不冒充客户端错误。
func TestAuthCodeHTTPConfigAndUnknownErrors(t *testing.T) {
	if got := authCodeStatus(oidc.ErrAuthBadConfig); got != http.StatusServiceUnavailable {
		t.Errorf("配置不完整应 503，实得 %d", got)
	}
	if got := authCodeWhy(oidc.ErrAuthBadConfig); got != "OIDC 授权码登录未正确配置" {
		t.Errorf("配置不完整的文案，实得 %q", got)
	}
	if got := authCodeStatus(errors.New("random source exhausted")); got != http.StatusInternalServerError {
		t.Errorf("未分类内部故障应 500，实得 %d", got)
	}
	nilFlow := &AuthCodeHTTP{}
	if _, status, _ := nilFlow.Authorize(context.Background(), ""); status != http.StatusNotFound {
		t.Errorf("流未装配应 404，实得 %d", status)
	}
}

// TestLoadAuthCodeFlowFailClosed 没开就不装配、开了配不齐就当场红。
func TestLoadAuthCodeFlowFailClosed(t *testing.T) {
	dir := t.TempDir()
	// 文件不存在：合法形态，不装配。
	flow, err := loadAuthCodeFlow(dir, nil, StorageFacts{}, nil)
	if err != nil || flow != nil {
		t.Fatalf("未配置应回 (nil, nil)，实得 flow=%v err=%v", flow, err)
	}
	write := func(body string) {
		t.Helper()
		p := OIDCConfigPath(dir)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := `"issuer":"https://idp.example","client_id":"aei","subject_map":{"ext-1":"bob"}`
	// 显式关闭：仍是合法形态，不给入口。
	write(`{` + base + `,"auth_code_enabled":false}`)
	flow, err = loadAuthCodeFlow(dir, nil, StorageFacts{}, nil)
	if err != nil || flow != nil {
		t.Fatalf("显式关闭应回 (nil, nil)，实得 flow=%v err=%v", flow, err)
	}
	// 半截配置：开了却缺端点，装配线当场红，不等浏览器跳出去。
	write(`{` + base + `,"auth_code_enabled":true,"auth_url":"https://idp.example/authorize","redirect_uri":"https://aei.example/oauth2/callback"}`)
	if _, err := loadAuthCodeFlow(dir, nil, StorageFacts{}, nil); err == nil {
		t.Fatal("开启却缺 token_url 必须装配失败")
	}
	// 配齐但验证器没装配：同样当场红。
	write(`{` + base + `,"auth_code_enabled":true,"auth_url":"https://idp.example/authorize","token_url":"https://idp.example/token","redirect_uri":"https://aei.example/oauth2/callback"}`)
	if _, err := loadAuthCodeFlow(dir, nil, StorageFacts{}, nil); err == nil {
		t.Fatal("验证器缺失必须装配失败")
	}
}

// TestLoadAuthCodeFlowUsesRdbmsStoreInFileDB 装配层必须把 0026 的 rdbms
// 台账接进流：authorize 写下的 state 要能在**另一个连接**上被消费。
// 反证：拆掉 wireAuthCodeStore 的落库分支（改回内存实现）⇒ 库里 0 行、
// 另一连接消费失败，本用例红。
func TestLoadAuthCodeFlowUsesRdbmsStoreInFileDB(t *testing.T) {
	dir, dbPath := authCodeDB(t)
	p := OIDCConfigPath(dir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"issuer":"https://idp.example","client_id":"aei","subject_map":{"ext-1":"bob"},` +
		`"auth_code_enabled":true,"auth_url":"https://idp.example/authorize",` +
		`"token_url":"https://idp.example/token","redirect_uri":"https://aei.example/oauth2/callback"}`
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开库：%v", err)
	}
	defer st.Close()
	facts := StorageFacts{RDBMS: "sqlite", RDBMSHint: dbPath}
	flow, err := loadAuthCodeFlow(dir, &authVerifierStub{}, facts, st)
	if err != nil {
		t.Fatalf("装配授权码流：%v", err)
	}
	if flow == nil {
		t.Fatal("配置已开启，流必须被装配")
	}
	target, err := flow.Authorize(context.Background(), "")
	if err != nil {
		t.Fatalf("authorize：%v", err)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("authorize URL 必须带 state")
	}
	if got := authCodeCount(t, dbPath, PlatformTenant); got != 1 {
		t.Fatalf("authorize 必须把 state 写进 0026 台账，实得 %d 行", got)
	}
	other := authCodeStoreAt(t, dbPath)
	if _, ok, err := other.Consume(context.Background(), state, time.Now().Unix()); err != nil || !ok {
		t.Fatalf("另一连接必须能消费这枚 state（跨进程前提），实得 ok=%v err=%v", ok, err)
	}
}
