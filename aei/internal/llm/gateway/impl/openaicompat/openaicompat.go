// Package openaicompat 是 C01 的**真实厂商适配器**：OpenAI 兼容 API。
//
// 之前C01 里只有 `devProvider`（回显原文）与 `devDistiller`（按行产出），
// 任何真实厂商都接不进来，「通用大模型的配置」只能靠改 `boot/l2.go`；
// 这个包补上第一个实现者。另有两个原生协议适配器（anthropic / gemini），
// 三者共用 `wire` 的错误映射表，各自只管自己的线上格式。
//
// 三条设计约束：
//   - **只用标准库**：SigV4 那种手写签名的先例（C25）说明这可行；引一个厂商 SDK
//     就把「换服务只改配置」变成「换服务要换依赖」
//   - **不持有密钥**：`APIKey` 是一个取用函数，明文每次现取、不缓存、不进日志。
//     凭据的唯一权威是 C20（`vault://llm/<provider>`）
//   - **错误映射是语义的一部分**：401/403 → 鉴权失败（不可转移）、
//     429 → 限流（可转移）、5xx → 不可用（可转移）。把 401 报成「不可用」
//     会让 C01 的降级链对着一个密钥错了的厂商反复重试
package openaicompat

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/llm/gateway/impl/wire"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// DefaultTimeout 是单次请求的默认阈值。
const DefaultTimeout = 60 * time.Second

// Config 是一个厂商连接。
type Config struct {
	// ID 厂商标识（C01 用它做降级与留痕），必填。
	ID string
	// BaseURL 形如 `https://api.openai.com/v1`，必填；末尾斜杠会被去掉。
	BaseURL string
	// Timeout 单次请求阈值；为 0 取 DefaultTimeout。
	Timeout time.Duration
	// APIKey 现取密钥。**不缓存**：密钥换掉之后下一次请求就该用新的。
	APIKey func(ctx context.Context) (string, error)
	// Models 注册中心的模型 id → 厂商原生模型名。
	//
	// 为什么需要这一层映射：注册中心里的 id 是治理标识（`gpt-4o`），
	// 而厂商侧可能要求一个带日期的名字（`gpt-4o-2024-11-20`）。
	// 让两者同名，等于把厂商的版本号写进治理标识里——换日期就要改注册。
	Models map[string]string
}

// Provider 是 OpenAI 兼容实现。
type Provider struct {
	cfg    Config
	client *http.Client
	caller *wire.Caller
}

// New 构造适配器。
func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.ID) == "" {
		return nil, fmt.Errorf("openaicompat: 厂商标识不能为空")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, fmt.Errorf("openaicompat: 端点不能为空")
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	client := &http.Client{Timeout: cfg.Timeout}
	return &Provider{
		cfg:    cfg,
		client: client,
		caller: &wire.Caller{
			Provider: cfg.ID,
			Client:   client,
			Key:      cfg.APIKey,
			Auth: func(req *http.Request, key string) {
				req.Header.Set("Authorization", "Bearer "+key)
			},
		},
	}, nil
}

// ID 厂商标识。
func (p *Provider) ID() string { return p.cfg.ID }

// native 返回发给厂商的模型名；未声明映射时按 id 原样发。
func (p *Provider) native(id string) string {
	if n, ok := p.cfg.Models[id]; ok && n != "" {
		return n
	}
	return id
}

// chatBody 构造 /chat/completions 的请求体；Chat 与 ChatStream 共用一份——
// 两处各写一遍的结果迟早分叉：某天其中一个加了 top_p，另一个没加。
func (p *Provider) chatBody(req mgw.ChatRequest) (map[string]any, error) {
	body := map[string]any{
		"model":    p.native(req.Model),
		"messages": req.Messages,
		"stream":   req.Stream,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if req.Seed != nil {
		body["seed"] = *req.Seed
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	if req.ResponseFormat != nil {
		body["response_format"] = req.ResponseFormat
	}
	if err := wire.MergeExtra(body, req.Metadata.Extra, p.cfg.ID); err != nil {
		return nil, err
	}
	return body, nil
}

// Chat 同步对话。
func (p *Provider) Chat(ctx context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	body, err := p.chatBody(req)
	if err != nil {
		return mgw.Completion{}, err
	}

	var out struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := p.doJSON(ctx, http.MethodPost, "/chat/completions", body, &out); err != nil {
		return mgw.Completion{}, err
	}

	comp := mgw.Completion{
		ID:    out.ID,
		Model: req.Model,
		Usage: mgw.Usage{PromptTokens: out.Usage.PromptTokens, CompletionTokens: out.Usage.CompletionTokens},
	}
	for _, c := range out.Choices {
		comp.Choices = append(comp.Choices, mgw.Choice{
			Index:        c.Index,
			Message:      mgw.Message{Role: mgw.Role(c.Message.Role), Content: c.Message.Content},
			FinishReason: c.FinishReason,
		})
	}
	// 空内容由 C01 统一判失败（`Completion.Empty()`）；这里不替它下结论，
	// 只把厂商给的原文如实交上去。
	return comp, nil
}

// ChatStream 流式对话（SSE）。
func (p *Provider) ChatStream(ctx context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	body, err := p.chatBody(req)
	if err != nil {
		return err
	}
	// 走这条入口必然是流式，不看调用方有没有记得置 Stream。
	body["stream"] = true

	resp, err := p.do(ctx, http.MethodPost, "/chat/completions", body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
	// 单帧可能很长（一帧里带整段工具调用），默认 64KB 会截断。
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			return nil
		}
		var frame struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			// 一帧解析不了不代表整条流坏了，但**不能静默跳过**：
			// 用户看到的是"少了一段"，而下一次同样的输入未必复现。
			return errors.Wrap(mgw.ErrUnavailable.Code, "流式帧解析失败："+wire.OneLine(payload), err).
				WithDetail("provider", p.cfg.ID)
		}
		chunk := mgw.StreamChunk{ID: frame.ID, Model: req.Model}
		for _, c := range frame.Choices {
			chunk.Delta += c.Delta.Content
			if c.FinishReason != "" {
				chunk.Finish = c.FinishReason
			}
		}
		if err := out(chunk); err != nil {
			return err
		}
	}
	return sc.Err()
}

// Embed 向量化。
func (p *Provider) Embed(ctx context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	body := map[string]any{"model": p.native(req.Model), "input": req.Input}
	if req.Dimensions != nil {
		body["dimensions"] = *req.Dimensions
	}
	if err := wire.MergeExtra(body, req.Metadata.Extra, p.cfg.ID); err != nil {
		return mgw.EmbedResult{}, err
	}
	var out struct {
		Model string `json:"model"`
		Data  []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := p.doJSON(ctx, http.MethodPost, "/embeddings", body, &out); err != nil {
		return mgw.EmbedResult{}, err
	}
	res := mgw.EmbedResult{
		Model:   req.Model,
		Vectors: make([][]float32, 0, len(out.Data)),
		Usage:   mgw.Usage{PromptTokens: out.Usage.PromptTokens, CompletionTokens: out.Usage.CompletionTokens},
	}
	for _, d := range out.Data {
		res.Vectors = append(res.Vectors, d.Embedding)
	}
	if len(res.Vectors) == 0 {
		return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnavailable.Code,
			"厂商返回空向量", nil).WithDetail("provider", p.cfg.ID)
	}
	return res, nil
}

// Health 探测 `/models`。
//
// 200 → healthy；401/403 → **degraded**（端点通、凭据错）；连不上或 5xx → down。
// 这个区分是运维要的：「服务挂了」与「密钥错了」的处理方式完全不同，
// 而把它们都报成 down，会让人先去查网络，最后才想起换密钥。
//
// 这里不复用 `do`：`do` 的职责是把状态码映射成 C01 的错误类目，
// 而健康检查要的是状态码本身。为了拿它去拆错误详情，反而会把错误形状搞复杂。
func (p *Provider) Health() health.Report {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Down, Detail: err.Error()})
	}
	if p.cfg.APIKey != nil {
		if key, kerr := p.cfg.APIKey(ctx); kerr == nil && key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Down, Detail: wire.OneLine(err.Error())})
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode >= 500:
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Down, Detail: resp.Status})
	case resp.StatusCode >= 400:
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Degraded,
			Detail: resp.Status + "（端点可达，凭据或权限需要核对）"})
	default:
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Healthy})
	}
}

// doJSON 发一次请求并把 2xx 的响应解进 out。
func (p *Provider) doJSON(ctx context.Context, method, path string, body, out any) error {
	return p.caller.JSON(ctx, method, p.cfg.BaseURL+path, body, out, nil)
}

// do 发一次请求；非 2xx 由 wire 统一映射成 C01 的错误类目。
func (p *Provider) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	return p.caller.Do(ctx, method, p.cfg.BaseURL+path, body, nil)
}
