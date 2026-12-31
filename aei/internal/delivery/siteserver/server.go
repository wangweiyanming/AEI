// Package siteserver 是三类站点（C15 工作台 / C32 管理控制台 / C33 用户站点）
// 的 HTTP 传输层。
//
// 它不是组件、没有契约卡——组件的全部判定（认证、授权、幂等、留痕）都在
// C15 / C32 / C33 的 Service 里，本包只做四件事：
//
//  1. JSON ↔ 契约请求结构的编解码；
//  2. 会话令牌的提取与注入——cookie（aei_session，HttpOnly）优先，
//     Authorization: Bearer 兜底；C33 / C32 的令牌注入 AuthRequest，
//     C15 的 Subject / TenantID 由 C26 校验后的会话**无条件覆盖**
//     （与 C16 同一原则：请求里的身份字段一律不可信）；
//  3. 错误翻译——errors.Category 就是 HTTP 状态码，非 AEI 错误一律
//     报 500 通用结构，绝不把内部细节泄给浏览器；
//  4. 静态资源——go:embed 内嵌 console 构建产物（单二进制硬约束），
//     SPA 路由回退 index.html；未构建时给出如实占位页，不伪装成成品。
package siteserver

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	usp "github.com/aei/aei/internal/delivery/userportal/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
)

// maxJSONBody JSON 请求的体积上限。
const maxJSONBody = 2 << 20 // 2 MiB

// SessionValidator 会话校验（C26 投影，只取一个方法）。
type SessionValidator interface {
	ValidateSession(ctx context.Context, token string) (iam.Session, error)
}

// Deps 传输层依赖——全部是契约接口，不碰任何 impl。
type Deps struct {
	Portal    usp.Service      // C33 用户站点
	Admin     adc.Service      // C32 管理控制台
	Workbench wbp.Service      // C15 工作台
	Sessions  SessionValidator // C26（C15 的 Subject/TenantID 来源）
	// AuthCode OIDC 授权码 + PKCE 流。nil 表示未启用——此时
	// /oauth2/* 两条路由根本不注册，不留「点了才报没配」的死入口。
	AuthCode AuthCodeFlow
}

// Server 站点 HTTP 服务。
type Server struct {
	deps Deps
	mux  *http.ServeMux
}

// New 注册全部路由。
func New(d Deps) *Server {
	s := &Server{deps: d, mux: http.NewServeMux()}
	s.routes()
	return s
}

// Handler 暴露根处理器（静态资源 + API）。
func (s *Server) Handler() http.Handler {
	return s.withStatic(s.mux)
}

// ListenAndServe 监听并服务，直到 ctx 取消后优雅关闭。
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// routes 登记三类站点的全部 API 路由。
func (s *Server) routes() {
	s.authRoutes()
	s.portalRoutes()
	s.adminRoutes()
	s.workbenchRoutes()
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
}

// ---------- 公共助手 ----------

// writeJSON 输出 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// decode 读取并解析 JSON 请求体（带体积上限）。
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, errBadJSON(err))
		return false
	}
	return true
}

// handleHealth 整机视角的三站点健康汇总（本机运维入口，与 aei doctor 同口径）。
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{}
	if s.deps.Portal != nil {
		out["user_portal"] = s.deps.Portal.Health()
	}
	if s.deps.Admin != nil {
		out["admin_console"] = s.deps.Admin.Health()
	}
	if s.deps.Workbench != nil {
		out["workbench"] = s.deps.Workbench.Health()
	}
	writeJSON(w, http.StatusOK, out)
}
