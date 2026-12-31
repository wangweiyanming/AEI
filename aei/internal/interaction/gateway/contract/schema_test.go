package contract

import (
	"strings"
	"testing"

	perrors "github.com/aei/aei/internal/platform/errors"
)

// codeOf 取一个错误的码；非 `perrors.Error` 一律返回空串（测试里点名用）。
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

// validInvoke 构造一个合法的最小调用请求（各条用例在此之上改一处）。
func validInvoke() InvokeRequest {
	return InvokeRequest{
		APIKey:   "aei_sk_test_0001",
		AgentID:  "a-1",
		TenantID: "t-1",
		Input:    map[string]any{"question": "hi"},
	}
}

// ---------- Invoke ----------

func TestInvokeAcceptsMinimalValidRequest(t *testing.T) {
	req := validInvoke()
	req.Normalize()
	if err := req.Validate(); err != nil {
		t.Fatalf("最小合法请求应通过，实得 %v", err)
	}
}

// TestInvokeRejectsCreateIntent 创建意图报 403（红线）。
func TestInvokeRejectsCreateIntent(t *testing.T) {
	req := validInvoke()
	req.Intent = "create"
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrNotPermitted.Code) {
		t.Fatalf("创建意图应报 %s，实得 %s", ErrNotPermitted.Code, got)
	}
}

// TestInvokeCreateGateIsFirst 创建闸门排在参数校验之前。
//
// 一个既想创建、又缺参数的请求，必须报「不许创建」而不是「参数不对」——
// 后者会让调用方照着提示把参数补齐，然后再撞一次同一条红线
func TestInvokeCreateGateIsFirst(t *testing.T) {
	req := InvokeRequest{Intent: "create"} // agent_id / tenant_id / key 全空
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrNotPermitted.Code) {
		t.Fatalf("应优先报 %s，实得 %s", ErrNotPermitted.Code, got)
	}
}

func TestInvokeValidatesEveryFieldByName(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*InvokeRequest)
		want string
	}{
		{"缺主体凭据", func(r *InvokeRequest) { r.APIKey = " " }, string(ErrNoCredential.Code)},
		{"缺 agent", func(r *InvokeRequest) { r.AgentID = "" }, string(ErrBadRequest.Code)},
		{"缺租户", func(r *InvokeRequest) { r.TenantID = "" }, string(ErrBadRequest.Code)},
		{"缺入参", func(r *InvokeRequest) { r.Input = nil }, string(ErrBadRequest.Code)},
		{"空串入参", func(r *InvokeRequest) { r.Input = "  " }, string(ErrBadRequest.Code)},
		{"空容器入参", func(r *InvokeRequest) { r.Input = map[string]any{} }, string(ErrBadRequest.Code)},
		{"回调协议非法", func(r *InvokeRequest) { r.CallbackURL = "ftp://h/cb" }, string(ErrCallbackURLInvalid.Code)},
		{"回调指向内网", func(r *InvokeRequest) { r.CallbackURL = "http://10.0.0.1/cb" }, string(ErrCallbackURLInvalid.Code)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := validInvoke()
			c.mut(&req)
			req.Normalize()
			if got := codeOf(req.Validate()); got != c.want {
				t.Fatalf("应报 %s，实得 %s", c.want, got)
			}
		})
	}
}

// TestInvokeNormalizeKeepsInvalidValues 归一化不剔非法值。
//
// 归一化里悄悄清掉非法值之后，调用方拿到的是「请求被接受了」的错觉，
// 而真正的错误被抹掉了——校验的存在意义就是把它点出来
func TestInvokeNormalizeKeepsInvalidValues(t *testing.T) {
	req := validInvoke()
	req.AgentID = ""
	req.Normalize()
	if req.AgentID != "" {
		t.Fatal("归一化不应补值")
	}
	if err := req.Validate(); err == nil {
		t.Fatal("非法值应被 Validate 点名")
	}
}

func TestInvokeNormalizeTrimsAndLowersIntent(t *testing.T) {
	req := validInvoke()
	req.APIKey = "  k  "
	req.Intent = "  Invoke  "
	req.Normalize()
	if req.APIKey != "k" {
		t.Errorf("APIKey 应去空白，实得 %q", req.APIKey)
	}
	if req.Intent != "invoke" {
		t.Errorf("Intent 应去空白并转小写，实得 %q", req.Intent)
	}
}

// ---------- GetTask / Stream ----------

func TestGetTaskValidatesTaskIDAndTenant(t *testing.T) {
	req := GetTaskRequest{APIKey: "k", TaskID: "t-1", TenantID: "tn-1"}
	req.Normalize()
	if err := req.Validate(); err != nil {
		t.Fatalf("合法请求应通过，实得 %v", err)
	}
	req.TaskID = ""
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 task_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.TaskID = "t-1"
	req.TenantID = ""
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 tenant_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.TenantID = "tn-1"
	req.APIKey = ""
	if got := codeOf(req.Validate()); got != string(ErrNoCredential.Code) {
		t.Errorf("缺 API Key 应报 %s，实得 %s", ErrNoCredential.Code, got)
	}
}

func TestStreamValidatesTaskIDAndTenant(t *testing.T) {
	req := StreamRequest{APIKey: "k", AgentID: "a-1", TaskID: "t-1", TenantID: "tn-1"}
	req.Normalize()
	if err := req.Validate(); err != nil {
		t.Fatalf("合法请求应通过，实得 %v", err)
	}
	req.AgentID = ""
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 agent_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.AgentID = "a-1"
	req.TaskID = ""
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 task_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.TaskID = "t-1"
	req.TenantID = ""
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 tenant_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.TenantID = "tn-1"
	req.APIKey = ""
	if got := codeOf(req.Validate()); got != string(ErrNoCredential.Code) {
		t.Errorf("缺 API Key 应报 %s，实得 %s", ErrNoCredential.Code, got)
	}
}

// ---------- 订阅 ----------

func TestSubscribeRequiresValidURL(t *testing.T) {
	req := SubscribeRequest{
		APIKey: "k", AgentID: "a-1", TenantID: "tn-1",
		CallbackURL: "https://example.com/cb",
		SecretRef:   "vault://gw/sig/1",
	}
	req.Normalize()
	if err := req.Validate(); err != nil {
		t.Fatalf("合法订阅应通过，实得 %v", err)
	}
	req.CallbackURL = "http://169.254.169.254/"
	if got := codeOf(req.Validate()); got != string(ErrCallbackURLInvalid.Code) {
		t.Errorf("元数据端点地址应被拒，实得 %s", got)
	}
}

func TestSubscribeRequiresSecretRef(t *testing.T) {
	req := SubscribeRequest{
		APIKey: "k", AgentID: "a-1", TenantID: "tn-1",
		CallbackURL: "https://example.com/cb",
	}
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 secret_ref 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
}

// TestSubscribeNormalizeDedupsAndSortsEvents 事件清单去重并排序。
//
// 为什么要排序：订阅清单会参与指纹计算（幂等冲突比对），
// 顺序不同但内容相同的两次订阅必须判成同一个
func TestSubscribeNormalizeDedupsAndSortsEvents(t *testing.T) {
	req := SubscribeRequest{
		APIKey: "k", AgentID: "a-1", TenantID: "tn-1",
		CallbackURL: "https://example.com/cb", SecretRef: "vault://x",
		Events: []EventType{EventSucceeded, EventQueued, EventSucceeded, EventType("bogus")},
	}
	req.Normalize()
	want := []EventType{EventQueued, EventSucceeded}
	if len(req.Events) != len(want) {
		t.Fatalf("应剩 %d 项，实得 %d", len(want), len(req.Events))
	}
	for i := range want {
		if req.Events[i] != want[i] {
			t.Errorf("第 %d 项：实得 %s，期望 %s", i, req.Events[i], want[i])
		}
	}
}

func TestUnsubscribeRequiresReason(t *testing.T) {
	req := UnsubscribeRequest{APIKey: "k", SubscriptionID: "s-1", TenantID: "tn-1"}
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺原因应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.Reason = "密钥轮换"
	if err := req.Validate(); err != nil {
		t.Errorf("补上原因后应通过，实得 %v", err)
	}
}

// ---------- 投递 ----------

func TestDeliverRequiresEventID(t *testing.T) {
	req := DeliverRequest{}
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Fatalf("缺 event_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	req.EventID = " e-1 "
	req.Normalize()
	if req.EventID != "e-1" {
		t.Errorf("应去空白，实得 %q", req.EventID)
	}
	if err := req.Validate(); err != nil {
		t.Errorf("补上后应通过，实得 %v", err)
	}
}

func TestReplayRequiresReason(t *testing.T) {
	req := ReplayRequest{EventID: "e-1"}
	req.Normalize()
	if got := codeOf(req.Validate()); got != string(ErrBadRequest.Code) {
		t.Fatalf("缺原因应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
}

// ---------- 列表 ----------

func TestListRequestsNormalizeLimits(t *testing.T) {
	le := ListEventsRequest{TenantID: "tn-1", Limit: 9999}
	le.Normalize()
	if le.Limit != MaxListLimit {
		t.Errorf("事件列表上限：实得 %d，期望 %d", le.Limit, MaxListLimit)
	}
	ls := ListSubscriptionsRequest{AgentID: "a-1", TenantID: "tn-1"}
	ls.Normalize()
	if ls.Limit != DefaultListLimit {
		t.Errorf("订阅列表缺省：实得 %d，期望 %d", ls.Limit, DefaultListLimit)
	}
}

func TestListRequestsValidateStateAndTenant(t *testing.T) {
	le := ListEventsRequest{APIKey: "k", TenantID: "tn-1", State: DeliveryState("weird")}
	le.Normalize()
	if got := codeOf(le.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("非法状态应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	le.State = DeliveryDead
	if err := le.Validate(); err != nil {
		t.Errorf("合法状态应通过，实得 %v", err)
	}
	le.APIKey = ""
	if got := codeOf(le.Validate()); got != string(ErrNoCredential.Code) {
		t.Errorf("缺 API Key 应报 %s，实得 %s", ErrNoCredential.Code, got)
	}
}

func TestListSubscriptionsRequiresAgentAndTenant(t *testing.T) {
	ls := ListSubscriptionsRequest{APIKey: "k", TenantID: "tn-1"}
	ls.Normalize()
	if got := codeOf(ls.Validate()); got != string(ErrBadRequest.Code) {
		t.Errorf("缺 agent_id 应报 %s，实得 %s", ErrBadRequest.Code, got)
	}
	ls.AgentID = "a-1"
	if err := ls.Validate(); err != nil {
		t.Errorf("补齐后应通过，实得 %v", err)
	}
}

// ---------- 回调地址判据 ----------

// TestCallbackURLRejectsLoopbackLiteralNames 文本形式的回环也要拒。
//
// 只判 IP 段会漏掉 `localhost` 这类写法——而对端填的往往就是这种
func TestCallbackURLRejectsLoopbackLiteralNames(t *testing.T) {
	for _, raw := range []string{
		"http://localhost/cb",
		"http://LOCALHOST/cb",
		"http://a.b.localhost/cb",
		"http://svc.local/cb",
	} {
		if err := ValidateCallbackURL(raw); err == nil {
			t.Errorf("%q 应被拒", raw)
		}
	}
}

func TestCallbackURLRejectsMalformed(t *testing.T) {
	for _, raw := range []string{
		"://bad",
		"http://[::1",
		"ht tp://a/cb",
	} {
		if err := ValidateCallbackURL(raw); err == nil {
			t.Errorf("%q 应被拒", raw)
		}
	}
}

// ---------- 指纹 ----------

func TestFingerprintDiffersAcrossTypes(t *testing.T) {
	a, err := fingerprint([]int{1, 2})
	if err != nil {
		t.Fatalf("指纹失败：%v", err)
	}
	b, err := fingerprint([]string{"1", "2"})
	if err != nil {
		t.Fatalf("指纹失败：%v", err)
	}
	if a == b {
		t.Error("不同类型的同一字面序列不应取到同一指纹")
	}
}

func TestCredentialFPIsShortAndHex(t *testing.T) {
	fp := CredentialFP("k")
	if len(fp) != 16 {
		t.Errorf("指纹长度应为 16（8 字节 hex），实得 %d", len(fp))
	}
	if strings.TrimFunc(fp, func(r rune) bool {
		return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
	}) != "" {
		t.Errorf("指纹应为小写 hex：%s", fp)
	}
}

// ---------- 取词 ----------

func TestTraceKeyHasDomainPrefix(t *testing.T) {
	if !strings.HasPrefix(TraceKeyOf(), "gateway.") {
		t.Errorf("取词键前缀不对：%s", TraceKeyOf())
	}
}

func TestRecoveryKeyCoversFailClosedCodes(t *testing.T) {
	for _, c := range []perrors.Code{
		ErrUnauthorized.Code, ErrNotPermitted.Code, ErrThrottled.Code,
		ErrExecutorUnavailable.Code, ErrSignatureInvalid.Code,
	} {
		k := RecoveryKeyOf(c)
		if !strings.HasPrefix(k, "gateway.recovery.") {
			t.Errorf("取词键前缀不对：%s", k)
		}
	}
}
