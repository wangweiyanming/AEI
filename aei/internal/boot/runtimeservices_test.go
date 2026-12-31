package boot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
)

func TestNormalizeTranscribeEndpoint(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://127.0.0.1:8300", "http://127.0.0.1:8300/transcribe"},
		{"http://127.0.0.1:8300/", "http://127.0.0.1:8300/transcribe"},
		{"http://127.0.0.1:8300/transcribe", "http://127.0.0.1:8300/transcribe"},
		{"http://127.0.0.1:8300/health", "http://127.0.0.1:8300/transcribe"},
		{"https://asr.example.com:5443/v1/audio-to-text", "https://asr.example.com:5443/v1/audio-to-text"},
		{"ftp://127.0.0.1:8300", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeTranscribeEndpoint(c.in); got != c.want {
			t.Fatalf("normalize(%q)=%q，期望 %q", c.in, got, c.want)
		}
	}
	if got := transcribeHealthEndpoint("http://127.0.0.1:8300/transcribe"); got != "http://127.0.0.1:8300/health" {
		t.Fatalf("health 推导错误：%s", got)
	}
}

func TestServiceConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg, err := loadServiceConfig(dir)
	if err != nil || cfg.Transcribe.Endpoint != TranscribeDefaultEndpoint {
		t.Fatalf("默认配置错误：%+v err=%v", cfg, err)
	}
	want := ServiceConfig{Transcribe: TranscribeServiceConfig{
		Endpoint:       "http://10.0.0.9:9000/transcribe",
		TimeoutSeconds: 60,
	}}
	if err := saveServiceConfig(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadServiceConfig(dir)
	if err != nil || got.Transcribe != want.Transcribe {
		t.Fatalf("落盘回读不一致：%+v err=%v", got, err)
	}
}

func writeModelConfigFile(t *testing.T, dir, content string) {
	t.Helper()
	path := filepath.Join(dir, ModelConfigRel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeServicesViewAndProbe(t *testing.T) {
	dir := t.TempDir()
	writeModelConfigFile(t, dir, `{
		"providers":[{"id":"deepseek","kind":"openai","endpoint":"https://api.deepseek.com","api_key_env":"AEI_TEST_KEY"}],
		"models":[{"id":"deepseek-flash","provider":"deepseek","native_id":"deepseek-flash","kind":"chat"}],
		"routes":null
	}`)
	_ = os.Setenv("AEI_TEST_KEY", "sk-should-never-leak")
	defer os.Unsetenv("AEI_TEST_KEY")
	cfg := ServiceConfig{Transcribe: TranscribeServiceConfig{
		Endpoint:       "http://127.0.0.1:8300/transcribe",
		TimeoutSeconds: 120,
	}}
	if err := saveServiceConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	svc := adcRuntimeServices{sys: &System{dataDir: dir}}

	view, err := svc.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.LLM.Model != "deepseek-flash" || view.LLM.Credential != "环境变量 AEI_TEST_KEY" {
		t.Fatalf("LLM 视图错误：%+v", view.LLM)
	}
	if strings.Contains(mustJSON(view), "sk-should-never-leak") {
		t.Fatal("密钥明文不得出现在配置视图里")
	}
	if view.Transcribe.Endpoint != "http://127.0.0.1:8300/transcribe" {
		t.Fatalf("语音视图错误：%+v", view.Transcribe)
	}

	// 模拟真实的大模型与语音服务，验证探针走真网络。
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-should-never-leak" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
	}))
	defer llm.Close()
	asr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","model":"iic/SenseVoiceSmall","device":"cuda"}`))
	}))
	defer asr.Close()

	r1, err := svc.Test(context.Background(), adc.ServiceTestRequest{
		Kind: adc.ServiceLLM,
		LLM:  &adc.LLMServiceInput{Endpoint: llm.URL},
	})
	if err != nil || !r1.Ok || !strings.Contains(r1.Detail, "deepseek-flash") || strings.Contains(r1.Detail, "sk-should-never-leak") {
		t.Fatalf("大模型探针应为成功且不回显密钥：%+v err=%v", r1, err)
	}
	r2, err := svc.Test(context.Background(), adc.ServiceTestRequest{
		Kind:       adc.ServiceTranscribe,
		Transcribe: &adc.TranscribeServiceInput{Endpoint: asr.URL},
	})
	if err != nil || !r2.Ok || !strings.Contains(r2.Detail, "SenseVoiceSmall") {
		t.Fatalf("语音探针应成功：%+v err=%v", r2, err)
	}
	// 错误凭据必须诚实报失败，绝不显示密钥本身。
	r3, err := svc.Test(context.Background(), adc.ServiceTestRequest{
		Kind: adc.ServiceLLM,
		LLM:  &adc.LLMServiceInput{Endpoint: llm.URL, APIKey: "sk-wrong-secret"},
	})
	if err != nil || r3.Ok || strings.Contains(r3.Detail, "sk-wrong-secret") {
		t.Fatalf("错误凭据应失败且不回显密钥：%+v err=%v", r3, err)
	}
}

func TestRuntimeServicesSave(t *testing.T) {
	dir := t.TempDir()
	writeModelConfigFile(t, dir, `{
		"providers":[{"id":"deepseek","kind":"openai","endpoint":"https://api.deepseek.com","api_key_env":"DEEPSEEK_API_KEY2"}],
		"models":[{"id":"deepseek-flash","provider":"deepseek","native_id":"deepseek-flash","kind":"chat"}],
		"routes":null
	}`)
	svc := adcRuntimeServices{sys: &System{dataDir: dir}}

	lr, err := svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind:   adc.ServiceLLM,
		LLM:    &adc.LLMServiceInput{Endpoint: "https://llm.example.com/v1", APIKey: "sk-new", Model: "chat-v2"},
		Reason: "更换模型服务",
	})
	if err != nil || !lr.Ok || lr.RestartRequired {
		t.Fatalf("大模型保存应即时生效：%+v err=%v", lr, err)
	}
	view, err := svc.View(context.Background())
	if err != nil || view.LLM.Endpoint != "https://llm.example.com/v1" || view.LLM.Model != "chat-v2" ||
		view.LLM.Credential != "已配置密钥（不显示）" {
		t.Fatalf("大模型保存未落到同一份配置：%+v err=%v", view.LLM, err)
	}
	f, err := LoadModelConfig(dir)
	if err != nil || f.Providers[0].APIKey != "sk-new" || f.Providers[0].APIKeyEnv != "" {
		t.Fatalf("models.json 未正确更新：%+v err=%v", f.Providers, err)
	}

	tr, err := svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind:       adc.ServiceTranscribe,
		Transcribe: &adc.TranscribeServiceInput{Endpoint: "http://10.0.0.8:9100", TimeoutSeconds: 45},
		Reason:     "更换语音服务",
	})
	if err != nil || !tr.Ok || tr.RestartRequired {
		t.Fatalf("语音保存应即时生效：%+v err=%v", tr, err)
	}
	got := (&System{dataDir: dir}).transcribeConfig()
	if got.Endpoint != "http://10.0.0.8:9100/transcribe" || got.TimeoutSeconds != 45 {
		t.Fatalf("语音配置未生效：%+v", got)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ServiceConfigRel))
	if strings.Contains(string(raw), "sk-new") {
		t.Fatal("语音配置文件不得混入大模型密钥")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
