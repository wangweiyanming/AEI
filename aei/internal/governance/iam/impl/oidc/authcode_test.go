package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 授权码流的假 IdP ----------

// authStub 在 idpStub（真 RSA 密钥 + JWKS/discovery）之上补一个
// /token 端点：它按真实客户端协议记录 code_verifier / redirect_uri，
// 并返回测试指定的 id_token（由 idpStub 用真私钥签，带 nonce）。
type authStub struct {
	st       *idpStub
	tokenSrv *httptest.Server
	mu       sync.Mutex
	idToken  string
	form     url.Values
	calls    int
}

func newAuthStub(t *testing.T) *authStub {
	t.Helper()
	a := &authStub{st: newIDP(t)}
	a.tokenSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.mu.Lock()
		a.form = r.Form
		a.calls++
		tok := a.idToken
		a.mu.Unlock()
		if tok == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": tok, "token_type": "Bearer"})
	}))
	t.Cleanup(a.tokenSrv.Close)
	return a
}

func (a *authStub) setToken(tok string) {
	a.mu.Lock()
	a.idToken = tok
	a.mu.Unlock()
}

func (a *authStub) config() Config {
	return Config{
		Issuer:          a.st.srv.URL,
		ClientID:        "aei",
		SubjectMap:      map[string]string{"ext-1": "bob"},
		AuthCodeEnabled: true,
		AuthURL:         a.st.srv.URL + "/authorize",
		TokenURL:        a.tokenSrv.URL + "/token",
		RedirectURI:     "https://aei.example/oauth2/callback",
	}
}

// signedToken 按给定 nonce 签一枚真 ID Token。
func (a *authStub) signedToken(nonce string) string {
	claims := a.st.goodClaims()
	if nonce != "" {
		claims["nonce"] = nonce
	}
	return a.st.sign("rsa-1", "RS256", claims)
}

// ---------- 判据 ----------

// TestAuthCodePKCES256AndRedirectWhitelist authorize 的 URL 必须是
// S256 挑战、state/nonce 齐备，且 redirect_uri 逐字严格匹配白名单。
func TestAuthCodePKCES256AndRedirectWhitelist(t *testing.T) {
	a := newAuthStub(t)
	cfg := a.config()
	ver := a.st.verifier(t)
	store := NewMemoryAuthRequestStore()
	flow, err := NewAuthCodeFlow(cfg, ver, store)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	u, err := flow.Authorize(context.Background(), "")
	if err != nil {
		t.Fatalf("authorize 失败：%v", err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	for _, k := range []string{"state", "nonce", "code_challenge", "redirect_uri", "client_id", "scope"} {
		if q.Get(k) == "" {
			t.Errorf("authorize URL 缺 %s：%s", k, u)
		}
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		t.Errorf("PKCE 方法必须是 S256，实得 %q", got)
	}
	if got := q.Get("response_type"); got != "code" {
		t.Errorf("response_type 必须是 code，实得 %q", got)
	}
	if got := q.Get("redirect_uri"); got != cfg.RedirectURI {
		t.Errorf("redirect_uri 必须是配置白名单原值，实得 %q", got)
	}
	// S256 等价式：challenge == BASE64URL(SHA256(verifier))
	state := q.Get("state")
	rows := store.(*memoryAuthRequestStore).rows
	req, ok := rows[state]
	if !ok {
		t.Fatal("authorize 必须把 state 落台账")
	}
	if want := PKCEChallenge(req.Verifier); q.Get("code_challenge") != want {
		t.Errorf("code_challenge 不是 S256(verifier)：实得 %q，应为 %q", q.Get("code_challenge"), want)
	}
	if q.Get("nonce") != req.Nonce {
		t.Error("URL 的 nonce 必须与台账里的 nonce 一致")
	}
	// 严格白名单：前缀匹配、多一段 query、换域名一律拒
	for _, bad := range []string{
		cfg.RedirectURI + ".evil.example",
		cfg.RedirectURI + "?x=1",
		"https://evil.example/oauth2/callback",
		strings.ToUpper(cfg.RedirectURI),
	} {
		if _, err := flow.Authorize(context.Background(), bad); !errors.Is(err, ErrAuthRedirect) {
			t.Errorf("redirect_uri %q 必须被拒（严格白名单），实得 %v", bad, err)
		}
	}
	// 合法形态：显式传同一个值应放行
	if _, err := flow.Authorize(context.Background(), cfg.RedirectURI); err != nil {
		t.Errorf("传白名单原值应放行：%v", err)
	}
}

// TestAuthCodeExchangeFullFlow 完整链路：authorize → IdP 换 token →
// 真验签 → nonce 绑定 → 返回 ID Token；重放同一 state 必须被拒。
func TestAuthCodeExchangeFullFlow(t *testing.T) {
	a := newAuthStub(t)
	cfg := a.config()
	store := NewMemoryAuthRequestStore()
	flow, err := NewAuthCodeFlow(cfg, a.st.verifier(t), store)
	if err != nil {
		t.Fatal(err)
	}
	u, err := flow.Authorize(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(u)
	state, nonce := q.Query().Get("state"), q.Query().Get("nonce")
	tok := a.signedToken(nonce)
	a.setToken(tok)

	got, err := flow.Exchange(context.Background(), "code-1", state)
	if err != nil {
		t.Fatalf("回调兑换应成功：%v", err)
	}
	if got != tok {
		t.Error("应原样返回验过的 ID Token")
	}
	// token endpoint 必须真收到 code_verifier 与 redirect_uri
	a.mu.Lock()
	form, calls := a.form, a.calls
	a.mu.Unlock()
	if calls != 1 {
		t.Errorf("token_endpoint 应被调用 1 次，实得 %d", calls)
	}
	if form.Get("code_verifier") == "" {
		t.Error("兑换请求必须带 code_verifier（PKCE 的兑现侧）")
	}
	if form.Get("redirect_uri") != cfg.RedirectURI {
		t.Errorf("兑换请求的 redirect_uri 必须与 authorize 一致，实得 %q", form.Get("redirect_uri"))
	}
	if form.Get("grant_type") != "authorization_code" {
		t.Errorf("grant_type 应为 authorization_code，实得 %q", form.Get("grant_type"))
	}
	// 重放：state 一次性
	if _, err := flow.Exchange(context.Background(), "code-1", state); !errors.Is(err, ErrAuthState) {
		t.Errorf("同一 state 重放必须被拒，实得 %v", err)
	}
	if a.calls != 1 {
		t.Errorf("重放不得再打一次 token_endpoint（先消费再换 token），实得 %d 次", a.calls)
	}
}

// TestAuthCodeNonceIsBoundToIDToken 换回的 token nonce 不符必须拒；
// 验签失败（坏签名）也必须拒——「从 IdP 换回来的」不等于可信。
func TestAuthCodeNonceIsBoundToIDToken(t *testing.T) {
	a := newAuthStub(t)
	cfg := a.config()
	newFlow := func() (*AuthCodeFlow, *memoryAuthRequestStore) {
		st := NewMemoryAuthRequestStore()
		f, err := NewAuthCodeFlow(cfg, a.st.verifier(t), st)
		if err != nil {
			t.Fatal(err)
		}
		return f, st.(*memoryAuthRequestStore)
	}
	// nonce 不符
	f1, _ := newFlow()
	u1, _ := f1.Authorize(context.Background(), "")
	q1, _ := url.Parse(u1)
	a.setToken(a.signedToken("another-nonce"))
	if _, err := f1.Exchange(context.Background(), "code-1", q1.Query().Get("state")); !errors.Is(err, ErrAuthNonce) {
		t.Errorf("nonce 不符必须被拒，实得 %v", err)
	}
	// ID Token 验不过（签名坏）
	f2, _ := newFlow()
	u2, _ := f2.Authorize(context.Background(), "")
	q2, _ := url.Parse(u2)
	bad := a.signedToken(q2.Query().Get("nonce"))
	bad = bad[:len(bad)-4] + "AAAA" // 改签名段
	a.setToken(bad)
	if _, err := f2.Exchange(context.Background(), "code-1", q2.Query().Get("state")); err == nil {
		t.Error("验签不过的 ID Token 必须被拒")
	}
}

// TestAuthCodeFailClosedOnBadEndpoint token_endpoint 非 2xx / 缺
// id_token / code 或 state 为空，一律 fail-closed。
func TestAuthCodeFailClosedOnBadEndpoint(t *testing.T) {
	a := newAuthStub(t)
	cfg := a.config()
	store := NewMemoryAuthRequestStore()
	flow, _ := NewAuthCodeFlow(cfg, a.st.verifier(t), store)
	u, _ := flow.Authorize(context.Background(), "")
	q, _ := url.Parse(u)
	state, nonce := q.Query().Get("state"), q.Query().Get("nonce")

	a.setToken("") // 端点回 400
	if _, err := flow.Exchange(context.Background(), "code-1", state); !errors.Is(err, ErrAuthExchange) {
		t.Errorf("token_endpoint 400 必须报兑换失败，实得 %v", err)
	}
	// 空 code / state 不得进兑换
	f2, _ := NewAuthCodeFlow(cfg, a.st.verifier(t), NewMemoryAuthRequestStore())
	u2, _ := f2.Authorize(context.Background(), "")
	q2, _ := url.Parse(u2)
	a.setToken(a.signedToken(q2.Query().Get("nonce")))
	if _, err := f2.Exchange(context.Background(), "", q2.Query().Get("state")); !errors.Is(err, ErrAuthState) {
		t.Errorf("空 code 必须被拒，实得 %v", err)
	}
	if _, err := f2.Exchange(context.Background(), "code-1", ""); !errors.Is(err, ErrAuthState) {
		t.Errorf("空 state 必须被拒，实得 %v", err)
	}
	_ = nonce
}

// TestAuthCodeStateExpires 过期 state 必须被拒（不是等清扫任务来删）。
func TestAuthCodeStateExpires(t *testing.T) {
	store := NewMemoryAuthRequestStore().(*memoryAuthRequestStore)
	now := time.Now().Unix()
	_ = store.Put(context.Background(), AuthRequest{State: "old", ExpiresAt: now - 1})
	_ = store.Put(context.Background(), AuthRequest{State: "fresh", ExpiresAt: now + 60})
	if _, ok, _ := store.Consume(context.Background(), "old", now); ok {
		t.Error("过期 state 必须消费失败")
	}
	if _, ok, _ := store.Consume(context.Background(), "fresh", now); !ok {
		t.Error("未过期 state 应可消费")
	}
}

// TestAuthCodeConcurrentConsumeIsSingleUse 确定性交错（教训 13/25）：
// 两个回调都先读到同一份未消费旧值，条件更新必须只放行一个。
func TestAuthCodeConcurrentConsumeIsSingleUse(t *testing.T) {
	store := NewMemoryAuthRequestStore().(*memoryAuthRequestStore)
	now := time.Now().Unix()
	_ = store.Put(context.Background(), AuthRequest{State: "race", ExpiresAt: now + 60})

	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	authConsumeHook = func() {
		arrived <- struct{}{}
		<-release
	}
	t.Cleanup(func() { authConsumeHook = nil })

	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, _ := store.Consume(context.Background(), "race", now)
			results[i] = ok
		}(i)
	}
	for i := 0; i < 2; i++ {
		<-arrived
	}
	close(release)
	wg.Wait()
	wins := 0
	for _, ok := range results {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("同一 state 只允许一个消费成功，实得 %d 个（%v）——条件更新的 Affected 分支没挡住第二个", wins, results)
	}
}

// TestAuthCodeConfigFailClosed 半截配置必须在构造时红，不能等浏览器
// 跳出去才发现换不回 token。
func TestAuthCodeConfigFailClosed(t *testing.T) {
	a := newAuthStub(t)
	ver := a.st.verifier(t)
	store := NewMemoryAuthRequestStore()
	base := a.config()
	if _, err := NewAuthCodeFlow(base, ver, store); err != nil {
		t.Fatalf("完整配置应构造成功：%v", err)
	}
	cases := []struct {
		name string
		mod  func(*Config)
	}{
		{"未开启", func(c *Config) { c.AuthCodeEnabled = false }},
		{"缺 auth_url", func(c *Config) { c.AuthURL = "" }},
		{"缺 token_url", func(c *Config) { c.TokenURL = "" }},
		{"缺 redirect_uri", func(c *Config) { c.RedirectURI = "" }},
		{"redirect_uri 带 fragment", func(c *Config) { c.RedirectURI += "#x" }},
	}
	for _, tc := range cases {
		cfg := base
		tc.mod(&cfg)
		if _, err := NewAuthCodeFlow(cfg, ver, store); err == nil {
			t.Errorf("%s 必须构造失败", tc.name)
		}
	}
	if _, err := NewAuthCodeFlow(base, nil, store); err == nil {
		t.Error("验签器缺失必须构造失败")
	}
	if _, err := NewAuthCodeFlow(base, ver, nil); err == nil {
		t.Error("台账缺失必须构造失败")
	}
}
