package siteserver

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// webFS 内嵌的站点静态资源（单二进制硬约束）。
//
// web/ 目录里提交的是**占位页**：前端（console/）未构建时，站点如实说明
// 「前端未构建」并列出 API 入口，绝不伪装成成品界面。
// 构建发布版时，`make console` 先把 console/dist 的产物复制进 web/ 再编译。
//
//go:embed web
var webFS embed.FS

// withStatic 把静态资源服务包在 API mux 外层：
// /api/* 一律进 mux；其余 GET 先按文件找，找不到回退 index.html（SPA 路由）。
func (s *Server) withStatic(api http.Handler) http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		// embed 子目录是编译期事实，取不到属于构建损坏——如实报 500。
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "静态资源未内嵌", http.StatusInternalServerError)
		})
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /oauth2/* 是授权码流入口，与 /api/* 一样必须交给业务
		// mux：只放行 /api/ 的话，浏览器回调会被下面的 SPA 回退吞成
		// index.html 200，路由注册了也永远到不了（装配在位≠链路在位）。
		// 未启用授权码流时业务 mux 没注册这两条，这里如实 404，
		// 比「点了才报没配」的静态首页诚实。
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/oauth2/") {
			api.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusMethodNotAllowed, errorBody{Error: errorDetail{
				Code: "HTTP-405", Category: 405, Message: "方法不允许",
			}})
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if f, err := sub.Open(p); err == nil {
				_ = f.Close()
				// 带内容 hash 的构建产物（assets/index-XXXX.js 等）文件名随内容变，
				// 可以放心长缓存；index.html 是入口清单，必须 no-store。
				// 否则浏览器缓存旧 HTML → 一直引用旧 hash 的 JS → 用户看到的是
				// 修复前的界面，刷新也未必拿到新产物（真机里已踩到）。
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-store")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		// 明确是静态资源（带扩展名）但文件不存在时如实 404，不回退 HTML。
		// 否则缓存了旧 HTML 的浏览器请求旧 hash 的 .js 会拿到 index.html，
		// 当作 JS 解析直接失败，界面白屏且难排查。
		if ext := strings.LastIndex(p, "."); ext >= 0 && ext > strings.LastIndex(p, "/") {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
		// SPA 回退：前端路由交给 index.html，入口清单同样 no-store。
		w.Header().Set("Cache-Control", "no-store")
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		files.ServeHTTP(w, r2)
	})
}
