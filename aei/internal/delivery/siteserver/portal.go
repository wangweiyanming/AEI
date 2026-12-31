package siteserver

import (
	"net/http"
	"strconv"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
)

// portalRoutes C33 用户站点：/api/portal/*（二十七个服务入口；健康检查在 /api/health）。
func (s *Server) portalRoutes() {
	s.mux.HandleFunc("POST /api/portal/register", s.portalRegister)
	s.mux.HandleFunc("POST /api/portal/login", s.portalLogin)
	s.mux.HandleFunc("POST /api/portal/logout", s.portalLogout)
	s.mux.HandleFunc("GET /api/portal/assets", s.portalAssets)
	s.mux.HandleFunc("POST /api/portal/agents", s.portalStartCreate)
	// 创建对话的两步：`{id}` 是**创建会话标识**，不是 Agent 标识——
	// 提交之前还没有 Agent。与 retire 的 `{id}` 同形但不同物，注释写清以免读错
	s.mux.HandleFunc("POST /api/portal/agents/{id}/answer", s.portalAnswerCreate)
	s.mux.HandleFunc("POST /api/portal/agents/{id}/commit", s.portalCommitCreate)
	// 退役的两步：先取「你要退的是哪一版」+ 派生令牌，再带着
	// 令牌提交。旧界面只有一步，且把「当前账号口令」塞进 confirm_token——
	// 于是门户上没人退得掉自己的 Agent（AGM-400-006）。prepare 回 200，
	// 提交仍回 202（异步任务号）。
	s.mux.HandleFunc("POST /api/portal/agents/{id}/retire/prepare", s.portalPrepareRetire)
	s.mux.HandleFunc("POST /api/portal/agents/{id}/retire", s.portalRetireAgent)
	// 命名与启停：同步操作、当场回终值，
	// 与 retire（异步 202）不同，这两条回 200。
	s.mux.HandleFunc("POST /api/portal/agents/{id}/update", s.portalUpdateAgent)
	s.mux.HandleFunc("POST /api/portal/agents/{id}/transit", s.portalTransitAgent)
	s.mux.HandleFunc("POST /api/portal/experience", s.portalSubmitExperience)
	// 萃取三入口：手动发起 / 查草稿 / 确认固化。
	// 录入后的自动萃取在 SubmitExperience 内部，不占路由。
	s.mux.HandleFunc("POST /api/portal/experience/distill", s.portalDistillExperience)
	s.mux.HandleFunc("GET /api/portal/experience/drafts/{id}", s.portalGetDistillDraft)
	s.mux.HandleFunc("POST /api/portal/experience/drafts/{id}/confirm", s.portalConfirmDistill)
	s.mux.HandleFunc("POST /api/portal/experience/drafts/{id}/auto-confirm", s.portalAutoConfirmDraft)
	s.mux.HandleFunc("GET /api/portal/prefs", s.portalGetPrefs)
	s.mux.HandleFunc("PUT /api/portal/prefs", s.portalSetPrefs)
	s.mux.HandleFunc("GET /api/portal/jobs/{id}", s.portalJobStatus)
	// 媒体上传：语音录入的 media_ref 从这里来。
	// 体积上限单独放宽（见 maxMediaJSONBody）。
	s.mux.HandleFunc("POST /api/portal/media", s.portalUploadMedia)
	// 语音转文字（Lite 语音录入）：麦克风录音上传后，从这里换成人能读的文字。
	// 只做「原件 → 文字」，不归档、不换形态；文字由人确认后走 experience 入口。
	s.mux.HandleFunc("POST /api/portal/transcribe", s.portalTranscribe)
}

func (s *Server) portalRegister(w http.ResponseWriter, r *http.Request) {
	var req usp.RegisterRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	out, err := s.deps.Portal.Register(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) portalLogin(w http.ResponseWriter, r *http.Request) {
	var req usp.LoginRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	sess, err := s.deps.Portal.Login(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	setSessionCookie(w, sess.Token, sess.ExpiresAt.Unix())
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) portalLogout(w http.ResponseWriter, r *http.Request) {
	var req usp.LogoutRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	if err := s.deps.Portal.Logout(r.Context(), req); err != nil {
		writeError(w, err)
		return
	}
	clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

// portalAssets 列当前主体的资产。
//
// `limit` 从查询串绑定：C33 的 `AssetsRequest.Limit` 一直在，
// `EffectiveLimit` 也一直在用它——但这一层从来没有人填，于是那位一直是 0，
// 永远走默认上限。**这不是缺功能，是一条通了半截的路**：契约与实现都在，
// 只有中间这一环没接。数不清的"界面只能拿到前 N 条"就是它造成的。
//
// 解析失败留 0（而不是编一个默认值）：0 在 C33 那里表示"按默认上限"，
// 与"没传"同义；编一个 50 反而会让人以为调用方要过 50。
func (s *Server) portalAssets(w http.ResponseWriter, r *http.Request) {
	var req usp.AssetsRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			req.Limit = n
		}
	}
	// raw_cursor 原样透传：它是不透明串，认不认得由契约的 Validate 判
	// （认不出 = USP-400-006），这一层不做任何解析——解析了就有两处判据。
	req.RawCursor = r.URL.Query().Get("raw_cursor")
	out, err := s.deps.Portal.ListAssets(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalStartCreate(w http.ResponseWriter, r *http.Request) {
	var req usp.StartCreateRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.StartCreate(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

// portalAnswerCreate 回答创建对话的一轮，返回下一问或装配预览。
func (s *Server) portalAnswerCreate(w http.ResponseWriter, r *http.Request) {
	var req usp.AnswerCreateRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	// 会话标识以路径为准——请求体与 URL 不一致时按 URL（防误答别人的会话）
	req.SessionID = r.PathValue("id")
	out, err := s.deps.Portal.AnswerCreate(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// portalCommitCreate 提交创建，产出 Agent 实例。
func (s *Server) portalCommitCreate(w http.ResponseWriter, r *http.Request) {
	var req usp.CommitCreateRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.SessionID = r.PathValue("id")
	out, err := s.deps.Portal.CommitCreate(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// portalPrepareRetire 取退役确认令牌。
//
// 回 200、同步、当场给终值：界面拿到的就是「第几版 + 令牌 + 有效期」，
// 没有任务号可查。目标以路径为准——URL 与请求体不一致时按 URL。
//
// `purge_data` 从请求体绑（默认 false）：它进令牌派生，也必须进
// 提交那一轮——两处不一致就是「清理意图填反了」，提交端按过期拒
// （`USP-409-013`），不会静默按另一份意图执行。
func (s *Server) portalPrepareRetire(w http.ResponseWriter, r *http.Request) {
	var req usp.ConfirmRetireRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.AgentID = r.PathValue("id")
	out, err := s.deps.Portal.PrepareRetire(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalRetireAgent(w http.ResponseWriter, r *http.Request) {
	var req usp.RetireAgentRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	// 目标 Agent 以路径为准——URL 与请求体不一致时按 URL（防误操作别人填的表单）。
	req.AgentID = r.PathValue("id")
	out, err := s.deps.Portal.RetireAgent(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

// portalUpdateAgent 给 Agent 起名 / 改描述；目标以路径为准（防误改别人填的表单）。
//
// 同步操作：C31 的 `Update` 当场写 Profile Store 当场回读，没有任务号——
// 回 200 与 retire 的 202 区分开，调用方不需要再查任务状态。
func (s *Server) portalUpdateAgent(w http.ResponseWriter, r *http.Request) {
	var req usp.UpdateAgentRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.AgentID = r.PathValue("id")
	out, err := s.deps.Portal.UpdateAgent(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// portalTransitAgent 启动 / 停用；目标以路径为准（防误停别人的 Agent）。
func (s *Server) portalTransitAgent(w http.ResponseWriter, r *http.Request) {
	var req usp.TransitAgentRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.AgentID = r.PathValue("id")
	out, err := s.deps.Portal.TransitAgent(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalSubmitExperience(w http.ResponseWriter, r *http.Request) {
	var req usp.ExperienceRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.SubmitExperience(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// portalDistillExperience 手动发起萃取，返回待确认草稿。
func (s *Server) portalDistillExperience(w http.ResponseWriter, r *http.Request) {
	var req usp.DistillRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.DistillExperience(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// portalGetDistillDraft 查一份萃取草稿；草稿标识以路径为准。
func (s *Server) portalGetDistillDraft(w http.ResponseWriter, r *http.Request) {
	req := usp.DraftRequest{DraftID: r.PathValue("id")}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.GetDistillDraft(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// portalConfirmDistill 确认草稿并固化；草稿标识以路径为准（防误确认别人填的表单）。
func (s *Server) portalConfirmDistill(w http.ResponseWriter, r *http.Request) {
	var req usp.ConfirmDistillRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.DraftID = r.PathValue("id")
	out, err := s.deps.Portal.ConfirmDistill(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalAutoConfirmDraft(w http.ResponseWriter, r *http.Request) {
	var req usp.AutoConfirmDraftRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	req.DraftID = r.PathValue("id")
	out, err := s.deps.Portal.AutoConfirmDraft(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalGetPrefs(w http.ResponseWriter, r *http.Request) {
	var req usp.AuthRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.GetPrefs(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalSetPrefs(w http.ResponseWriter, r *http.Request) {
	var req usp.PrefsRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.SetPrefs(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) portalJobStatus(w http.ResponseWriter, r *http.Request) {
	req := usp.JobRequest{JobID: r.PathValue("id")}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.JobStatus(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// maxMediaJSONBody 媒体上传路由的请求体上限。
//
// C33 契约的解码后上限是 64 MiB（`MaxMediaBytes`），base64 膨胀约 4/3
// 后 ≈85.9 MiB，再留 JSON 字段包装的余量给到 88 MiB。真正的内容上限
// 由契约校验把关，传输层不设第二道判据——反代侧对应 6.9 的
// `client_max_body_size 64m`（那一条注释点名的就是「经验材料上传」）。
const maxMediaJSONBody = 88 << 20

// portalUploadMedia 上传一段语音原件，回 media_ref。
//
// 与文档上传同一形态：base64 走 JSON、同步回 201、幂等键照占。
// 回执里的 media_ref 原样填进 experience 入口的 media_ref 字段——
// 语音录入自此在站点上有完整入口。
func (s *Server) portalUploadMedia(w http.ResponseWriter, r *http.Request) {
	var req usp.UploadMediaRequest
	if !decode(w, r, maxMediaJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.UploadMedia(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// portalTranscribe 把本人上传的语音原件转成文字（Lite 语音录入）。
// 同步回 200：文字是输入法的产物，不是一条新经验，没有任务号可查。
func (s *Server) portalTranscribe(w http.ResponseWriter, r *http.Request) {
	var req usp.TranscribeRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Portal.Transcribe(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
