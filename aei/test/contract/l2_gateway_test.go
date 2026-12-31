package contract

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/llm/gateway/impl/multiprovider"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

// fakeProvider 厂商适配器替身。
type fakeProvider struct {
	id       string
	chatErr  error
	embedErr error
	// emptyOnce 首次返回空内容，用于验证"绝不返回空内容伪装成功"。
	emptyOnce bool
	// emptyHit 标记 emptyOnce 是否已用掉。
	emptyHit bool
	// streamErr 流式失败时机："" 不失败；"before" 发帧前；"after" 发帧后。
	streamErr string

	chatCalls  int
	embedCalls int
	status     health.Status
}

func (f *fakeProvider) ID() string { return f.id }

func (f *fakeProvider) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	f.chatCalls++
	if f.emptyOnce && !f.emptyHit {
		f.emptyHit = true
		return mgw.Completion{
			ID: "empty", Model: req.Model,
			Choices: []mgw.Choice{{Index: 0, FinishReason: "stop"}},
		}, nil
	}
	if f.chatErr != nil {
		return mgw.Completion{}, f.chatErr
	}
	return mgw.Completion{
		ID: "cmpl-1", Model: req.Model,
		Choices:  []mgw.Choice{{Index: 0, Message: mgw.Message{Role: mgw.RoleAssistant, Content: "回答内容"}, FinishReason: "stop"}},
		Usage:    mgw.Usage{PromptTokens: 10, CompletionTokens: 5},
		Provider: f.id,
	}, nil
}

func (f *fakeProvider) ChatStream(_ context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	if f.streamErr == "before" {
		return f.chatErr
	}
	if err := out(mgw.StreamChunk{ID: "s1", Model: req.Model, Delta: "第一段"}); err != nil {
		return err
	}
	if f.streamErr == "after" {
		return f.chatErr
	}
	return out(mgw.StreamChunk{ID: "s1", Model: req.Model, Delta: "第二段", Finish: "stop"})
}

func (f *fakeProvider) Embed(_ context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	f.embedCalls++
	if f.embedErr != nil {
		return mgw.EmbedResult{}, f.embedErr
	}
	vecs := make([][]float32, 0, len(req.Input))
	for range req.Input {
		vecs = append(vecs, []float32{0.1, 0.2, 0.3})
	}
	return mgw.EmbedResult{Model: req.Model, Provider: f.id, Vectors: vecs,
		Usage: mgw.Usage{PromptTokens: len(req.Input), CompletionTokens: 0}}, nil
}

func (f *fakeProvider) Health() health.Report {
	st := f.status
	if st == "" {
		st = health.Healthy
	}
	return health.Report{Component: f.id, Status: st, CheckedAt: time.Now().UTC()}
}

// mapRouter 降级链替身。
type mapRouter struct {
	chain map[string]string
	calls int
}

func (m *mapRouter) Fallback(_ context.Context, current, _ string) (string, bool) {
	m.calls++
	next, ok := m.chain[current]
	return next, ok && next != ""
}

// fakeVault C20 替身。
type fakeVault struct {
	ok  map[string]bool
	err error
}

func (v *fakeVault) Resolve(_ context.Context, ref mgw.CredentialRef) (string, error) {
	if v.err != nil {
		return "", v.err
	}
	if v.ok != nil && !v.ok[string(ref)] {
		return "", errors.New("凭据不存在")
	}
	return "resolved-secret", nil
}

func mgwErr(code aierrors.Category, seq int, msg string) error {
	return aierrors.New(aierrors.NewCode(mgw.Domain, code, seq), msg)
}

func newGatewayFixture(opts ...multiprovider.Option) (*multiprovider.Service, *metrics.Mem, *[]mgw.AuditEvent) {
	reg := metrics.NewMem()
	evs := &[]mgw.AuditEvent{}
	base := []multiprovider.Option{
		multiprovider.WithRegistry(reg),
		multiprovider.WithSleeper(func(time.Duration) {}),
		multiprovider.WithAuditor(func(_ context.Context, e mgw.AuditEvent) { *evs = append(*evs, e) }),
	}
	return multiprovider.New(append(base, opts...)...), reg, evs
}

func chatReq(model string) mgw.ChatRequest {
	return mgw.ChatRequest{
		Model: model,
		Messages: []mgw.Message{
			{Role: mgw.RoleSystem, Content: "你是助手"},
			{Role: mgw.RoleUser, Content: "你好"},
		},
		Metadata:       mgw.Metadata{TraceID: "t-1", AgentID: "a-1"},
		IdempotencyKey: "k-1",
	}
}

func wantMgwCode(t *testing.T, err error, want string) {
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

// TestContractGatewayC1 逐条验证 C01 契约卡的硬语义。
func TestContractGatewayC1(t *testing.T) {
	ctx := context.Background()

	t.Run("同步对话成功并回带厂商与用量", func(t *testing.T) {
		p := &fakeProvider{id: "vendor-a"}
		svc, reg, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		comp, err := svc.Chat(ctx, chatReq("m1"))
		if err != nil {
			t.Fatalf("调用失败：%v", err)
		}
		if comp.Provider != "vendor-a" || comp.Choices[0].Message.Content != "回答内容" {
			t.Fatalf("结果异常：%+v", comp)
		}
		if comp.Usage.Total() != 15 {
			t.Fatalf("用量异常：%+v", comp.Usage)
		}
		if reg.Snapshot()["aei_gateway_request_total"] != 1 {
			t.Fatal("请求计数不符")
		}
		if reg.Snapshot()["aei_gateway_token_total"] != 15 {
			t.Fatal("token 计数不符")
		}
	})

	t.Run("空内容绝不伪装成功", func(t *testing.T) {
		// 唯一厂商返回空内容，且没有降级链 → 必须报错。
		p := &fakeProvider{id: "vendor-a", emptyOnce: true}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-503-004")
	})

	t.Run("空内容触发降级并成功", func(t *testing.T) {
		p := &fakeProvider{id: "vendor-a", emptyOnce: true}
		q := &fakeProvider{id: "vendor-b"}
		svc, reg, evs := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
			multiprovider.WithRouter(&mapRouter{chain: map[string]string{"m1": "m2"}}),
		)
		comp, err := svc.Chat(ctx, chatReq("m1"))
		if err != nil {
			t.Fatalf("应降级成功：%v", err)
		}
		if comp.Provider != "vendor-b" || comp.Failovers != 1 {
			t.Fatalf("降级结果异常：%+v", comp)
		}
		if reg.Snapshot()["aei_gateway_failover_total"] != 1 {
			t.Fatal("故障转移必须计数")
		}
		if len(*evs) == 0 || (*evs)[0].Action != "failover" {
			t.Fatalf("故障转移必须留痕：%+v", *evs)
		}
	})

	t.Run("跨厂商切换不超过 2 次", func(t *testing.T) {
		// 每次都失败，降级链无限长——切换次数必须被 MaxFailover 卡住。
		down := mgwErr(aierrors.Unavailable, 4, "厂商不可用")
		p := &fakeProvider{id: "a", chatErr: down}
		q := &fakeProvider{id: "b", chatErr: down}
		r := &fakeProvider{id: "c", chatErr: down}
		s4 := &fakeProvider{id: "d", chatErr: down}
		svc, reg, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
			multiprovider.WithProvider(r, []string{"m3"}, ""),
			multiprovider.WithProvider(s4, []string{"m4"}, ""),
			multiprovider.WithRouter(&mapRouter{chain: map[string]string{
				"m1": "m2", "m2": "m3", "m3": "m4",
			}}),
		)
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-503-004")
		if got := reg.Snapshot()["aei_gateway_failover_total"]; got > float64(mgw.MaxFailover) {
			t.Fatalf("跨厂商切换 %v 次，超过上限 %d", got, mgw.MaxFailover)
		}
	})

	t.Run("凭据解析失败即 401 且不打厂商", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, "vault://llm/a"),
			multiprovider.WithVault(&fakeVault{ok: map[string]bool{}}),
		)
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-401-001")
		if p.chatCalls != 0 {
			t.Fatalf("凭据都没解析出来就打厂商了，实际 %d 次", p.chatCalls)
		}
	})

	t.Run("厂商鉴权失败即 401 且不重试不转移", func(t *testing.T) {
		p := &fakeProvider{id: "a", chatErr: mgwErr(aierrors.Unauthenticated, 1, "厂商鉴权失败")}
		rt := &mapRouter{chain: map[string]string{"m1": "m2"}}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, "vault://llm/a"),
			multiprovider.WithVault(&fakeVault{ok: map[string]bool{"vault://llm/a": true}}),
			multiprovider.WithRouter(rt),
		)
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-401-001")
		if p.chatCalls != 1 {
			t.Fatalf("鉴权失败不得重试，实际调用 %d 次", p.chatCalls)
		}
		if rt.calls != 0 {
			t.Fatal("鉴权失败不得换厂商（换了也没用）")
		}
	})

	t.Run("凭据必须是 vault 引用且本组件不持密钥", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, "sk-明文密钥"),
		)
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-401-001")

		if (mgw.CredentialRef("vault://llm/a")).IsVaultRef() != true {
			t.Fatal("vault:// 应被识别为合法引用")
		}
		if (mgw.CredentialRef("sk-xxx")).IsVaultRef() {
			t.Fatal("明文密钥不得被识别为合法引用")
		}
	})

	t.Run("参数不被支持即 422 且不重试", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		req := chatReq("m1")
		req.ResponseFormat = &mgw.ResponseFormat{Type: "protobuf"}
		_, err := svc.Chat(ctx, req)
		wantMgwCode(t, err, "MGW-422-002")
		if p.chatCalls != 0 {
			t.Fatal("参数校验失败不应打到厂商")
		}
	})

	t.Run("入参校验一律 422", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		bad := []mgw.ChatRequest{
			{Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}}},
			{Model: "m1"},
			{Model: "m1", Messages: []mgw.Message{{Role: "robot", Content: "x"}}},
			{Model: "m1", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}}, MaxTokens: -1},
		}
		for _, r := range bad {
			if _, err := svc.Chat(ctx, r); err == nil {
				t.Fatalf("请求 %+v 应被拒绝", r)
			} else {
				wantMgwCode(t, err, "MGW-422-002")
			}
		}
		temp := 3.0
		r := chatReq("m1")
		r.Temperature = &temp
		if _, err := svc.Chat(ctx, r); err == nil {
			t.Fatal("temperature 越界应被拒绝")
		} else {
			wantMgwCode(t, err, "MGW-422-002")
		}
	})

	t.Run("全部厂商不可用即 503", func(t *testing.T) {
		down := mgwErr(aierrors.Unavailable, 4, "厂商不可用")
		p := &fakeProvider{id: "a", chatErr: down, status: health.Down}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		_, err := svc.Chat(ctx, chatReq("m1"))
		wantMgwCode(t, err, "MGW-503-004")
	})

	t.Run("没有厂商能提供该模型即 422", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		_, err := svc.Chat(ctx, chatReq("不存在的模型"))
		wantMgwCode(t, err, "MGW-422-002")
	})

	t.Run("限流重试 2 次后转降级", func(t *testing.T) {
		limited := mgwErr(aierrors.TooManyRequests, 3, "厂商限流")
		p := &retryProvider{fakeProvider: &fakeProvider{id: "a"}, errs: []error{limited, limited, limited}}
		q := &fakeProvider{id: "b"}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
			multiprovider.WithRouter(&mapRouter{chain: map[string]string{"m1": "m2"}}),
		)
		comp, err := svc.Chat(ctx, chatReq("m1"))
		if err != nil {
			t.Fatalf("应降级成功：%v", err)
		}
		if p.calls != mgw.MaxRetries+1 {
			t.Fatalf("原地重试次数 = %d，期望 %d", p.calls, mgw.MaxRetries+1)
		}
		if comp.Provider != "b" {
			t.Fatalf("应切到 b，实际 %s", comp.Provider)
		}
	})

	t.Run("流式输出", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		var sb strings.Builder
		err := svc.ChatStream(ctx, chatReq("m1"), func(c mgw.StreamChunk) error {
			sb.WriteString(c.Delta)
			if c.Provider != "a" {
				t.Fatalf("流式帧必须带厂商：%+v", c)
			}
			return nil
		})
		if err != nil || sb.String() != "第一段第二段" {
			t.Fatalf("流式输出异常：%q / %v", sb.String(), err)
		}
	})

	t.Run("流式已发帧后不得换厂商", func(t *testing.T) {
		down := mgwErr(aierrors.Unavailable, 4, "厂商不可用")
		p := &fakeProvider{id: "a", chatErr: down, streamErr: "after"}
		q := &fakeProvider{id: "b"}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
			multiprovider.WithRouter(&mapRouter{chain: map[string]string{"m1": "m2"}}),
		)
		got := 0
		err := svc.ChatStream(ctx, chatReq("m1"), func(mgw.StreamChunk) error { got++; return nil })
		if err == nil {
			t.Fatal("发帧后失败应返回错误")
		}
		wantMgwCode(t, err, "MGW-503-004")
		if got != 1 {
			t.Fatalf("应只收到已发出的 1 帧，实际 %d", got)
		}
	})

	t.Run("流式发帧前失败可换厂商", func(t *testing.T) {
		down := mgwErr(aierrors.Unavailable, 4, "厂商不可用")
		p := &fakeProvider{id: "a", chatErr: down, streamErr: "before"}
		q := &fakeProvider{id: "b"}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
			multiprovider.WithRouter(&mapRouter{chain: map[string]string{"m1": "m2"}}),
		)
		var sb strings.Builder
		err := svc.ChatStream(ctx, chatReq("m1"), func(c mgw.StreamChunk) error {
			sb.WriteString(c.Delta)
			return nil
		})
		if err != nil || sb.String() != "第一段第二段" {
			t.Fatalf("应换厂商后成功：%q / %v", sb.String(), err)
		}
	})

	t.Run("向量化", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, reg, _ := newGatewayFixture(multiprovider.WithProvider(p, []string{"emb-1"}, ""))
		res, err := svc.Embed(ctx, mgw.EmbedRequest{Model: "emb-1", Input: []string{"甲", "乙"}})
		if err != nil {
			t.Fatalf("向量化失败：%v", err)
		}
		if len(res.Vectors) != 2 || res.Provider != "a" {
			t.Fatalf("结果异常：%+v", res)
		}
		if reg.Snapshot()["aei_gateway_request_total"] != 1 {
			t.Fatal("请求计数不符")
		}
		for _, bad := range []mgw.EmbedRequest{
			{Input: []string{"x"}},
			{Model: "emb-1"},
			{Model: "emb-1", Input: []string{""}},
		} {
			if _, err := svc.Embed(ctx, bad); err == nil {
				t.Fatalf("请求 %+v 应被拒绝", bad)
			} else {
				wantMgwCode(t, err, "MGW-422-002")
			}
		}
	})

	t.Run("健康三态", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		q := &fakeProvider{id: "b", status: health.Degraded}
		svc, _, _ := newGatewayFixture(
			multiprovider.WithProvider(p, []string{"m1"}, ""),
			multiprovider.WithProvider(q, []string{"m2"}, ""),
		)
		if svc.Health("").Status != health.Degraded {
			t.Fatal("聚合应取最差态")
		}
		if svc.Health("a").Status != health.Healthy {
			t.Fatal("单厂商查询不符")
		}
		if svc.Health("不存在").Status != health.Down {
			t.Fatal("未知厂商应为 down")
		}
		if multiprovider.New().Health("").Status != health.Down {
			t.Fatal("未注册任何厂商应为 down")
		}
	})

	t.Run("留痕与审计", func(t *testing.T) {
		p := &fakeProvider{id: "a"}
		svc, _, evs := newGatewayFixture(multiprovider.WithProvider(p, []string{"m1"}, ""))
		if _, err := svc.Chat(ctx, chatReq("m1")); err != nil {
			t.Fatal(err)
		}
		if len(*evs) != 1 || (*evs)[0].TraceID != "t-1" || (*evs)[0].Provider != "a" {
			t.Fatalf("留痕异常：%+v", *evs)
		}
	})
}

// retryProvider 按顺序返回预设错误，之后转交内层实现。
type retryProvider struct {
	*fakeProvider
	errs  []error
	calls int
}

func (r *retryProvider) ID() string { return r.fakeProvider.id }

func (r *retryProvider) Chat(ctx context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	r.calls++
	if r.calls <= len(r.errs) {
		return mgw.Completion{}, r.errs[r.calls-1]
	}
	return r.fakeProvider.Chat(ctx, req)
}

func (r *retryProvider) Health() health.Report { return r.fakeProvider.Health() }
