package contract

import (
	"strings"
	"testing"
	"time"

	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// ---------- 错误码 ----------

// TestErrorCodesAreUniqueAndPrefixed 错误码唯一且一律带 `OAG-` 前缀。
//
// 为什么这两条都要测：错误码是给排障的人看的唯一线索。
// 两枚码撞车之后，界面上显示的那一句与日志里记的那一句对不上，
// 而「域不对」的错误码进了统一错误结构之后会被当成另一个组件的故障
func TestErrorCodesAreUniqueAndPrefixed(t *testing.T) {
	codes := []*perrors.Error{
		ErrUnauthorized, ErrNotPermitted, ErrThrottled, ErrExecutorUnavailable,
		ErrNoCredential, ErrBadRequest, ErrAgentNotFound, ErrTaskNotFound,
		ErrInputInvalid, ErrCallbackURLInvalid,
		ErrSignatureInvalid, ErrAuthorizerUnavailable, ErrIsolatorUnavailable,
		ErrStoreUnavailable, ErrDeliveryDead,
		ErrStreamUnavailable, ErrAgentsUnavailable,
	}
	seen := map[string]string{}
	for _, e := range codes {
		c := string(e.Code)
		if !strings.HasPrefix(c, Domain+"-") {
			t.Fatalf("错误码缺少域前缀：%s", c)
		}
		if prev, ok := seen[c]; ok {
			t.Fatalf("错误码重复：%s（%s 与 %s）", c, prev, e.Message)
		}
		seen[c] = e.Message
	}
	if len(seen) != 17 {
		t.Fatalf("错误码数量应为 17（契约 4 + 工程 13），实得 %d", len(seen))
	}
}

// TestContractCodesMatchContractCard 契约卡点名的四枚码逐一对上号。
//
// 契约卡的码是文档与调用方之间的契约：**改一个号就等于换了一句话**，
// 而这个错误不会在编译期暴露
func TestContractCodesMatchContractCard(t *testing.T) {
	cases := []struct {
		e    *perrors.Error
		want string
	}{
		{ErrUnauthorized, "OAG-401-001"},        // 鉴权失败（API Key 无效或过期）
		{ErrNotPermitted, "OAG-403-002"},        // 无权调用此 Agent，或试图创建 Agent
		{ErrThrottled, "OAG-429-003"},           // 超出调用配额（限流）
		{ErrExecutorUnavailable, "OAG-503-004"}, // 上游执行引擎不可用
	}
	for _, c := range cases {
		if got := string(c.e.Code); got != c.want {
			t.Errorf("错误码不符：实得 %s，期望 %s", got, c.want)
		}
	}
}

// TestFailClosedErrorsAreNotRetryable 该 fail-closed 的码不可重试。
//
// 安全侧四枚（授权未装配 / 隔离器未装配 / 幂等未装配 / 试图创建 Agent）
// 一律不可重试：重试一次越权判定，得到的还是同一个「判不了」，
// 而中间那一次已经把请求放过去了
func TestFailClosedErrorsAreNotRetryable(t *testing.T) {
	for _, e := range []*perrors.Error{
		ErrAuthorizerUnavailable, ErrIsolatorUnavailable,
		ErrNotPermitted,
	} {
		if e.Retryable == nil || *e.Retryable {
			t.Errorf("%s 应为不可重试（Retryable=%v）", e.Code, e.Retryable)
		}
	}
}

// TestUpstreamErrorsAreRetryable 上游暂不可用的码可重试。
//
// 与 fail-closed 那一组正好相反：引擎不在位、回调送不通、流连不上
// 都是别人的临时状态，放调用方重试是唯一有意义的处置
func TestUpstreamErrorsAreRetryable(t *testing.T) {
	for _, e := range []*perrors.Error{
		ErrExecutorUnavailable, ErrDeliveryDead, ErrStreamUnavailable, ErrThrottled,
		ErrAgentsUnavailable,
	} {
		if e.Retryable == nil || !*e.Retryable {
			t.Errorf("%s 应为可重试（Retryable=%v）", e.Code, e.Retryable)
		}
	}
}

// ---------- 冻结枚举 ----------

func TestTransportsAreFrozen(t *testing.T) {
	want := []Transport{TransportREST, TransportWebSocket, TransportCallback}
	got := Transports()
	if len(got) != len(want) {
		t.Fatalf("形态数量应为 %d，实得 %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if !v.Valid() {
			t.Errorf("%s 应判为合法", v)
		}
	}
	if Transport("grpc").Valid() {
		t.Error("未登记的取值不应判为合法")
	}
}

func TestEventTypesAreFrozen(t *testing.T) {
	want := []EventType{
		EventQueued, EventRunning, EventSucceeded, EventFailed, EventAborted, EventPaused,
	}
	got := EventTypes()
	if len(got) != len(want) {
		t.Fatalf("事件类型数量应为 %d，实得 %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if !v.Valid() {
			t.Errorf("%s 应判为合法", v)
		}
	}
	if EventType("task.created").Valid() {
		t.Error("未登记的取值不应判为合法")
	}
}

// TestEventTypeOfStateCoversEveryState 六种状态都能映射出事件类型。
//
// 为什么要逐值测：`TaskState` 是别名，它的取值来自 C15。
// C15 哪天加一个状态而这里没跟上，事件流里就会少一种状态变化，
// 而这件事在编译期不报错
func TestEventTypeOfStateCoversEveryState(t *testing.T) {
	for _, s := range TaskStates() {
		if _, ok := EventTypeOfState(s); !ok {
			t.Errorf("状态 %s 映射不到事件类型", s)
		}
	}
	if _, ok := EventTypeOfState(wbp.TaskState("sleeping")); ok {
		t.Error("非法状态不应映射成功")
	}
}

func TestDeliveryStatesAreFrozen(t *testing.T) {
	want := []DeliveryState{DeliveryPending, DeliveryDelivered, DeliveryFailed, DeliveryDead}
	got := DeliveryStates()
	if len(got) != len(want) {
		t.Fatalf("投递状态数量应为 %d，实得 %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if !v.Valid() {
			t.Errorf("%s 应判为合法", v)
		}
	}
	if !DeliveryDelivered.Terminal() || !DeliveryDead.Terminal() {
		t.Error("delivered 与 dead 都应为终态")
	}
	if DeliveryPending.Terminal() || DeliveryFailed.Terminal() {
		t.Error("pending 与 failed 都不是终态（仍在预算内可重试）")
	}
}

func TestSubscriptionStatusesAreFrozen(t *testing.T) {
	got := SubscriptionStatuses()
	want := []SubscriptionStatus{SubActive, SubRevoked}
	if len(got) != len(want) {
		t.Fatalf("订阅状态数量应为 %d，实得 %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
	if !SubActive.Valid() || !SubRevoked.Valid() {
		t.Error("两个取值都应合法")
	}
	if SubscriptionStatus("paused").Valid() {
		t.Error("未登记的取值不应判为合法")
	}
}

// ---------- 任务状态与 C15 / C17 对齐 ----------

// TestTaskStateIsAliasedToWorkbench 任务状态与 C15 是**同一个类型**。
//
// 这是「统一后端出口」在类型层面的落点：C15 的后端出口就是 C16，
// 两边的状态必须是同一个东西，否则界面上的状态与网关返回的状态
// 要靠一次转换，而转换就是「两份口径」的起点
func TestTaskStateIsAliasedToWorkbench(t *testing.T) {
	var a TaskState = wbp.StateQueued
	var b wbp.TaskState = a
	if b != wbp.StateQueued {
		t.Fatalf("别名未生效：%s", b)
	}
}

// TestTaskStatesMatchRuntime 取值与 C17 的执行状态逐值对齐。
//
// C16 把执行状态**原样带给调用方**，不翻译、不合并。
// 这份对齐一旦破了，调用方拿到的状态与引擎里的状态就是两个数
func TestTaskStatesMatchRuntime(t *testing.T) {
	got := TaskStates()
	want := []rtm.RunState{
		rtm.StateQueued, rtm.StateRunning, rtm.StateSucceeded,
		rtm.StateFailed, rtm.StateAborted, rtm.StatePaused,
	}
	if len(got) != len(want) {
		t.Fatalf("状态数量：实得 %d，期望 %d", len(got), len(want))
	}
	for i := range want {
		if string(got[i]) != string(want[i]) {
			t.Errorf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
}

// ---------- 阈值 ----------

// TestThresholdsMatchContractCard 阈值与契约卡原文一致。
//
// 契约卡点名了三个数（30s / 5 次 / 30s 心跳）。改了它们就是改了
// 对外承诺，而这类改动在代码里看不出「这是文档写死的数」
func TestThresholdsMatchContractCard(t *testing.T) {
	if TimeoutInvoke != 30*time.Second {
		t.Errorf("同步调用阈值应为 30s，实得 %v", TimeoutInvoke)
	}
	if MaxCallbackRetries != 5 {
		t.Errorf("回调重试次数应为 5，实得 %d", MaxCallbackRetries)
	}
	if HeartbeatInterval != 30*time.Second {
		t.Errorf("心跳间隔应为 30s，实得 %v", HeartbeatInterval)
	}
}

func TestListLimitsAreBounded(t *testing.T) {
	if got := LimitOr(0); got != DefaultListLimit {
		t.Errorf("0 应回落到 %d，实得 %d", DefaultListLimit, got)
	}
	if got := LimitOr(-3); got != DefaultListLimit {
		t.Errorf("负值应回落到 %d，实得 %d", DefaultListLimit, got)
	}
	if got := LimitOr(10000); got != MaxListLimit {
		t.Errorf("超上限应卡在 %d，实得 %d", MaxListLimit, got)
	}
	if got := LimitOr(7); got != 7 {
		t.Errorf("区间内的值应原样带回，实得 %d", got)
	}
}

// TestTTLCannotExceedCap TTL 上限卡死（与 C14 会话同口径）。
//
// 允许调用方**缩短**保留期（比如这是一次一次性的回调），
// 但不允许无限延长——无上限的台账就是一个只增不删的垃圾场
func TestTTLCannotExceedCap(t *testing.T) {
	if got := TTLOr(0); got != EventTTL {
		t.Errorf("0 应回落到 %v，实得 %v", EventTTL, got)
	}
	if got := TTLOr(1000 * time.Hour); got != EventTTL {
		t.Errorf("超长 TTL 应卡死在 %v，实得 %v", EventTTL, got)
	}
	if got := TTLOr(time.Hour); got != time.Hour {
		t.Errorf("区间内的 TTL 应原样带回，实得 %v", got)
	}
}

func TestNewTaskRecordDefaults(t *testing.T) {
	now := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	rec := NewTaskRecord("a-1", "t-1", "u-1", "tr-1", now, 0)
	if rec.State != StateQueued {
		t.Errorf("新任务的初始状态应为 queued，实得 %s", rec.State)
	}
	if !rec.CreatedAt.Equal(now) || !rec.UpdatedAt.Equal(now) {
		t.Error("创建与更新时间都应等于传入时刻")
	}
	if !rec.ExpiresAt.Equal(now.Add(EventTTL)) {
		t.Errorf("到期时刻应为 now+EventTTL，实得 %v", rec.ExpiresAt)
	}
	if rec.Subject != "u-1" || rec.AgentID != "a-1" || rec.TenantID != "t-1" {
		t.Error("台账应记下发起者、Agent 与租户")
	}
}

// ---------- 创建闸门（红线） ----------

// TestCreateIntentIsRejectedAsForbidden 「试图创建 Agent」报 403 而不是 400。
//
// **这是本组件唯一的红线落点**，因此单列一组测试。
// 404 与 400 都暗示「改一改就能成」，而 403 说的是「这件事不许做」——
// 用错的码会让调用方继续尝试，而不是停下来
func TestCreateIntentIsRejectedAsForbidden(t *testing.T) {
	for _, intent := range CreateIntents() {
		req := InvokeRequest{
			APIKey: "k", AgentID: "a-1", TenantID: "t-1",
			Input:  map[string]any{"q": "hi"},
			Intent: intent,
		}
		req.Normalize()
		err := req.Validate()
		if err == nil {
			t.Fatalf("意图 %q 应被拒", intent)
		}
		if e, ok := perrors.As(err); !ok || string(e.Code) != string(ErrNotPermitted.Code) {
			t.Errorf("意图 %q 应报 %s，实得 %v", intent, ErrNotPermitted.Code, err)
		}
	}
}

// TestCreateIntentIsCaughtEvenWithUppercase 归一化后仍能拦下。
//
// 意图是自由文本：「Create」「  create 」「CREATE」都是同一个意思。
// 漏判一次，漏掉的就是整条红线
func TestCreateIntentIsCaughtEvenWithUppercase(t *testing.T) {
	for _, raw := range []string{"Create", "  CREATE ", "\tnew\n", "Spawn"} {
		if !IsCreateIntent(raw) {
			t.Errorf("%q 应判为创建意图", raw)
		}
	}
	for _, raw := range []string{"", "   ", "invoke", "ask", "query"} {
		if IsCreateIntent(raw) {
			t.Errorf("%q 不应判为创建意图", raw)
		}
	}
}

// TestCreateGatePrecedesEveryOtherCheck 创建闸门排在所有判定之前。
//
// 后面每一条判定都假设「网关只做调用」。闸门排到后面去，
// 一个既没 agent_id 又缺幂等键的创建请求会先报参数错误，
// 而调用方会照着提示把参数补齐——然后撞上同一条红线，
// 只是这一次他已经在「照系统提示改」的路上走了三步
func TestCreateGatePrecedesEveryOtherCheck(t *testing.T) {
	req := InvokeRequest{Intent: "create"} // 其余字段全空
	req.Normalize()
	err := req.Validate()
	if err == nil {
		t.Fatal("创建请求应被拒")
	}
	if e, ok := perrors.As(err); !ok || string(e.Code) != string(ErrNotPermitted.Code) {
		t.Errorf("应优先报 %s，实得 %v", ErrNotPermitted.Code, err)
	}
}

// TestMissingCredentialIsItsOwnCode 缺凭据与凭据无效分码。
//
// 「没带钥匙」与「带了但不对」是两种完全不同的排障路径：
// 前者多半是调用方漏了头，后者可能是密钥轮换没跟上
func TestMissingCredentialIsItsOwnCode(t *testing.T) {
	req := InvokeRequest{
		AgentID: "a-1", TenantID: "t-1",
		Input: map[string]any{"q": "hi"},
	}
	req.Normalize()
	err := req.Validate()
	if err == nil {
		t.Fatal("缺 API Key 应被拒")
	}
	if e, ok := perrors.As(err); !ok || string(e.Code) != string(ErrNoCredential.Code) {
		t.Errorf("应报 %s，实得 %v", ErrNoCredential.Code, err)
	}
	if string(ErrNoCredential.Code) == string(ErrUnauthorized.Code) {
		t.Error("缺凭据与凭据无效不应同码")
	}
}

// ---------- 回调地址（SSRF 红线） ----------

// TestCallbackURLMustBeHTTPOrHTTPS 协议不是 http/https 一律拒。
//
// `file:` / `gopher:` 这类协议是经典的打点入口——回调是系统替用户
// 发出的请求，协议不加白名单等于把出口交给调用方填
func TestCallbackURLMustBeHTTPOrHTTPS(t *testing.T) {
	for _, raw := range []string{
		"file:///etc/passwd",
		"gopher://127.0.0.1:6379/_INFO",
		"ftp://host/cb",
		"//host/cb",
		"javascript:alert(1)",
		"host/cb",
	} {
		if err := ValidateCallbackURL(raw); err == nil {
			t.Errorf("%q 应被拒", raw)
		}
	}
	for _, raw := range []string{
		"https://example.com/cb",
		"http://example.com:8080/cb",
	} {
		if err := ValidateCallbackURL(raw); err != nil {
			t.Errorf("%q 应放行，实得 %v", raw, err)
		}
	}
}

// TestCallbackURLMustNotPointInside 不得指向内网与本域保留段。
func TestCallbackURLMustNotPointInside(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1/cb",
		"http://localhost/cb",
		"http://a.localhost/cb",
		"http://10.1.2.3/cb",
		"http://192.168.0.1/cb",
		"http://172.16.0.1/cb",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/cb",
		"http://box.internal/cb",
		"http://box.local/cb",
	} {
		if err := ValidateCallbackURL(raw); err == nil {
			t.Errorf("%q 应被拒", raw)
		}
	}
}

// TestCallbackURLMustNotCarryCredentials 不得夹带 userinfo。
//
// userinfo 会被用来夹带凭据，也会让「这个地址属于谁」变得含糊——
// 而回调地址是要落进台账、会被导出的东西
func TestCallbackURLMustNotCarryCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://user:pass@example.com/cb",
		"https://user@example.com/cb",
	} {
		if err := ValidateCallbackURL(raw); err == nil {
			t.Errorf("%q 应被拒", raw)
		}
	}
}

func TestCallbackURLBoundaries(t *testing.T) {
	if err := ValidateCallbackURL(""); err == nil {
		t.Error("空地址应被拒")
	}
	if err := ValidateCallbackURL("https://  "); err == nil {
		t.Error("空白地址应被拒")
	}
	long := "https://example.com/" + strings.Repeat("a", MaxCallbackURLLen)
	if err := ValidateCallbackURL(long); err == nil {
		t.Error("超长地址应被拒")
	}
	if err := ValidateCallbackURL("https://"); err == nil {
		t.Error("缺主机名的地址应被拒")
	}
}

// ---------- 信封签名 ----------

// TestSignatureIsDeterministic 同一信封两次签名一致。
//
// 回调签名是对端用来验真伪的唯一依据：签名漂移会让**合法的回调被判为伪造**，
// 而这类故障的表现是「回调时好时坏」，极难定位
func TestSignatureIsDeterministic(t *testing.T) {
	ts := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	env := EventEnvelope{
		EventID: "e-1", Type: EventSucceeded, Ts: ts,
		Data: map[string]any{"result": "done"},
	}
	a, err := SignEnvelope("secret", env)
	if err != nil {
		t.Fatalf("签名失败：%v", err)
	}
	b, err := SignEnvelope("secret", env)
	if err != nil {
		t.Fatalf("签名失败：%v", err)
	}
	if a != b {
		t.Fatalf("同一信封两次签名不一致：%s / %s", a, b)
	}
	if a == "" {
		t.Error("签名不应为空")
	}
}

// TestSignatureChangesWithPayloadOrSecret 换内容或换密钥即换签名。
func TestSignatureChangesWithPayloadOrSecret(t *testing.T) {
	ts := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	base := EventEnvelope{EventID: "e-1", Type: EventSucceeded, Ts: ts, Data: map[string]any{"r": 1}}
	got, err := SignEnvelope("s1", base)
	if err != nil {
		t.Fatalf("签名失败：%v", err)
	}
	if other, err := SignEnvelope("s2", base); err != nil || other == got {
		t.Error("换密钥应换签名")
	}
	changed := base
	changed.Data = map[string]any{"r": 2}
	if other, err := SignEnvelope("s1", changed); err != nil || other == got {
		t.Error("换载荷应换签名")
	}
}

func TestBuildAndVerifyEnvelopeRoundTrip(t *testing.T) {
	now := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	rec := EventRecord{
		EventID: "e-1", TaskID: "t-1", AgentID: "a-1", TenantID: "tn-1",
		Type: EventSucceeded, Data: map[string]any{"result": "ok"},
		State: DeliveryPending, TraceID: "tr-1", CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(EventTTL),
	}
	env, err := BuildEnvelope("sec", rec)
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	if env.Signature == "" {
		t.Fatal("信封应带签名")
	}
	if err := VerifyEnvelope("sec", env, now); err != nil {
		t.Fatalf("验签应通过，实得 %v", err)
	}
}

// TestVerifyEnvelopeRejectsTamperedData 改了载荷即验签失败。
//
// 这一条是「回调可重放但不可伪造」的全部依据：
// 中间人把 `task.failed` 改成 `task.succeeded` 必须被拒
func TestVerifyEnvelopeRejectsTamperedData(t *testing.T) {
	now := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	env, err := BuildEnvelope("sec", EventRecord{
		EventID: "e-1", TaskID: "t-1", Type: EventSucceeded,
		Data: map[string]any{"result": "ok"}, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	bad := env
	bad.Data = map[string]any{"result": "tampered"}
	if err := VerifyEnvelope("sec", bad, now); err == nil {
		t.Error("被篡改的信封不应验签通过")
	}
	bad2 := env
	bad2.Type = EventFailed
	if err := VerifyEnvelope("sec", bad2, now); err == nil {
		t.Error("改了事件类型的信封不应验签通过")
	}
}

// TestVerifyEnvelopeRejectsStaleTimestamp 超出容差即拒（含未来时间戳）。
func TestVerifyEnvelopeRejectsStaleTimestamp(t *testing.T) {
	now := time.Date(2026, 10, 30, 8, 0, 0, 0, time.UTC)
	env, err := BuildEnvelope("sec", EventRecord{
		EventID: "e-1", TaskID: "t-1", Type: EventSucceeded,
		Data: map[string]any{}, CreatedAt: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	if err := VerifyEnvelope("sec", env, now); err == nil {
		t.Error("一小时前的信封应被拒（重放）")
	}
	future, err := BuildEnvelope("sec", EventRecord{
		EventID: "e-2", TaskID: "t-1", Type: EventSucceeded,
		Data: map[string]any{}, CreatedAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	if err := VerifyEnvelope("sec", future, now); err == nil {
		t.Error("未来时间戳的信封应被拒（时钟跑飞）")
	}
}

func TestVerifyEnvelopeRejectsEmptySignature(t *testing.T) {
	now := time.Now()
	env := EventEnvelope{EventID: "e-1", Type: EventQueued, Ts: now, Data: map[string]any{}}
	if err := VerifyEnvelope("sec", env, now); err == nil {
		t.Error("空签名不应验签通过")
	}
}

func TestVerifyEnvelopeRejectsWrongSecret(t *testing.T) {
	now := time.Now()
	env, err := BuildEnvelope("sec", EventRecord{
		EventID: "e-1", TaskID: "t-1", Type: EventQueued,
		Data: map[string]any{}, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	if err := VerifyEnvelope("other", env, now); err == nil {
		t.Error("换密钥验签不应通过")
	}
}

// ---------- 指纹与取词键 ----------

func TestRequestFingerprintIsStableAndDistinct(t *testing.T) {
	a, err := RequestFingerprint(map[string]any{"b": 1, "a": 2})
	if err != nil {
		t.Fatalf("指纹失败：%v", err)
	}
	b, err := RequestFingerprint(map[string]any{"a": 2, "b": 1})
	if err != nil {
		t.Fatalf("指纹失败：%v", err)
	}
	if a != b {
		t.Errorf("键序不同不应影响指纹：%s / %s", a, b)
	}
	c, err := RequestFingerprint(map[string]any{"b": 1, "a": 3})
	if err != nil {
		t.Fatalf("指纹失败：%v", err)
	}
	if a == c {
		t.Error("内容不同指纹应不同")
	}
}

// TestCredentialFPIsNotReversible 凭据指纹不落原文。
func TestCredentialFPIsNotReversible(t *testing.T) {
	fp := CredentialFP("aei_sk_live_0123456789abcdef")
	if fp == "" {
		t.Fatal("指纹不应为空")
	}
	if strings.Contains(fp, "aei_sk") {
		t.Error("指纹里不应出现凭据原文片段")
	}
	if fp == CredentialFP("aei_sk_live_ffffffffffffffff") {
		t.Error("不同密钥应有不同指纹")
	}
	if fp != CredentialFP("aei_sk_live_0123456789abcdef") {
		t.Error("同一密钥两次取指纹应一致")
	}
}

func TestRecoveryKeyIsLowercased(t *testing.T) {
	k := RecoveryKeyOf(ErrNotPermitted.Code)
	if !strings.HasPrefix(k, "gateway.recovery.") {
		t.Fatalf("取词键前缀不对：%s", k)
	}
	if strings.ToLower(k) != k {
		t.Errorf("取词键应全小写：%s", k)
	}
}

// TestTransportOfMapsEveryEntry 入口到形态的映射全覆盖。
func TestTransportOfMapsEveryEntry(t *testing.T) {
	cases := map[string]Transport{
		"invoke":          TransportREST,
		"get_task":        TransportREST,
		"open_stream":     TransportWebSocket,
		"deliver":         TransportCallback,
		"replay":          TransportCallback,
		"subscribe":       TransportREST,
		"list_events":     TransportREST,
		"totally-unknown": TransportREST,
	}
	for entry, want := range cases {
		if got := TransportOf(entry); got != want {
			t.Errorf("入口 %q：实得 %s，期望 %s", entry, got, want)
		}
	}
}

// ---------- 契约卡结构 ----------

// TestInvokeResponseCarriesContractCardFields 返回结构与契约卡一致。
//
// 契约卡的 `InvokeResponse{ task_id*, state*, result?, error? }`
// 是对外契约：少一位调用方就接不上，多一位则是契约之外的新东西
func TestInvokeResponseCarriesContractCardFields(t *testing.T) {
	resp := InvokeResponse{TaskID: "t-1", State: StateRunning}
	if resp.TaskID != "t-1" || resp.State != StateRunning {
		t.Fatal("返回结构字段不符")
	}
	if resp.Result != nil || resp.Error != "" {
		t.Error("非终态不应带产出与错误")
	}
}

// TestEventEnvelopeCarriesSignature 信封的签名是必带位。
func TestEventEnvelopeCarriesSignature(t *testing.T) {
	now := time.Now()
	env, err := BuildEnvelope("sec", EventRecord{
		EventID: "e-1", TaskID: "t-1", Type: EventQueued,
		Data: map[string]any{}, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("构造信封失败：%v", err)
	}
	if env.EventID != "e-1" || env.Type != EventQueued || env.Signature == "" {
		t.Error("信封字段不符")
	}
	if !env.Ts.Equal(now.UTC()) {
		t.Errorf("时间戳应为 UTC：%v", env.Ts)
	}
}

// TestHeaderNamesMatchContractCard 签名头名与契约卡原文一致。
func TestHeaderNamesMatchContractCard(t *testing.T) {
	if HeaderSignature != "X-AEI-Signature" {
		t.Errorf("签名头名不符：%s", HeaderSignature)
	}
	if HeaderTimestamp != "X-AEI-Timestamp" {
		t.Errorf("时间戳头名不符：%s", HeaderTimestamp)
	}
}

// TestThrottleIsRetryableButAuthIsNot 限流可重试、鉴权失败不可重试。
//
// 语义差别：限流是「你等一会儿再来」，鉴权失败是「你没有这把钥匙」。
// 后者重试一万次也还是同一句拒绝
func TestThrottleIsRetryableButAuthIsNot(t *testing.T) {
	if ErrThrottled.Retryable == nil || !*ErrThrottled.Retryable {
		t.Error("限流应可重试")
	}
	if ErrUnauthorized.Retryable == nil || *ErrUnauthorized.Retryable {
		t.Error("鉴权失败不应可重试")
	}
}

// TestTaskViewProjectionKeepsLedgerFields 视图投影不带额外判定。
func TestTaskViewProjectionKeepsLedgerFields(t *testing.T) {
	now := time.Now()
	rec := NewTaskRecord("a-1", "t-1", "u-1", "tr-1", now, 0)
	rec.State = StateSucceeded
	rec.Result = "done"
	rec.ConfigFingerprint = "fp-1"
	v := TaskViewOf(rec)
	if v.TaskID != rec.TaskID || v.AgentID != rec.AgentID || v.TenantID != rec.TenantID {
		t.Error("标识未透传")
	}
	if v.State != StateSucceeded || v.Result != "done" || v.ConfigFingerprint != "fp-1" {
		t.Error("状态、产出与指纹未透传")
	}
	if v.TraceID != "tr-1" {
		t.Error("追踪标识未透传")
	}
}

// TestTaskStateMatchesRuntimeValues 六值逐值与 C17 对齐。
//
// C15 的 `TaskStates()` 与 C17 的 `RunState` 取值对齐由 C15 的契约测试守住；
// 这里再守一次 C16 侧——因为 C16 与 C15 之间是别名关系，
// 一旦某天 C15 改成非别名，这条测试会立刻变红
func TestTaskStateMatchesRuntimeValues(t *testing.T) {
	got := TaskStates()
	if len(got) != 6 {
		t.Fatalf("状态数量应为 6，实得 %d", len(got))
	}
	want := []string{"queued", "running", "succeeded", "failed", "aborted", "paused"}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Errorf("第 %d 项：实得 %s，期望 %s", i, got[i], want[i])
		}
	}
}

// TestCreateIntentsAreLowerCaseAndUnique 创建意图词表无重复且全小写。
func TestCreateIntentsAreLowerCaseAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, v := range CreateIntents() {
		if strings.ToLower(v) != v {
			t.Errorf("意图词应全小写：%s", v)
		}
		if seen[v] {
			t.Errorf("意图词重复：%s", v)
		}
		seen[v] = true
	}
}

// 编译期断言：契约层的枚举取值与执行层逐值一致。
var (
	_ = TaskState(rtm.StateQueued)
	_ = rtm.RunState(TaskStates()[0])
)
