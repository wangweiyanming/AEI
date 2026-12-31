package siteserver

// OIDC 授权码 + PKCE 重定向流的两条传输层入口。
//
// 与 `POST /api/portal/login` 的「ID Token 提交形态」是两条可分开验收的
// 入口：授权码流把浏览器 302 到 IdP，回调拿 code 换 token，最后**复用**
// 同一个 `Portal.Login(LoginRequest{OIDCToken})` 发本地会话。传输层没有
// 第二套登录逻辑，也不自己判 token 可信与否——那在装配层的验签入口。
//
// 为什么接口返回 (值, status, why) 而不是 error：错误分类的真源在装配层
// （errors.Is 判 impl/oidc 的拒因），传输层不该 import 组件 impl。
// 约定 status == 0 表示成功；非 0 是 HTTP 状态码，why 是不含内部细节的
// 简短原因——state、nonce、IdP 响应体一律不回给浏览器。

import (
	"context"
	"net/http"
	"strconv"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
)

// AuthCodeFlow 是传输层对授权码流的投影。生产实现是 boot.AuthCodeHTTP，
// 它把 *oidc.AuthCodeFlow 的拒因翻译成 HTTP 状态码；判据用记录型替身。
type AuthCodeFlow interface {
	Authorize(ctx context.Context, redirectURI string) (target string, status int, why string)
	Exchange(ctx context.Context, code, state string) (idToken string, status int, why string)
}

// authRoutes 只在流已装配时登记入口。
//
// 没开授权码流就**不给**这两条路由：留一个「点了才报没配」的死入口，
// 排障时会先怀疑 IdP，而答案其实在本地配置文件里（与 subject_map 为空
// 同源）。404 比 503 诚实——这台机器上根本没有这项功能。
func (s *Server) authRoutes() {
	if s.deps.AuthCode == nil {
		return
	}
	s.mux.HandleFunc("GET /oauth2/authorize", s.handleOAuthAuthorize)
	s.mux.HandleFunc("GET /oauth2/callback", s.handleOAuthCallback)
}

// handleOAuthAuthorize 把浏览器 302 到 IdP 的 authorization_endpoint。
//
// redirect_uri 只作透传，白名单的严格比对在装配层；这里不自己拼 URL、
// 不自己放宽参数——开放重定向就是这么从「再加一个可选参数」开始的。
func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	target, status, why := s.deps.AuthCode.Authorize(r.Context(), r.URL.Query().Get("redirect_uri"))
	if status != 0 {
		writeOAuthError(w, status, why)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, http.StatusFound)
}

// handleOAuthCallback 用 code + state 换回 ID Token，再走 C33 登录。
//
// IdP 主动报 error（用户拒绝授权、consent 失败）时当场 400，不进 Exchange：
// 没有 code 的回调不具备任何可消费的一次性凭据，让它去撞 state 台账
// 只会把「用户点了取消」记成「state 无效」。
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("error") != "" {
		writeOAuthError(w, http.StatusBadRequest, "身份提供方拒绝授权")
		return
	}
	idToken, status, why := s.deps.AuthCode.Exchange(r.Context(), q.Get("code"), q.Get("state"))
	if status != 0 {
		writeOAuthError(w, status, why)
		return
	}
	sess, err := s.deps.Portal.Login(r.Context(), usp.LoginRequest{OIDCToken: idToken})
	if err != nil {
		writeError(w, err)
		return
	}
	setSessionCookie(w, sess.Token, sess.ExpiresAt.Unix())
	w.Header().Set("Cache-Control", "no-store")
	// 回门户首页而不是把会话 JSON 吐在地址栏里：cookie 已经设好，
	// SPA 自己会按会话去取主体信息。
	http.Redirect(w, r, "/", http.StatusFound)
}

// writeOAuthError 沿用站点的统一错误结构（浏览器只按 category 分支）。
func writeOAuthError(w http.ResponseWriter, status int, why string) {
	writeJSON(w, status, errorBody{Error: errorDetail{
		Code:     "HTTP-" + strconv.Itoa(status),
		Category: status,
		Message:  why,
	}})
}
