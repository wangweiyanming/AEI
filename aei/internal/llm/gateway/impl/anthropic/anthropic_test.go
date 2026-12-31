package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	aerr "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// newProvider 起一个假 Anthropic 端点并返回指向它的适配器。
func newProvider(t *testing.T, handler http.HandlerFunc, models map[string]string) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(Config{
		ID: "claude", BaseURL: srv.URL + "/v1", Models: models,
		APIKey: func(context.Context) (string, error) { return "sk-ant-test", nil },
	})
	if err != nil {
		t.Fatalf("构造适配器失败：%v", err)
	}
	return p, srv
}

// TestNewValidates 覆盖构造参数校验。
func TestNewValidates(t *testing.T) {
	if _, err := New(Config{BaseURL: "https://x/v1"}); err == nil {
		t.Fatal("缺少厂商标识应报错")
	}
	if _, err := New(Config{ID: "v"}); err == nil {
		t.Fatal("缺少端点应报错")
	}
	p, err := New(Config{ID: "v", BaseURL: "https://x/v1/", Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	if p.cfg.BaseURL != "https://x/v1" {
		t.Fatalf("端点末尾斜杠应被去掉：%s", p.cfg.BaseURL)
	}
	if p.cfg.Timeout != DefaultTimeout {
		t.Fatalf("未给超时应取默认值，实得 %v", p.cfg.Timeout)
	}
	if p.ID() != "v" {
		t.Fatalf("ID() 返回 %s", p.ID())
	}
}

// TestChat 断言**协议形状**：路径、两个头、system 上提、角色名、max_tokens 兜底。
func TestChat(t *testing.T) {
	var (
		gotPath    string
		gotAPIKey  string
		gotVersion string
		gotBody    map[string]any
	)
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{
			"id":"msg_01","model":"claude-3-5-sonnet-20241022","stop_reason":"end_turn",
			"content":[{"type":"text","text":"你好"},{"type":"text","text":"，世界"}],
			"usage":{"input_tokens":12,"output_tokens":5}}`))
	}, map[string]string{"claude-haiku": "claude-3-5-haiku-20241022"})

	temp := 0.3
	topP := 0.9
	comp, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model: "claude-haiku",
		Messages: []mgw.Message{
			{Role: mgw.RoleSystem, Content: "你是严谨的评审"},
			{Role: mgw.RoleSystem, Content: "只答事实"},
			{Role: mgw.RoleUser, Content: "介绍一下自己"},
			{Role: mgw.RoleAssistant, Content: "好的"},
			{Role: mgw.RoleUser, Content: "继续"},
		},
		Temperature: &temp,
		TopP:        &topP,
	})
	if err != nil {
		t.Fatalf("对话失败：%v", err)
	}

	if gotPath != "/v1/messages" {
		t.Fatalf("路径应为 /v1/messages，实得 %s", gotPath)
	}
	if gotAPIKey != "sk-ant-test" {
		t.Fatalf("密钥应走 x-api-key，实得 %q", gotAPIKey)
	}
	if gotVersion != APIVersion {
		t.Fatalf("anthropic-version 应为 %s，实得 %q", APIVersion, gotVersion)
	}
	if gotBody["model"] != "claude-3-5-haiku-20241022" {
		t.Fatalf("模型名应映射成原生名，实得 %v", gotBody["model"])
	}
	// 两条 system 用空行连接、顺序不变；且 messages 里不能再有 system。
	if gotBody["system"] != "你是严谨的评审\n\n只答事实" {
		t.Fatalf("system 上提有误：%v", gotBody["system"])
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages 应只剩 3 条（user/assistant），实得 %d", len(msgs))
	}
	for _, m := range msgs {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "system" {
			t.Fatal("system 不得留在 messages 里")
		}
	}
	if gotBody["max_tokens"] != float64(DefaultMaxTokens) {
		t.Fatalf("未给 max_tokens 应取兜底值 %d，实得 %v", DefaultMaxTokens, gotBody["max_tokens"])
	}
	if gotBody["temperature"] != 0.3 || gotBody["top_p"] != 0.9 {
		t.Fatalf("采样参数未进请求体：%v / %v", gotBody["temperature"], gotBody["top_p"])
	}
	if _, has := gotBody["seed"]; has {
		t.Fatal("协议没有 seed，不得出现在请求体里")
	}

	if len(comp.Choices) != 1 {
		t.Fatalf("应有一条候选，实得 %d", len(comp.Choices))
	}
	if comp.Choices[0].Message.Content != "你好，世界" {
		t.Fatalf("多个文本块应按序拼接，实得 %q", comp.Choices[0].Message.Content)
	}
	// 终态词原样回传：厂商的知识由厂商的名词表达。
	if comp.Choices[0].FinishReason != "end_turn" {
		t.Fatalf("stop_reason 应原样回传，实得 %q", comp.Choices[0].FinishReason)
	}
	if comp.Usage.PromptTokens != 12 || comp.Usage.CompletionTokens != 5 {
		t.Fatalf("用量映射有误：%+v", comp.Usage)
	}
	if comp.Model != "claude-haiku" {
		t.Fatalf("回执的 Model 应是治理标识，实得 %q", comp.Model)
	}
}

// TestChatExplicitMaxTokens 显式值优先于兜底值。
func TestChatExplicitMaxTokens(t *testing.T) {
	var gotBody map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"id":"m","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn"}`))
	}, nil)
	if _, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", MaxTokens: 256,
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	if gotBody["max_tokens"] != float64(256) {
		t.Fatalf("显式 max_tokens 应生效，实得 %v", gotBody["max_tokens"])
	}
}

// TestChatJSONObjectInstruction json_object 用系统指令翻译（协议无 response_format）。
func TestChatJSONObjectInstruction(t *testing.T) {
	var gotBody map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"id":"m","content":[{"type":"text","text":"{}"}],"stop_reason":"end_turn"}`))
	}, nil)
	if _, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:          "m",
		Messages:       []mgw.Message{{Role: mgw.RoleSystem, Content: "严格"}, {Role: mgw.RoleUser, Content: "hi"}},
		ResponseFormat: &mgw.ResponseFormat{Type: "json_object"},
	}); err != nil {
		t.Fatal(err)
	}
	sys, _ := gotBody["system"].(string)
	if !strings.Contains(sys, "严格") || !strings.Contains(sys, JSONOnlyInstruction) {
		t.Fatalf("json_object 应翻译成系统指令且保留原 system：%q", sys)
	}
	if _, has := gotBody["response_format"]; has {
		t.Fatal("协议没有 response_format，不得出现在请求体里")
	}
}

// TestChatRejections 四条「拒绝而不是静默丢」的路径。
func TestChatRejections(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("被拒绝的请求不该发到厂商")
	}, nil)
	cases := []struct {
		name string
		req  mgw.ChatRequest
		why  string
	}{
		{
			name: "工具声明",
			req: mgw.ChatRequest{Model: "m",
				Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
				Tools:    []mgw.Tool{{Type: "function", Function: mgw.ToolFunction{Name: "f"}}}},
			why: "C01 的 Choice 承不住 tool_use 块",
		},
		{
			name: "tool 角色消息",
			req: mgw.ChatRequest{Model: "m",
				Messages: []mgw.Message{{Role: mgw.RoleTool, Content: "x", ToolCallID: "t1"}}},
			why: "工具调用结果无处安放",
		},
		{
			name: "json_schema",
			req: mgw.ChatRequest{Model: "m",
				Messages:       []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
				ResponseFormat: &mgw.ResponseFormat{Type: "json_schema", JSONSchema: map[string]any{"type": "object"}}},
			why: "强约束不能悄悄降级",
		},
		{
			name: "只有 system 消息",
			req: mgw.ChatRequest{Model: "m",
				Messages: []mgw.Message{{Role: mgw.RoleSystem, Content: "x"}}},
			why: "协议要求至少一条 user/assistant",
		},
	}
	for _, c := range cases {
		_, err := p.Chat(context.Background(), c.req)
		ae, ok := aerr.As(err)
		if !ok {
			t.Fatalf("%s：应返回带码的错误，实得 %v", c.name, err)
		}
		if string(ae.Code) != string(mgw.ErrUnsupportedParam.Code) {
			t.Fatalf("%s：应报 %s，实得 %s", c.name, mgw.ErrUnsupportedParam.Code, ae.Code)
		}
		if ae.Details["provider"] != "claude" {
			t.Fatalf("%s：错误应带 provider 详情（%s），实得 %v", c.name, c.why, ae.Details)
		}
	}
}

// TestChatExtraConflict 撞标准键必须报错，不静默覆盖。
func TestChatExtraConflict(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("冲突请求不该发到厂商")
	}, nil)
	temp := 0.5
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:       "m",
		Messages:    []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
		Temperature: &temp,
		Metadata:    mgw.Metadata{Extra: map[string]any{"temperature": 0.1}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnsupportedParam.Code) {
		t.Fatalf("应报 MGW-422-002，实得 %v", err)
	}
}

// TestChatExtraMerged 非冲突键合入顶层。
func TestChatExtraMerged(t *testing.T) {
	var gotBody map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"id":"m","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn"}`))
	}, nil)
	if _, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:    "m",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
		Metadata: mgw.Metadata{Extra: map[string]any{"top_k": 5}},
	}); err != nil {
		t.Fatal(err)
	}
	if gotBody["top_k"] != float64(5) {
		t.Fatalf("Extra 应合入顶层，实得 %v", gotBody["top_k"])
	}
}

// TestChatErrorMapping 状态码 → 类目（与另外两个协议共用一张表）。
func TestChatErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, string(mgw.ErrAuthFailed.Code)},
		{http.StatusForbidden, string(mgw.ErrAuthFailed.Code)},
		{http.StatusTooManyRequests, string(mgw.ErrRateLimited.Code)},
		{http.StatusBadRequest, string(mgw.ErrUnsupportedParam.Code)},
		{http.StatusInternalServerError, string(mgw.ErrUnavailable.Code)},
	}
	for _, c := range cases {
		p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"nope"}}`))
		}, nil)
		_, err := p.Chat(context.Background(), mgw.ChatRequest{
			Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
		})
		ae, ok := aerr.As(err)
		if !ok {
			t.Fatalf("%d：应返回带码错误，实得 %v", c.status, err)
		}
		if string(ae.Code) != c.want {
			t.Fatalf("%d 应映射成 %s，实得 %s", c.status, c.want, ae.Code)
		}
		if !strings.Contains(err.Error(), "nope") {
			t.Fatalf("%d：错误里应带上游原文，实得 %v", c.status, err)
		}
	}
}

// TestChatKeyError 取不到密钥 = 鉴权失败（不是不可用）。
func TestChatKeyError(t *testing.T) {
	p, err := New(Config{
		ID: "claude", BaseURL: "https://x/v1",
		APIKey: func(context.Context) (string, error) { return "", errors.New("vault sealed") },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrAuthFailed.Code) {
		t.Fatalf("应报鉴权失败，实得 %v", err)
	}
}

// TestChatStream 覆盖协议的事件形状：ping / message_start / content_block_delta /
// message_delta / message_stop，以及 event 行与 data 行重复时只读 data。
func TestChatStream(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stream"] != true {
			t.Errorf("走流式入口时 stream 必须为 true，实得 %v", body["stream"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_9"}}`,
			`event: ping` + "\n" + `data: {"type":"ping"}`,
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"你"}}`,
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"好"}}`,
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n\n"))
		}
	}, nil)

	var got []mgw.StreamChunk
	err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(c mgw.StreamChunk) error {
		got = append(got, c)
		return nil
	})
	if err != nil {
		t.Fatalf("流式失败：%v", err)
	}
	var text string
	finish := ""
	for _, c := range got {
		text += c.Delta
		if c.Finish != "" {
			finish = c.Finish
		}
		if c.ID != "msg_9" {
			t.Fatalf("帧上应带 message id，实得 %q", c.ID)
		}
	}
	if text != "你好" {
		t.Fatalf("增量拼接应为「你好」，实得 %q", text)
	}
	if finish != "end_turn" {
		t.Fatalf("终态应为 end_turn，实得 %q", finish)
	}
}

// TestChatStreamErrorFrame 流内错误按语义映射——不能一律报"不可用"。
func TestChatStreamErrorFrame(t *testing.T) {
	cases := []struct {
		typ  string
		want string
	}{
		{"authentication_error", string(mgw.ErrAuthFailed.Code)},
		{"rate_limit_error", string(mgw.ErrRateLimited.Code)},
		{"invalid_request_error", string(mgw.ErrUnsupportedParam.Code)},
		{"overloaded_error", string(mgw.ErrUnavailable.Code)},
	}
	for _, c := range cases {
		p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`event: error` + "\n" +
				`data: {"type":"error","error":{"type":"` + c.typ + `","message":"boom"}}` + "\n\n"))
		}, nil)
		err := p.ChatStream(context.Background(), mgw.ChatRequest{
			Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
		}, func(mgw.StreamChunk) error { return nil })
		ae, ok := aerr.As(err)
		if !ok {
			t.Fatalf("%s：应返回带码错误，实得 %v", c.typ, err)
		}
		if string(ae.Code) != c.want {
			t.Fatalf("%s 应映射成 %s，实得 %s", c.typ, c.want, ae.Code)
		}
	}
}

// TestChatStreamBadFrame 坏帧必须报错，不许静默跳过。
func TestChatStreamBadFrame(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {not json}\n\n"))
	}, nil)
	err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(mgw.StreamChunk) error { return nil })
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnavailable.Code) {
		t.Fatalf("坏帧应报不可用，实得 %v", err)
	}
}

// TestEmbedRejected 协议没有向量化接口：说"没有"，不假装。
func TestEmbedRejected(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("Embed 不该发请求")
	}, nil)
	_, err := p.Embed(context.Background(), mgw.EmbedRequest{Model: "e", Input: []string{"x"}})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnsupportedParam.Code) {
		t.Fatalf("应报参数不支持，实得 %v", err)
	}
	if len(ae.Details) == 0 {
		t.Fatal("错误应带详情（provider）")
	}
}

// TestHealth 三种探测结论。
func TestHealth(t *testing.T) {
	cases := []struct {
		status int
		want   health.Status
	}{
		{http.StatusOK, health.Healthy},
		{http.StatusUnauthorized, health.Degraded},
		{http.StatusInternalServerError, health.Down},
	}
	for _, c := range cases {
		p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				t.Errorf("健康探测路径应为 /v1/models，实得 %s", r.URL.Path)
			}
			if r.Header.Get("x-api-key") != "sk-ant-test" {
				t.Errorf("健康探测也要带密钥")
			}
			w.WriteHeader(c.status)
		}, nil)
		rep := p.Health()
		if rep.Status != c.want {
			t.Fatalf("%d 应判 %s，实得 %s", c.status, c.want, rep.Status)
		}
	}
}
