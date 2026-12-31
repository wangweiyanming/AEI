package openaicompat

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

// newProvider 起一个假厂商并返回指向它的适配器。
func newProvider(t *testing.T, handler http.HandlerFunc, models map[string]string) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(Config{
		ID: "vendor", BaseURL: srv.URL, Models: models,
		APIKey: func(context.Context) (string, error) { return "sk-test", nil },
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

// TestChat 覆盖一次成功的对话，并断言**请求里带上了凭据与映射后的模型名**。
//
// 模型名映射是这里最容易错的地方：注册中心的 id（`gpt-4o`）与厂商要求的
// 原生名（`gpt-4o-2024-11-20`）不是一回事，映射漏了会得到一个 404 或 400，
// 而那看起来像"端点写错了"。
func TestChat(t *testing.T) {
	var gotAuth, gotModel string
	var gotMessages int
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("路径错误：%s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string        `json:"model"`
			Messages []mgw.Message `json:"messages"`
			Stream   bool          `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, gotMessages = body.Model, len(body.Messages)
		if body.Stream {
			t.Error("同步对话不应请求流式")
		}
		_, _ = w.Write([]byte(`{"id":"c1","model":"native-1","choices":[{"index":0,
			"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
	}, map[string]string{"gpt-4o": "native-1"})

	comp, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:    "gpt-4o",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("对话失败：%v", err)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("凭据没有带到请求头：%q", gotAuth)
	}
	if gotModel != "native-1" {
		t.Fatalf("模型名没有映射：%q", gotModel)
	}
	if gotMessages != 1 {
		t.Fatalf("消息条数错误：%d", gotMessages)
	}
	if comp.Empty() {
		t.Fatal("返回内容为空")
	}
	if comp.Choices[0].Message.Content != "你好" {
		t.Fatalf("内容错误：%q", comp.Choices[0].Message.Content)
	}
	if comp.Usage.Total() != 10 {
		t.Fatalf("用量统计错误：%+v", comp.Usage)
	}
	if comp.Model != "gpt-4o" {
		t.Fatalf("回执里的模型应是注册中心的 id，实得 %q", comp.Model)
	}
}

// TestChatErrorMapping 覆盖四类状态码到 C01 错误类目的映射。
//
// **这个映射是语义的一部分**：401 被报成"不可用"会让 C01 对着一个密钥错了的
// 厂商反复重试并转移，而真正的处置动作是换密钥。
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
			_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
		}, nil)
		_, err := p.Chat(context.Background(), mgw.ChatRequest{
			Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
		})
		ae, ok := aerr.As(err)
		if !ok {
			t.Fatalf("%d：应返回带错误码的错误，实得 %v", c.status, err)
		}
		if string(ae.Code) != c.want {
			t.Fatalf("%d 应映射成 %s，实得 %s", c.status, c.want, string(ae.Code))
		}
		if !strings.Contains(err.Error(), "nope") {
			t.Fatalf("%d：错误里应带上游原文，实得 %v", c.status, err)
		}
	}
}

// TestChatUnreachable 覆盖端点连不上。
func TestChatUnreachable(t *testing.T) {
	p, err := New(Config{ID: "v", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrUnavailable.Code) {
		t.Fatalf("连不上应报不可用，实得 %v", err)
	}
}

// TestChatAPIKeyError 覆盖"凭据取不到"——必须报鉴权失败而不是不可用。
func TestChatAPIKeyError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("凭据都取不到，不该发出请求")
	}))
	defer srv.Close()
	p, err := New(Config{ID: "v", BaseURL: srv.URL, APIKey: func(context.Context) (string, error) {
		return "", errors.New("vault 里没有这条凭据")
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
	})
	ae, ok := aerr.As(err)
	if !ok || string(ae.Code) != string(mgw.ErrAuthFailed.Code) {
		t.Fatalf("凭据取用失败应报鉴权失败，实得 %v", err)
	}
}

// TestChatBadJSON 覆盖上游返回非 JSON。
func TestChatBadJSON(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>gateway timeout</html>"))
	}, nil)
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "x"}},
	})
	if err == nil {
		t.Fatal("响应不是 JSON 时应报错")
	}
}

// TestEmbed 覆盖向量化。
func TestEmbed(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("路径错误：%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"model":"e","data":[{"embedding":[0.1,0.2]},{"embedding":[0.3]}],
			"usage":{"prompt_tokens":4}}`))
	}, nil)
	res, err := p.Embed(context.Background(), mgw.EmbedRequest{Model: "e", Input: []string{"a", "b"}})
	if err != nil {
		t.Fatalf("向量化失败：%v", err)
	}
	if len(res.Vectors) != 2 || len(res.Vectors[0]) != 2 {
		t.Fatalf("向量结果错误：%+v", res.Vectors)
	}
	if res.Model != "e" || res.Usage.PromptTokens != 4 {
		t.Fatalf("回执字段错误：%+v", res)
	}
}

// TestEmbedEmpty 覆盖"厂商返回空向量"——不得伪装成功。
func TestEmbedEmpty(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}, nil)
	if _, err := p.Embed(context.Background(), mgw.EmbedRequest{Model: "e", Input: []string{"a"}}); err == nil {
		t.Fatal("空向量应报错")
	}
}

// TestChatStream 覆盖 SSE 逐帧解析。
func TestChatStream(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, line := range []string{
			`data: {"id":"s1","choices":[{"delta":{"content":"你"}}]}`,
			``,
			`data: {"id":"s1","choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		} {
			_, _ = w.Write([]byte(line + "\n\n"))
			fl.Flush()
		}
	}, nil)

	var out strings.Builder
	var finish string
	err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(c mgw.StreamChunk) error {
		out.WriteString(c.Delta)
		if c.Finish != "" {
			finish = c.Finish
		}
		return nil
	})
	if err != nil {
		t.Fatalf("流式失败：%v", err)
	}
	if out.String() != "你好" {
		t.Fatalf("拼接结果错误：%q", out.String())
	}
	if finish != "stop" {
		t.Fatalf("结束原因应透传，实得 %q", finish)
	}
}

// TestChatStreamBadFrame 覆盖坏帧：**不得静默跳过**。
func TestChatStreamBadFrame(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data: {not json}\n\n"))
	}, nil)
	err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(mgw.StreamChunk) error { return nil })
	if err == nil {
		t.Fatal("坏帧应报错——静默跳过会让用户看到少了一段，而同样的输入未必复现")
	}
}

// TestHealth 覆盖三态：200 healthy / 401 degraded / 5xx down / 连不上 down。
func TestHealth(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   health.Status
	}{
		{"ok", http.StatusOK, health.Healthy},
		{"auth", http.StatusUnauthorized, health.Degraded},
		{"forbidden", http.StatusForbidden, health.Degraded},
		{"boom", http.StatusInternalServerError, health.Down},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/models" {
					t.Errorf("健康检查路径错误：%s", r.URL.Path)
				}
				w.WriteHeader(c.status)
			}, nil)
			rep := p.Health()
			if len(rep.Checks) == 0 || rep.Checks[0].Status != c.want {
				t.Fatalf("期望 %v，实得 %+v", c.want, rep.Checks)
			}
		})
	}

	dead, err := New(Config{ID: "v", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if rep := dead.Health(); len(rep.Checks) == 0 || rep.Checks[0].Status != health.Down {
		t.Fatalf("连不上应报 down，实得 %+v", rep.Checks)
	}

	// 端点格式非法（构造请求就失败）也要有结论，不能 panic。
	bad, err := New(Config{ID: "v", BaseURL: "://bad"})
	if err != nil {
		t.Fatal(err)
	}
	if rep := bad.Health(); len(rep.Checks) == 0 {
		t.Fatal("非法端点也应给出一条检查结论")
	}
}

// TestChatSamplingParamsAndExtra 断言标准采样参数与厂商专有参数都进请求体。
//
// Extra 此前被承诺却没人读——配了不生效比配不上更坏。这里用真 HTTP 断言
// 请求体长什么样，而不是测内部函数：请求体才是厂商看到的东西。
func TestChatSamplingParamsAndExtra(t *testing.T) {
	var got map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"index":0,
			"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}, nil)
	topP, seed := 0.9, int64(7)
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:    "gpt-4o",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
		TopP:     &topP,
		Seed:     &seed,
		Metadata: mgw.Metadata{Extra: map[string]any{
			"reasoning_effort":      "medium",
			"max_completion_tokens": 512,
		}},
	})
	if err != nil {
		t.Fatalf("对话失败：%v", err)
	}
	if got["top_p"] != 0.9 {
		t.Fatalf("top_p 没有进请求体：%v", got["top_p"])
	}
	if got["seed"] != float64(7) {
		t.Fatalf("seed 没有进请求体：%v", got["seed"])
	}
	if got["reasoning_effort"] != "medium" {
		t.Fatalf("Extra 键 reasoning_effort 没有透传：%v", got["reasoning_effort"])
	}
	if got["max_completion_tokens"] != float64(512) {
		t.Fatalf("Extra 键 max_completion_tokens 没有透传：%v", got["max_completion_tokens"])
	}
}

// TestChatExtraConflict 断言 Extra 键撞上标准参数时报错而非静默覆盖。
func TestChatExtraConflict(t *testing.T) {
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("冲突请求不该发到厂商")
	}, nil)
	tmp := 0.5
	_, err := p.Chat(context.Background(), mgw.ChatRequest{
		Model:    "gpt-4o",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
		TopP:     &tmp,
		Metadata: mgw.Metadata{Extra: map[string]any{"top_p": 0.1}},
	})
	if err == nil {
		t.Fatal("Extra 覆盖 top_p 必须报错")
	}
	var a *aerr.Error
	if !errors.As(err, &a) || a.Code != "MGW-422-002" {
		t.Fatalf("应报 MGW-422-002，实得 %v", err)
	}
}

// TestEmbedDimensionsAndExtra 断言向量化参数进请求体。
func TestEmbedDimensionsAndExtra(t *testing.T) {
	var got map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("路径错误：%s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"e","data":[{"embedding":[0.1,0.2]}],
			"usage":{"prompt_tokens":2,"completion_tokens":0}}`))
	}, nil)
	dims := 256
	_, err := p.Embed(context.Background(), mgw.EmbedRequest{
		Model:      "e",
		Input:      []string{"hi"},
		Dimensions: &dims,
		Metadata:   mgw.Metadata{Extra: map[string]any{"user_tag": "nightly"}},
	})
	if err != nil {
		t.Fatalf("向量化失败：%v", err)
	}
	if got["dimensions"] != float64(256) {
		t.Fatalf("dimensions 没有进请求体：%v", got["dimensions"])
	}
	if got["user_tag"] != "nightly" {
		t.Fatalf("Extra 键没有透传：%v", got["user_tag"])
	}
}

// TestChatStreamCarriesParams 断言流式入口共用同一份请求体构造。
func TestChatStreamCarriesParams(t *testing.T) {
	var got map[string]any
	p, _ := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
	}, nil)
	topP := 0.8
	err := p.ChatStream(context.Background(), mgw.ChatRequest{
		Model:    "gpt-4o",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
		TopP:     &topP,
	}, func(mgw.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("流式失败：%v", err)
	}
	if got["top_p"] != 0.8 {
		t.Fatalf("流式请求体缺 top_p：%v", got["top_p"])
	}
	if got["stream"] != true {
		t.Fatalf("流式请求体必须 stream=true：%v", got["stream"])
	}
}
