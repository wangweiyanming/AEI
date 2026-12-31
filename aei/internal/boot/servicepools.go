package boot

// 运行期服务池：大模型与语音转写都支持多个端点、按优先级选择、
// 请求级故障转移与探测冷却。
//
// 与 C01 的关系：C01 网关本身已有「同模型多厂商」的健康选择与降级链，
// 但那条链由构造期 C02 静态能力表决定，无法热重载管理员排的优先级。
// 因此这里通过 multiprovider.SetChatHook 在 C01 入口挂一层池化转发：
// 池为空时原样走 C01；池非空时按优先级逐个真连，失败即冷却并切下一个。
// 所有大模型调用点（萃取 / 专业标签 / 冲突排解 / 对话）共用这一层，
// 不存在「有的链路会切换、有的不会」。
//
// 语音池由 uspTranscriber 直接消费（见 userportal.go）。

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"sort"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	gw "github.com/aei/aei/internal/llm/gateway/contract"
)

const (
	poolFailureCooldown   = 30 * time.Second
	poolDefaultLLMTimeout = 30
	poolProbeTimeout      = 10 * time.Second
	poolStatusOK          = "ok"
	poolStatusDown        = "down"
	poolStatusUnknown     = "unknown"
)

// poolProbeState 池内某条端点的实时健康态（进程内，不落盘）。
type poolProbeState struct {
	Status    string
	Detail    string
	CheckedAt time.Time
	LatencyMS int64
	Failures  int
}

func poolKey(kind adc.ServiceKind, id string) string { return string(kind) + ":" + id }

func (s *System) poolStateOf(kind adc.ServiceKind, id string) poolProbeState {
	if s == nil {
		return poolProbeState{Status: poolStatusUnknown}
	}
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	return s.poolState[poolKey(kind, id)]
}

func (s *System) markPoolProbe(kind adc.ServiceKind, id string, ok bool, detail string, latency int64) {
	if s == nil {
		return
	}
	key := poolKey(kind, id)
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.poolState == nil {
		s.poolState = map[string]poolProbeState{}
	}
	prev := s.poolState[key]
	st := poolProbeState{
		Status:    poolStatusOK,
		Detail:    detail,
		CheckedAt: time.Now().UTC(),
		LatencyMS: latency,
	}
	if ok {
		st.Failures = 0
	} else {
		st.Status = poolStatusDown
		st.Failures = prev.Failures + 1
	}
	s.poolState[key] = st
}

func (s *System) poolInCooldown(kind adc.ServiceKind, id string) bool {
	st := s.poolStateOf(kind, id)
	if st.Status != poolStatusDown {
		return false
	}
	return time.Since(st.CheckedAt) < poolFailureCooldown
}

func normalizeLLMPool(in []LLMPoolConfig) []LLMPoolConfig {
	out := make([]LLMPoolConfig, 0, len(in))
	seen := map[string]bool{}
	for _, e := range in {
		e.ID = strings.TrimSpace(e.ID)
		e.Name = strings.TrimSpace(e.Name)
		e.Endpoint = strings.TrimSpace(e.Endpoint)
		e.Model = strings.TrimSpace(e.Model)
		e.APIKeyEnv = strings.TrimSpace(e.APIKeyEnv)
		e.APIKey = strings.TrimSpace(e.APIKey)
		if e.Endpoint == "" || e.Model == "" || seen[e.ID] {
			continue
		}
		if e.ID == "" {
			e.ID = "llm-" + fmt.Sprintf("%d", len(out)+1)
		}
		seen[e.ID] = true
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func normalizeTranscribePool(in []TranscribePoolConfig) []TranscribePoolConfig {
	out := make([]TranscribePoolConfig, 0, len(in))
	seen := map[string]bool{}
	for _, e := range in {
		e.ID = strings.TrimSpace(e.ID)
		e.Name = strings.TrimSpace(e.Name)
		e.Endpoint = normalizeTranscribeEndpoint(e.Endpoint)
		e.APIKeyEnv = strings.TrimSpace(e.APIKeyEnv)
		e.APIKey = strings.TrimSpace(e.APIKey)
		if e.Endpoint == "" || seen[e.ID] {
			continue
		}
		if e.ID == "" {
			e.ID = "asr-" + fmt.Sprintf("%d", len(out)+1)
		}
		seen[e.ID] = true
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func llmPoolSecret(e LLMPoolConfig) string {
	if e.APIKeyEnv != "" {
		return strings.TrimSpace(os.Getenv(e.APIKeyEnv))
	}
	return e.APIKey
}

func llmCredentialText(e LLMPoolConfig) string {
	if e.APIKeyEnv != "" {
		return "环境变量 " + e.APIKeyEnv
	}
	if e.APIKey != "" {
		return "已配置密钥（不显示）"
	}
	return "未配置密钥"
}

func transcribePoolSecret(e TranscribePoolConfig) string {
	if e.APIKeyEnv != "" {
		return strings.TrimSpace(os.Getenv(e.APIKeyEnv))
	}
	return e.APIKey
}

func transcribeCredentialText(e TranscribePoolConfig) string {
	if e.APIKeyEnv != "" {
		return "环境变量 " + e.APIKeyEnv
	}
	if e.APIKey != "" {
		return "已配置密钥（不显示）"
	}
	return "无需鉴权"
}

// poolChatHook 返回挂在 C01 入口的池化转发函数。
func (s *System) poolChatHook(ctx context.Context, req gw.ChatRequest,
	next func(context.Context, gw.ChatRequest) (gw.Completion, error)) (gw.Completion, error) {
	if s == nil {
		return next(ctx, req)
	}
	cfg, err := loadServiceConfig(s.dataDir)
	if err != nil || len(cfg.LLMPool) == 0 {
		return next(ctx, req)
	}
	var lastErr error
	tried := 0
	for _, e := range cfg.LLMPool {
		if !e.Enabled || s.poolInCooldown(adc.ServiceLLM, e.ID) {
			continue
		}
		tried++
		comp, callErr := callLLMPoolEntry(ctx, e, req)
		if callErr == nil && !comp.Empty() {
			comp.Provider = "pool:" + e.ID
			comp.Failovers = tried - 1
			s.markPoolProbe(adc.ServiceLLM, e.ID, true, "调用正常", 0)
			return comp, nil
		}
		if callErr == nil {
			callErr = errors.New("模型返回空内容")
		}
		lastErr = callErr
		s.markPoolProbe(adc.ServiceLLM, e.ID, false, callErr.Error(), 0)
	}
	if lastErr != nil {
		return gw.Completion{}, fmt.Errorf("全部可用大模型端点均不可用（已尝试 %d 个）：%w", tried, lastErr)
	}
	return next(ctx, req)
}

// callLLMPoolEntry 直接向池内某条 OpenAI 兼容端点发起一次对话。
func callLLMPoolEntry(ctx context.Context, e LLMPoolConfig, req gw.ChatRequest) (gw.Completion, error) {
	postURL := strings.TrimRight(e.Endpoint, "/")
	if !strings.HasSuffix(postURL, "/chat/completions") {
		postURL += "/chat/completions"
	}
	payload := map[string]any{
		"model":    e.Model,
		"messages": req.Messages,
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.Seed != nil {
		payload["seed"] = *req.Seed
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if req.ResponseFormat != nil {
		payload["response_format"] = req.ResponseFormat
	}
	if req.Tools != nil {
		payload["tools"] = req.Tools
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return gw.Completion{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, bytes.NewReader(raw))
	if err != nil {
		return gw.Completion{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key := llmPoolSecret(e); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	timeout := poolDefaultLLMTimeout
	if e.TimeoutSeconds > 0 {
		timeout = e.TimeoutSeconds
	}
	resp, err := (&http.Client{Timeout: time.Duration(timeout) * time.Second}).Do(httpReq)
	if err != nil {
		return gw.Completion{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return gw.Completion{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return gw.Completion{}, fmt.Errorf("服务返回 %d：%s", resp.StatusCode, scrubSecret(strings.TrimSpace(string(body)), llmPoolSecret(e)))
	}
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Index        int        `json:"index"`
			Message      gw.Message `json:"message"`
			FinishReason string     `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return gw.Completion{}, fmt.Errorf("响应解析失败：%w", err)
	}
	out := gw.Completion{ID: parsed.ID, Model: parsed.Model, Provider: "pool:" + e.ID}
	for _, c := range parsed.Choices {
		out.Choices = append(out.Choices, gw.Choice{
			Index: c.Index, Message: c.Message, FinishReason: c.FinishReason,
		})
	}
	out.Usage = gw.Usage{PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens}
	if out.Empty() {
		return gw.Completion{}, errors.New("模型返回空内容")
	}
	return out, nil
}

// poolCandidates 返回启用且不在冷却中的语音池端点（按优先级升序）。
func (s *System) transcribePoolCandidates() []TranscribePoolConfig {
	cfg, err := loadServiceConfig(s.dataDir)
	if err != nil {
		return nil
	}
	out := make([]TranscribePoolConfig, 0, len(cfg.TranscribePool))
	for _, e := range cfg.TranscribePool {
		if e.Enabled && !s.poolInCooldown(adc.ServiceTranscribe, e.ID) {
			out = append(out, e)
		}
	}
	return out
}

// poolsView 把配置与实时健康态合成管理员视图；绝不回显密钥。
func (p adcRuntimeServices) poolsView(cfg ServiceConfig) ([]adc.LLMPoolView, []adc.TranscribePoolView) {
	llms := make([]adc.LLMPoolView, 0, len(cfg.LLMPool))
	for _, e := range cfg.LLMPool {
		st := p.sys.poolStateOf(adc.ServiceLLM, e.ID)
		v := adc.LLMPoolView{
			ID: e.ID, Name: e.Name, Endpoint: e.Endpoint, Model: e.Model,
			APIKeyEnv: e.APIKeyEnv, Credential: llmCredentialText(e),
			Priority: e.Priority, Enabled: e.Enabled,
			TimeoutSeconds: e.TimeoutSeconds, Status: st.Status, Detail: st.Detail,
			LatencyMS: st.LatencyMS,
		}
		if !st.CheckedAt.IsZero() {
			v.CheckedAt = st.CheckedAt.Format(time.RFC3339)
		}
		llms = append(llms, v)
	}
	voices := make([]adc.TranscribePoolView, 0, len(cfg.TranscribePool))
	for _, e := range cfg.TranscribePool {
		st := p.sys.poolStateOf(adc.ServiceTranscribe, e.ID)
		v := adc.TranscribePoolView{
			ID: e.ID, Name: e.Name, Endpoint: e.Endpoint,
			APIKeyEnv: e.APIKeyEnv, Credential: transcribeCredentialText(e),
			Priority: e.Priority, Enabled: e.Enabled, TimeoutSeconds: e.TimeoutSeconds,
			Status: st.Status, Detail: st.Detail, LatencyMS: st.LatencyMS,
		}
		if !st.CheckedAt.IsZero() {
			v.CheckedAt = st.CheckedAt.Format(time.RFC3339)
		}
		voices = append(voices, v)
	}
	return llms, voices
}

// testPoolLLM 探测池内已保存的大模型端点，并把结论写入健康态。
func (p adcRuntimeServices) testPoolLLM(ctx context.Context, id string) (adc.ServiceTestResult, error) {
	out := adc.ServiceTestResult{Kind: adc.ServiceLLM}
	cfg, err := loadServiceConfig(p.sys.dataDir)
	if err != nil {
		return out, err
	}
	var found *LLMPoolConfig
	for i := range cfg.LLMPool {
		if cfg.LLMPool[i].ID == id {
			found = &cfg.LLMPool[i]
			break
		}
	}
	if found == nil {
		return out, fmt.Errorf("未找到大模型端点：%s", id)
	}
	start := time.Now()
	_, err = callLLMPoolEntry(ctx, *found, gw.ChatRequest{
		Messages: []gw.Message{{Role: gw.RoleUser, Content: "ping"}},
	})
	out.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Detail = "不可用：" + err.Error()
		p.sys.markPoolProbe(adc.ServiceLLM, id, false, out.Detail, out.LatencyMS)
		return out, nil
	}
	out.Ok = true
	out.Detail = fmt.Sprintf("可用：模型 %s 返回正常（%d ms）", found.Model, out.LatencyMS)
	p.sys.markPoolProbe(adc.ServiceLLM, id, true, out.Detail, out.LatencyMS)
	return out, nil
}

// probeTranscribeAudio 生成一段 0.1 秒静音 WAV，按真实转写协议 POST 一次。
// 这样 Dify /v1/audio-to-text 与本地 /transcribe 都能用同一套探针，
// 且鉴权密钥、文件路径、响应形状都能被真实验证。
func probeTranscribeAudio(ctx context.Context, endpoint string, secret string, timeoutSec int) (string, int64, error) {
	const sampleRate = 16000
	const samples = sampleRate / 10
	dataLen := samples * 2
	wav := make([]byte, 44+dataLen)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(36+dataLen))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], sampleRate)
	binary.LittleEndian.PutUint32(wav[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(dataLen))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="probe.wav"`},
		"Content-Type":        {"audio/wav"},
	})
	if err != nil {
		return "", 0, err
	}
	if _, err := part.Write(wav); err != nil {
		return "", 0, err
	}
	_ = mw.WriteField("request_id", "aei-probe")
	if err := mw.Close(); err != nil {
		return "", 0, err
	}
	if timeoutSec <= 0 || timeoutSec > 30 {
		timeoutSec = 15
	}
	start := time.Now()
	text, err := callTranscribeEndpoint(ctx, endpoint, timeoutSec, mw.FormDataContentType(), body.Bytes(), secret)
	return text, time.Since(start).Milliseconds(), err
}

// testPoolTranscribe 探测池内已保存的语音端点（真实 POST 一段静音音频），
// 并把结论写入健康态；密钥绝不出现在详情里。
func (p adcRuntimeServices) testPoolTranscribe(ctx context.Context, id string) (adc.ServiceTestResult, error) {
	out := adc.ServiceTestResult{Kind: adc.ServiceTranscribe}
	cfg, err := loadServiceConfig(p.sys.dataDir)
	if err != nil {
		return out, err
	}
	var found *TranscribePoolConfig
	for i := range cfg.TranscribePool {
		if cfg.TranscribePool[i].ID == id {
			found = &cfg.TranscribePool[i]
			break
		}
	}
	if found == nil {
		return out, fmt.Errorf("未找到语音转写端点：%s", id)
	}
	secret := transcribePoolSecret(*found)
	_, out.LatencyMS, err = probeTranscribeAudio(ctx, found.Endpoint, secret, found.TimeoutSeconds)
	if err != nil {
		out.Detail = "不可用：" + scrubSecret(err.Error(), secret)
		p.sys.markPoolProbe(adc.ServiceTranscribe, id, false, out.Detail, out.LatencyMS)
		return out, nil
	}
	out.Ok = true
	out.Detail = fmt.Sprintf("可用：语音服务响应正常（%d ms）", out.LatencyMS)
	p.sys.markPoolProbe(adc.ServiceTranscribe, id, true, out.Detail, out.LatencyMS)
	return out, nil
}

// savePools 原子写入大模型池与语音池；密钥留空时沿用同 ID 旧值，不清空环境变量凭据。
func (p adcRuntimeServices) savePools(ctx context.Context, req adc.ServiceSaveRequest) (adc.ServiceSaveResult, error) {
	out := adc.ServiceSaveResult{Kind: adc.ServicePools}
	old, err := loadServiceConfig(p.sys.dataDir)
	if err != nil {
		return out, err
	}
	oldLLM := map[string]LLMPoolConfig{}
	for _, e := range old.LLMPool {
		oldLLM[e.ID] = e
	}
	oldVoice := map[string]TranscribePoolConfig{}
	for _, e := range old.TranscribePool {
		oldVoice[e.ID] = e
	}
	llm := make([]LLMPoolConfig, 0, len(req.LLMPool))
	for _, e := range req.LLMPool {
		item := LLMPoolConfig{
			ID: e.ID, Name: e.Name, Endpoint: strings.TrimSpace(e.Endpoint),
			Model: strings.TrimSpace(e.Model), APIKeyEnv: strings.TrimSpace(e.APIKeyEnv),
			APIKey: strings.TrimSpace(e.APIKey), Priority: e.Priority,
			Enabled: e.Enabled, TimeoutSeconds: e.TimeoutSeconds,
		}
		if item.APIKeyEnv == "" && item.APIKey == "" {
			if prev, ok := oldLLM[strings.TrimSpace(e.ID)]; ok {
				item.APIKeyEnv = prev.APIKeyEnv
				item.APIKey = prev.APIKey
			}
		}
		llm = append(llm, item)
	}
	voices := make([]TranscribePoolConfig, 0, len(req.TranscribePool))
	for _, e := range req.TranscribePool {
		item := TranscribePoolConfig{
			ID: e.ID, Name: e.Name, Endpoint: e.Endpoint,
			APIKeyEnv: strings.TrimSpace(e.APIKeyEnv), APIKey: strings.TrimSpace(e.APIKey),
			Priority: e.Priority, Enabled: e.Enabled, TimeoutSeconds: e.TimeoutSeconds,
		}
		if item.APIKeyEnv == "" && item.APIKey == "" {
			if prev, ok := oldVoice[strings.TrimSpace(e.ID)]; ok {
				item.APIKeyEnv = prev.APIKeyEnv
				item.APIKey = prev.APIKey
			}
		}
		voices = append(voices, item)
	}
	cfg := ServiceConfig{
		LLMPool:        normalizeLLMPool(llm),
		TranscribePool: normalizeTranscribePool(voices),
	}
	if len(cfg.LLMPool) == 0 && len(cfg.TranscribePool) == 0 {
		return out, errors.New("至少要保留一条大模型或语音转写端点")
	}
	if err := saveServiceConfig(p.sys.dataDir, cfg); err != nil {
		return out, err
	}
	// 配置已变，清空旧健康态与冷却，让新端点立刻参与选择。
	p.sys.poolMu.Lock()
	p.sys.poolState = map[string]poolProbeState{}
	p.sys.poolMu.Unlock()
	_ = ctx
	out.Ok = true
	out.Detail = "服务池已保存并即时生效（按优先级自动故障转移）"
	return out, nil
}
