package siteserver

import (
	"net/http"
	"strings"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aeierrors "github.com/aei/aei/internal/platform/errors"
)

// sessionCookie 会话 cookie 名。
const sessionCookie = "aei_session"

// sessionToken 提取会话令牌：cookie 优先，Authorization: Bearer 兜底。
// 两种载体服务的是同一批浏览器与脚本调用方，令牌本身没有差别。
func sessionToken(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		return c.Value
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return ""
}

// setSessionCookie 登录成功后写 cookie（HttpOnly，脚本读不到）。
func setSessionCookie(w http.ResponseWriter, token string, expiresAtUnix int64) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Secure 由部署形态决定：本机 http 调试不得强制，TLS 终结后须开。
	})
}

// clearSessionCookie 注销时清 cookie。
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// resolveSession 校验会话并返回主体视图——C15 的 Subject / TenantID 唯一来源。
func (s *Server) resolveSession(r *http.Request) (iam.Session, error) {
	tok := sessionToken(r)
	if tok == "" {
		return iam.Session{}, aeierrors.New(
			aeierrors.NewCode("HTTP", aeierrors.Unauthenticated, 2), "缺少会话令牌")
	}
	return s.deps.Sessions.ValidateSession(r.Context(), tok)
}

// injectToken 把令牌注入内嵌 AuthRequest 的请求（C33 / C32）。
// 请求体里自带的 session_token 一律被覆盖——身份只认 cookie / Bearer。
func injectToken(r *http.Request, set func(string)) {
	set(sessionToken(r))
}
