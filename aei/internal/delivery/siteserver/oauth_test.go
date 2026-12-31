package siteserver

// 授权码流传输层判据。
//
// 这一层最容易出的缺陷不是「handler 写错」，而是**路由根本到不了**：
// withStatic 只放行 /api/ 时，/oauth2/* 会被 SPA 回退吞成 index.html 200。
// 所以下面每条都走 s.Handler 而不是 s.mux，把静态链路一起钉住。
//
// 反证锚点：
//   - 摘掉 withStatic 的 /oauth2/ 前缀 ⇒ 跳转判据红在 200（SPA 首页）
//   - 摘掉 authRoutes 的 nil 判定 ⇒ 未装配时 404 判据红（或 panic）
//   - 摘掉 callback 里 Portal.Login(OIDCToken) ⇒ OIDCToken 绑定判据红
//   - 摘掉 IdP error 短路 ⇒ 取消授权会去撞 state 台账，判据红在 exCalls

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
)

// ---------- 替身 ----------

type oauthFlowStub struct {
	target          string
	authStatus      int
	authWhy         string
	authRedirectURI string
	authCalls       int

	idToken  string
	exStatus int
	exWhy    string
	exCode   string
	exState  string
	exCalls  int
}

func (f *oauthFlowStub) Authorize(_ context.Context, redirectURI string) (string, int, string) {
	f.authCalls++
	f.authRedirectURI = redirectURI
	return f.target, f.authStatus, f.authWhy
}

func (f *oauthFlowStub) Exchange(_ context.Context, code, state string) (string, int, string) {
	f.exCalls++
	f.exCode, f.exState = code, state
	return f.idToken, f.exStatus, f.exWhy
}

// oauthPortalStub 只覆盖 Login——授权码回调唯一会碰到的门户入口。
type oauthPortalStub struct {
	usp.Service
	req   usp.LoginRequest
	calls int
	sess  usp.Session
	err   error
}

func (p *oauthPortalStub) Login(_ context.Context, req usp.LoginRequest) (usp.Session, error) {
	p.calls++
	p.req = req
	return p.sess, p.err
}

func oauthSession() usp.Session {
	return usp.Session{
		Subject: "bob", TenantID: "t-1", Token: "sess-oauth-1",
		ExpiresAt: time.Now().Add(time.Hour),
	}
}

func newOAuthServer(flow AuthCodeFlow, portal *oauthPortalStub) *Server {
	return New(Deps{Portal: portal, AuthCode: flow})
}

// ---------- 判据 ----------

// TestOAuthRoutesNotRegisteredWhenFlowUnwired 没开授权码流就不给入口。
// 走 Handler() 而不是 mux：静态回退若没放行 /oauth2/，这里会拿到
// SPA 首页 200，而不是诚实的 404。
func TestOAuthRoutesNotRegisteredWhenFlowUnwired(t *testing.T) {
	s := newOAuthServer(nil, &oauthPortalStub{})
	for _, path := range []string{"/oauth2/authorize", "/oauth2/callback"} {
		rec := do(t, s.Handler(), http.MethodGet, path, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s 未装配时应 404（连入口都不给），实得 %d", path, rec.Code)
		}
	}
}

// TestOAuthAuthorizeRedirectsWithStrictPassThrough authorize 必须 302 到
// 装配层给的 URL，redirect_uri 只透传不自己拼；响应不许被缓存。
func TestOAuthAuthorizeRedirectsWithStrictPassThrough(t *testing.T) {
	f := &oauthFlowStub{target: "https://idp.example/authorize?response_type=code&state=s1"}
	s := newOAuthServer(f, &oauthPortalStub{})
	rec := do(t, s.Handler(), http.MethodGet,
		"/oauth2/authorize?redirect_uri=https%3A%2F%2Faei.example%2Foauth2%2Fcallback", "", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("authorize 应 302，实得 %d：%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != f.target {
		t.Errorf("Location 必须是装配层给的 URL，实得 %q", got)
	}
	if f.authRedirectURI != "https://aei.example/oauth2/callback" {
		t.Errorf("redirect_uri 必须原样透传给装配层，实得 %q", f.authRedirectURI)
	}
	if f.authCalls != 1 {
		t.Errorf("Authorize 应被调用 1 次，实得 %d", f.authCalls)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("authorize 跳转不得缓存，实得 %q", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("跳转不得把 Referer 带给 IdP，实得 %q", got)
	}
}

// TestOAuthAuthorizeRejectionIsNotARedirect 装配层拒绝时是 400 错误体，
// 不是 302——严格白名单不能被传输层「帮忙」放宽成一次跳转。
func TestOAuthAuthorizeRejectionIsNotARedirect(t *testing.T) {
	f := &oauthFlowStub{authStatus: http.StatusBadRequest, authWhy: "回调地址不在白名单"}
	p := &oauthPortalStub{}
	s := newOAuthServer(f, p)
	rec := do(t, s.Handler(), http.MethodGet, "/oauth2/authorize?redirect_uri=https://evil.example/", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("白名单拒绝应 400，实得 %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "" {
		t.Errorf("拒绝时不得给 Location，实得 %q", got)
	}
	if !strings.Contains(rec.Body.String(), "回调地址不在白名单") {
		t.Errorf("错误体要带回简短原因，实得 %s", rec.Body.String())
	}
	if p.calls != 0 {
		t.Error("authorize 被拒时不得触发任何登录")
	}
}

// TestOAuthCallbackExchangesAndLogsInWithOIDCToken 回调把 code/state 原样
// 交给装配层，换回的 ID Token 只走 Portal.Login(OIDCToken)，且发本地会话
// cookie——不复制第二套登录逻辑。
func TestOAuthCallbackExchangesAndLogsInWithOIDCToken(t *testing.T) {
	f := &oauthFlowStub{idToken: "signed.jwt.token"}
	p := &oauthPortalStub{sess: oauthSession()}
	s := newOAuthServer(f, p)
	rec := do(t, s.Handler(), http.MethodGet, "/oauth2/callback?code=c-1&state=s-1", "", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("回调成功应 302 回门户，实得 %d：%s", rec.Code, rec.Body.String())
	}
	if f.exCode != "c-1" || f.exState != "s-1" {
		t.Errorf("code/state 必须原样交给装配层，实得 code=%q state=%q", f.exCode, f.exState)
	}
	if p.calls != 1 {
		t.Fatalf("必须只登录一次，实得 %d", p.calls)
	}
	if p.req.OIDCToken != "signed.jwt.token" {
		t.Errorf("换回的 ID Token 必须交给 Portal.Login(OIDCToken)，实得 %q", p.req.OIDCToken)
	}
	if p.req.Username != "" || p.req.Password != "" {
		t.Error("OIDC 登录不得同时带用户名口令（契约二选一）")
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("登录成功应回门户首页，实得 %q", got)
	}
	cookie := rec.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, "aei_session=sess-oauth-1") || !strings.Contains(cookie, "HttpOnly") {
		t.Errorf("必须发 HttpOnly 本地会话 cookie，实得 %q", cookie)
	}
}

// TestOAuthCallbackIDPErrorSkipsExchangeAndLogin IdP 主动报 error（用户
// 取消授权）时当场 400，不拿一个不存在的 code 去撞 state 台账。
func TestOAuthCallbackIDPErrorSkipsExchangeAndLogin(t *testing.T) {
	f := &oauthFlowStub{idToken: "signed.jwt.token"}
	p := &oauthPortalStub{sess: oauthSession()}
	s := newOAuthServer(f, p)
	rec := do(t, s.Handler(), http.MethodGet,
		"/oauth2/callback?error=access_denied&code=c-1&state=s-1", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("IdP 拒绝授权应 400，实得 %d", rec.Code)
	}
	if f.exCalls != 0 {
		t.Errorf("IdP 报错时不得进 Exchange，实得 %d 次", f.exCalls)
	}
	if p.calls != 0 {
		t.Errorf("IdP 报错时不得登录，实得 %d 次", p.calls)
	}
	if got := rec.Header().Get("Set-Cookie"); got != "" {
		t.Errorf("失败回不得发会话 cookie，实得 %q", got)
	}
}

// TestOAuthCallbackExchangeRejectionSkipsLogin 兑换/验签/nonce 任一环
// 拒绝时，登录一步都不能发生，也不留 cookie。
func TestOAuthCallbackExchangeRejectionSkipsLogin(t *testing.T) {
	f := &oauthFlowStub{exStatus: http.StatusBadRequest, exWhy: "登录请求无效或已过期"}
	p := &oauthPortalStub{sess: oauthSession()}
	s := newOAuthServer(f, p)
	rec := do(t, s.Handler(), http.MethodGet, "/oauth2/callback?code=c-1&state=s-1", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("兑换拒绝应 400，实得 %d", rec.Code)
	}
	if p.calls != 0 {
		t.Errorf("兑换拒绝时不得登录，实得 %d 次", p.calls)
	}
	if got := rec.Header().Get("Set-Cookie"); got != "" {
		t.Errorf("失败回调不得发会话 cookie，实得 %q", got)
	}
	if !strings.Contains(rec.Body.String(), "登录请求无效或已过期") {
		t.Errorf("错误体要带回装配层给的原因，实得 %s", rec.Body.String())
	}
}

// TestOAuthCallbackLoginFailureSetsNoCookie 门户登录失败要如实上报，
// 不能因为「token 已经验过了」就先发一个空会话。
func TestOAuthCallbackLoginFailureSetsNoCookie(t *testing.T) {
	f := &oauthFlowStub{idToken: "signed.jwt.token"}
	p := &oauthPortalStub{err: errors.New("iam unavailable")}
	s := newOAuthServer(f, p)
	rec := do(t, s.Handler(), http.MethodGet, "/oauth2/callback?code=c-1&state=s-1", "", nil)
	if rec.Code == http.StatusFound {
		t.Fatal("登录失败不得 302 回门户")
	}
	if got := rec.Header().Get("Set-Cookie"); got != "" {
		t.Errorf("登录失败不得发会话 cookie，实得 %q", got)
	}
	if p.calls != 1 {
		t.Errorf("登录必须被真实调用一次（失败要看得见），实得 %d", p.calls)
	}
}
