package boot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	gwx "github.com/aei/aei/internal/interaction/gateway/contract"
	"github.com/aei/aei/internal/platform/health"
)

// gatewayKey 给一个服务主体建号并发一把 API 密钥。
//
// 为什么要建号而不是直接发密钥：密钥换出来的会话要带租户，
// 而租户在签发那一刻从账号上取。没有账号的密钥能认证过、
// 但租户是空的——隔离那一关会当场拒掉，看起来像「网关坏了」。
func gatewayKey(t *testing.T, sys *System, subject string) string {
	t.Helper()
	ctx := context.Background()
	if err := sys.IAM.CreateAccount(ctx, subject, "P@ss-Openapi-2026", "t-1", []string{"tenant_admin"}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	key, err := sys.IAM.IssueAPIKey(ctx, iam.APIKeyRequest{
		Subject: subject, Scopes: []iam.Scope{iam.ScopeInvoke}, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("IssueAPIKey: %v", err)
	}
	if key.Secret == "" {
		t.Fatal("签发的密钥是空的")
	}
	return key.Secret
}

// gatewayCode 取错误码。
func gatewayCode(t *testing.T, err error) string {
	t.Helper()
	return creatorCode(t, err)
}

// gatewayInvoke 一次合法调用（目标由 C14 真建出来）。
//
// 入参用 `value` 而不是 `question`：网关的 `input` 是**接口体原样透传**，
// 里面该有哪些键由这个 Agent 的流程入口约定决定（装配生成的流程引用
// `${input.value}`，见 `rtm.DefaultPrompt`）。网关不替调用方编键——
// 它编的那个键会与流程要的那个键悄悄分叉，而两边看起来都对。
func gatewayInvoke(apiKey, agentID string) gwx.InvokeRequest {
	return gwx.InvokeRequest{
		APIKey:   apiKey,
		AgentID:  agentID,
		TenantID: "t-1",
		Input:    map[string]any{"value": "给我本周摘要"},
		TraceID:  "tr-openapi-1",
	}
}

// TestGatewayIsWired 开放接口网关（C16）已接进系统。
func TestGatewayIsWired(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)
	if sys.Gateway == nil || sys.Gateway.Service == nil {
		t.Fatal("C16 未装配")
	}

	rep := sys.Gateway.Health()
	if rep.Status == health.Down {
		t.Fatalf("全装配时不该有 down 项：%+v", rep.Checks)
	}
	// 单机形态下流式通道不装配（C17 没有流），它在 C16 侧只影响
	// 「要了流能不能给」——因此这里要求的是「没有任何一项 down」，
	// 不是「全绿」；同时**十二项都要点得出名字**
	names := map[string]health.Status{}
	for _, c := range rep.Checks {
		if c.Status == health.Down {
			t.Errorf("%s 不应为 down：%s", c.Name, c.Detail)
		}
		names[c.Name] = c.Status
	}
	for _, n := range []string{
		"store", "executor", "isolator", "authorizer", "agents",
		"quota", "secrets", "dispatcher", "streamer", "localizer", "auditor",
	} {
		if _, ok := names[n]; !ok {
			t.Fatalf("健康态缺 %s：%+v", n, names)
		}
	}
	// 流式这一项必须**如实报降级**，而不是悄悄消失
	if got := names["streamer"]; got != health.Degraded {
		t.Fatalf("streamer 应为 degraded（单机形态没有流），实得 %s", got)
	}

	// 整机健康要带上 C16
	found := false
	for _, c := range sys.Health().Checks {
		if c.Name == gwx.Component {
			found = true
		}
	}
	if !found {
		t.Error("整机健康报告里没有 C16")
	}
}

// TestGatewayInvokeThroughSystem 端到端：真密钥 → C26 认证 → C22 隔离
// → C26 授权（execute）→ 旧C34 占位 → C14 台账 → C17 执行 → 台账 → 审计。
func TestGatewayInvokeThroughSystem(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)

	agentID := workbenchAgent(t, sys) // 目标由 C14 真建出来
	apiKey := gatewayKey(t, sys, "svc-openapi")
	ctx := context.Background()

	resp, err := sys.Gateway.Service.Invoke(ctx, gatewayInvoke(apiKey, agentID))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if resp.TaskID == "" {
		t.Fatal("没有返回任务标识")
	}
	if resp.State != gwx.StateSucceeded {
		t.Fatalf("开发态回显引擎应跑通，实得状态 %s（%s）", resp.State, resp.Error)
	}

	// 台账里查得到，且归属是**凭据换出来的那个主体**
	view, err := sys.Gateway.Service.GetTask(ctx, gwx.GetTaskRequest{
		APIKey: apiKey, TaskID: resp.TaskID, TenantID: "t-1",
	})
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if view.AgentID != agentID {
		t.Fatalf("台账里的 Agent：期望 %s，实得 %s", agentID, view.AgentID)
	}
	if view.TenantID != "t-1" {
		t.Fatalf("台账里的租户：期望 t-1，实得 %s", view.TenantID)
	}

	// Lite：创建/提交幂等已彻底删除（旧C34 不在保留集），同键再次调用是一次新任务。
	again, err := sys.Gateway.Service.Invoke(ctx, gatewayInvoke(apiKey, agentID))
	if err != nil {
		t.Fatalf("再次提交：%v", err)
	}
	if again.TaskID == resp.TaskID {
		t.Fatalf("Lite 不做幂等重放，两次调用应是两个任务：%s", resp.TaskID)
	}
}

// TestGatewayRejectsUnknownAgentThroughSystem 不存在的 Agent 一律 404。
//
// 这条是「目标存在」那一步真的接上了的证据：不接的话，随便写一个
// 标识也会跑通，而审计会把它记在一个根本不存在的 Agent 名下。
func TestGatewayRejectsUnknownAgentThroughSystem(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)

	apiKey := gatewayKey(t, sys, "svc-openapi")
	_, err = sys.Gateway.Service.Invoke(context.Background(),
		gatewayInvoke(apiKey, "agent-does-not-exist"))
	if got := gatewayCode(t, err); got != string(gwx.ErrAgentNotFound.Code) {
		t.Fatalf("不存在的 Agent：期望 %s，实得 %s", gwx.ErrAgentNotFound.Code, got)
	}
}

// TestGatewayRejectsBadKeyAndCreateIntentThroughSystem 两条红线在真系统上成立。
func TestGatewayRejectsBadKeyAndCreateIntentThroughSystem(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)

	agentID := workbenchAgent(t, sys)
	ctx := context.Background()

	// 瞎编的密钥：C26 认不出来 ⇒ 401，**绝不降级为匿名**
	_, err = sys.Gateway.Service.Invoke(ctx, gatewayInvoke("aei_sk_not-a-real-key", agentID))
	if got := gatewayCode(t, err); got != string(gwx.ErrUnauthorized.Code) {
		t.Fatalf("坏密钥：期望 %s，实得 %s", gwx.ErrUnauthorized.Code, got)
	}

	// 一把合法密钥也不能拿来创建 Agent：这个形状在网关里不存在
	apiKey := gatewayKey(t, sys, "svc-openapi")
	req := gatewayInvoke(apiKey, agentID)
	req.Intent = "create"
	_, err = sys.Gateway.Service.Invoke(ctx, req)
	if got := gatewayCode(t, err); got != string(gwx.ErrNotPermitted.Code) {
		t.Fatalf("创建意图：期望 %s，实得 %s", gwx.ErrNotPermitted.Code, got)
	}
}

// TestGatewayStreamIsRefusedThroughSystem 单机形态要流 ⇒ 明确拒绝，不给假端点。
func TestGatewayStreamIsRefusedThroughSystem(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)

	agentID := workbenchAgent(t, sys)
	apiKey := gatewayKey(t, sys, "svc-openapi")
	ctx := context.Background()
	resp, err := sys.Gateway.Service.Invoke(ctx, gatewayInvoke(apiKey, agentID))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	_, err = sys.Gateway.Service.OpenStream(ctx, gwx.StreamRequest{
		APIKey: apiKey, AgentID: agentID, TaskID: resp.TaskID, TenantID: "t-1",
	})
	if got := gatewayCode(t, err); got != string(gwx.ErrStreamUnavailable.Code) {
		t.Fatalf("要流：期望 %s，实得 %s", gwx.ErrStreamUnavailable.Code, got)
	}
}

// TestGatewaySubscribeLifecycleThroughSystem 订阅的登记、去重、吊销。
func TestGatewaySubscribeLifecycleThroughSystem(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sys.Close()
	seedStandards(t, sys)

	agentID := workbenchAgent(t, sys)
	apiKey := gatewayKey(t, sys, "svc-openapi")
	ctx := context.Background()
	subReq := gwx.SubscribeRequest{
		APIKey: apiKey, AgentID: agentID, TenantID: "t-1",
		CallbackURL: "https://cb.example.com/aei", SecretRef: "cb/agent-1",
		Events: []gwx.EventType{gwx.EventSucceeded, gwx.EventFailed},
	}
	sub, err := sys.Gateway.Service.Subscribe(ctx, subReq)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if sub.Status != gwx.SubActive {
		t.Fatalf("新订阅应为 active，实得 %s", sub.Status)
	}

	// 同一 Agent + 同一地址不重复登记：否则一次事件会被推两遍
	dup, err := sys.Gateway.Service.Subscribe(ctx, subReq)
	if err != nil {
		t.Fatalf("重复 Subscribe: %v", err)
	}
	if dup.SubscriptionID != sub.SubscriptionID {
		t.Fatalf("同一地址登记出了两条订阅：%s vs %s", sub.SubscriptionID, dup.SubscriptionID)
	}

	// 内网地址在落库之前就被挡住
	bad := subReq
	bad.CallbackURL = "http://169.254.169.254/latest/meta-data"
	_, err = sys.Gateway.Service.Subscribe(ctx, bad)
	if got := gatewayCode(t, err); got != string(gwx.ErrCallbackURLInvalid.Code) {
		t.Fatalf("内网回调地址：期望 %s，实得 %s", gwx.ErrCallbackURLInvalid.Code, got)
	}

	// 真跑一次调用：结果状态落一条待投递事件
	resp, err := sys.Gateway.Service.Invoke(ctx, gatewayInvoke(apiKey, agentID))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	events, err := sys.Gateway.Service.ListEvents(ctx, gwx.ListEventsRequest{
		APIKey: apiKey, AgentID: agentID, TenantID: "t-1",
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 1 || events[0].TaskID != resp.TaskID {
		t.Fatalf("一次调用应落一条事件，实得 %+v", events)
	}
	if events[0].Type != gwx.EventSucceeded || events[0].State != gwx.DeliveryPending {
		t.Fatalf("事件应为「成功·待投递」，实得 %s/%s", events[0].Type, events[0].State)
	}

	// 刻意不给 `cb/` 下的密钥：**取不到签名密钥就拒绝投递**，
	// 绝不发明文为零的签名送出去
	_, err = sys.Gateway.Service.Deliver(ctx, gwx.DeliverRequest{EventID: events[0].EventID})
	if got := gatewayCode(t, err); got != string(gwx.ErrSignatureInvalid.Code) {
		t.Fatalf("无签名密钥：期望 %s，实得 %s", gwx.ErrSignatureInvalid.Code, got)
	}

	// 吊销：**只吊销不删除**，台账里查得到且状态为 revoked
	revoked, err := sys.Gateway.Service.Unsubscribe(ctx, gwx.UnsubscribeRequest{
		APIKey: apiKey, SubscriptionID: sub.SubscriptionID, TenantID: "t-1", Reason: "不再需要",
	})
	if err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}
	if revoked.Status != gwx.SubRevoked {
		t.Fatalf("吊销后状态：期望 revoked，实得 %s", revoked.Status)
	}
	list, err := sys.Gateway.Service.ListSubscriptions(ctx, gwx.ListSubscriptionsRequest{
		APIKey: apiKey, AgentID: agentID, TenantID: "t-1",
	})
	if err != nil {
		t.Fatalf("ListSubscriptions: %v", err)
	}
	if len(list) != 1 || list[0].Status != gwx.SubRevoked {
		t.Fatalf("台账里应留一条已吊销的订阅，实得 %+v", list)
	}
}

// ---------- 回调投递适配器 ----------
//
// 这一组直接测 `gatewayDispatcher`：走 `Deliver` 需要一条已登记订阅 +
// `cb/` 下的真密钥，且会真的往外发 HTTP。适配器本身的四条行为
// （2xx 算送达、5xx 值不值得重试、4xx 不值得、**不跟随重定向**）
// 在这里逐条钉住。

func TestGatewayDispatcherClassifiesResponses(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantOK    bool
		wantRetry bool
	}{
		{"200 算送达", http.StatusOK, true, false},
		{"204 也算送达", http.StatusNoContent, true, false},
		{"500 值得重试", http.StatusInternalServerError, false, true},
		{"429 值得重试", http.StatusTooManyRequests, false, true},
		{"404 不值得重试", http.StatusNotFound, false, false},
		{"400 不值得重试", http.StatusBadRequest, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// 签名与时间戳必须都在头上：对端就是靠这两个头验票的
				if r.Header.Get(gwx.HeaderSignature) == "" || r.Header.Get(gwx.HeaderTimestamp) == "" {
					t.Errorf("投递时缺签名头：sig=%q ts=%q",
						r.Header.Get(gwx.HeaderSignature), r.Header.Get(gwx.HeaderTimestamp))
				}
				w.WriteHeader(c.status)
			}))
			defer srv.Close()

			out, err := newGatewayDispatcher().Send(context.Background(), gwx.DispatchRequest{
				URL: srv.URL,
				Envelope: gwx.EventEnvelope{
					EventID: "ev-1", Type: gwx.EventSucceeded,
					Ts: time.Now(), Signature: "sig",
				},
				Timeout: 2 * time.Second,
			})
			if err != nil {
				t.Fatalf("投递不该报错（失败由结果表达）：%v", err)
			}
			if out.OK != c.wantOK {
				t.Fatalf("OK：期望 %v，实得 %v（%s）", c.wantOK, out.OK, out.Error)
			}
			if !out.OK && out.Retryable != c.wantRetry {
				t.Fatalf("Retryable：期望 %v，实得 %v（状态 %s）", c.wantRetry, out.Retryable, out.Status)
			}
		})
	}
}

// TestGatewayDispatcherDoesNotFollowRedirects 一个 302 不能把 SSRF 判据绕过去。
//
// 订阅时判的是原始地址；对端回一个 `302 → http://127.0.0.1:...` 的话，
// 若投递器跟着跳，前面那三条判据当场作废。拦截点必须落在真正发出去的那一跳上。
func TestGatewayDispatcherDoesNotFollowRedirects(t *testing.T) {
	hit := 0
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit++
		w.WriteHeader(http.StatusOK)
	}))
	defer inner.Close()

	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inner.URL+"/steal", http.StatusFound)
	}))
	defer outer.Close()

	out, err := newGatewayDispatcher().Send(context.Background(), gwx.DispatchRequest{
		URL:      outer.URL,
		Envelope: gwx.EventEnvelope{EventID: "ev-1", Type: gwx.EventSucceeded, Ts: time.Now()},
		Timeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("投递不该报错：%v", err)
	}
	if hit != 0 {
		t.Fatalf("投递器跟着重定向走了 %d 次——SSRF 判据被绕过", hit)
	}
	if out.OK {
		t.Fatal("302 不该算送达")
	}
	if !strings.Contains(out.Status, "302") {
		t.Fatalf("应把对端的状态如实带回来，实得 %q", out.Status)
	}
}

// TestGatewayDispatcherReportsUnreachable 连不上 = 没送到、可重试。
func TestGatewayDispatcherReportsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // 关掉之后再投

	out, err := newGatewayDispatcher().Send(context.Background(), gwx.DispatchRequest{
		URL:      url,
		Envelope: gwx.EventEnvelope{EventID: "ev-1", Type: gwx.EventSucceeded, Ts: time.Now()},
		Timeout:  time.Second,
	})
	if err != nil {
		t.Fatalf("连不上不该报错（由结果表达）：%v", err)
	}
	if out.OK {
		t.Fatal("连不上却算送达")
	}
	if !out.Retryable || out.Error == "" {
		t.Fatalf("连不上应可重试并带原因，实得 %+v", out)
	}
}
