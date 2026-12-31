package siteserver

import (
	"net/http"

	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
)

// workbenchRoutes C15 工作台：/api/workbench/*（Lite：只保留问答与任务查询）。
//
// 与 C33 / C32 不同：C15 的契约请求带 Subject / TenantID 字段
// （它与 C16 共用同一套 API 契约），因此本层负责把会话解析成主体后
// **无条件覆盖**这两个字段——请求体里填什么一律不认（与 C16 同一原则）。
func (s *Server) workbenchRoutes() {
	s.mux.HandleFunc("POST /api/workbench/ask", s.wbAsk)
	s.mux.HandleFunc("GET /api/workbench/tasks/{id}", s.wbGetTask)
	s.mux.HandleFunc("GET /api/workbench/health", s.wbHealth)
}

func (s *Server) wbAsk(w http.ResponseWriter, r *http.Request) {
	sess, err := s.resolveSession(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var req wbp.AskRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	req.Subject = sess.Subject
	req.TenantID = sess.TenantID
	out, err := s.deps.Workbench.Ask(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) wbGetTask(w http.ResponseWriter, r *http.Request) {
	sess, err := s.resolveSession(r)
	if err != nil {
		writeError(w, err)
		return
	}
	req := wbp.GetTaskRequest{
		Subject:  sess.Subject,
		TenantID: sess.TenantID,
		TaskID:   r.PathValue("id"),
		Locale:   r.URL.Query().Get("locale"),
	}
	out, err := s.deps.Workbench.GetTask(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) wbHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.deps.Workbench.Health())
}
