package siteserver

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	usp "github.com/aei/aei/internal/delivery/userportal/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
	"github.com/aei/aei/internal/platform/health"
)

// ---------- 假服务：嵌入契约接口，只实现被测方法 ----------

type fakePortal struct {
	usp.Service
	loginFn      func(ctx context.Context, req usp.LoginRequest) (usp.Session, error)
	listAssetsFn func(ctx context.Context, req usp.AssetsRequest) (usp.Assets, error)
	prepareFn    func(ctx context.Context, req usp.ConfirmRetireRequest) (usp.ConfirmRetireReply, error)
	retireFn     func(ctx context.Context, req usp.RetireAgentRequest) (usp.JobRef, error)
	updateFn     func(ctx context.Context, req usp.UpdateAgentRequest) (agm.Result, error)
	transitFn    func(ctx context.Context, req usp.TransitAgentRequest) (agm.Result, error)
	registerFn   func(ctx context.Context, req usp.RegisterRequest) (usp.Account, error)
}

func (f *fakePortal) Login(ctx context.Context, req usp.LoginRequest) (usp.Session, error) {
	return f.loginFn(ctx, req)
}
func (f *fakePortal) ListAssets(ctx context.Context, req usp.AssetsRequest) (usp.Assets, error) {
	return f.listAssetsFn(ctx, req)
}
func (f *fakePortal) PrepareRetire(ctx context.Context, req usp.ConfirmRetireRequest) (usp.ConfirmRetireReply, error) {
	return f.prepareFn(ctx, req)
}
func (f *fakePortal) RetireAgent(ctx context.Context, req usp.RetireAgentRequest) (usp.JobRef, error) {
	return f.retireFn(ctx, req)
}
func (f *fakePortal) UpdateAgent(ctx context.Context, req usp.UpdateAgentRequest) (agm.Result, error) {
	return f.updateFn(ctx, req)
}
func (f *fakePortal) TransitAgent(ctx context.Context, req usp.TransitAgentRequest) (agm.Result, error) {
	return f.transitFn(ctx, req)
}
func (f *fakePortal) Register(ctx context.Context, req usp.RegisterRequest) (usp.Account, error) {
	return f.registerFn(ctx, req)
}
func (f *fakePortal) Health() health.Report {
	return health.Report{Component: "user_portal", Status: health.Healthy}
}

type fakeAdmin struct {
	adc.Service
	metricsFn func(ctx context.Context, req adc.MetricsRequest) (adc.Snapshot, error)
}

func (f *fakeAdmin) Metrics(ctx context.Context, req adc.MetricsRequest) (adc.Snapshot, error) {
	return f.metricsFn(ctx, req)
}
func (f *fakeAdmin) Health() health.Report {
	return health.Report{Component: "admin_console", Status: health.Healthy}
}

type fakeWorkbench struct {
	wbp.Service
	askFn func(ctx context.Context, req wbp.AskRequest) (wbp.AskResult, error)
}

func (f *fakeWorkbench) Ask(ctx context.Context, req wbp.AskRequest) (wbp.AskResult, error) {
	return f.askFn(ctx, req)
}
func (f *fakeWorkbench) Health() health.Report {
	return health.Report{Component: "workbench", Status: health.Healthy}
}

type fakeSessions struct {
	fn func(ctx context.Context, token string) (iam.Session, error)
}

func (f *fakeSessions) ValidateSession(ctx context.Context, token string) (iam.Session, error) {
	return f.fn(ctx, token)
}

// ---------- 夹具 ----------

func newTestServer(t *testing.T) (*Server, *fakePortal, *fakeAdmin, *fakeWorkbench, *fakeSessions) {
	t.Helper()
	fp := &fakePortal{}
	fa := &fakeAdmin{}
	fw := &fakeWorkbench{}
	fs := &fakeSessions{}
	s := New(Deps{Portal: fp, Admin: fa, Workbench: fw, Sessions: fs})
	return s, fp, fa, fw, fs
}

func do(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ---------- 测试 ----------

func TestLoginSetsHttpOnlyCookie(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.loginFn = func(_ context.Context, _ usp.LoginRequest) (usp.Session, error) {
		return usp.Session{Subject: "u-1", TenantID: "t-1", Token: "tk-1",
			ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/login", `{"account":"u-1","password":"x"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("登录应 200，实得 %d：%s", rec.Code, rec.Body)
	}
	cookie := rec.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, "aei_session=tk-1") || !strings.Contains(cookie, "HttpOnly") {
		t.Fatalf("应写 HttpOnly 会话 cookie：%s", cookie)
	}
}

func TestAssetsInjectsCookieToken(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.listAssetsFn = func(_ context.Context, req usp.AssetsRequest) (usp.Assets, error) {
		if req.SessionToken != "tk-abc" {
			t.Errorf("令牌应来自 cookie，实得 %q", req.SessionToken)
		}
		return usp.Assets{}, nil
	}
	rec := do(t, s.Handler(), "GET", "/api/portal/assets", "", map[string]string{
		"Cookie": "aei_session=tk-abc",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
}

func TestBearerFallback(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.listAssetsFn = func(_ context.Context, req usp.AssetsRequest) (usp.Assets, error) {
		if req.SessionToken != "tk-bearer" {
			t.Errorf("Bearer 应被提取，实得 %q", req.SessionToken)
		}
		return usp.Assets{}, nil
	}
	rec := do(t, s.Handler(), "GET", "/api/portal/assets", "", map[string]string{
		"Authorization": "Bearer tk-bearer",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d", rec.Code)
	}
}

func TestErrorMappingContractAndPlain(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.registerFn = func(_ context.Context, _ usp.RegisterRequest) (usp.Account, error) {
		return usp.Account{}, usp.ErrRegisterConflict
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/register", `{"account":"a","password":"x","idempotency_key":"k"}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("注册冲突应 409，实得 %d", rec.Code)
	}
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("错误体应为 JSON：%v", err)
	}
	if body.Error.Code != string(usp.ErrRegisterConflict.Code) || body.Error.Category != 409 {
		t.Fatalf("错误结构不符：%+v", body.Error)
	}

	// 非 AEI 错误：一律 500 通用结构，不泄细节
	fp.registerFn = func(_ context.Context, _ usp.RegisterRequest) (usp.Account, error) {
		return usp.Account{}, errors.New("db connection string host=secret.internal")
	}
	rec = do(t, s.Handler(), "POST", "/api/portal/register", `{"account":"a","password":"x","idempotency_key":"k"}`, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("内部错误应 500，实得 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret.internal") {
		t.Fatalf("内部细节不得泄给浏览器：%s", rec.Body)
	}
}

func TestBadJSONIs400(t *testing.T) {
	s, _, _, _, _ := newTestServer(t)
	rec := do(t, s.Handler(), "POST", "/api/portal/login", `{not json`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 JSON 应 400，实得 %d", rec.Code)
	}
}

func TestWorkbenchIdentityComesFromSession(t *testing.T) {
	s, _, _, fw, fs := newTestServer(t)
	fs.fn = func(_ context.Context, token string) (iam.Session, error) {
		if token != "tk-real" {
			t.Errorf("令牌应为 tk-real，实得 %q", token)
		}
		return iam.Session{Subject: "u-real", TenantID: "t-real"}, nil
	}
	fw.askFn = func(_ context.Context, req wbp.AskRequest) (wbp.AskResult, error) {
		if req.Subject != "u-real" || req.TenantID != "t-real" {
			t.Errorf("身份应被会话覆盖：subject=%q tenant=%q", req.Subject, req.TenantID)
		}
		return wbp.AskResult{}, nil
	}
	// 请求体里伪造的身份字段必须被无条件覆盖（与 C16 同一原则）
	rec := do(t, s.Handler(), "POST", "/api/workbench/ask",
		`{"subject":"attacker","tenant_id":"t-other","agent_id":"ag-1","question":"你好"}`,
		map[string]string{"Cookie": "aei_session=tk-real"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
}

func TestWorkbenchWithoutTokenIs401(t *testing.T) {
	s, _, _, _, fs := newTestServer(t)
	fs.fn = func(_ context.Context, _ string) (iam.Session, error) {
		t.Error("没有令牌时不应走到会话校验")
		return iam.Session{}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/workbench/ask", `{"question":"x"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺令牌应 401，实得 %d", rec.Code)
	}
}

func TestAdminMetricsQueryBinding(t *testing.T) {
	s, _, fa, _, _ := newTestServer(t)
	fa.metricsFn = func(_ context.Context, req adc.MetricsRequest) (adc.Snapshot, error) {
		if req.SessionToken != "tk-admin" {
			t.Errorf("令牌注入失败：%q", req.SessionToken)
		}
		if req.Window != adc.Window("24h") || req.Granularity != adc.Granularity("5m") {
			t.Errorf("查询参数绑定失败：%v / %v", req.Window, req.Granularity)
		}
		return adc.Snapshot{}, nil
	}
	rec := do(t, s.Handler(), "GET", "/api/admin/metrics?window=24h&granularity=5m", "",
		map[string]string{"Cookie": "aei_session=tk-admin"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
}

func TestRetireAgentIDComesFromPath(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.retireFn = func(_ context.Context, req usp.RetireAgentRequest) (usp.JobRef, error) {
		if req.AgentID != "ag-9" {
			t.Errorf("AgentID 应以路径为准，实得 %q", req.AgentID)
		}
		return usp.JobRef{}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/agents/ag-9/retire",
		`{"agent_id":"ag-other","confirm_token":"c","confirmed":true,"reason":"r","idempotency_key":"k"}`,
		map[string]string{"Cookie": "aei_session=tk-1"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实得 %d：%s", rec.Code, rec.Body)
	}
}

// 退役的第一步：取确认令牌。与 retire 同一条规矩——
// 目标以路径为准；回 200（同步、当场给终值），与提交的 202 区分开。
func TestPrepareRetireAgentIDComesFromPath(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.prepareFn = func(_ context.Context, req usp.ConfirmRetireRequest) (usp.ConfirmRetireReply, error) {
		if req.AgentID != "ag-9" {
			t.Errorf("AgentID 应以路径为准，实得 %q", req.AgentID)
		}
		if req.PurgeData {
			t.Errorf("purge_data 应原样透传（这里是 false），实得 true")
		}
		return usp.ConfirmRetireReply{
			Token: "tk", AgentID: req.AgentID, Name: "助手", Version: 3, PurgeData: req.PurgeData,
		}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/agents/ag-9/retire/prepare",
		`{"agent_id":"ag-other","purge_data":false}`,
		map[string]string{"Cookie": "aei_session=tk-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
	// 回执里的版本必须原样出去：界面靠它回答「你退的是哪一版」，
	// 少写字段不会让任何东西报错，只会让那一行永远空着。
	var got usp.ConfirmRetireReply
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("回执解析失败：%v", err)
	}
	if got.Version != 3 || got.Token != "tk" || got.Name != "助手" {
		t.Fatalf("确认信息应原样写出去：%+v", got)
	}
}

// 命名与启停：与 retire 同一条规矩——目标以路径为准，
// 请求体里的 agent_id 白填；不同点在回包：同步操作当场回 200，没有任务号。
func TestUpdateAgentIDComesFromPath(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.updateFn = func(_ context.Context, req usp.UpdateAgentRequest) (agm.Result, error) {
		if req.AgentID != "ag-9" {
			t.Errorf("AgentID 应以路径为准，实得 %q", req.AgentID)
		}
		if req.Name == nil || *req.Name != "助手" {
			t.Errorf("name 补丁未透传：%+v", req.Name)
		}
		return agm.Result{OK: true, Op: agm.OpUpdate, AgentID: req.AgentID, Version: 2}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/agents/ag-9/update",
		`{"agent_id":"ag-other","name":"助手","reason":"起个名字"}`,
		map[string]string{"Cookie": "aei_session=tk-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
}

func TestTransitAgentIDComesFromPath(t *testing.T) {
	s, fp, _, _, _ := newTestServer(t)
	fp.transitFn = func(_ context.Context, req usp.TransitAgentRequest) (agm.Result, error) {
		if req.AgentID != "ag-9" {
			t.Errorf("AgentID 应以路径为准，实得 %q", req.AgentID)
		}
		if req.To != "suspended" {
			t.Errorf("目标状态未透传，实得 %q", req.To)
		}
		return agm.Result{OK: true, Op: agm.OpTransit, AgentID: req.AgentID, State: "suspended"}, nil
	}
	rec := do(t, s.Handler(), "POST", "/api/portal/agents/ag-9/transit",
		`{"agent_id":"ag-other","to":"suspended","reason":"暂停使用","idempotency_key":"k-1"}`,
		map[string]string{"Cookie": "aei_session=tk-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实得 %d：%s", rec.Code, rec.Body)
	}
}

func TestSPAFallbackServesAppShell(t *testing.T) {
	s, _, _, _, _ := newTestServer(t)
	rec := do(t, s.Handler(), "GET", "/portal/agents/create", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("SPA 路由应回退 index.html，实得 %d", rec.Code)
	}
	// web/ 里的 index.html 由 make console 从 console/dist 复制而来（F2 起前端已构建，
	// 占位页时代结束）；应用壳的恒定标记是 #root 挂载点。
	if !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Fatalf("SPA 回退应给出应用壳（#root），实得：%.120s", rec.Body.String())
	}
	// API 前缀不回退
	rec = do(t, s.Handler(), "GET", "/api/nonexistent", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知 API 应 404，实得 %d", rec.Code)
	}
}

func TestStaticCacheControl(t *testing.T) {
	s, _, _, _, _ := newTestServer(t)
	// SPA 路由回退到 index.html，是入口清单，必须 no-store：
	// 否则浏览器缓存旧 HTML → 一直引用旧 hash 的 JS → 修复后的界面永远不生效。
	rec := do(t, s.Handler(), "GET", "/portal/experience", "", nil)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("SPA 回退入口应 no-store，实得 %q", got)
	}
	// 直接请求 index.html 同理。
	rec = do(t, s.Handler(), "GET", "/index.html", "", nil)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("index.html 应 no-store，实得 %q", got)
	}
	// 带 hash 的产物可长缓存；名字随内容变，不存在旧内容复用问题。
	// 从 embed 里动态找一个真实的 assets 文件，避免硬编码 hash——
	// 前端每次换代 hash 都变，写死会让这条测试在换代后误报。
	var assetPath string
	_ = fs.WalkDir(webFS, "web/assets", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && assetPath == "" {
			assetPath = p
		}
		return nil
	})
	if assetPath == "" {
		t.Fatal("embed 中没有 assets 产物，无法验证长缓存")
	}
	rec = do(t, s.Handler(), "GET", "/"+strings.TrimPrefix(assetPath, "web/"), "", nil)
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("带 hash 产物应长缓存 immutable（%s），实得 %q", assetPath, got)
	}
	// 明确是 .js 资源但文件不存在时如实 404，不回退 HTML——
	// 缓存旧 HTML 的浏览器请求旧 hash 的 JS 时应直接失败，而不是拿到 HTML 白屏。
	rec = do(t, s.Handler(), "GET", "/assets/index-OLD_HASH.js", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("缺失的 .js 资源应 404，实得 %d", rec.Code)
	}
}

func TestStaticMethodGuard(t *testing.T) {
	s, _, _, _, _ := newTestServer(t)
	rec := do(t, s.Handler(), "DELETE", "/index.html", "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("静态资源非 GET 应 405，实得 %d", rec.Code)
	}
}

func TestHealthAggregates(t *testing.T) {
	s, _, _, _, _ := newTestServer(t)
	rec := do(t, s.Handler(), "GET", "/api/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("健康汇总应 200，实得 %d", rec.Code)
	}
}
