package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	"github.com/aei/aei/internal/llm/contextmgr/impl/window"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/locator"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

func loc(ref string) locator.Locator {
	return locator.Locator{SourceRef: ref}
}

type fakeMemory struct {
	hits []ctxm.MemoryHit
	err  error
	got  struct {
		agentID, userID, query string
		topK                   int
	}
}

func (f *fakeMemory) Retrieve(_ context.Context, agentID, userID, query string, topK int) ([]ctxm.MemoryHit, error) {
	f.got.agentID, f.got.userID, f.got.query, f.got.topK = agentID, userID, query, topK
	if f.err != nil {
		return nil, f.err
	}
	return append([]ctxm.MemoryHit(nil), f.hits...), nil
}

type fixedTokenizer struct{ per int }

func (t fixedTokenizer) Count(text string) int {
	if text == "" {
		return 0
	}
	return t.per * len([]rune(text))
}

func wantCtxCode(t *testing.T, err error, want string) {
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

func newCtxFixture(opts ...window.Option) (*window.Service, *metrics.Mem, *fakeMemory) {
	reg := metrics.NewMem()
	m := &fakeMemory{}
	base := []window.Option{
		window.WithRegistry(reg),
		window.WithMemory(m),
		window.WithTokenizer(fixedTokenizer{per: 1}),
	}
	return window.New(append(base, opts...)...), reg, m
}

func buildReq(budget int) ctxm.BuildRequest {
	return ctxm.BuildRequest{
		SessionID:   "s1",
		AgentID:     "a1",
		UserID:      "u1",
		TokenBudget: budget,
		Messages: []ctxm.Message{
			{Role: ctxm.RoleSystem, Content: "SYS"},
			{Role: ctxm.RoleUser, Content: "旧问题"},
			{Role: ctxm.RoleAssistant, Content: "旧回答"},
			{Role: ctxm.RoleUser, Content: "最新问题"},
		},
	}
}

// ---------- 契约测试 ----------

// TestContractContextManagerC3 逐条验证 C03 契约卡的硬语义。
func TestContractContextManagerC3(t *testing.T) {
	ctx := context.Background()

	t.Run("注入内容必须可溯源", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		m.hits = []ctxm.MemoryHit{{EntryID: "e1", Content: "记忆内容", Loc: loc("mem://e1")}}

		req := buildReq(1000)
		req.Sources = []ctxm.Source{
			{Type: ctxm.SourceMemory, Ref: "mem://e1"},
		}
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Injected) != 1 {
			t.Fatalf("注入条数 = %d，期望 1", len(c.Injected))
		}
		for _, in := range c.Injected {
			if in.SourceRef == "" {
				t.Fatal("source_ref 必填")
			}
			if err := in.Locator.Validate(); err != nil {
				t.Fatalf("locator 非法（注入内容必须可溯源）：%v", err)
			}
		}
	})

	t.Run("Lite 只接受记忆来源", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		req := buildReq(1000)
		// 文档检索（旧C42）与输入数据端口已随 Lite 裁剪，传进去必须被拒。
		req.Sources = []ctxm.Source{{Type: "document"}}
		_, err := svc.Build(ctx, req)
		wantCtxCode(t, err, "CTX-400-001")
		req.Sources = []ctxm.Source{{Type: "input", Ref: "input://x"}}
		_, err = svc.Build(ctx, req)
		wantCtxCode(t, err, "CTX-400-001")
	})

	t.Run("缺 locator 的来源一律不注入", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		m.hits = []ctxm.MemoryHit{
			{EntryID: "e1", Content: "有来源", Loc: loc("mem://e1")},
			{EntryID: "e2", Content: "没来源"},
		}
		req := buildReq(1000)
		req.Sources = []ctxm.Source{{Type: ctxm.SourceMemory, Ref: "mem://e1"}}
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Injected) != 1 || c.Injected[0].Content != "有来源" {
			t.Fatalf("不可溯源的内容被注入了：%+v", c.Injected)
		}
		if len(c.Degraded) == 0 {
			t.Fatal("跳过注入必须留下降级说明")
		}
	})

	t.Run("检索不可用跳过注入并标 partial 但不阻塞生成", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		m.err = errors.New("记忆不可用")
		req := buildReq(1000)
		req.Sources = []ctxm.Source{
			{Type: ctxm.SourceMemory},
			{Type: ctxm.SourceMemory, Query: "第二个来源"},
		}
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatalf("检索不可用不应阻塞生成：%v", err)
		}
		if !c.Partial {
			t.Fatal("必须标记 partial")
		}
		if len(c.Injected) != 0 {
			t.Fatal("不可用的来源不应注入")
		}
		if len(c.Messages) == 0 {
			t.Fatal("对话历史必须保留")
		}
		if len(c.Degraded) != 2 {
			t.Fatalf("降级原因应逐条记录，实际 %d 条", len(c.Degraded))
		}
	})

	t.Run("必需来源不可用即 503", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		m.err = errors.New("记忆不可用")
		req := buildReq(1000)
		req.Sources = []ctxm.Source{{Type: ctxm.SourceMemory, Required: true}}
		_, err := svc.Build(ctx, req)
		wantCtxCode(t, err, "CTX-503-003")
	})

	t.Run("检索必须显式传隔离维度", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		req := buildReq(1000)
		req.Sources = []ctxm.Source{
			{Type: ctxm.SourceMemory},
		}
		if _, err := svc.Build(ctx, req); err != nil {
			t.Fatal(err)
		}
		if m.got.agentID != "a1" || m.got.userID != "u1" {
			t.Fatalf("记忆检索未传隔离维度：%+v", m.got)
		}
		// 未给 query 时回落到最后一条用户消息。
		if m.got.query != "最新问题" {
			t.Fatalf("query 回落异常：%q", m.got.query)
		}
	})

	t.Run("裁剪顺序固定：系统提示与最近对话优先", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		// 预算 6 token：SYS(3) + 最新问题(4) 放不下 → 只能保住 SYS。
		req := buildReq(6)
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Messages) == 0 || c.Messages[0].Role != ctxm.RoleSystem || c.Messages[0].Content != "SYS" {
			t.Fatalf("系统提示必须优先保留：%+v", c.Messages)
		}
		if !c.Truncated {
			t.Fatal("发生裁剪必须标记 truncated")
		}
		if c.TokenUsed > c.TokenBudget {
			t.Fatalf("超出预算：%d > %d", c.TokenUsed, c.TokenBudget)
		}
	})

	t.Run("中间历史按重要性补回", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		req := buildReq(20)
		req.Messages = []ctxm.Message{
			{Role: ctxm.RoleSystem, Content: "S"},
			{Role: ctxm.RoleUser, Content: "普通历史"},
			{Role: ctxm.RoleUser, Content: "重要约束", Important: true},
			{Role: ctxm.RoleUser, Content: "最新问题"},
		}
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		joined := ""
		for _, m := range c.Messages {
			joined += m.Content + "|"
		}
		if !strings.Contains(joined, "重要约束") {
			t.Fatalf("重要历史应被优先补回：%s", joined)
		}
	})

	t.Run("预算装不下系统提示即 422", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		req := buildReq(2) // SYS 占 3 token
		_, err := svc.Build(ctx, req)
		wantCtxCode(t, err, "CTX-422-002")
	})

	t.Run("入参校验", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		for _, r := range []ctxm.BuildRequest{
			{Messages: []ctxm.Message{{Role: ctxm.RoleUser, Content: "x"}}, TokenBudget: 100},
			{SessionID: "s1", TokenBudget: 100},
			{SessionID: "s1", Messages: []ctxm.Message{{Role: ctxm.RoleUser, Content: "x"}}},
			{SessionID: "s1", Messages: []ctxm.Message{{Role: "robot", Content: "x"}}, TokenBudget: 100},
			{SessionID: "s1", Messages: []ctxm.Message{{Role: ctxm.RoleUser, Content: "x"}},
				TokenBudget: 100, Sources: []ctxm.Source{{Type: "dream"}}},
		} {
			if _, err := svc.Build(ctx, r); err == nil {
				t.Fatalf("请求 %+v 应被拒绝", r)
			} else {
				wantCtxCode(t, err, "CTX-400-001")
			}
		}
	})

	t.Run("Trim 按新预算裁剪", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		c, err := svc.Build(ctx, buildReq(1000))
		if err != nil {
			t.Fatal(err)
		}
		trimmed, err := svc.Trim(ctx, c, 5)
		if err != nil {
			t.Fatal(err)
		}
		if trimmed.TokenUsed > 5 {
			t.Fatalf("裁剪后仍超预算：%d", trimmed.TokenUsed)
		}
		if !trimmed.Truncated {
			t.Fatal("裁剪后应标记 truncated")
		}
		if _, err := svc.Trim(ctx, c, 0); err == nil {
			t.Fatal("预算必须为正")
		} else {
			wantCtxCode(t, err, "CTX-400-001")
		}
	})

	t.Run("注入按分数排序且受预算约束", func(t *testing.T) {
		svc, _, m := newCtxFixture()
		m.hits = []ctxm.MemoryHit{
			{EntryID: "e1", Content: "低分内容", Score: 0.1, Loc: loc("mem://e1")},
			{EntryID: "e2", Content: "高分内容", Score: 0.9, Loc: loc("mem://e2")},
		}
		req := buildReq(21) // SYS(3) + 3 条对话(10) + 2 条注入(8) 正好装下
		req.Sources = []ctxm.Source{{Type: ctxm.SourceMemory, Query: "q"}}
		c, err := svc.Build(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if c.TokenUsed > c.TokenBudget {
			t.Fatalf("超出预算：%d > %d", c.TokenUsed, c.TokenBudget)
		}
		if len(c.Injected) != 2 {
			t.Fatalf("注入条数 = %d，期望 2", len(c.Injected))
		}
		if c.Injected[0].Score != 0.9 || c.Injected[1].Score != 0.1 {
			t.Fatalf("注入未按分数排序：%+v", c.Injected)
		}
	})

	t.Run("健康三态", func(t *testing.T) {
		svc, _, _ := newCtxFixture()
		if svc.Health().Status != health.Healthy {
			t.Fatal("全部端口可用时应健康")
		}
		svc.SetMemoryDown(true)
		if svc.Health().Status != health.Down {
			t.Fatal("记忆不可用应为 down")
		}
		noPorts := window.New()
		if noPorts.Health().Status != health.Degraded {
			t.Fatal("端口未装配应为 degraded（仍可工作，只是不注入）")
		}
	})
}
