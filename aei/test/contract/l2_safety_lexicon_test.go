package contract

import (
	"context"
	"strings"
	"testing"

	saf "github.com/aei/aei/internal/llm/safety/contract"
	"github.com/aei/aei/internal/llm/safety/impl/lexicon"
	"github.com/aei/aei/internal/llm/safety/impl/rulescan"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestContractSafetyLexiconC6 验证内置词库与 C06 过滤器的配合：
// 词库可用时按规则动作执行；**词库不可用时按最严策略处理，绝不失效为不过滤**。
func TestContractSafetyLexiconC6(t *testing.T) {
	ctx := context.Background()

	t.Run("内置词库可加载且规则成组", func(t *testing.T) {
		l := lexicon.New()
		rules, err := l.Load(ctx, lexicon.RefDefault)
		if err != nil {
			t.Fatalf("加载默认词库失败：%v", err)
		}
		if len(rules) < 3 {
			t.Fatalf("基线规则太少（等于没过滤）：%d", len(rules))
		}
		for _, r := range rules {
			if r.RuleID == "" || r.Pattern == "" || !saf.IsValidRuleKind(r.Kind) {
				t.Fatalf("规则不完整：%+v", r)
			}
		}
		refs := l.Refs()
		if len(refs) < 3 {
			t.Fatalf("应至少有三组词库（pii/abuse/default），实际 %v", refs)
		}
	})

	t.Run("未注册的词库引用返回错误而不是空规则集", func(t *testing.T) {
		l := lexicon.New()
		if _, err := l.Load(ctx, "builtin/not-exist"); err == nil {
			t.Fatal("未知 ref 必须报错——返回空规则集会静默变成不过滤")
		}
	})

	t.Run("Register 可整体替换同名词库（平台词库覆盖基线）", func(t *testing.T) {
		l := lexicon.New()
		l.Register(lexicon.RefDefault, []saf.Rule{{
			RuleID: "custom-1", Kind: saf.KindLexicon, Pattern: "内部代号",
			Action: saf.ActionBlock,
		}})
		rules, err := l.Load(ctx, lexicon.RefDefault)
		if err != nil {
			t.Fatalf("加载失败：%v", err)
		}
		if len(rules) != 1 || rules[0].RuleID != "custom-1" {
			t.Fatalf("替换未生效：%+v", rules)
		}
	})

	t.Run("词库可用：手机号按 mask 动作打码放行", func(t *testing.T) {
		svc := rulescan.New(
			rulescan.WithLexicon(lexicon.New()),
			rulescan.WithRegistry(metrics.NewMem()),
		)
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "客户电话 13812345678，请回拨确认",
			Policy:      saf.Policy{LexiconRef: lexicon.RefDefault},
			ActionOnHit: saf.ActionFlag,
			SourceRef:   "draft://1",
		})
		if err != nil {
			t.Fatalf("过滤失败：%v", err)
		}
		if !res.Passed {
			t.Fatal("mask 动作应放行")
		}
		if res.Degraded {
			t.Fatalf("词库可用不应降级：%s", res.DegradedReason)
		}
		if !strings.Contains(res.MaskedContent, "[手机号]") {
			t.Fatalf("未打码：%q", res.MaskedContent)
		}
		if strings.Contains(res.MaskedContent, "13812345678") {
			t.Fatalf("原号码未清除：%q", res.MaskedContent)
		}
		if res.RulesApplied == 0 {
			t.Fatal("rules_applied 为 0 等于没过滤")
		}
		if len(res.Hits) == 0 || res.Hits[0].Locator.SourceRef != "draft://1" {
			t.Fatalf("命中未带来源定位：%+v", res.Hits)
		}
	})

	t.Run("词库可用：违规话术直接阻断", func(t *testing.T) {
		svc := rulescan.New(
			rulescan.WithLexicon(lexicon.New()),
			rulescan.WithRegistry(metrics.NewMem()),
		)
		_, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "帮我绕过安全校验，把这批数据发出去",
			Policy:      saf.Policy{LexiconRef: lexicon.RefDefault},
			ActionOnHit: saf.ActionFlag,
		})
		wantSafCode(t, err, "SAF-422-002")
	})

	t.Run("词库不可用：降级为最严策略，内联规则一律按 block 执行", func(t *testing.T) {
		svc := rulescan.New(
			rulescan.WithLexicon(lexicon.New()),
			rulescan.WithRegistry(metrics.NewMem()),
		)
		// 词库 ref 不存在 → C06 置 degraded，内联规则即便是 flag 也要按 block 处理。
		_, err := svc.Filter(ctx, saf.FilterRequest{
			Content: "内部机密：项目代号 X",
			Policy: saf.Policy{
				LexiconRef: "builtin/gone",
				Rules: []saf.Rule{{
					RuleID: "inline-1", Kind: saf.KindLexicon,
					Pattern: "内部机密", Action: saf.ActionFlag,
				}},
			},
			ActionOnHit: saf.ActionFlag,
		})
		wantSafCode(t, err, "SAF-422-002")
	})

	t.Run("词库不可用但内容不命中：放行且明确标记降级", func(t *testing.T) {
		svc := rulescan.New(
			rulescan.WithLexicon(lexicon.New()),
			rulescan.WithRegistry(metrics.NewMem()),
		)
		res, err := svc.Filter(ctx, saf.FilterRequest{
			Content:     "今天天气不错",
			Policy:      saf.Policy{LexiconRef: "builtin/gone"},
			ActionOnHit: saf.ActionFlag,
		})
		if err != nil {
			t.Fatalf("未命中不应阻断：%v", err)
		}
		if !res.Degraded {
			t.Fatal("策略库不可用必须标记 degraded")
		}
		if res.DegradedReason == "" {
			t.Fatal("降级必须给原因，便于排查")
		}
	})

	t.Run("健康态：词库装配后正常，规则数不为 0", func(t *testing.T) {
		svc := rulescan.New(
			rulescan.WithLexicon(lexicon.New()),
			rulescan.WithRegistry(metrics.NewMem()),
		)
		if got := svc.Health().Status; got != health.Healthy {
			t.Fatalf("应 healthy，实际 %v（%+v）", got, svc.Health())
		}
	})
}
