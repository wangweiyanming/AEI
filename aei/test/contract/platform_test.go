// 平台层契约测试：统一错误、UUIDv7、三态健康、规范序列化、隔离上下文、重试。
package contract

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/platform/canonical"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/locator"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/platform/retry"
	"github.com/aei/aei/internal/platform/scope"
)

// 5.14：错误码结构 <域>-<类别>-<序号>，类别只允许十种。
func TestContractErrorCategoryWhitelist(t *testing.T) {
	valid := []aerrors.Category{400, 401, 403, 404, 409, 413, 415, 422, 429, 503}
	for _, c := range valid {
		if !c.Valid() {
			t.Fatalf("类别 %d 应被允许", int(c))
		}
	}
	for _, c := range []aerrors.Category{402, 405, 500, 502, 504} {
		if c.Valid() {
			t.Fatalf("类别 %d 不应被允许（只允许十种）", int(c))
		}
	}
	// 自造类别码必须 panic。
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("非法类别未 panic")
			}
		}()
		_ = aerrors.NewCode("TST", 402, 1)
	}()
}

// 5.14：错误响应不得携带凭据或敏感字段。
func TestContractErrorResponseRedactsSecrets(t *testing.T) {
	e := aerrors.New(aerrors.NewCode("VLT", 403, 2), "无权访问").
		WithTraceID("trace-1").
		WithDetail("api_key", "sk-123456").
		WithDetail("password", "hunter2").
		WithDetail("table", "credentials")
	resp := e.Response()
	if resp.Code != "VLT-403-002" {
		t.Fatalf("错误码拼接错误：%s", resp.Code)
	}
	if resp.Details["api_key"] != "[redacted]" || resp.Details["password"] != "[redacted]" {
		t.Fatalf("敏感字段未被剔除：%#v", resp.Details)
	}
	if resp.Details["table"] != "credentials" {
		t.Fatalf("非敏感字段不应被剔除")
	}
	if resp.TraceID != "trace-1" {
		t.Fatalf("trace_id 丢失")
	}
	// 结构必须是 { code, message, trace_id, details? }
	b, _ := json.Marshal(resp)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"code", "message", "trace_id"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("错误响应缺少字段 %s", k)
		}
	}
}

// 5.14：可重试性默认由类别决定，且可被实例覆盖。
func TestContractErrorRetryability(t *testing.T) {
	if !aerrors.IsRetryable(aerrors.New(aerrors.NewCode("RDS", 409, 2), "冲突")) {
		t.Fatal("409 应默认可重试")
	}
	if aerrors.IsRetryable(aerrors.New(aerrors.NewCode("SGN", 422, 2), "校验不通过")) {
		t.Fatal("422 不应默认可重试")
	}
	// 签发重复属幂等命中，必须显式不可重试。
	if aerrors.IsRetryable(aerrors.New(aerrors.NewCode("SGN", 409, 3), "重复签发").AsRetryable(false)) {
		t.Fatal("显式声明不可重试后仍被判定为可重试")
	}
	if !errors.Is(aerrors.New(aerrors.NewCode("DC", 400, 1), "缺字段"),
		aerrors.New(aerrors.NewCode("DC", 400, 1), "另一条消息")) {
		t.Fatal("同一错误码应视为同一错误")
	}
}

// 契约卡要求标识为 UUIDv7：时间有序 + 全局唯一。
func TestContractUUIDv7(t *testing.T) {
	base := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	var prev ids.UUID
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		u := ids.NewV7FromTime(base.Add(time.Duration(i)*time.Millisecond), nil)
		if u.Version() != 7 {
			t.Fatalf("版本号应为 7，实际 %d", u.Version())
		}
		if seen[u.String()] {
			t.Fatalf("出现重复 UUID：%s", u.String())
		}
		seen[u.String()] = true
		if i > 0 && u.String() <= prev.String() {
			t.Fatalf("UUIDv7 应随时间单调增：%s <= %s", u.String(), prev.String())
		}
		if got := u.Time(); !got.Equal(base.Add(time.Duration(i) * time.Millisecond)) {
			t.Fatalf("时间戳还原错误：%v", got)
		}
		prev = u
	}
	if _, err := ids.Parse("not-a-uuid"); err == nil {
		t.Fatal("非法 UUID 未报错")
	}
}

// 5.14：统一三态 healthy / degraded / down，取最差态聚合。
func TestContractHealthThreeStates(t *testing.T) {
	rep := health.Aggregate("C23",
		health.Check{Name: "ping", Status: health.Healthy},
		health.Check{Name: "pool", Status: health.Degraded, Detail: "占用超 90%"},
	)
	if rep.Status != health.Degraded {
		t.Fatalf("聚合应取更差态，实际 %s", rep.Status)
	}
	if rep.Reason == "" {
		t.Fatal("降级时必须给出最近一次失败原因")
	}
	merged := health.Merge(rep, health.Aggregate("C24",
		health.Check{Name: "backend", Status: health.Down, Detail: "缓存关闭"}))
	if merged.Status != health.Down {
		t.Fatalf("总状态应为 down，实际 %s", merged.Status)
	}
}

// 旧C38/旧C36 依赖：规范序列化必须确定性（键序无关）。
func TestContractCanonicalDeterministic(t *testing.T) {
	a := map[string]any{"b": 1, "a": map[string]any{"z": true, "y": nil}, "c": []any{1, 2}}
	b := map[string]any{"c": []any{1, 2}, "a": map[string]any{"y": nil, "z": true}, "b": 1}
	if canonical.String(a) != canonical.String(b) {
		t.Fatalf("键序不同应得到同一规范串：\n%s\n%s", canonical.String(a), canonical.String(b))
	}
	want := `{"a":{"y":null,"z":true},"b":1,"c":[1,2]}`
	if canonical.String(a) != want {
		t.Fatalf("规范串不符：%s", canonical.String(a))
	}
	// 数字字面量不做 float 往返，避免精度漂移。
	type big struct{ N json.Number }
	if got := canonical.String(map[string]any{"n": json.Number("1234567890123456789")}); !strings.Contains(got, "1234567890123456789") {
		t.Fatalf("大整数精度丢失：%s", got)
	}
	_ = big{}
}

// 5.14：locator 是冻结的统一结构，source_ref 必填。
func TestContractLocator(t *testing.T) {
	if err := (locator.Locator{}).Validate(); err == nil {
		t.Fatal("缺少 source_ref 应报错")
	}
	page := 3
	conf := 0.9
	l := locator.Locator{
		SourceRef:  "obj://bucket/key",
		CharRange:  &locator.CharRange{Start: 10, End: 20},
		Page:       &page,
		Confidence: &conf,
	}
	if err := l.Validate(); err != nil {
		t.Fatalf("合法 locator 被拒：%v", err)
	}
	bad := locator.Locator{SourceRef: "doc://x", Confidence: func() *float64 { v := 1.5; return &v }()}
	if err := bad.Validate(); err == nil {
		t.Fatal("confidence 越界应报错")
	}
	if err := (locator.Ref{Source: "C26"}).Validate(); err == nil {
		t.Fatal("ref 缺 locator 的 source_ref 应报错")
	}
}

// 隔离维度沿 context 透传（C22 判定的输入来源）。
func TestContractScopePropagation(t *testing.T) {
	ctx := scope.With(context.Background(), scope.Scope{TenantID: "t1", AgentID: "a1", UserID: "u1", TraceID: "tr"})
	got, ok := scope.From(ctx)
	if !ok || got.TenantID != "t1" || got.AgentID != "a1" {
		t.Fatalf("透传失败：%#v ok=%v", got, ok)
	}
	if _, ok := scope.From(context.Background()); ok {
		t.Fatal("未注入时不应取到 Scope")
	}
}

// 5.14：可重试错误默认 3 次指数退避（含抖动），不可重试立即失败。
func TestContractRetryPolicy(t *testing.T) {
	calls := 0
	err := retry.Do(context.Background(), retry.Default, func(attempt int) error {
		calls++
		return aerrors.New(aerrors.NewCode("T", 503, 1), "暂不可用")
	})
	if calls != 3 || err == nil {
		t.Fatalf("应重试至 3 次后失败，实际 %d 次", calls)
	}
	calls = 0
	_ = retry.Do(context.Background(), retry.Default, func(attempt int) error {
		calls++
		return aerrors.New(aerrors.NewCode("T", 422, 1), "不可重试")
	})
	if calls != 1 {
		t.Fatalf("不可重试错误应立即返回，实际 %d 次", calls)
	}
	p := retry.Policy{Max: 4, Base: 100 * time.Millisecond, MaxDelay: time.Second, Jitter: false}
	if p.Delay(1) != 100*time.Millisecond || p.Delay(2) != 200*time.Millisecond || p.Delay(3) != 400*time.Millisecond {
		t.Fatal("退避未翻倍")
	}
	if p.Delay(9) > time.Second {
		t.Fatal("退避应封顶")
	}
}

// 5.14：指标命名 aei_<component>_<metric>。
func TestContractMetricNaming(t *testing.T) {
	if got := metrics.Name("rdbms", "query_total"); got != "aei_rdbms_query_total" {
		t.Fatalf("指标名错误：%s", got)
	}
	reg := metrics.NewMem()
	reg.Counter("aei_test_x").Inc()
	reg.Gauge("aei_test_g").Set(2)
	reg.Histogram("aei_test_h").Observe(5)
	if reg.Snapshot()["aei_test_x"] != 1 || reg.Snapshot()["aei_test_g"] != 2 || reg.Snapshot()["aei_test_h"] != 1 {
		t.Fatalf("指标采集异常：%#v", reg.Snapshot())
	}
}
