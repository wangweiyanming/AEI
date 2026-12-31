package contract

import (
	"context"
	"strings"
)

// 运行期外部服务的两类配置：大模型与语音转写。
//
// Lite 归一化后，管理员配置统一落在 `<data_dir>/config/services.json`
// 的 llm_pool / transcribe_pool，保存即热重载，不再有第二份需要重启的
// 模型接入配置。`config/models.json` 只作为 C01 网关的构造期兜底保留。
const (
	ServiceLLM        ServiceKind = "llm"
	ServiceTranscribe ServiceKind = "transcribe"
	// ServicePools 原子保存「大模型池 + 语音池」，支持多端点与优先级故障转移。
	ServicePools ServiceKind = "pools"
)

type ServiceKind string

// LLMServiceInput 大模型服务的配置表单。APIKey 留空表示沿用当前已保存的密钥
// （或 provider 指定的环境变量），绝不把密钥回显到界面。
type LLMServiceInput struct {
	Endpoint       string `json:"endpoint"`
	APIKey         string `json:"api_key,omitempty"`
	Model          string `json:"model"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// TranscribeServiceInput 语音转写服务的配置表单。
// Endpoint 可以是完整的 /transcribe 地址，也可以是服务基地址（自动补 /transcribe）。
type TranscribeServiceInput struct {
	Endpoint       string `json:"endpoint"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// LLMServiceView 大模型服务的当前值（密钥只给来源，不给明文）。
type LLMServiceView struct {
	Endpoint       string `json:"endpoint"`
	Model          string `json:"model"`
	ProviderID     string `json:"provider_id"`
	Credential     string `json:"credential"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type TranscribeServiceView struct {
	Endpoint       string `json:"endpoint"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// LLMPoolEntry 大模型池中的一条端点配置（APIKey 只进不出）。
type LLMPoolEntry struct {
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

// LLMPoolView 大模型池展示项：附带实时探测状态，绝不回显密钥。
type LLMPoolView struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Endpoint       string `json:"endpoint"`
	Model          string `json:"model"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	Credential     string `json:"credential"`
	Priority       int    `json:"priority"`
	Enabled        bool   `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	Status         string `json:"status,omitempty"`
	Detail         string `json:"detail,omitempty"`
	CheckedAt      string `json:"checked_at,omitempty"`
	LatencyMS      int64  `json:"latency_ms,omitempty"`
}

// TranscribePoolEntry 语音转写池中的一条端点配置。
// APIKey 留空表示沿用同 ID 已保存的密钥；支持 Dify 等需要 Bearer 鉴权的
// /v1/audio-to-text 端点，也与本地无鉴权 /transcribe 服务兼容。
type TranscribePoolEntry struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Endpoint       string `json:"endpoint"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	APIKey         string `json:"api_key,omitempty"`
	Priority       int    `json:"priority"`
	Enabled        bool   `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// TranscribePoolView 语音池展示项：附带实时探测状态，绝不回显密钥。
type TranscribePoolView struct {
	ID             string `json:"id"`
	Name           string `json:"name,omitempty"`
	Endpoint       string `json:"endpoint"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	Credential     string `json:"credential"`
	Priority       int    `json:"priority"`
	Enabled        bool   `json:"enabled"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	Status         string `json:"status,omitempty"`
	Detail         string `json:"detail,omitempty"`
	CheckedAt      string `json:"checked_at,omitempty"`
	LatencyMS      int64  `json:"latency_ms,omitempty"`
}

type ServicesView struct {
	LLM            LLMServiceView        `json:"llm"`
	Transcribe     TranscribeServiceView `json:"transcribe"`
	LLMPool        []LLMPoolView         `json:"llm_pool"`
	TranscribePool []TranscribePoolView  `json:"transcribe_pool"`
}

// ServiceTestRequest 连通性探针：按表单里的参数真连一次，不写盘。
// 表单留空的参数（例如 APIKey）由服务端从当前生效配置补齐；ID 非空时探测池内对应端点。
type ServiceTestRequest struct {
	AuthRequest
	Kind       ServiceKind             `json:"kind"`
	ID         string                  `json:"id,omitempty"`
	LLM        *LLMServiceInput        `json:"llm,omitempty"`
	Transcribe *TranscribeServiceInput `json:"transcribe,omitempty"`
}

func (r ServiceTestRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	return r.validateTarget()
}

// ServiceSaveRequest 写盘并热重载。Reason 必填，与模型接入同一留痕规矩。
type ServiceSaveRequest struct {
	AuthRequest
	Kind           ServiceKind             `json:"kind"`
	ID             string                  `json:"id,omitempty"`
	LLM            *LLMServiceInput        `json:"llm,omitempty"`
	Transcribe     *TranscribeServiceInput `json:"transcribe,omitempty"`
	LLMPool        []LLMPoolEntry          `json:"llm_pool,omitempty"`
	TranscribePool []TranscribePoolEntry   `json:"transcribe_pool,omitempty"`
	Reason         string                  `json:"reason"`
}

func (r ServiceSaveRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason")
	}
	return r.validateTarget()
}

func (r ServiceTestRequest) validateTarget() error {
	switch r.Kind {
	case ServiceLLM:
		if r.ID != "" {
			return nil // 探测池内已保存端点，参数由服务端补齐
		}
		if r.LLM == nil {
			return ErrBadRequest.Clone().WithDetail("field", "llm")
		}
		if strings.TrimSpace(r.LLM.Endpoint) == "" && strings.TrimSpace(r.LLM.Model) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "llm.endpoint")
		}
	case ServiceTranscribe:
		if r.ID != "" {
			return nil
		}
		if r.Transcribe == nil || strings.TrimSpace(r.Transcribe.Endpoint) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "transcribe.endpoint")
		}
	case ServicePools:
		return nil
	default:
		return ErrBadRequest.Clone().WithDetail("field", "kind")
	}
	return nil
}

func (r ServiceSaveRequest) validateTarget() error {
	switch r.Kind {
	case ServiceLLM:
		if r.LLM == nil {
			return ErrBadRequest.Clone().WithDetail("field", "llm")
		}
		if strings.TrimSpace(r.LLM.Endpoint) == "" || strings.TrimSpace(r.LLM.Model) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "llm.endpoint")
		}
	case ServiceTranscribe:
		if r.Transcribe == nil || strings.TrimSpace(r.Transcribe.Endpoint) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "transcribe.endpoint")
		}
	case ServicePools:
		if len(r.LLMPool) == 0 && len(r.TranscribePool) == 0 {
			return ErrBadRequest.Clone().WithDetail("field", "llm_pool")
		}
		for _, e := range r.LLMPool {
			if strings.TrimSpace(e.Endpoint) == "" || strings.TrimSpace(e.Model) == "" {
				return ErrBadRequest.Clone().WithDetail("field", "llm_pool.endpoint")
			}
		}
		for _, e := range r.TranscribePool {
			if strings.TrimSpace(e.Endpoint) == "" {
				return ErrBadRequest.Clone().WithDetail("field", "transcribe_pool.endpoint")
			}
		}
	default:
		return ErrBadRequest.Clone().WithDetail("field", "kind")
	}
	return nil
}

// ServiceTestResult 探针结论。Detail 只给人读，绝不回显任何密钥。
type ServiceTestResult struct {
	Kind      ServiceKind `json:"kind"`
	Ok        bool        `json:"ok"`
	Detail    string      `json:"detail"`
	LatencyMS int64       `json:"latency_ms"`
}

// ServiceSaveResult 保存结论。RestartRequired 恒为 false：两类配置都写盘即热重载。
type ServiceSaveResult struct {
	Kind            ServiceKind `json:"kind"`
	Ok              bool        `json:"ok"`
	Detail          string      `json:"detail"`
	RestartRequired bool        `json:"restart_required"`
}

// RuntimeServices 运行期外部服务配置的写口与探针，由 boot 装配。
// 管理台只守会话、管理员门槛、动作级授权与留痕，不碰配置文件与网络实现。
type RuntimeServices interface {
	View(ctx context.Context) (ServicesView, error)
	Test(ctx context.Context, req ServiceTestRequest) (ServiceTestResult, error)
	Save(ctx context.Context, req ServiceSaveRequest) (ServiceSaveResult, error)
}
