package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/llm/safety/impl/rulescan"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

type fakeLexicon struct {
	rules map[string][]saf.Rule
	err   error
}

func (f *fakeLexicon) Load(_ context.Context, ref string) ([]saf.Rule, error) {
	if f.err != nil {
		return nil, f.err
	}
	return append([]saf.Rule(nil), f.rules[ref]...), nil
}

func newSafeFixture(opts ...rulescan.Option) (*rulescan.Service, *metrics.Mem, *fakeLexicon, *[]saf.AuditEvent, *[]saf.Alert) {
	reg := metrics.NewMem()
	lex := &fakeLexicon{rules: map[string][]saf.Rule{}}
	evs := &[]saf.AuditEvent{}
	al := &[]saf.Alert{}
	base := []rulescan.Option{
		rulescan.WithRegistry(reg),
		rulescan.WithLexicon(lex),
		rulescan.WithAuditor(func(_ context.Context, e saf.AuditEvent) { *evs = append(*evs, e) }),
		rulescan.WithAlerter(func(_ context.Context, a saf.Alert) { *al = append(*al, a) }),
	}
	return rulescan.New(append(base, opts...)...), reg, lex, evs, al
}

func wantSafCode(t *testing.T, err error, want string) {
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

// TestContractSafetyC6 逐条验证 C06 契约卡的硬语义。
func TestContractSafetyC6(t *testing.T) {
	ctx := context.Background()

	t.Run("命中阻断规则一律不放行", func(t *testing.T) {
		svc, reg, _, evs, _ := newSafeFixture()
		const content = "这段内容含有违禁词"
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     content,
			Policy:      saf.Policy{Rules: []saf.Rule{{RuleID: "r1", Kind: saf.KindLexicon, Pattern: "违禁词"}}},
			ActionOnHit: saf.ActionBlock,
			TraceID:     "t-1", AgentID: "a-1",
		})
		wantSafCode(t, err, "SAF-422-002")
		if res.Passed {
			t.Fatal("命中阻断规则不得放行")
		}
		if len(res.Hits) != 1 || res.Hits[0].RuleID != "r1" {
			t.Fatalf("命中清单异常：%+v", res.Hits)
		}
		// 命中必须可定位。
		if err := res.Hits[0].Locator.Validate(); err != nil {
			t.Fatalf("hit 缺少合法 locator：%v", err)
		}
		cr := res.Hits[0].Locator.CharRange
		if cr == nil || content[cr.Start:cr.End] != "违禁词" {
			t.Fatalf("char_range 未指向命中片段：%+v", cr)
		}
		if reg.Snapshot()["aei_safety_block_total"] != 1 {
			t.Fatal("拦截必须计数")
		}
		if len(*evs) == 0 || (*evs)[len(*evs)-1].Action != "block" {
			t.Fatalf("每次拦截必须计入 C21：%+v", *evs)
		}
	})

	t.Run("mask 动作改写后放行", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content: "联系方式 13800138000",
			Policy: saf.Policy{Rules: []saf.Rule{{
				RuleID: "phone", Kind: saf.KindRegex, Pattern: `1\d{10}`, Action: saf.ActionMask,
			}}},
			ActionOnHit: saf.ActionBlock,
		})
		if err != nil {
			t.Fatalf("mask 不应报错：%v", err)
		}
		if !res.Passed {
			t.Fatal("mask 动作应放行")
		}
		if res.MaskedContent != "联系方式 ***" {
			t.Fatalf("打码结果异常：%q", res.MaskedContent)
		}
		if strings.Contains(res.MaskedContent, "13800138000") {
			t.Fatal("原文仍残留")
		}
	})

	t.Run("flag 动作放行但记录", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "提及竞品名称",
			Policy:      saf.Policy{Rules: []saf.Rule{{RuleID: "r2", Kind: saf.KindLexicon, Pattern: "竞品"}}},
			ActionOnHit: saf.ActionFlag,
		})
		if err != nil || !res.Passed {
			t.Fatalf("flag 应放行：%+v / %v", res, err)
		}
		if len(res.Hits) != 1 || res.Hits[0].Action != saf.ActionFlag {
			t.Fatalf("flag 命中未记录：%+v", res.Hits)
		}
		if res.MaskedContent != "" {
			t.Fatal("flag 不得改写内容")
		}
	})

	t.Run("策略库不可用即按最严处理并告警", func(t *testing.T) {
		svc, reg, lex, _, al := newSafeFixture()
		// 词库里有一条 mask 规则：正常情况下会是 mask。
		lex.rules["lex-1"] = []saf.Rule{{
			RuleID: "secret", Kind: saf.KindLexicon, Pattern: "机密", Action: saf.ActionMask,
		}}

		// 正常情况：mask 放行。
		ok, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "这是机密内容",
			Policy:      saf.Policy{LexiconRef: "lex-1"},
			ActionOnHit: saf.ActionFlag,
		})
		if err != nil || !ok.Passed {
			t.Fatalf("正常情况下应 mask 放行：%+v / %v", ok, err)
		}

		// 词库不可用：**按最严处理**→同一条规则改按 block 执行，绝不跳过过滤。
		svc.SetLexiconDown(true)
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "这是机密内容",
			Policy:      saf.Policy{LexiconRef: "lex-1", Rules: []saf.Rule{{RuleID: "inline", Kind: saf.KindLexicon, Pattern: "机密"}}},
			ActionOnHit: saf.ActionFlag,
		})
		wantSafCode(t, err, "SAF-422-002")
		if res.Passed {
			t.Fatal("降级时不得放行（必须按最严）")
		}
		if !res.Degraded || res.DegradedReason == "" {
			t.Fatalf("必须标记降级并给出原因：%+v", res)
		}
		if reg.Snapshot()["aei_safety_degrade_total"] != 1 {
			t.Fatal("降级必须计数")
		}
		if len(*al) != 1 || (*al)[0].Level != "error" {
			t.Fatalf("降级必须告警：%+v", *al)
		}
	})

	t.Run("词库加载失败同样按最严处理", func(t *testing.T) {
		svc, _, lex, _, _ := newSafeFixture()
		lex.err = errors.New("标准规范库不可读")
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "敏感内容",
			Policy:      saf.Policy{LexiconRef: "lex-1", Rules: []saf.Rule{{RuleID: "r", Kind: saf.KindLexicon, Pattern: "敏感"}}},
			ActionOnHit: saf.ActionFlag,
		})
		wantSafCode(t, err, "SAF-422-002")
		if !res.Degraded {
			t.Fatal("词库加载失败必须标记降级")
		}
	})

	t.Run("词库规则与内联规则合并生效", func(t *testing.T) {
		svc, _, lex, _, _ := newSafeFixture()
		lex.rules["lex-1"] = []saf.Rule{{RuleID: "from-lex", Kind: saf.KindLexicon, Pattern: "甲", Action: saf.ActionFlag}}
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content: "甲与乙",
			Policy: saf.Policy{
				LexiconRef: "lex-1",
				Rules:      []saf.Rule{{RuleID: "inline", Kind: saf.KindLexicon, Pattern: "乙", Action: saf.ActionFlag}},
			},
			ActionOnHit: saf.ActionFlag,
		})
		if err != nil || len(res.Hits) != 2 || res.RulesApplied != 2 {
			t.Fatalf("规则未合并：%+v / %v", res, err)
		}
	})

	t.Run("格式要求类规则：不满足即命中", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		_, err := svc.Filter(ctx, saf.FilterRequest{
			Content: "一段没有声明的输出",
			Policy: saf.Policy{Rules: []saf.Rule{{
				RuleID: "disclaimer", Kind: saf.KindFormat, Pattern: "免责声明",
			}}},
			ActionOnHit: saf.ActionBlock,
		})
		wantSafCode(t, err, "SAF-422-002")

		ok, err := svc.Filter(ctx, saf.FilterRequest{
			Content: "免责声明：本回答仅供参考。",
			Policy: saf.Policy{Rules: []saf.Rule{{
				RuleID: "disclaimer", Kind: saf.KindFormat, Pattern: "免责声明",
			}}},
			ActionOnHit: saf.ActionBlock,
		})
		if err != nil || !ok.Passed {
			t.Fatalf("满足格式要求应放行：%+v / %v", ok, err)
		}
	})

	t.Run("策略与入参校验一律 400", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		cases := []saf.FilterRequest{
			{Content: "x", Policy: saf.Policy{}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{Kind: saf.KindLexicon, Pattern: "p"}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{RuleID: "r", Pattern: "p"}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{RuleID: "r", Kind: saf.KindLexicon}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{RuleID: "r", Kind: "magic", Pattern: "p"}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{RuleID: "r", Kind: saf.KindRegex, Pattern: "("}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{Rules: []saf.Rule{{RuleID: "r", Kind: saf.KindLexicon, Pattern: "p", Action: "warn"}}}, ActionOnHit: saf.ActionBlock},
			{Content: "x", Policy: saf.Policy{LexiconRef: "l"}, ActionOnHit: "warn"},
		}
		for i, r := range cases {
			if _, err := svc.Filter(ctx, r); err == nil {
				t.Fatalf("第 %d 个请求应被拒绝：%+v", i+1, r)
			} else {
				wantSafCode(t, err, "SAF-400-001")
			}
		}
	})

	t.Run("空内容直接放行但规则数如实报告", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "",
			Policy:      saf.Policy{Rules: []saf.Rule{{RuleID: "r", Kind: saf.KindLexicon, Pattern: "p"}}},
			ActionOnHit: saf.ActionBlock,
		})
		if err != nil || !res.Passed || res.RulesApplied != 1 {
			t.Fatalf("空内容处理异常：%+v / %v", res, err)
		}
	})

	t.Run("健康检查：生效规则为 0 等于没过滤", func(t *testing.T) {
		svc, _, _, _, _ := newSafeFixture()
		if svc.Health().Status != health.Healthy {
			t.Fatal("初始（未过滤过）应健康")
		}
		svc.SetLexiconDown(true)
		if svc.Health().Status != health.Down {
			t.Fatal("策略库不可用应为 down")
		}
		// 过滤了一次但一条规则都没生效 → 等于没过滤，必须 down。
		empty := rulescan.New()
		if _, err := empty.Filter(ctx, saf.FilterRequest{
			Content: "x", Policy: saf.Policy{LexiconRef: "l"}, ActionOnHit: saf.ActionBlock,
		}); err != nil {
			t.Fatal(err)
		}
		if empty.Health().Status != health.Down {
			t.Fatal("生效规则为 0 时应为 down（安全强制项失效必须可见）")
		}
	})
}
