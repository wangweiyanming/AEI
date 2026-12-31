package boot_test

// 三个协议在**整机上**的判据。
//
// 为什么不能只测适配器单测：适配器单测证明的是"给它一个说这种协议的端点，
// 它能说对";这里要证明的是另一半——**models.json 里写 kind=anthropic，
// 装配期真的会建出那个适配器**。这两半分开时各自都绿，拼起来才可能错：
// 配置里写了新协议、装配期还按老协议建，正是"配了不生效"的形状。
// 所以判据必须是「同一进程里，写侧（models.json）与读侧（C01 发请求）见面」。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aei/aei/internal/boot"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
)

// TestNativeProtocolEndToEnd 两个原生协议各走一遍真链路。
func TestNativeProtocolEndToEnd(t *testing.T) {
	cases := []struct {
		name string
		kind string
		// serve 起一个只说该协议的假端点，返回它的 URL 与「请求形状是否合法」的收集器。
		serve func(t *testing.T) (string, func(t *testing.T))
	}{
		{
			name: "anthropic",
			kind: "anthropic",
			serve: func(t *testing.T) (string, func(t *testing.T)) {
				var (
					gotPath string
					gotKey  string
					gotVer  string
					gotSys  string
					gotMax  float64
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/models" { // 装配期健康探测，不是被测对象
						w.WriteHeader(http.StatusOK)
						return
					}
					gotPath = r.URL.Path
					gotKey = r.Header.Get("x-api-key")
					gotVer = r.Header.Get("anthropic-version")
					var body struct {
						System    string  `json:"system"`
						MaxTokens float64 `json:"max_tokens"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					gotSys, gotMax = body.System, body.MaxTokens
					_, _ = w.Write([]byte(`{"id":"msg_e2e","stop_reason":"end_turn",
						"content":[{"type":"text","text":"来自 Claude"}],
						"usage":{"input_tokens":3,"output_tokens":2}}`))
				}))
				t.Cleanup(srv.Close)
				return srv.URL + "/v1", func(t *testing.T) {
					if gotPath != "/v1/messages" {
						t.Fatalf("请求没走 Messages 协议：%s", gotPath)
					}
					if gotKey != "sk-ant-e2e" {
						t.Fatalf("凭据没有从 C20 送到 x-api-key：%q", gotKey)
					}
					if gotVer == "" {
						t.Fatal("缺 anthropic-version 头")
					}
					if gotSys != "你是评审" {
						t.Fatalf("system 没有上提成顶层字段：%q", gotSys)
					}
					if gotMax != 4096 {
						t.Fatalf("max_tokens 兜底值应为 4096，实得 %v", gotMax)
					}
				}
			},
		},
		{
			name: "gemini",
			kind: "gemini",
			serve: func(t *testing.T) (string, func(t *testing.T)) {
				var (
					gotPath string
					gotKey  string
					roles   []string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1beta/models" {
						w.WriteHeader(http.StatusOK)
						return
					}
					gotPath = r.URL.Path
					gotKey = r.Header.Get("x-goog-api-key")
					var body struct {
						Contents []struct {
							Role string `json:"role"`
						} `json:"contents"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					for _, c := range body.Contents {
						roles = append(roles, c.Role)
					}
					_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"来自 Gemini"}]},
						"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`))
				}))
				t.Cleanup(srv.Close)
				return srv.URL + "/v1beta", func(t *testing.T) {
					if gotPath != "/v1beta/models/gemini-native:generateContent" {
						t.Fatalf("请求没走 generateContent：%s", gotPath)
					}
					if gotKey != "AIza-e2e" {
						t.Fatalf("凭据没有送到 x-goog-api-key：%q", gotKey)
					}
					// 三条非 system 消息按序进来：user / assistant→model / user；
					// system 必须被上提，不出现在 contents 里。
					want := []string{"user", "model", "user"}
					if len(roles) != len(want) {
						t.Fatalf("contents 条数错误（system 应被上提）：%v", roles)
					}
					for i := range want {
						if roles[i] != want[i] {
							t.Fatalf("角色映射错误：期望 %v，实得 %v", want, roles)
						}
					}
				}
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			endpoint, verify := c.serve(t)
			dir := t.TempDir()
			writeModels(t, dir, fmt.Sprintf(`{
			  "providers": [
			    {"id": "vendor", "kind": %q, "endpoint": %q, "api_key": %q}
			  ],
			  "models": [
			    {"id": "gov-model", "kind": "chat", "provider": "vendor", "native_id": %q}
			  ],
			  "routes": [
			    {"task": "signal_anomaly", "model": "gov-model", "priority": 1, "timeout_seconds": 20}
			  ]
			}`, c.kind, endpoint, keyOf(c.kind), nativeOf(c.kind)))

			sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
			if err != nil {
				t.Fatalf("装配失败（kind=%s 应被接受）：%v", c.kind, err)
			}
			defer sys.Close()

			comp, err := sys.L2.Gateway.Chat(context.Background(), mgw.ChatRequest{
				Model: "gov-model",
				Messages: []mgw.Message{
					{Role: mgw.RoleSystem, Content: "你是评审"},
					{Role: mgw.RoleUser, Content: "你好"},
					{Role: mgw.RoleAssistant, Content: "在"},
					{Role: mgw.RoleUser, Content: "再说一句"},
				},
			})
			if err != nil {
				t.Fatalf("调用失败（kind=%s）：%v", c.kind, err)
			}
			if comp.Empty() {
				t.Fatalf("回执为空（kind=%s）", c.kind)
			}
			verify(t)
		})
	}
}

func keyOf(kind string) string {
	if kind == "gemini" {
		return "AIza-e2e"
	}
	return "sk-ant-e2e"
}

func nativeOf(kind string) string {
	if kind == "gemini" {
		return "gemini-native"
	}
	return "claude-native"
}

// TestAnthropicEmbeddingRejectedAtBoot 交叉校验：anthropic 没有向量化接口，
// 配上去必须**启动即报**，而不是等第一次向量化请求才炸。
func TestAnthropicEmbeddingRejectedAtBoot(t *testing.T) {
	dir := t.TempDir()
	writeModels(t, dir, `{
	  "providers": [
	    {"id": "vendor", "kind": "anthropic", "endpoint": "https://api.anthropic.com/v1", "api_key": "k"}
	  ],
	  "models": [
	    {"id": "emb", "kind": "embedding", "provider": "vendor"}
	  ]
	}`)
	if _, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
		t.Fatal("anthropic 协议配 embedding 模型应拦下启动")
	}
}

// TestUnknownProviderKindRejectedAtBoot 未知协议必须报错，不静默退回 openai。
func TestUnknownProviderKindRejectedAtBoot(t *testing.T) {
	dir := t.TempDir()
	writeModels(t, dir, `{
	  "providers": [
	    {"id": "vendor", "kind": "claude", "endpoint": "https://x/v1", "api_key": "k"}
	  ],
	  "models": [
	    {"id": "m", "kind": "chat", "provider": "vendor"}
	  ]
	}`)
	if _, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
		t.Fatal("未知协议应拦下启动")
	}
}
