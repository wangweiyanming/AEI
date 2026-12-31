package gemini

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

// newProvider 起一个假 Gemini 端点并返回指向它的适配器。
func newProvider(t *testing.T, handler http.HandlerFunc, models map[string]string) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(Config{
		ID: "google", BaseURL: srv.URL + "/v1beta", Models: models,
		APIKey: func(context.Context) (string, error) { return "AIza-test", nil },
	})
	if err != nil {
		t.Fatalf("构造适配器失败：%v", err)
	}
	return p, srv
}

// TestNewValidates 覆盖构造参数校验与端点缺省。
func TestNewValidates(t *testing.T) {
	if _, err := New(Config{BaseURL: "https://x"}); err == nil {
		t.Fatal("缺少厂商标识应报错")
	}
	p, err := New(Config{ID: "v", Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	if p.cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("端点留空应取官方端点，实得 %s", p.cfg.BaseURL)
	}
	if p.cfg.Timeout != DefaultTimeout {
		t.Fatalf("未给超时应取默认值，实得 %v", p.cfg.Timeout)
	}
	p2, err := New(Config{ID: "v", BaseURL: "https://x/v1beta/"})
	if err != nil {
		t.Fatal(err)
	}
	if p2.cfg.BaseURL != "https://x/v1beta" {
		t.Fatalf("末尾斜杠应被去掉：%s", p2.cfg.BaseURL)
	}
	if p2.ID() != "v" {
		t.Fatalf("ID() 返回 %s", p2.ID())
	}
}

// TestChat 断言协议形状：模型在路径里、密钥在头里、角色换名、system 上提。
func TestChat(t *testing.T) {
	var (
		gotPath string
		gotKey  string
		gotBody map[string]any
	)
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-goog-api-key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"role":"model","parts":[{"text":"你好"},{"text":"，世界"}]},"finishReason":"STOP"}],
			"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":4},
			"modelVersion":"gemini-2.5-flash"}`))
	}, map[string]string{"fast": "gemini-2.5-flash"})

	temp := 0.2
	topP := 0.8
	seed := int64(42)
	comp, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model: "fast",
		Messages: []mgw.Message{
			{Role: mgw.RoleSystem, Content: "你是评审"},
			{Role: mgw.RoleUser, Content: "问一句"},
			{Role: mgw.RoleAssistant, Content: "答一句"},
			{Role: mgw.RoleUser, Content: "再问"},
		},
		Temperature: &temp,
		TopP:        &topP,
		Seed:        &seed,
		MaxTokens:   512,
	})
	if err != nil {
		t.Fatalf("对话失败：%v", err)
	}

	if gotPath != "/v1beta/models/gemini-2.5-flash:generateContent" {
		t.Fatalf("路径应带原生模型名，实得 %s", gotPath)
	}
	if gotKey != "AIza-test" {
		t.Fatalf("密钥应走 x-goog-api-key，实得 %q", gotKey)
	}
	if strings.Contains(gotPath, "key=") {
		t.Fatal("密钥不得出现在 URL 里")
	}
	// system 上提成 systemInstruction。
	si, _ := gotBody["systemInstruction"].(map[string]any)
	parts, _ := si["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("systemInstruction 应有 1 段，实得 %d", len(parts))
	}
	if parts[0].(map[string]any)["text"] != "你是评审" {
		t.Fatalf("system 原文有误：%v", parts[0])
	}
	// 角色映射：assistant → model，且 contents 里不含 system。
	contents, _ := gotBody["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents 应有 3 条，实得 %d", len(contents))
	}
	roles := []string{}
	for _, c := range contents {
		roles = append(roles, c.(map[string]any)["role"].(string))
	}
	want := []string{"user", "model", "user"}
	for i := range want {
		if roles[i] != want[i] {
			t.Fatalf("角色映射错误：期望 %v，实得 %v", want, roles)
		}
	}
	// generationConfig 四件套。
	gen, _ := gotBody["generationConfig"].(map[string]any)
	if gen["temperature"] != 0.2 || gen["topP"] != 0.8 || gen["seed"] != float64(42) || gen["maxOutputTokens"] != float64(512) {
		t.Fatalf("generationConfig 不全：%v", gen)
	}

	if comp.Choices[0].Message.Content != "你好，世界" {
		t.Fatalf("文本块应拼接，实得 %q", comp.Choices[0].Message.Content)
	}
	// 厂商终态词原样回传（STOP / MAX_TOKENS / SAFETY…）。
	if comp.Choices[0].FinishReason != "STOP" {
		t.Fatalf("finishReason 应原样回传，实得 %q", comp.Choices[0].FinishReason)
	}
	if comp.Usage.PromptTokens != 9 || comp.Usage.CompletionTokens != 4 {
		t.Fatalf("用量映射有误：%+v", comp.Usage)
	}
	if comp.Model != "fast" {
		t.Fatalf("回执 Model 应是治理标识，实得 %q", comp.Model)
	}
}

// TestChatJSONObject json_object → responseMimeType。
func TestChatJSONObject(t *testing.T) {
	var gotBody map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{}"}]},"finishReason":"STOP"}]}`))
	}, nil)
	if _, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:          "m",
		Messages:       []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
		ResponseFormat: &mgw.ResponseFormat{Type: "json_object"},
	}); err != nil {
		t.Fatal(err)
	}
	gen, _ := gotBody["generationConfig"].(map[string]any)
	if gen["responseMimeType"] != "application/json" {
		t.Fatalf("json_object 应映射成 responseMimeType，实得 %v", gen)
	}
}

// TestChatNoCandidates 没有候选不是"空字符串"：至少把 blockReason 交回去。
func TestChatNoCandidates(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`))
	}, nil)
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnavailable.Code) {
		t.Fatalf("应报不可用，实得 %v", err)
	}
	if ae.Details["block_reason"] != "SAFETY" {
		t.Fatalf("blockReason 应交回详情，实得 %v", ae.Details)
	}
	if !strings.Contains(err.Error(), "SAFETY") {
		t.Fatalf("错误信息应带上 blockReason，实得 %v", err)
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
	}{
		{"工具声明", mgw.ChatRequest{Model: "m",
			Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
			Tools:    []mgw.Tool{{Type: "function", Function: mgw.ToolFunction{Name: "f"}}}}},
		{"tool 角色消息", mgw.ChatRequest{Model: "m",
			Messages: []mgw.Message{{Role: mgw.RoleTool, Content: "x"}}}},
		{"json_schema", mgw.ChatRequest{Model: "m",
			Messages:       []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
			ResponseFormat: &mgw.ResponseFormat{Type: "json_schema", JSONSchema: map[string]any{"type": "object"}}}},
		{"只有 system 消息", mgw.ChatRequest{Model: "m",
			Messages: []mgw.Message{{Role: mgw.RoleSystem, Content: "x"}}}},
	}
	for _, c := range cases {
		_, err := p.Chat(context.Background(), c.req)
		ae, ok := aerr.As(err)
		if !ok {
			t.Fatalf("%s：应返回带码错误，实得 %v", c.name, err)
		}
		if string(ae.Code) != string(mgw.ErrUnsupportedParam.Code) {
			t.Fatalf("%s：应报 %s，实得 %s", c.name, mgw.ErrUnsupportedParam.Code, ae.Code)
		}
		if ae.Details["provider"] != "google" {
			t.Fatalf("%s：错误应带 provider 详情，实得 %v", c.name, ae.Details)
		}
	}
}

// TestChatExtraConflict 撞标准键必须报错。
func TestChatExtraConflict(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("冲突请求不该发到厂商")
	}, nil)
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:    "m",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
		Metadata: mgw.Metadata{Extra: map[string]any{"contents": []any{}}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnsupportedParam.Code) {
		t.Fatalf("应报 MGW-422-002，实得 %v", err)
	}
}

// TestChatErrorMapping 状态码 → 类目。
func TestChatErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, string(mgw.ErrAuthFailed.Code)},
		{http.StatusForbidden, string(mgw.ErrAuthFailed.Code)},
		{http.StatusTooManyRequests, string(mgw.ErrRateLimited.Code)},
		{http.StatusUnprocessableEntity, string(mgw.ErrUnsupportedParam.Code)},
		{http.StatusBadGateway, string(mgw.ErrUnavailable.Code)},
	}
	for _, c := range cases {
		p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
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

// TestChatKeyError 取不到密钥 = 鉴权失败。
func TestChatKeyError(t *testing.T) {
	p, err := New(Config{
		ID:     "google",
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

// TestChatStream 覆盖 alt=sse 与帧内文本。
func TestChatStream(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/m:streamGenerateContent" {
			t.Errorf("流式路径错误：%s", r.URL.Path)
		}
		if r.URL.Query().Get("alt") != "sse" {
			t.Errorf("流式必须带 alt=sse，实得 %q", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`data: {"candidates":[{"content":{"parts":[{"text":"你"}]}}]}`,
			`data: {"candidates":[{"content":{"parts":[{"text":"好"}]},"finishReason":"STOP"}]}`,
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n\n"))
		}
	}, nil)

	var got []mgw.StreamChunk
	if err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(c mgw.StreamChunk) error {
		got = append(got, c)
		return nil
	}); err != nil {
		t.Fatalf("流式失败：%v", err)
	}
	var text, finish string
	for _, c := range got {
		text += c.Delta
		if c.Finish != "" {
			finish = c.Finish
		}
	}
	if text != "你好" {
		t.Fatalf("增量拼接应为「你好」，实得 %q", text)
	}
	if finish != "STOP" {
		t.Fatalf("终态应为 STOP，实得 %q", finish)
	}
}

// TestChatStreamBadFrame 坏帧必须报错。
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

// TestEmbedBatch 批量向量化：路径、模型前缀、降维参数、空向量判定。
func TestEmbedBatch(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"embeddings":[{"values":[0.1,0.2]},{"values":[0.3,0.4]}]}`))
	}, map[string]string{"emb": "text-embedding-004"})

	dims := 2
	res, err := p.Embed(context.Background(), mgw.EmbedRequest{
		Model: "emb", Input: []string{"甲", "乙"}, Dimensions: &dims,
	})
	if err != nil {
		t.Fatalf("向量化失败：%v", err)
	}
	if gotPath != "/v1beta/models/text-embedding-004:batchEmbedContents" {
		t.Fatalf("批量向量化路径错误：%s", gotPath)
	}
	reqs, _ := gotBody["requests"].([]any)
	if len(reqs) != 2 {
		t.Fatalf("应一次带两条，实得 %d", len(reqs))
	}
	first := reqs[0].(map[string]any)
	if first["model"] != "models/text-embedding-004" {
		t.Fatalf("子请求的 model 要带 models/ 前缀，实得 %v", first["model"])
	}
	if first["outputDimensionality"] != float64(2) {
		t.Fatalf("降维参数未进子请求：%v", first)
	}
	if len(res.Vectors) != 2 || len(res.Vectors[0]) != 2 {
		t.Fatalf("向量数量或维度不对：%v", res.Vectors)
	}
	if res.Model != "emb" {
		t.Fatalf("回执 Model 应是治理标识，实得 %q", res.Model)
	}
}

// TestEmbedEmpty 空输入与空返回都不得伪装成功。
func TestEmbedEmpty(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"embeddings":[]}`))
	}, nil)
	if _, err := p.Embed(context.Background(), mgw.EmbedRequest{Model: "e", Input: []string{}}); err == nil {
		t.Fatal("空输入应报错")
	}
	_, err := p.Embed(context.Background(), mgw.EmbedRequest{Model: "e", Input: []string{"x"}})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnavailable.Code) {
		t.Fatalf("空向量应报不可用，实得 %v", err)
	}
}

// TestHealth 三种探测结论。
func TestHealth(t *testing.T) {
	cases := []struct {
		status int
		want   health.Status
	}{
		{http.StatusOK, health.Healthy},
		{http.StatusForbidden, health.Degraded},
		{http.StatusServiceUnavailable, health.Down},
	}
	for _, c := range cases {
		p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1beta/models" {
				t.Errorf("健康探测路径应为 /v1beta/models，实得 %s", r.URL.Path)
			}
			if r.Header.Get("x-goog-api-key") != "AIza-test" {
				t.Errorf("健康探测也要带密钥")
			}
			w.WriteHeader(c.status)
		}, nil)
		if rep := p.Health(); rep.Status != c.want {
			t.Fatalf("%d 应判 %s，实得 %s", c.status, c.want, rep.Status)
		}
	}
}
