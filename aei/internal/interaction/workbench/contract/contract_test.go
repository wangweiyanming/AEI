package contract

import (
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/recovery"
)

// codeOf 取错误码串；不是本域错误或根本没报错都要能当场看出来。
func codeOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("期望报错，实得 nil")
	}
	e, ok := errors.As(err)
	if !ok {
		t.Fatalf("错误不是平台错误结构：%T %v", err, err)
	}
	return string(e.Code)
}

func TestComponentAndDomain(t *testing.T) {
	if Component != "C15" || Domain != "WBP" {
		t.Fatalf("组件编号/域 = %s / %s", Component, Domain)
	}
}

// TestErrorCodesAndCategories Lite 保留的十二枚错误码，码串必须与契约卡一致。
func TestErrorCodesAndCategories(t *testing.T) {
	cases := []struct {
		e    *errors.Error
		want string
	}{
		// 契约四枚
		{ErrUnauthenticated, "WBP-401-001"},
		{ErrForbidden, "WBP-403-002"},
		{ErrNotFound, "WBP-404-003"},
		{ErrBackendUnavailable, "WBP-503-004"},
		// 工程八枚（编号沿用完整版，Lite 裁掉的 9–13、16–19 不再定义）
		{ErrBadRequest, "WBP-400-005"},
		{ErrStoreUnavailable, "WBP-503-006"},
		{ErrGatewayUnavailable, "WBP-503-007"},
		{ErrRuntimeUnavailable, "WBP-503-008"},
		{ErrIsolatorUnavailable, "WBP-503-014"},
		{ErrAuthorizerUnavailable, "WBP-503-015"},
		{ErrAgentNotConfigured, "WBP-422-020"},
		{ErrAgentModelMissing, "WBP-422-021"},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		got := string(c.e.Code)
		if got != c.want {
			t.Fatalf("实得 %s，期望 %s", got, c.want)
		}
		if seen[got] {
			t.Fatalf("错误码重复：%s", got)
		}
		seen[got] = true
		// 码串的域段必须是 WBP。
		if !strings.HasPrefix(got, "WBP-") {
			t.Fatalf("错误码域不对：%s", got)
		}
	}
	if len(seen) != len(cases) {
		t.Fatalf("错误码总数 = %d，期望 %d", len(seen), len(cases))
	}
}

// TestFailClosedCodesAreNotRetryable fail-closed 的码不可重试：
// 重试一次授权判不了的请求，只会再判一次判不了的授权。
func TestFailClosedCodesAreNotRetryable(t *testing.T) {
	for _, c := range []struct {
		name string
		e    *errors.Error
	}{
		{"未登录", ErrUnauthenticated},
		{"无权", ErrForbidden},
		{"隔离器未装配", ErrIsolatorUnavailable},
		{"授权未装配", ErrAuthorizerUnavailable},
		{"后端出口未装配", ErrGatewayUnavailable},
	} {
		if c.e.IsRetryable() {
			t.Fatalf("%s 不该可重试", c.name)
		}
	}
}

func TestTaskStatesFrozen(t *testing.T) {
	want := []TaskState{"queued", "running", "succeeded", "failed", "aborted", "paused"}
	got := TaskStates()
	if len(got) != len(want) {
		t.Fatalf("状态数 = %d，期望 %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个状态 = %q，期望 %q", i, got[i], want[i])
		}
	}
	for _, s := range want {
		if !s.Valid() {
			t.Fatalf("%q 应合法", s)
		}
	}
	if TaskState("thinking").Valid() {
		t.Fatal("未登记的取值不该合法")
	}
	// 终态只有三个。
	for _, s := range []TaskState{StateSucceeded, StateFailed, StateAborted} {
		if !s.Terminal() {
			t.Fatalf("%q 应是终态", s)
		}
	}
	for _, s := range []TaskState{StateQueued, StateRunning, StatePaused} {
		if s.Terminal() {
			t.Fatalf("%q 不该是终态", s)
		}
	}
}

func TestSurfacesFrozen(t *testing.T) {
	if len(Surfaces()) != 2 {
		t.Fatalf("界面形态数 = %d，期望 2", len(Surfaces()))
	}
	if !SurfaceWeb.Valid() || !SurfaceCLI.Valid() || Surface("desktop").Valid() {
		t.Fatal("界面形态枚举不对")
	}
}

func TestThresholdsAndLimits(t *testing.T) {
	if TimeoutInteractive != 5*time.Second {
		t.Fatalf("交互阈值 = %v，契约卡写的是 5s", TimeoutInteractive)
	}
	if MaxQuestionLen != 8192 {
		t.Fatalf("提问上限 = %d", MaxQuestionLen)
	}
}

func TestMetricNames(t *testing.T) {
	want := []string{
		"aei_portal_ask_total",
		"aei_portal_error_total",
		"aei_portal_latency_ms",
		"aei_portal_recovery_shown_total",
	}
	got := []string{MetricAskTotal, MetricErrorTotal, MetricLatencyMS, MetricRecoveryShown}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 枚指标 = %q，期望 %q", i, got[i], want[i])
		}
	}
}

// ---------- 请求校验：逐项点名 ----------

func TestAskValidateNamesEachMissingField(t *testing.T) {
	ok := AskRequest{Subject: "u-1", AgentID: "a-1", TenantID: "t-1", Question: "这是什么"}
	for _, c := range []struct {
		name string
		mut  func(*AskRequest)
		want string
	}{
		{"缺主体", func(r *AskRequest) { r.Subject = "" }, "WBP-400-005"},
		{"缺 Agent", func(r *AskRequest) { r.AgentID = "" }, "WBP-400-005"},
		{"缺租户", func(r *AskRequest) { r.TenantID = "" }, "WBP-400-005"},
		{"缺提问", func(r *AskRequest) { r.Question = "" }, "WBP-400-005"},
		{"提问超长", func(r *AskRequest) { r.Question = strings.Repeat("x", MaxQuestionLen+1) }, "WBP-400-005"},
	} {
		r := ok
		c.mut(&r)
		r.Normalize()
		if got := codeOf(t, r.Validate()); got != c.want {
			t.Fatalf("%s：实得 %s，期望 %s", c.name, got, c.want)
		}
	}
	ok.Normalize()
	if err := ok.Validate(); err != nil {
		t.Fatalf("合法请求不该报错：%v", err)
	}
}

func TestRecoveryKeyOfSplitsBySurface(t *testing.T) {
	web := RecoveryKeyOf("WBP-503-004", SurfaceWeb)
	cli := RecoveryKeyOf("WBP-503-004", SurfaceCLI)
	if web == cli {
		t.Fatalf("两种界面形态的指引不该是同一个键：%s", web)
	}
	if !strings.HasPrefix(web, "portal.recovery.wbp_503_004.") {
		t.Fatalf("键格式 = %s", web)
	}
	// 非法形态回落到 web，绝不给出空键。
	if got := RecoveryKeyOf("WBP-401-001", Surface("x")); !strings.HasPrefix(got, "portal.recovery.wbp_401_001.web.") {
		t.Fatalf("非法形态应回落 web，实得 %s", got)
	}
}

// TestRecoveryKeyCarriesCause
// 同一个码、同一个形态，**原因不同就必须是不同的键**。
func TestRecoveryKeyCarriesCause(t *testing.T) {
	cred := RecoveryKeyFor("WBP-503-004", SurfaceWeb, recovery.CauseCredential)
	down := RecoveryKeyFor("WBP-503-004", SurfaceWeb, recovery.CauseDependency)
	def := RecoveryKeyFor("WBP-503-004", SurfaceWeb, recovery.CauseUnknown)
	if cred == down || cred == def || down == def {
		t.Fatalf("三种原因必须落在三个不同的键上：cred=%s down=%s def=%s", cred, down, def)
	}
	for _, k := range []string{cred, down, def} {
		if !strings.HasPrefix(k, "portal.recovery.wbp_503_004.web.") {
			t.Fatalf("原因段应在形态之后：%s", k)
		}
	}
	// 空原因 = 未分类，不许出现 `..` 这种畸形键。
	if got := RecoveryKeyFor("WBP-503-004", SurfaceWeb, ""); got != def {
		t.Fatalf("空原因应等价于 default，实得 %s", got)
	}
}

func TestNewTaskRecordDefaults(t *testing.T) {
	req := AskRequest{Subject: "u-1", AgentID: "a-1", TenantID: "t-1", Question: "q"}
	rec := NewTaskRecord("t-1", req, time.Now())
	if rec.Task.State != StateQueued {
		t.Fatalf("初始状态 = %q", rec.Task.State)
	}
	if rec.TraceID != "portal:t-1" {
		t.Fatalf("缺省 trace = %q", rec.TraceID)
	}
	req.TraceID = "tr-given"
	if got := NewTaskRecord("t-1", req, time.Now()).TraceID; got != "tr-given" {
		t.Fatalf("给了 trace 就不该覆盖：%q", got)
	}
}

// TestValidateNamesEachMissingFieldForEveryRequest 两个入口的校验一律逐项点名。
func TestValidateNamesEachMissingFieldForEveryRequest(t *testing.T) {
	getTask := GetTaskRequest{Subject: "u-1", TaskID: "tk-1", TenantID: "t-1", Surface: SurfaceWeb}

	bad := []struct {
		name string
		err  error
	}{
		{"查任务 缺 subject", func() error { r := getTask; r.Subject = ""; return r.Validate() }()},
		{"查任务 缺 task_id", func() error { r := getTask; r.TaskID = ""; return r.Validate() }()},
		{"查任务 缺 tenant_id", func() error { r := getTask; r.TenantID = ""; return r.Validate() }()},
		{"查任务 surface 非法", func() error { r := getTask; r.Surface = "carrier"; return r.Validate() }()},
	}
	for _, c := range bad {
		if got := codeOf(t, c.err); got != "WBP-400-005" {
			t.Fatalf("%s：实得 %s，期望 WBP-400-005", c.name, got)
		}
	}
	if err := getTask.Validate(); err != nil {
		t.Fatalf("合法请求不该报错：%v", err)
	}
}
