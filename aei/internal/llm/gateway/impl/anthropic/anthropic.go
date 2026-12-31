// Package anthropic 是 C01 的第二个真实厂商适配器：Anthropic Messages API。
//
// 为什么需要它：「换模型只改配置」只在**OpenAI 兼容**这一种线上格式里成立。
// Claude 的 Messages API 不是 OpenAI 兼容的——路径（`/v1/messages`）、鉴权头
// （`x-api-key` + `anthropic-version`）、请求体（`system` 独立于 `messages`、
// `max_tokens` 必填）、响应体（`content` 是块数组、`stop_reason` 而非 `finish_reason`）
// 全都不同。此前把它接到 C01 的唯一办法是让运维在前面架一个协议转换代理——
// 那是把「换模型只改配置」这句话转嫁给别人兑现。
//
// 五条协议差异，逐条给出处理**或拒绝**（不静默丢）：
//  1. **system 消息上提**：协议里 system 是顶层字段，不是 messages 的一员。
//     多条 system 按出现顺序用空行连接——顺序即语义，重排会让后加的约束失效。
//  2. **max_tokens 必填**：不给就 400。这里用 `DefaultMaxTokens` 兜底，
//     而**兜底值必须是一个常量、写进文档**：一个隐形的魔法数会让"为什么输出被截断"
//     变成一个查不出来的问题。
//  3. **工具调用拒绝**（`Tools` 非空或出现 `tool` 角色消息时）：协议支持工具，
//     但 C01 的 `Choice` 承不住 `tool_use` 块——静默把工具调用丢成空文本，
//     等于让上层以为模型没话说。**说"不支持"比假装成功好。**
//  4. **`seed` 忽略**：契约明写「厂商忽略它时按无种子处理」，这是**已声明的**差异。
//  5. **`response_format` 翻译**：协议没有这个字段。`json_object` 用系统指令翻译
//     `json_schema` **拒绝**——那是强约束，悄悄降级成"请输出 JSON"会让下游
//     按 schema 解析时收到一份不合 schema 的东西，错误落点从"这里"漂到"下游"。
//
// 错误映射不在这里写：401/403 → 鉴权失败、429 → 限流、5xx → 不可用，
// 三个协议共用 `wire` 那一张表（同一语义在两处各写一遍，迟早有一处分叉）。
package anthropic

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

// DefaultTimeout 是单次请求的默认阈值（与 openai 兼容适配器一致）。
const DefaultTimeout = 60 * time.Second

// DefaultMaxTokens 是调用方没给 `max_tokens` 时的兜底值。
//
// 协议的 `max_tokens` 是必填项，缺了直接 400。兜底值必须显式写在这里、
// 并出现在 6.5.2 的协议对照表里：一个隐形的默认值会让"输出为什么被截断"
// 变成查不出来的问题。
const DefaultMaxTokens = 4096

// APIVersion 是 `anthropic-version` 头。协议要求显式声明版本，
// 且**它是 URL 之外的第二条版本线**——不跟着 BaseURL 走。
const APIVersion = "2023-06-01"

// JSONOnlyInstruction 是 `json_object` 的翻译手段（协议无 response_format）。
const JSONOnlyInstruction = "请只输出一个 JSON 对象本身：不要 Markdown 代码块、不要前后解释。"

// Config 是一个 Anthropic 连接。
type Config struct {
	// ID 厂商标识（C01 用它做降级与留痕），必填。
	ID string
	// BaseURL 形如 `https://api.anthropic.com/v1`，必填；末尾斜杠会被去掉。
	BaseURL string
	// Timeout 单次请求阈值；为 0 取 DefaultTimeout。
	Timeout time.Duration
	// APIKey 现取密钥。**不缓存**：密钥换掉之后下一次请求就该用新的。
	APIKey func(ctx context.Context) (string, error)
	// Models 注册中心的模型 id → 厂商原生模型名。
	Models map[string]string
}

// Provider 是 Anthropic Messages 实现。
type Provider struct {
	cfg    Config
	client *http.Client
	caller *wire.Caller
}

// New 构造适配器。
func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.ID) == "" {
		return nil, fmt.Errorf("anthropic: 厂商标识不能为空")
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, fmt.Errorf("anthropic: 端点不能为空")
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
				// 与 OpenAI 兼容协议的第一处不同：密钥走 `x-api-key`，
				// 不是 `Authorization: Bearer`。发错头得到的是 401，
				// 而 401 在这张映射表里是"鉴权失败"——报得对，指得错。
				req.Header.Set("x-api-key", key)
			},
		},
	}, nil
}

// ID 厂商标识。
func (p *Provider) ID() string { return p.cfg.ID }

// headers 返回协议固定头。
func (p *Provider) headers() map[string]string {
	return map[string]string{"anthropic-version": APIVersion}
}

// native 返回发给厂商的模型名；未声明映射时按 id 原样发。
func (p *Provider) native(id string) string {
	if n, ok := p.cfg.Models[id]; ok && n != "" {
		return n
	}
	return id
}

// chatBody 构造 `/messages` 的请求体；Chat 与 ChatStream 共用一份。
//
// 共用是刻意的：两处各写一遍的结果迟早分叉（某天其中一处加了 top_p，另一处没加）。
func (p *Provider) chatBody(req mgw.ChatRequest) (map[string]any, error) {
	if len(req.Tools) > 0 {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"anthropic 协议适配器不支持工具声明：C01 的 Choice 承不住 tool_use 块，静默丢弃会让上层以为模型没话说", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "tools")
	}
	if rf := req.ResponseFormat; rf != nil && rf.Type == "json_schema" {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"anthropic 协议没有 response_format：json_schema 无法等价翻译，请改用 openai 兼容厂商", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "response_format")
	}

	var systems []string
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case mgw.RoleSystem:
			if s := strings.TrimSpace(m.Content); s != "" {
				systems = append(systems, s)
			}
		case mgw.RoleUser, mgw.RoleAssistant:
			msgs = append(msgs, map[string]any{"role": string(m.Role), "content": m.Content})
		case mgw.RoleTool:
			return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"anthropic 协议适配器不支持 tool 角色消息：工具调用结果无处安放", nil).
				WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
		default:
			return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"未知消息角色："+string(m.Role), nil).
				WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
		}
	}
	if len(msgs) == 0 {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"anthropic 协议要求至少一条 user/assistant 消息", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
	}
	if rf := req.ResponseFormat; rf != nil && rf.Type == "json_object" {
		systems = append(systems, JSONOnlyInstruction)
	}

	body := map[string]any{
		"model":      p.native(req.Model),
		"messages":   msgs,
		"max_tokens": DefaultMaxTokens,
		"stream":     req.Stream,
	}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if len(systems) > 0 {
		body["system"] = strings.Join(systems, "\n\n")
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		// 协议把 temperature 与 top_p 描述为"二选一调，别同时调"，
		// 但没有禁止同时给；照传，取舍留给调用方。
		body["top_p"] = *req.TopP
	}
	// req.Seed 故意不传：协议没有这个字段，而契约明写"厂商忽略它时按无种子处理"。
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
		ID         string `json:"id"`
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := p.caller.JSON(ctx, http.MethodPost, p.cfg.BaseURL+"/messages", body, &out, p.headers()); err != nil {
		return mgw.Completion{}, err
	}

	var text strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	// 空内容由 C01 统一判失败（`Completion.Empty()`），这里不替它下结论。
	return mgw.Completion{
		ID:    out.ID,
		Model: req.Model,
		Choices: []mgw.Choice{{
			Index: 0,
			Message: mgw.Message{
				Role:    mgw.RoleAssistant,
				Content: text.String(),
			},
			// stop_reason 原样回传，**不翻译成 OpenAI 的 finish_reason**：
			// 终态词是厂商的知识（`end_turn` / `max_tokens` / `stop_sequence` /
			// `tool_use`），翻译一份"看起来一样"的词表，等于造第二个真相。
			FinishReason: out.StopReason,
		}},
		Usage: mgw.Usage{PromptTokens: out.Usage.InputTokens, CompletionTokens: out.Usage.OutputTokens},
	}, nil
}

// ChatStream 流式对话（SSE）。
//
// 协议的事件形状：`event: <类型>` + `data: <json>`。这里只看 `data` 里的
// `type` 字段——event 行与它重复，读两处会让"两种说法不一致时信谁"成为问题。
func (p *Provider) ChatStream(ctx context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	body, err := p.chatBody(req)
	if err != nil {
		return err
	}
	// 走这条入口必然是流式，不看调用方有没有记得置 Stream。
	body["stream"] = true

	resp, err := p.caller.Do(ctx, http.MethodPost, p.cfg.BaseURL+"/messages", body, p.headers())
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var id string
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
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
			Delta struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			// 一帧解析不了不代表整条流坏了，但**不能静默跳过**：
			// 用户看到的是"少了一段"，而下一次同样的输入未必复现。
			return errors.Wrap(mgw.ErrUnavailable.Code, "流式帧解析失败："+wire.OneLine(payload), err).
				WithDetail("provider", p.cfg.ID)
		}
		switch frame.Type {
		case "ping":
			continue
		case "message_start":
			id = frame.Message.ID
		case "content_block_delta":
			if frame.Delta.Text == "" {
				continue
			}
			if err := out(mgw.StreamChunk{ID: id, Model: req.Model, Delta: frame.Delta.Text}); err != nil {
				return err
			}
		case "message_delta":
			if frame.Delta.StopReason != "" {
				if err := out(mgw.StreamChunk{ID: id, Model: req.Model, Finish: frame.Delta.StopReason}); err != nil {
					return err
				}
			}
		case "message_stop":
			return nil
		case "error":
			// 流内错误按同一张语义表映射：认证错是鉴权失败、限流是限流、
			// 参数错是参数错——**不一律报"不可用"**，否则降级链会对着
			// 一个密钥错了的厂商继续重试。
			return streamError(p.cfg.ID, frame.Error.Type, frame.Error.Message)
		}
	}
	if err := sc.Err(); err != nil {
		return errors.Wrap(mgw.ErrUnavailable.Code, "流式响应读取失败："+wire.OneLine(err.Error()), err).
			WithDetail("provider", p.cfg.ID)
	}
	return nil
}

// streamError 把流内错误类型映射成 C01 的错误类目。
func streamError(provider, typ, msg string) error {
	code := mgw.ErrUnavailable.Code
	switch typ {
	case "authentication_error", "permission_error":
		code = mgw.ErrAuthFailed.Code
	case "rate_limit_error":
		code = mgw.ErrRateLimited.Code
	case "invalid_request_error", "not_found_error", "request_too_large":
		code = mgw.ErrUnsupportedParam.Code
	}
	return errors.Wrap(code, "流内错误（"+typ+"）："+wire.OneLine(msg), nil).
		WithDetail("provider", provider).WithDetail("type", typ)
}

// Embed 拒绝：协议不提供向量化接口。
//
// **不去假装**：返回一份空向量或全零向量，会让下游把它当成"模型说这段文本
// 没有语义"，而事实是这个厂商根本没有这个能力。
func (p *Provider) Embed(context.Context, mgw.EmbedRequest) (mgw.EmbedResult, error) {
	return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code,
		"anthropic 协议不提供向量化接口：embedding 模型请指向 openai 兼容或 gemini 厂商", nil).
		WithDetail("provider", p.cfg.ID)
}

// Health 探测 `/models`。
//
// 200 → healthy；4xx → **degraded**（端点通、凭据或权限要核对）；连不上或 5xx → down。
// 这个区分是运维要的：「服务挂了」与「密钥错了」的处理方式完全不同。
func (p *Provider) Health() health.Report {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Down, Detail: err.Error()})
	}
	req.Header.Set("anthropic-version", APIVersion)
	if p.cfg.APIKey != nil {
		if key, kerr := p.cfg.APIKey(ctx); kerr == nil && key != "" {
			req.Header.Set("x-api-key", key)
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
