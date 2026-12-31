package boot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
)

// ServiceConfigRel 运行期服务配置文件（相对 <data_dir>）。
//
// 大模型池与语音池都落在这里，保存即热重载；config/models.json 仅作 C01
// 网关构造期兜底，不再由管理台写入。
const ServiceConfigRel = "config/services.json"

const (
	transcribeDefaultTimeout = 120
	serviceProbeTimeout      = 10 * time.Second
)

type ServiceConfig struct {
	// Transcribe 兼容旧单点配置；新的多端点池以 TranscribePool 为准，保存时自动同步。
	Transcribe     TranscribeServiceConfig `json:"transcribe"`
	LLMPool        []LLMPoolConfig         `json:"llm_pool,omitempty"`
	TranscribePool []TranscribePoolConfig  `json:"transcribe_pool,omitempty"`
}

type TranscribeServiceConfig struct {
	Endpoint       string `json:"endpoint"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// LLMPoolConfig 大模型池中的一条端点（按 Priority 升序故障转移）。
type LLMPoolConfig struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Endpoint       string `json:"endpoint"`
	Model          string `json:"model"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	APIKey         string `json:"api_key,omitempty"`
	Priority       int    `json:"priority"`
	Enabled        bool   `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// TranscribePoolConfig 语音转写池中的一条端点（按 Priority 升序故障转移）。
// Endpoint 为完整的转写 POST 地址；APIKey / APIKeyEnv 用于 Bearer 鉴权端点。
type TranscribePoolConfig struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Endpoint       string `json:"endpoint"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	APIKey         string `json:"api_key,omitempty"`
	Priority       int    `json:"priority"`
	Enabled        bool   `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

func defaultServiceConfig() ServiceConfig {
	return ServiceConfig{
		Transcribe: TranscribeServiceConfig{
			Endpoint:       TranscribeDefaultEndpoint,
			TimeoutSeconds: transcribeDefaultTimeout,
		},
		TranscribePool: []TranscribePoolConfig{{
			ID:       "asr-default",
			Name:     "默认语音转写",
			Endpoint: TranscribeDefaultEndpoint,
			Priority: 1,
			Enabled:  true,
		}},
	}
}

func loadServiceConfig(dataDir string) (ServiceConfig, error) {
	cfg := defaultServiceConfig()
	if env := strings.TrimSpace(os.Getenv(TranscribeEndpointEnv)); env != "" {
		cfg.Transcribe.Endpoint = normalizeTranscribeEndpoint(env)
	}
	path := filepath.Join(dataDir, ServiceConfigRel)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("读取服务配置失败（%s）：%w", path, err)
	}
	var disk ServiceConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&disk); err != nil {
		return cfg, fmt.Errorf("服务配置不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	if ep := normalizeTranscribeEndpoint(disk.Transcribe.Endpoint); ep != "" {
		cfg.Transcribe.Endpoint = ep
	}
	if disk.Transcribe.TimeoutSeconds > 0 {
		cfg.Transcribe.TimeoutSeconds = disk.Transcribe.TimeoutSeconds
	}
	cfg.LLMPool = normalizeLLMPool(disk.LLMPool)
	cfg.TranscribePool = normalizeTranscribePool(disk.TranscribePool)
	// 旧版只有单点 transcribe 字段：自动并入语音池，升级无感。
	if len(cfg.TranscribePool) == 0 && cfg.Transcribe.Endpoint != "" {
		cfg.TranscribePool = []TranscribePoolConfig{{
			ID:             "asr-default",
			Name:           "默认语音转写",
			Endpoint:       cfg.Transcribe.Endpoint,
			Priority:       1,
			Enabled:        true,
			TimeoutSeconds: cfg.Transcribe.TimeoutSeconds,
		}}
	}
	if len(cfg.TranscribePool) > 0 {
		cfg.Transcribe = TranscribeServiceConfig{
			Endpoint:       cfg.TranscribePool[0].Endpoint,
			TimeoutSeconds: cfg.TranscribePool[0].TimeoutSeconds,
		}
	}
	return cfg, nil
}

func saveServiceConfig(dataDir string, cfg ServiceConfig) error {
	cfg.LLMPool = normalizeLLMPool(cfg.LLMPool)
	cfg.TranscribePool = normalizeTranscribePool(cfg.TranscribePool)
	if len(cfg.TranscribePool) > 0 {
		cfg.Transcribe = TranscribeServiceConfig{
			Endpoint:       cfg.TranscribePool[0].Endpoint,
			TimeoutSeconds: cfg.TranscribePool[0].TimeoutSeconds,
		}
	}
	path := filepath.Join(dataDir, ServiceConfigRel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// normalizeTranscribeEndpoint 接受完整转写地址（含 /v1/audio-to-text 等自定义路径）
// 或服务基地址（自动补 /transcribe）；非法 URL 返回空串。
func normalizeTranscribeEndpoint(in string) string {
	s := strings.TrimSpace(in)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	s = strings.TrimRight(s, "/")
	if strings.HasSuffix(s, "/transcribe") {
		return s
	}
	if strings.HasSuffix(s, "/health") {
		s = strings.TrimSuffix(s, "/health")
		return s + "/transcribe"
	}
	if u.Path == "" || u.Path == "/" {
		return s + "/transcribe"
	}
	// 带有自定义路径（如 /v1/audio-to-text）时原样保留，不再追加 /transcribe。
	return s
}

func transcribeHealthEndpoint(endpoint string) string {
	s := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if strings.HasSuffix(s, "/transcribe") {
		return strings.TrimSuffix(s, "/transcribe") + "/health"
	}
	if strings.HasSuffix(s, "/health") {
		return s
	}
	return s + "/health"
}

// 语音服务每次调用现读一份配置：管理员在控制台保存后即刻生效，无需重启。
// 多端点池启用时返回优先级最高的启用项，保证旧单点调用点也有确定行为。
func (s *System) transcribeConfig() TranscribeServiceConfig {
	cfg, err := loadServiceConfig(s.dataDir)
	if err != nil {
		return defaultServiceConfig().Transcribe
	}
	for _, e := range cfg.TranscribePool {
		if e.Enabled {
			return TranscribeServiceConfig{Endpoint: e.Endpoint, TimeoutSeconds: e.TimeoutSeconds}
		}
	}
	return cfg.Transcribe
}

// adcRuntimeServices 是 C32 运行期服务配置的 boot 侧唯一实现。
type adcRuntimeServices struct {
	sys *System
}

var _ adc.RuntimeServices = adcRuntimeServices{}

func (p adcRuntimeServices) View(_ context.Context) (adc.ServicesView, error) {
	if p.sys == nil {
		return adc.ServicesView{}, errors.New("boot: 系统未装配")
	}
	f, err := LoadModelConfig(p.sys.dataDir)
	if err != nil {
		return adc.ServicesView{}, err
	}
	llm := adc.LLMServiceView{}
	if m, prov := activeChatModel(f); m != nil {
		if prov != nil {
			llm.ProviderID = prov.ID
			llm.Endpoint = prov.Endpoint
			llm.Credential = providerCredentialText(prov)
			llm.TimeoutSeconds = prov.TimeoutSeconds
		}
		llm.Model = m.NativeID
		if llm.Model == "" {
			llm.Model = m.ID
		}
	}
	tr := p.sys.transcribeConfig()
	cfg, err := loadServiceConfig(p.sys.dataDir)
	if err != nil {
		return adc.ServicesView{}, err
	}
	llmPool, voicePool := p.poolsView(cfg)
	return adc.ServicesView{
		LLM: llm,
		Transcribe: adc.TranscribeServiceView{
			Endpoint:       tr.Endpoint,
			TimeoutSeconds: tr.TimeoutSeconds,
		},
		LLMPool:        llmPool,
		TranscribePool: voicePool,
	}, nil
}

// activeChatModel 取当前生效的对话模型及其厂商（与 pickChatModel 同一选择规则）。
func activeChatModel(f *ModelConfig) (*ModelEndpoint, *ModelProvider) {
	ids := configuredChatModels(f)
	if len(ids) == 0 {
		return nil, nil
	}
	id := ids[0]
	for i := range f.Models {
		if f.Models[i].ID != id {
			continue
		}
		m := &f.Models[i]
		for j := range f.Providers {
			if f.Providers[j].ID == m.Provider {
				return m, &f.Providers[j]
			}
		}
		return m, nil
	}
	return nil, nil
}

func providerCredentialText(p *ModelProvider) string {
	if p == nil {
		return "未配置密钥"
	}
	if p.APIKeyEnv != "" {
		return "环境变量 " + p.APIKeyEnv
	}
	if strings.TrimSpace(p.APIKey) != "" {
		return "已配置密钥（不显示）"
	}
	return "未配置密钥"
}

func (p adcRuntimeServices) Test(ctx context.Context, req adc.ServiceTestRequest) (adc.ServiceTestResult, error) {
	if p.sys == nil {
		return adc.ServiceTestResult{}, errors.New("boot: 系统未装配")
	}
	switch req.Kind {
	case adc.ServiceLLM:
		if req.ID != "" {
			return p.testPoolLLM(ctx, req.ID)
		}
		return p.testLLM(ctx, req.LLM)
	case adc.ServiceTranscribe:
		if req.ID != "" {
			return p.testPoolTranscribe(ctx, req.ID)
		}
		return p.testTranscribe(ctx, req.Transcribe)
	case adc.ServicePools:
		return adc.ServiceTestResult{}, errors.New("探针须指定 llm 或 transcribe 及端点 ID")
	default:
		return adc.ServiceTestResult{}, fmt.Errorf("未知服务类型：%s", req.Kind)
	}
}

func (p adcRuntimeServices) resolvedLLM(in *adc.LLMServiceInput) (endpoint, model, key string, timeout time.Duration, kind string, err error) {
	f, lerr := LoadModelConfig(p.sys.dataDir)
	if lerr != nil {
		return "", "", "", 0, "", lerr
	}
	m, prov := activeChatModel(f)
	timeout = 15 * time.Second
	if prov != nil {
		endpoint = prov.Endpoint
		kind = providerKindOrDefault(prov.Kind)
		if prov.TimeoutSeconds > 0 {
			timeout = time.Duration(prov.TimeoutSeconds) * time.Second
		}
		if secret, serr := prov.secretOf(); serr == nil {
			key = secret
		}
	}
	if m != nil {
		model = m.NativeID
		if model == "" {
			model = m.ID
		}
	}
	if in != nil {
		if ep := strings.TrimSpace(in.Endpoint); ep != "" {
			endpoint = ep
		}
		if mod := strings.TrimSpace(in.Model); mod != "" {
			model = mod
		}
		if k := strings.TrimSpace(in.APIKey); k != "" {
			key = k
		}
		if in.TimeoutSeconds > 0 {
			timeout = time.Duration(in.TimeoutSeconds) * time.Second
		}
	}
	if timeout > serviceProbeTimeout {
		timeout = serviceProbeTimeout
	}
	return endpoint, model, key, timeout, kind, nil
}

func (p adcRuntimeServices) testLLM(ctx context.Context, in *adc.LLMServiceInput) (adc.ServiceTestResult, error) {
	out := adc.ServiceTestResult{Kind: adc.ServiceLLM}
	endpoint, model, key, timeout, kind, err := p.resolvedLLM(in)
	if err != nil {
		out.Detail = "读取当前模型配置失败：" + err.Error()
		return out, nil
	}
	if endpoint == "" || model == "" {
		out.Detail = "尚未配置大模型地址或模型名，请先保存配置"
		return out, nil
	}
	if kind != providerKindOpenAI {
		out.Detail = "当前探针仅验证 OpenAI 兼容接口（" + kind + " 需通过模型接入页确认）"
		return out, nil
	}
	postURL := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(postURL, "/chat/completions") {
		postURL += "/chat/completions"
	}
	payload := []byte(`{"model":` + mustJSONString(model) + `,"messages":[{"role":"user","content":"ping"}],"max_tokens":8}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, bytes.NewReader(payload))
	if err != nil {
		out.Detail = "请求构造失败：" + err.Error()
		return out, nil
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	start := time.Now()
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	out.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Detail = "连接失败：" + scrubSecret(err.Error(), key)
		return out, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Detail = fmt.Sprintf("服务返回 %d：%s", resp.StatusCode, scrubSecret(strings.TrimSpace(string(body)), key))
		return out, nil
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &parsed) != nil || len(parsed.Choices) == 0 {
		out.Detail = "服务已响应，但未返回有效的对话结果（请核对模型名与接口路径）"
		return out, nil
	}
	out.Ok = true
	out.Detail = fmt.Sprintf("已连通，模型 %s 返回正常（%d ms）", model, out.LatencyMS)
	return out, nil
}

func (p adcRuntimeServices) testTranscribe(ctx context.Context, in *adc.TranscribeServiceInput) (adc.ServiceTestResult, error) {
	out := adc.ServiceTestResult{Kind: adc.ServiceTranscribe}
	endpoint := ""
	if in != nil {
		endpoint = normalizeTranscribeEndpoint(in.Endpoint)
	}
	if endpoint == "" {
		endpoint = p.sys.transcribeConfig().Endpoint
	}
	if endpoint == "" {
		out.Detail = "尚未配置语音转写地址"
		return out, nil
	}
	healthURL := transcribeHealthEndpoint(endpoint)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		out.Detail = "请求构造失败：" + err.Error()
		return out, nil
	}
	start := time.Now()
	resp, err := (&http.Client{Timeout: serviceProbeTimeout}).Do(req)
	out.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Detail = "连接失败：" + err.Error()
		return out, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Detail = fmt.Sprintf("服务返回 %d：%s", resp.StatusCode, strings.TrimSpace(string(body)))
		return out, nil
	}
	var parsed struct {
		Status string `json:"status"`
		Model  string `json:"model"`
		Device string `json:"device"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Status != "" && parsed.Status != "ok" {
		out.Detail = "服务报告异常状态：" + parsed.Status
		return out, nil
	}
	out.Ok = true
	switch {
	case parsed.Model != "" && parsed.Device != "":
		out.Detail = fmt.Sprintf("已连通，模型 %s（%s），%d ms", parsed.Model, parsed.Device, out.LatencyMS)
	case parsed.Model != "":
		out.Detail = fmt.Sprintf("已连通，模型 %s（%d ms）", parsed.Model, out.LatencyMS)
	default:
		out.Detail = fmt.Sprintf("已连通（%d ms）", out.LatencyMS)
	}
	return out, nil
}

func (p adcRuntimeServices) Save(ctx context.Context, req adc.ServiceSaveRequest) (adc.ServiceSaveResult, error) {
	if p.sys == nil {
		return adc.ServiceSaveResult{}, errors.New("boot: 系统未装配")
	}
	switch req.Kind {
	case adc.ServiceLLM:
		return p.saveLLM(ctx, req.LLM)
	case adc.ServiceTranscribe:
		return p.saveTranscribe(req.Transcribe)
	case adc.ServicePools:
		return p.savePools(ctx, req)
	default:
		return adc.ServiceSaveResult{}, fmt.Errorf("未知服务类型：%s", req.Kind)
	}
}

func (p adcRuntimeServices) saveLLM(ctx context.Context, in *adc.LLMServiceInput) (adc.ServiceSaveResult, error) {
	out := adc.ServiceSaveResult{Kind: adc.ServiceLLM}
	endpoint := strings.TrimSpace(in.Endpoint)
	model := strings.TrimSpace(in.Model)
	if endpoint == "" || model == "" {
		return out, errors.New("大模型地址与模型名都不能为空")
	}
	f, err := LoadModelConfig(p.sys.dataDir)
	if err != nil {
		return out, err
	}
	m, prov := activeChatModel(f)
	if m == nil {
		prov = &ModelProvider{ID: "primary", Kind: providerKindOpenAI}
		m = &ModelEndpoint{ID: "primary-chat", Kind: ModelKindChat, Provider: prov.ID}
		f.Providers = append(f.Providers, *prov)
		f.Models = append(f.Models, *m)
	}
	// 写回原条目，保持 ID 与路由引用不变；改模型名改的是发给厂商的 native_id。
	prov.Endpoint = endpoint
	if key := strings.TrimSpace(in.APIKey); key != "" {
		prov.APIKey = key
		prov.APIKeyEnv = ""
	}
	if in.TimeoutSeconds > 0 {
		prov.TimeoutSeconds = in.TimeoutSeconds
	}
	m.NativeID = model
	for i := range f.Providers {
		if f.Providers[i].ID == prov.ID {
			f.Providers[i] = *prov
		}
	}
	for i := range f.Models {
		if f.Models[i].ID == m.ID {
			f.Models[i] = *m
		}
	}
	if err := f.Save(p.sys.dataDir); err != nil {
		return out, err
	}
	if err := p.sys.ReloadModelConfig(ctx); err != nil {
		out.Ok = true
		out.Detail = "配置已写入，但运行期重载未生效（重启后生效）：" + err.Error()
		out.RestartRequired = true
		return out, nil
	}
	out.Ok = true
	out.Detail = "大模型配置已保存并即时生效"
	return out, nil
}

func (p adcRuntimeServices) saveTranscribe(in *adc.TranscribeServiceInput) (adc.ServiceSaveResult, error) {
	out := adc.ServiceSaveResult{Kind: adc.ServiceTranscribe}
	endpoint := normalizeTranscribeEndpoint(in.Endpoint)
	if endpoint == "" {
		return out, errors.New("语音转写地址必须以 http:// 或 https:// 开头")
	}
	timeout := in.TimeoutSeconds
	if timeout <= 0 {
		timeout = transcribeDefaultTimeout
	}
	if timeout > 600 {
		timeout = 600
	}
	cfg := ServiceConfig{Transcribe: TranscribeServiceConfig{
		Endpoint:       endpoint,
		TimeoutSeconds: timeout,
	}}
	if err := saveServiceConfig(p.sys.dataDir, cfg); err != nil {
		return out, err
	}
	out.Ok = true
	out.Detail = "语音转写配置已保存并即时生效"
	return out, nil
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func scrubSecret(text, secret string) string {
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "***")
	}
	if len(text) > 300 {
		text = text[:300] + "…"
	}
	return text
}
