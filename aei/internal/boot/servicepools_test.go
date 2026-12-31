package boot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	gw "github.com/aei/aei/internal/llm/gateway/contract"
)

func TestLLMPoolFailoverByPriority(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + body.Model + ` ok"}}]}`))
	}))
	defer secondary.Close()

	dir := t.TempDir()
	cfg := ServiceConfig{
		LLMPool: []LLMPoolConfig{
			{ID: "llm-1", Endpoint: primary.URL, Model: "bad-model", Priority: 1, Enabled: true},
			{ID: "llm-2", Endpoint: secondary.URL, Model: "good-model", Priority: 2, Enabled: true},
		},
	}
	if err := saveServiceConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	sys := &System{dataDir: dir}
	comp, err := sys.poolChatHook(context.Background(), gw.ChatRequest{
		Messages: []gw.Message{{Role: gw.RoleUser, Content: "ping"}},
	}, func(context.Context, gw.ChatRequest) (gw.Completion, error) {
		t.Fatal("池非空时不应回落到 C01")
		return gw.Completion{}, nil
	})
	if err != nil {
		t.Fatalf("故障转移失败：%v", err)
	}
	if len(comp.Choices) == 0 || comp.Choices[0].Message.Content != "good-model ok" {
		t.Fatalf("未切到备用模型：%+v", comp)
	}
	if comp.Provider != "pool:llm-2" || comp.Failovers != 1 {
		t.Fatalf("回执未标明实际端点与切换次数：%+v", comp)
	}
	if st := sys.poolStateOf(adc.ServiceLLM, "llm-1"); st.Status != poolStatusDown {
		t.Fatalf("故障端点未标记冷却：%+v", st)
	}
	if !sys.poolInCooldown(adc.ServiceLLM, "llm-1") {
		t.Fatal("故障端点应处于冷却期")
	}
	// 下一次请求应直接跳过冷却中的主端点。
	comp2, err := sys.poolChatHook(context.Background(), gw.ChatRequest{
		Messages: []gw.Message{{Role: gw.RoleUser, Content: "ping"}},
	}, func(context.Context, gw.ChatRequest) (gw.Completion, error) {
		t.Fatal("池非空时不应回落到 C01")
		return gw.Completion{}, nil
	})
	if err != nil || comp2.Provider != "pool:llm-2" || comp2.Failovers != 0 {
		t.Fatalf("冷却跳过未生效：%+v err=%v", comp2, err)
	}
}

func TestPoolEmptyFallsBackToC1(t *testing.T) {
	sys := &System{dataDir: t.TempDir()}
	called := false
	_, err := sys.poolChatHook(context.Background(), gw.ChatRequest{},
		func(context.Context, gw.ChatRequest) (gw.Completion, error) {
			called = true
			return gw.Completion{Choices: []gw.Choice{{Message: gw.Message{Content: "c1"}}}}, nil
		})
	if err != nil || !called {
		t.Fatalf("空池应原样走 C01：called=%v err=%v", called, err)
	}
}

func TestSavePoolsKeepsSecretAndNormalizesPriority(t *testing.T) {
	dir := t.TempDir()
	_ = os.Setenv("AEI_POOL_TEST_KEY", "sk-env-secret")
	defer os.Unsetenv("AEI_POOL_TEST_KEY")
	svc := adcRuntimeServices{sys: &System{dataDir: dir}}
	_, err := svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind: adc.ServicePools,
		LLMPool: []adc.LLMPoolEntry{
			{ID: "b", Endpoint: "https://b.example.com", Model: "m-b", Priority: 20, Enabled: true, APIKeyEnv: "AEI_POOL_TEST_KEY"},
			{ID: "a", Endpoint: "https://a.example.com", Model: "m-a", Priority: 1, Enabled: true},
		},
		TranscribePool: []adc.TranscribePoolEntry{
			{ID: "asr-2", Endpoint: "http://127.0.0.1:8301", Priority: 2, Enabled: true},
			{ID: "asr-1", Endpoint: "http://127.0.0.1:8300/transcribe", Priority: 1, Enabled: true},
		},
		Reason: "配置多端点池",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 仅改优先级，不重填密钥：原环境变量凭据必须保留。
	_, err = svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind: adc.ServicePools,
		LLMPool: []adc.LLMPoolEntry{
			{ID: "a", Endpoint: "https://a.example.com", Model: "m-a", Priority: 1, Enabled: true},
			{ID: "b", Endpoint: "https://b.example.com", Model: "m-b", Priority: 0, Enabled: true},
		},
		TranscribePool: []adc.TranscribePoolEntry{
			{ID: "asr-2", Endpoint: "http://127.0.0.1:8301", Priority: 2, Enabled: true},
			{ID: "asr-1", Endpoint: "http://127.0.0.1:8300/transcribe", Priority: 1, Enabled: true},
		},
		Reason: "调整优先级",
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.LLMPool) != 2 || view.LLMPool[0].ID != "b" || view.LLMPool[1].ID != "a" {
		t.Fatalf("优先级排序错误：%+v", view.LLMPool)
	}
	if view.LLMPool[0].Credential != "环境变量 AEI_POOL_TEST_KEY" {
		t.Fatalf("密钥凭据丢失：%+v", view.LLMPool[0])
	}
	if strings.Contains(mustJSON(view), "sk-env-secret") {
		t.Fatal("视图不得回显密钥")
	}
	if len(view.TranscribePool) != 2 || view.TranscribePool[0].Endpoint != "http://127.0.0.1:8300/transcribe" {
		t.Fatalf("语音池排序/规范化错误：%+v", view.TranscribePool)
	}
}

func TestTranscribePoolFailover(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"备用语音服务转写成功"}`))
	}))
	defer good.Close()

	dir := t.TempDir()
	if err := saveServiceConfig(dir, ServiceConfig{TranscribePool: []TranscribePoolConfig{
		{ID: "asr-1", Endpoint: bad.URL + "/transcribe", Priority: 1, Enabled: true},
		{ID: "asr-2", Endpoint: good.URL + "/transcribe", Priority: 2, Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	sys := &System{dataDir: dir}
	cands := sys.transcribePoolCandidates()
	if len(cands) != 2 {
		t.Fatalf("候选数量错误：%d", len(cands))
	}
	var lastErr error
	var text string
	for i, e := range cands {
		text, lastErr = callTranscribeEndpoint(context.Background(), e.Endpoint, 5, "multipart/form-data; boundary=x", []byte("x"), "")
		if lastErr == nil {
			sys.markPoolProbe(adc.ServiceTranscribe, e.ID, true, "转写正常", 0)
			break
		}
		sys.markPoolProbe(adc.ServiceTranscribe, e.ID, false, lastErr.Error(), 0)
		if i == len(cands)-1 {
			t.Fatalf("语音故障转移失败：%v", lastErr)
		}
	}
	if text != "备用语音服务转写成功" {
		t.Fatalf("未取到备用服务结果：%q", text)
	}
	if len(sys.transcribePoolCandidates()) != 1 {
		t.Fatal("故障端点应进入冷却，下次只留备用端点")
	}
}

func TestTranscribePoolBearerAuthProbeAndCall(t *testing.T) {
	const secret = "app-test-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio-to-text" || r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = f.Close()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"远端转写结果"}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	svc := adcRuntimeServices{sys: &System{dataDir: dir}}
	_, err := svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind: adc.ServicePools,
		TranscribePool: []adc.TranscribePoolEntry{{
			ID: "asr-dify", Name: "远端语音", Endpoint: server.URL + "/v1/audio-to-text",
			APIKey: secret, Priority: 1, Enabled: true,
		}},
		Reason: "配置远端语音服务",
	})
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.View(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.TranscribePool[0].Credential != "已配置密钥（不显示）" || strings.Contains(mustJSON(view), secret) {
		t.Fatalf("语音端点凭据视图错误或泄露密钥：%+v", view.TranscribePool[0])
	}
	probe, err := svc.Test(context.Background(), adc.ServiceTestRequest{
		Kind: adc.ServiceTranscribe, ID: "asr-dify",
	})
	if err != nil || !probe.Ok || strings.Contains(probe.Detail, secret) {
		t.Fatalf("远端语音探针应成功且不回显密钥：%+v err=%v", probe, err)
	}
	// 再次保存仅改优先级，不重填密钥：已保存的 Bearer 凭据必须保留。
	_, err = svc.Save(context.Background(), adc.ServiceSaveRequest{
		Kind: adc.ServicePools,
		TranscribePool: []adc.TranscribePoolEntry{{
			ID: "asr-dify", Name: "远端语音", Endpoint: server.URL + "/v1/audio-to-text",
			Priority: 5, Enabled: true,
		}},
		Reason: "调整优先级",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServiceConfig(dir)
	if err != nil || len(cfg.TranscribePool) != 1 || cfg.TranscribePool[0].APIKey != secret {
		t.Fatalf("省略密钥保存后凭据丢失：%+v err=%v", cfg.TranscribePool, err)
	}
	text, ms, err := probeTranscribeAudio(context.Background(), server.URL+"/v1/audio-to-text", transcribePoolSecret(cfg.TranscribePool[0]), 10)
	if err != nil || text != "远端转写结果" || ms < 0 {
		t.Fatalf("真实转写调用失败：%q err=%v", text, err)
	}
}
