package siteserver

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
)

// adminRoutes C32 管理控制台：/api/admin/*。
//
// 存储配置独立成端点：storage.* 是部署事实，且全部高危——
// 切换的是整个部署的数据落点。运行期服务配置（services）读写即热重载，
// 是 Lite 唯一的大模型与语音配置入口。
//
// 模块参数读 /params、写 /params/publish。
// 写入口不是第二条配置通道：它后面仍是旧C38，只是把「N 条改动」压成**一个**版本。
// 值域判据也只有一份（契约的 ParamSpec）：页面只收窄输入，服务端才是权威。
func (s *Server) adminRoutes() {
	s.mux.HandleFunc("GET /api/admin/metrics", s.adminMetrics)
	s.mux.HandleFunc("POST /api/admin/act", s.adminAct)
	s.mux.HandleFunc("POST /api/admin/confirm", s.adminConfirm)
	s.mux.HandleFunc("POST /api/admin/config", s.adminSetConfig)
	s.mux.HandleFunc("GET /api/admin/params", s.adminParams)
	s.mux.HandleFunc("POST /api/admin/params/publish", s.adminPublishParams)
	s.mux.HandleFunc("GET /api/admin/storage", s.adminStorage)
	s.mux.HandleFunc("POST /api/admin/storage/confirm", s.adminStorageConfirm)
	s.mux.HandleFunc("POST /api/admin/storage/act", s.adminStorageAct)
	s.mux.HandleFunc("POST /api/admin/storage/test", s.adminStorageTest)
	// 运行期服务配置：大模型 + 语音转写的读、探针与保存（写盘即热重载）。
	s.mux.HandleFunc("GET /api/admin/services", s.adminServices)
	s.mux.HandleFunc("POST /api/admin/services/test", s.adminServiceTest)
	s.mux.HandleFunc("POST /api/admin/services/save", s.adminServiceSave)
	s.mux.HandleFunc("GET /api/admin/audit", s.adminSearchAudit)
	s.mux.HandleFunc("GET /api/admin/progress", s.adminProgress)
	s.mux.HandleFunc("GET /api/admin/health", s.adminHealth)
	// Agent 清单：退役与转态都要「已知标识」，而此前界面上
	// 没有任何地方能拿到这个标识——只能去用户站点里翻。只读，故 GET。
	s.mux.HandleFunc("GET /api/admin/agents", s.adminAgents)
}

// adminParams 读四个模块的参数目录与当前值。
func (s *Server) adminParams(w http.ResponseWriter, r *http.Request) {
	var req adc.AuthRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.ParamCatalog(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminPublishParams 把参数页上的多处改动一次发布。
//
// 回执里的 Version 只有一个：一次发布 = 一个版本号。
func (s *Server) adminPublishParams(w http.ResponseWriter, r *http.Request) {
	var req adc.ParamPublishRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.PublishParams(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminStorage 读存储配置现状：文件投影（待生效）+ 运行时三槽。
// DSN 与密钥在到达这一层之前就已被掩掉，明文不出端口。
func (s *Server) adminStorage(w http.ResponseWriter, r *http.Request) {
	var req adc.AuthRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.Storage(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminStorageConfirm 为高危存储操作签发单次确认令牌。
func (s *Server) adminStorageConfirm(w http.ResponseWriter, r *http.Request) {
	var req adc.StorageConfirmRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.StorageConfirm(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminStorageAct 执行一个存储写操作。
//
// 预检不过不落盘；落盘即回执（重启后生效）。pg_set 新建首管理员的
// 一次性口令在这个响应里、且只在这个响应里。
func (s *Server) adminStorageAct(w http.ResponseWriter, r *http.Request) {
	var req adc.StorageActRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.StorageAct(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminStorageTest 连接探针：按参数真连接，不读环境变量、不写盘。
func (s *Server) adminStorageTest(w http.ResponseWriter, r *http.Request) {
	var req adc.StorageTestRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.StorageTest(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminServices(w http.ResponseWriter, r *http.Request) {
	var req adc.AuthRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.Services(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminServiceTest(w http.ResponseWriter, r *http.Request) {
	var req adc.ServiceTestRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.ServiceTest(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminServiceSave(w http.ResponseWriter, r *http.Request) {
	var req adc.ServiceSaveRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.ServiceSave(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminProgress 查一次异步动作的进度。
//
// `source` 与 `job_id` 都从查询串取：任务标识是下游的命名空间，本站没有
// 映射表，也不去猜它属于谁（见契约卡的 TaskSource）。
func (s *Server) adminProgress(w http.ResponseWriter, r *http.Request) {
	var req adc.ProgressRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	q := r.URL.Query()
	req.Source = adc.TaskSource(q.Get("source"))
	req.JobID = q.Get("job_id")
	out, err := s.deps.Admin.Progress(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// adminAgents 按会话租户列 Agent。
//
// `states` 收逗号分隔的多个值：浏览器里多选状态最自然的写法，而 C31 的
// 过滤本来就是"这几种之一"。空串表示不限（与 C31 的空 `States` 同义）。
func (s *Server) adminAgents(w http.ResponseWriter, r *http.Request) {
	var req adc.AgentListRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	q := r.URL.Query()
	for _, st := range strings.Split(q.Get("states"), ",") {
		if v := strings.TrimSpace(st); v != "" {
			req.States = append(req.States, v)
		}
	}
	req.Keyword = q.Get("keyword")
	req.ExcludeTerminal = q.Get("exclude_terminal") == "1" || q.Get("exclude_terminal") == "true"
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, adc.ErrBadRequest.Clone().WithDetail("field", "limit").
				WithDetail("value", v).WithDetail("why", "只接受整数"))
			return
		}
		req.Limit = n
	}
	out, err := s.deps.Admin.ListAgents(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminMetrics(w http.ResponseWriter, r *http.Request) {
	var req adc.MetricsRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	q := r.URL.Query()
	req.Window = adc.Window(q.Get("window"))
	req.Granularity = adc.Granularity(q.Get("granularity"))
	out, err := s.deps.Admin.Metrics(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminAct(w http.ResponseWriter, r *http.Request) {
	var req adc.ActRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.Act(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminConfirm(w http.ResponseWriter, r *http.Request) {
	var req adc.ConfirmRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.Confirm(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminSetConfig(w http.ResponseWriter, r *http.Request) {
	var req adc.SetConfigRequest
	if !decode(w, r, maxJSONBody, &req) {
		return
	}
	injectToken(r, func(t string) { req.SessionToken = t })
	out, err := s.deps.Admin.SetConfig(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminSearchAudit(w http.ResponseWriter, r *http.Request) {
	var req adc.SearchAuditRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	q := r.URL.Query()
	req.Actor = q.Get("actor")
	req.Object = q.Get("object")
	req.Kind = auditcontract.Action(q.Get("kind"))
	req.Cursor = q.Get("cursor")
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			req.Limit = n
		}
	}
	if v := q.Get("from"); v != "" {
		if ts, err := time.Parse(time.RFC3339, v); err == nil {
			req.From = ts
		}
	}
	if v := q.Get("to"); v != "" {
		if ts, err := time.Parse(time.RFC3339, v); err == nil {
			req.To = ts
		}
	}
	out, err := s.deps.Admin.SearchAudit(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) adminHealth(w http.ResponseWriter, r *http.Request) {
	var req adc.AuthRequest
	injectToken(r, func(t string) { req.SessionToken = t })
	writeJSON(w, http.StatusOK, s.deps.Admin.Health())
}
