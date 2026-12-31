// Package gemini 是 C01 的第三个真实厂商适配器：Google Gemini generateContent。
//
// 与 OpenAI 兼容协议的差异，逐条处理或拒绝：
//  1. **路径里带模型名**：`/models/{model}:generateContent`——模型不是请求体的字段，
//     而是 URL 的一段。所以 `native` 必须在拼路径之前算好，两处各算一次
//     就会在改名之后出现"注册表里是 A、实际打给 B"。
//  2. **鉴权走请求头**：`x-goog-api-key`。官方文档也支持 `?key=`，**这里不用**：
//     URL 会进访问日志、进代理、进错误信息，密钥趴在查询串里等于到处撒。
//  3. **角色只有两种**：`user` / `model`。`assistant` 要映射成 `model`；
//     `system` 上提到 `systemInstruction`，不是 contents 的一员。
//  4. **工具调用拒绝**（`Tools` 非空或 `tool` 角色消息）：协议用 `functionCall`
//     部分承载工具调用，而 C01 的 `Choice` 承不住它——静默丢掉会让上层
//     以为模型没话说。
//  5. **`response_format` 翻译**：`json_object` → `generationConfig.responseMimeType`；
//     `json_schema` 拒绝（Gemini 的 `responseSchema` 是 JSON Schema 的子集，
//     任意 schema 映射过去会悄悄丢约束，下游按原 schema 解析就会撞上"少字段"）。
//
// 错误映射共用 `wire` 那张表（401/403 鉴权、429 限流、5xx 不可用），
// 与另外两个协议**同一份语义**。
package gemini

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

// DefaultTimeout 是单次请求的默认阈值（与另外两个适配器一致）。
const DefaultTimeout = 60 * time.Second

// DefaultBaseURL 是官方端点；配置里留空时用它。
const DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// Config 是一个 Gemini 连接。
type Config struct {
	// ID 厂商标识（C01 用它做降级与留痕），必填。
	ID string
	// BaseURL 形如 `https://generativelanguage.googleapis.com/v1beta`；
	// 留空取 DefaultBaseURL。末尾斜杠会被去掉。
	BaseURL string
	// Timeout 单次请求阈值；为 0 取 DefaultTimeout。
	Timeout time.Duration
	// APIKey 现取密钥。**不缓存**：密钥换掉之后下一次请求就该用新的。
	APIKey func(ctx context.Context) (string, error)
	// Models 注册中心的模型 id → 厂商原生模型名。
	Models map[string]string
}

// Provider 是 Gemini generateContent 实现。
type Provider struct {
	cfg    Config
	client *http.Client
	caller *wire.Caller
}

// New 构造适配器。
func New(cfg Config) (*Provider, error) {
	if strings.TrimSpace(cfg.ID) == "" {
		return nil, fmt.Errorf("gemini: 厂商标识不能为空")
	}
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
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
				// 不进查询串：URL 会进访问日志、进代理、进错误信息。
				req.Header.Set("x-goog-api-key", key)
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

// chatURL 拼出带模型名的端点。模型名是 URL 的一段，**必须先算 native 再拼**
// ——两处各算一次，就会在改名之后出现"注册表里是 A、实际打给 B"。
//
// 模型 id 用**显式传参**而不是存成字段：字段会被并发请求互相踩，
// 而这里唯一的输入就是这次请求的 model。
func (p *Provider) chatURL(model, method string) string {
	return p.cfg.BaseURL + "/models/" + p.native(model) + ":" + method
}

// chatBody 构造 generateContent 的请求体；Chat 与 ChatStream 共用一份。
func (p *Provider) chatBody(req mgw.ChatRequest) (map[string]any, error) {
	if len(req.Tools) > 0 {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"gemini 协议适配器不支持工具声明：C01 的 Choice 承不住 functionCall，静默丢弃会让上层以为模型没话说", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "tools")
	}
	if rf := req.ResponseFormat; rf != nil && rf.Type == "json_schema" {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"gemini 协议不支持任意 JSON Schema：responseSchema 只是子集，映射过去会悄悄丢约束，请改用 openai 兼容厂商", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "response_format")
	}

	var systems []string
	contents := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case mgw.RoleSystem:
			if s := strings.TrimSpace(m.Content); s != "" {
				systems = append(systems, s)
			}
		case mgw.RoleUser:
			contents = append(contents, map[string]any{
				"role": "user", "parts": []map[string]any{{"text": m.Content}},
			})
		case mgw.RoleAssistant:
			// 协议里助手的角色名是 `model`——照抄 OpenAI 的 `assistant`
			// 会被当成未知角色拒掉，而错误信息不会指出"是角色名的问题"。
			contents = append(contents, map[string]any{
				"role": "model", "parts": []map[string]any{{"text": m.Content}},
			})
		case mgw.RoleTool:
			return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"gemini 协议适配器不支持 tool 角色消息：工具调用结果无处安放", nil).
				WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
		default:
			return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"未知消息角色："+string(m.Role), nil).
				WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
		}
	}
	if len(contents) == 0 {
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"gemini 协议要求至少一条 user/model 消息", nil).
			WithDetail("provider", p.cfg.ID).WithDetail("field", "messages")
	}

	body := map[string]any{"contents": contents}
	if len(systems) > 0 {
		body["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": strings.Join(systems, "\n\n")}},
		}
	}
	gen := map[string]any{}
	if req.Temperature != nil {
		gen["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		gen["topP"] = *req.TopP
	}
	if req.Seed != nil {
		gen["seed"] = *req.Seed
	}
	if req.MaxTokens > 0 {
		gen["maxOutputTokens"] = req.MaxTokens
	}
	if rf := req.ResponseFormat; rf != nil && rf.Type == "json_object" {
		gen["responseMimeType"] = "application/json"
	}
	if len(gen) > 0 {
		body["generationConfig"] = gen
	}
	// Extra 合入顶层；撞标准键报错（generationConfig 里的参数请用标准字段）。
	if err := wire.MergeExtra(body, req.Metadata.Extra, p.cfg.ID); err != nil {
		return nil, err
	}
	return body, nil
}

// genResponse 是 generateContent 的响应形状（同步与流式共用）。
type genResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
	} `json:"usageMetadata"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

// text 把候选里的文本块拼起来。
func (r genResponse) text() (string, string) {
	var sb strings.Builder
	finish := ""
	for _, c := range r.Candidates {
		for _, p := range c.Content.Parts {
			sb.WriteString(p.Text)
		}
		if c.FinishReason != "" {
			finish = c.FinishReason
		}
	}
	return sb.String(), finish
}

// emptyError 处理"没有候选"的情形。**不当成空字符串放过去**：
// 内容被安全策略拦下与模型无话可说，是两件不同的事，而它们的处置也不同
// （前者换厂商可能有用，后者换也没用）——所以至少把 blockReason 交回去。
func (p *Provider) emptyError(r genResponse) error {
	reason := ""
	if r.PromptFeedback.BlockReason != "" {
		reason = r.PromptFeedback.BlockReason
	}
	return errors.Wrap(mgw.ErrUnavailable.Code,
		"厂商返回空候选（blockReason="+orNone(reason)+"）", nil).
		WithDetail("provider", p.cfg.ID).WithDetail("block_reason", reason)
}

func orNone(s string) string {
	if s == "" {
		return "无"
	}
	return s
}

// Chat 同步对话。
func (p *Provider) Chat(ctx context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	body, err := p.chatBody(req)
	if err != nil {
		return mgw.Completion{}, err
	}
	var out genResponse
	if err := p.caller.JSON(ctx, http.MethodPost, p.chatURL(req.Model, "generateContent"), body, &out, nil); err != nil {
		return mgw.Completion{}, err
	}
	if len(out.Candidates) == 0 {
		return mgw.Completion{}, p.emptyError(out)
	}
	text, finish := out.text()
	// 空内容由 C01 统一判失败（`Completion.Empty()`），这里不替它下结论。
	return mgw.Completion{
		Model: req.Model,
		Choices: []mgw.Choice{{
			Index:        0,
			Message:      mgw.Message{Role: mgw.RoleAssistant, Content: text},
			FinishReason: finish, // 厂商原词（STOP / MAX_TOKENS / SAFETY…），不翻译
		}},
		Usage: mgw.Usage{
			PromptTokens:     out.UsageMetadata.PromptTokenCount,
			CompletionTokens: out.UsageMetadata.CandidatesTokenCount,
		},
	}, nil
}

// ChatStream 流式对话（SSE，`:streamGenerateContent?alt=sse`）。
func (p *Provider) ChatStream(ctx context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	body, err := p.chatBody(req)
	if err != nil {
		return err
	}
	resp, err := p.caller.Do(ctx, http.MethodPost, p.chatURL(req.Model, "streamGenerateContent")+"?alt=sse", body, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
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
		var frame genResponse
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			// 一帧解析不了不代表整条流坏了，但**不能静默跳过**。
			return errors.Wrap(mgw.ErrUnavailable.Code, "流式帧解析失败："+wire.OneLine(payload), err).
				WithDetail("provider", p.cfg.ID)
		}
		text, finish := frame.text()
		if text == "" && finish == "" {
			continue
		}
		if err := out(mgw.StreamChunk{Model: req.Model, Delta: text, Finish: finish}); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return errors.Wrap(mgw.ErrUnavailable.Code, "流式响应读取失败："+wire.OneLine(err.Error()), err).
			WithDetail("provider", p.cfg.ID)
	}
	return nil
}

// Embed 向量化（`:batchEmbedContents`）。
//
// 协议有原生批量入口，就**不要**在适配器里循环发 N 次单条请求：
// 那样一次向量化会变成 N 次计费、N 次限流判定、N 个可以失败的点。
func (p *Provider) Embed(ctx context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	if len(req.Input) == 0 {
		return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			"待向量化文本为空", nil).WithDetail("provider", p.cfg.ID).WithDetail("field", "input")
	}
	native := p.native(req.Model)
	reqs := make([]map[string]any, 0, len(req.Input))
	for _, text := range req.Input {
		one := map[string]any{
			"model":   "models/" + native,
			"content": map[string]any{"parts": []map[string]any{{"text": text}}},
		}
		if req.Dimensions != nil && *req.Dimensions > 0 {
			one["outputDimensionality"] = *req.Dimensions
		}
		reqs = append(reqs, one)
	}
	body := map[string]any{"requests": reqs}
	if err := wire.MergeExtra(body, req.Metadata.Extra, p.cfg.ID); err != nil {
		return mgw.EmbedResult{}, err
	}
	var out struct {
		Embeddings []struct {
			Values []float32 `json:"values"`
		} `json:"embeddings"`
	}
	url := p.cfg.BaseURL + "/models/" + native + ":batchEmbedContents"
	if err := p.caller.JSON(ctx, http.MethodPost, url, body, &out, nil); err != nil {
		return mgw.EmbedResult{}, err
	}
	res := mgw.EmbedResult{Model: req.Model, Vectors: make([][]float32, 0, len(out.Embeddings))}
	for _, e := range out.Embeddings {
		res.Vectors = append(res.Vectors, e.Values)
	}
	if len(res.Vectors) == 0 {
		return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnavailable.Code,
			"厂商返回空向量", nil).WithDetail("provider", p.cfg.ID)
	}
	return res, nil
}

// Health 探测 `/models`。
func (p *Provider) Health() health.Report {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return health.Aggregate("C01", health.Check{Name: p.cfg.ID, Status: health.Down, Detail: err.Error()})
	}
	if p.cfg.APIKey != nil {
		if key, kerr := p.cfg.APIKey(ctx); kerr == nil && key != "" {
			req.Header.Set("x-goog-api-key", key)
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
