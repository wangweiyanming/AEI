package contract

import (
	"context"
	"strings"
	"testing"

	rtr "github.com/aei/aei/internal/llm/router/contract"
	"github.com/aei/aei/internal/llm/router/impl/policy"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

type fakeCapTable struct {
	caps []rtr.Capability
	err  error
}

func (f *fakeCapTable) List(_ context.Context) ([]rtr.Capability, error) {
	if f.err != nil {
		return nil, f.err
	}
	return append([]rtr.Capability(nil), f.caps...), nil
}

type fakeChain struct {
	recs []rtr.DecisionRecord
}

func (f *fakeChain) Record(_ context.Context, rec rtr.DecisionRecord) error {
	f.recs = append(f.recs, rec)
	return nil
}

type routerFixture struct {
	svc   *policy.Service
	table *fakeCapTable
	chain *fakeChain
	reg   *metrics.Mem
	audit *[]rtr.AuditEvent
}

func newRouterFixture(opts ...policy.Option) *routerFixture {
	f := &routerFixture{
		table: &fakeCapTable{},
		chain: &fakeChain{},
		reg:   metrics.NewMem(),
		audit: &[]rtr.AuditEvent{},
	}
	base := []policy.Option{
		policy.WithRegistry(f.reg),
		policy.WithCapabilityTable(f.table),
		policy.WithDecisionChain(f.chain),
		policy.WithAuditor(func(_ context.Context, e rtr.AuditEvent) { *f.audit = append(*f.audit, e) }),
	}
	f.svc = policy.New(append(base, opts...)...)
	return f
}

func wantRtrCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("期望错误，实际为 nil")
	}
	ae, ok := aierrors.As(err)
	if !ok {
		t.Fatalf("不是 AEI 错误：%v", err)
	}
	if string(ae.Code) != want {
		t.Fatalf("错误码不符：期望 %s，实际 %s（%v）", want, ae.Code, err)
	}
}

// ---------- 契约测试 ----------

// TestContractRouterC2 逐条验证 C02 契约卡的硬语义。
func TestContractRouterC2(t *testing.T) {
	ctx := context.Background()

	t.Run("不硬依赖 C7：未装配能力表时靠静态表工作", func(t *testing.T) {
		// 完全不注入 旧C7，只给静态表。
		svc := policy.New()
		dec, err := svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityMedium})
		if err != nil {
			t.Fatalf("能力表端口未装配时应靠静态表工作：%v", err)
		}
		if dec.Source != "static" {
			t.Fatalf("能力表来源 = %s，期望 static", dec.Source)
		}
		if dec.ModelID == "" || dec.Provider == "" || dec.Reason == "" {
			t.Fatalf("决策要素缺失：%+v", dec)
		}
		if svc.Health().Status != health.Healthy {
			t.Fatal("靠静态表工作时不应判为不可用")
		}
	})

	t.Run("C7 可用时优先用 C7 并标注来源", func(t *testing.T) {
		f := newRouterFixture()
		f.table.caps = []rtr.Capability{
			{ModelID: "reg-high", Provider: "vendor-a", Capabilities: []string{"chat"},
				MaxComplexity: rtr.ComplexityHigh, LatencyMS: 800, CostPerKToken: 0.02,
				MaxSensitivity: rtr.SensitivityInternal, Enabled: true},
		}
		dec, err := f.svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityHigh})
		if err != nil {
			t.Fatal(err)
		}
		if dec.ModelID != "reg-high" || dec.Source != "registry" {
			t.Fatalf("应优先用 C7：%+v", dec)
		}
	})

	t.Run("能力表端口不可用回落静态表且不报错", func(t *testing.T) {
		f := newRouterFixture()
		f.svc.SetTableDown(true)
		dec, err := f.svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityMedium})
		if err != nil {
			t.Fatalf("能力表端口不可用时应回落静态表：%v", err)
		}
		if dec.Source != "static" {
			t.Fatalf("来源 = %s，期望 static", dec.Source)
		}
	})

	t.Run("能力表与静态表均不可用即 503", func(t *testing.T) {
		// 显式置空静态表 + 旧C7 未装配 → 两条路都没有，必须 RTR-503-003。
		empty := policy.New(policy.WithStaticCapabilities([]rtr.Capability{}))
		_, err := empty.Route(ctx, rtr.Task{Complexity: rtr.ComplexityLow})
		wantRtrCode(t, err, "RTR-503-003")
		if empty.Health().Status != health.Down {
			t.Fatal("两张表都不可用时健康态必须为 down")
		}

		// 旧C7 已装配但不可用，且静态表为空 → 同样 503（不得拿 旧C7 的失败当成功）。
		withDown := policy.New(
			policy.WithCapabilityTable(&fakeCapTable{}),
			policy.WithStaticCapabilities([]rtr.Capability{}),
		)
		withDown.SetTableDown(true)
		_, err = withDown.Route(ctx, rtr.Task{Complexity: rtr.ComplexityLow})
		wantRtrCode(t, err, "RTR-503-003")
	})

	t.Run("敏感度约束：confidential 只能选本地模型", func(t *testing.T) {
		f := newRouterFixture()
		dec, err := f.svc.Route(ctx, rtr.Task{
			Complexity:  rtr.ComplexityMedium,
			Sensitivity: rtr.SensitivityConfidential,
		})
		if err != nil {
			t.Fatal(err)
		}
		// 静态表里 cloud-* 的 MaxSensitivity 都低于 confidential。
		if !strings.HasPrefix(dec.ModelID, "local-") {
			t.Fatalf("机密数据不得路由到云端模型：%s", dec.ModelID)
		}
		if !strings.Contains(dec.Reason, "confidential") {
			t.Fatalf("理由必须可解释：%s", dec.Reason)
		}
	})

	t.Run("延迟与成本预算过滤", func(t *testing.T) {
		f := newRouterFixture()
		// 预算 400ms：静态表里只有 local-small(300) / cloud-cheap(500 不满足) 可选。
		dec, err := f.svc.Route(ctx, rtr.Task{
			Complexity: rtr.ComplexityLow, LatencyBudgetMS: 400,
		})
		if err != nil {
			t.Fatal(err)
		}
		if dec.ModelID != "local-small" {
			t.Fatalf("延迟预算下应选 local-small，实际 %s", dec.ModelID)
		}

		// 成本预算压到 0.0003：cloud-cheap(0.0004) 也出局，只剩本地模型。
		dec2, err := f.svc.Route(ctx, rtr.Task{
			Complexity: rtr.ComplexityLow, CostBudget: 0.0003,
		})
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(dec2.ModelID, "cloud-") {
			t.Fatalf("成本预算下不应选云端模型：%s", dec2.ModelID)
		}
	})

	t.Run("必需能力未覆盖即无可用模型", func(t *testing.T) {
		f := newRouterFixture()
		_, err := f.svc.Route(ctx, rtr.Task{
			Complexity:           rtr.ComplexityHigh,
			RequiredCapabilities: []string{"量子计算"},
		})
		wantRtrCode(t, err, "RTR-404-002")
	})

	t.Run("无满足约束的模型即 404", func(t *testing.T) {
		f := newRouterFixture()
		_, err := f.svc.Route(ctx, rtr.Task{
			Complexity:  rtr.ComplexityHigh,
			Sensitivity: rtr.SensitivityConfidential,
		})
		// 静态表里没有同时满足 high + confidential 的模型。
		wantRtrCode(t, err, "RTR-404-002")
	})

	t.Run("任务描述缺字段即 400", func(t *testing.T) {
		f := newRouterFixture()
		for _, task := range []rtr.Task{
			{}, // 全空
			{Complexity: "ultra"},
			{Sensitivity: "top-secret"},
			{LatencyBudgetMS: -1},
			{CostBudget: -0.1},
		} {
			if _, err := f.svc.Route(ctx, task); err == nil {
				t.Fatalf("任务 %+v 应被拒绝", task)
			} else {
				wantRtrCode(t, err, "RTR-400-001")
			}
		}
	})

	t.Run("降级链按优先级给出且不含被选模型", func(t *testing.T) {
		f := newRouterFixture()
		dec, err := f.svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityMedium})
		if err != nil {
			t.Fatal(err)
		}
		if len(dec.FallbackChain) == 0 {
			t.Fatal("必须给出降级链")
		}
		for _, m := range dec.FallbackChain {
			if m == dec.ModelID {
				t.Fatal("降级链不应包含已选模型")
			}
		}
	})

	t.Run("不静默降级到低精度模型", func(t *testing.T) {
		// 严格约束下没有候选：默认策略（AllowLowerCapability=false）应直接 404。
		f := newRouterFixture()
		_, err := f.svc.Route(ctx, rtr.Task{
			Complexity:  rtr.ComplexityHigh,
			Sensitivity: rtr.SensitivityConfidential,
		})
		wantRtrCode(t, err, "RTR-404-002")

		// 开启允许降档后，可以用低精度模型，但必须标记 Degraded。
		loose := newRouterFixture(policy.WithAllowLowerCapability(true))
		dec, err := loose.svc.Route(ctx, rtr.Task{
			Complexity:  rtr.ComplexityHigh,
			Sensitivity: rtr.SensitivityConfidential,
		})
		if err != nil {
			t.Fatalf("允许降档后应能选出模型：%v", err)
		}
		if !dec.Degraded {
			t.Fatal("降档选择必须标记 Degraded=true")
		}
		if !strings.Contains(dec.Reason, "已降档") {
			t.Fatalf("降档必须在理由中写明：%s", dec.Reason)
		}
	})

	t.Run("Fallback 沿降级链推进", func(t *testing.T) {
		f := newRouterFixture()
		first, err := f.svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityMedium})
		if err != nil {
			t.Fatal(err)
		}
		next, err := f.svc.Fallback(ctx, rtr.Current{ModelID: first.ModelID, Reason: "厂商限流"})
		if err != nil {
			t.Fatalf("降级失败：%v", err)
		}
		if next.ModelID == first.ModelID {
			t.Fatal("降级目标不得与当前模型相同")
		}
		if !strings.Contains(next.Reason, "降级") {
			t.Fatalf("降级理由缺失：%s", next.Reason)
		}
		if f.reg.Snapshot()["aei_router_fallback_total"] != 1 {
			t.Fatal("降级必须计数")
		}
		if len(f.chain.recs) != 2 {
			t.Fatalf("路由与降级都必须记入 C19，实际 %d 条", len(f.chain.recs))
		}
	})

	t.Run("Fallback 链耗尽即 404", func(t *testing.T) {
		f := newRouterFixture()
		first, err := f.svc.Route(ctx, rtr.Task{Complexity: rtr.ComplexityHigh})
		if err != nil {
			t.Fatal(err)
		}
		// 一步步耗尽降级链。
		cur := first.ModelID
		for i := 0; i < 10; i++ {
			dec, err := f.svc.Fallback(ctx, rtr.Current{ModelID: cur, Reason: "不可用"})
			if err != nil {
				wantRtrCode(t, err, "RTR-404-002")
				return
			}
			cur = dec.ModelID
		}
		t.Fatal("降级链应当能耗尽并报错")
	})

	t.Run("Fallback 入参校验", func(t *testing.T) {
		f := newRouterFixture()
		if _, err := f.svc.Fallback(ctx, rtr.Current{}); err == nil {
			t.Fatal("缺 model_id 应被拒绝")
		} else {
			wantRtrCode(t, err, "RTR-400-001")
		}
	})

	t.Run("判定不重试且记录进 C19 与 C21", func(t *testing.T) {
		f := newRouterFixture()
		dec, err := f.svc.Route(ctx, rtr.Task{
			Complexity: rtr.ComplexityLow, TraceID: "t-1", AgentID: "a-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(f.chain.recs) != 1 || f.chain.recs[0].Action != "route" ||
			f.chain.recs[0].Decision.ModelID != dec.ModelID {
			t.Fatalf("未记入 C19：%+v", f.chain.recs)
		}
		if len(*f.audit) != 1 || (*f.audit)[0].TraceID != "t-1" {
			t.Fatalf("未留痕 C21：%+v", *f.audit)
		}
		if f.reg.Snapshot()["aei_router_decision_total"] != 1 {
			t.Fatal("决策必须计数")
		}
	})

	t.Run("健康三态", func(t *testing.T) {
		f := newRouterFixture()
		if f.svc.Health().Status != health.Healthy {
			t.Fatal("C7 已装配且静态表非空时应健康")
		}
		f.svc.SetTableDown(true)
		if f.svc.Health().Status != health.Healthy {
			t.Fatal("仅 C7 不可用（已回落静态表）不应判为不可用")
		}

		// 静态表显式置空且 旧C7 不可用 → down。
		bad := policy.New(policy.WithStaticCapabilities([]rtr.Capability{}))
		if bad.Health().Status != health.Down {
			t.Fatal("静态表为空且无 C7 时必须为 down")
		}
	})
}
