// Package contract 定义 **C26 身份与访问服务**（Identity & Access Service）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。对应 6.7.1（认证）与 6.7.2（授权）。
//
//   - 职责：认证（OIDC / SAML 2.0 / LDAP / 本地账号）、授权（RBAC + ABAC）、
//     API 密钥与短期令牌、会话与令牌轮换
//   - 接口：Authenticate / Authorize / IssueAPIKey / Revoke / Refresh（同步调用）
//   - 错误码：IAM-401-001 凭证无效或已过期／IAM-403-002 未授权（含 RBAC 与 ABAC 两类）／
//     IAM-409-003 主体已停用／IAM-429-004 认证或密钥签发频率超限
//   - 超时：认证 3s（外部 IdP 可能较慢），超时按失败处理，重试 1 次；
//     授权判定为本地策略计算，阈值 10ms，不重试
//   - 降级：IdP 不可用→已有会话在 TTL 内继续有效，新认证失败并给出明确提示；
//     授权判定不可降级，判定失败即拒绝
//   - 健康与指标：aei_iam_auth_total / aei_iam_auth_failed_total / aei_iam_deny_total /
//     aei_iam_session_active / aei_iam_authorize_latency_ms
//   - 版本：契约 v1；**四类必检操作**（通道派发、凭据读取、配置变更、数据导出）
//     在策略中硬编码为必须过检项，变更属破坏性变更
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C26"

// Domain 错误码域。
const Domain = "IAM"

// 契约卡定义的错误码。
var (
	// ErrBadCredential 凭证无效或已过期。
	ErrBadCredential = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 1), "凭证无效或已过期")
	// ErrDenied 未授权（RBAC 与 ABAC 两类）。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "未授权")
	// ErrDisabled 主体已停用。
	ErrDisabled = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "主体已停用")
	// ErrThrottled 认证或密钥签发频率超限。
	ErrThrottled = errors.New(errors.NewCode(Domain, errors.TooManyRequests, 4), "认证或密钥签发频率超限")
	// ErrAccountExists 本地账号已存在（工程补充，C33 原子注册使用）。
	//
	// 与 CreateAccount 的覆盖语义分开：RegisterAccount 只用于「不存在才创建」，
	// 并发注册同一账号时必须有一个得到冲突，绝不能让后一次覆盖前一次口令。
	ErrAccountExists = errors.New(errors.NewCode(Domain, errors.Conflict, 5), "本地账号已存在").AsRetryable(false)
	// ErrExternalIdentity 外部身份被拒。
	//
	// 涵盖 OIDC ID Token 的验签失败、issuer / audience / 有效期不符、
	// 主体没有映射、映射指向的本地账号不存在或已停用。统一回 401 而不细分：
	// 登录端不向外部分析者泄露「哪一步能过」；明细进 WithDetail 供排障。
	// **配置缺失（OIDC 未启用）同码**：配了才启用是部署事实，没配不构成错误类别，
	// 但必须拒绝——绝不能降级成「当作本地账号试一遍」。
	ErrExternalIdentity = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 6), "外部身份被拒（验证未通过、未映射或未启用）").AsRetryable(false)
	// ErrIdPUnavailable 外部身份提供方不可用。
	//
	// 对应契约降级第 1 条的另一半：IdP 联不上（discovery / JWKS 拉取失败且无
	// 可用缓存）时，**新**认证失败并给出明确提示；已有会话在 TTL 内继续有效。
	// 与 ErrExternalIdentity 分开：一个是「IdP 说不行」，一个是「IdP 说不上话」
	// ——重试对前者毫无意义，对后者是唯一合理动作。
	ErrIdPUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 7), "外部身份提供方不可用，新认证失败；已有会话在有效期内继续可用").AsRetryable(true)
)

// CredentialType 认证方式枚举。
//
// `apikey` 是给**系统对系统**调用用的：开放接口网关（C16）收的就是一把
// API 密钥，而密钥的签发与校验必须落在同一个组件里——否则「签发」与
// 「认账」各持一份账本，吊销之后还认的那一边就成了后门。
type CredentialType string

const (
	CredOIDC   CredentialType = "oidc"
	CredSAML   CredentialType = "saml"
	CredLDAP   CredentialType = "ldap"
	CredLocal  CredentialType = "local"
	CredAPIKey CredentialType = "apikey"
)

// Credential 认证凭据。
//
// `oidc` 的 Payload 键冻结为 `id_token`：第一版 OIDC 是**ID Token
// 提交形态**——调用方（站点登录 / CLI）从自己的 IdP 会话拿到 ID Token 后
// 原样提交，本组件负责验签与映射；授权码重定向流不在这一版（要回调路由
// 与前端改造，另版立题）。验签口径、issuer / audience 判据、`sub` → 本地
// 账号的**预配映射**（不自动建号）见 `impl/oidc`。
type Credential struct {
	Type    CredentialType    `json:"type"`
	Payload map[string]string `json:"payload"`
}

// Session 会话。
type Session struct {
	Subject   string    `json:"subject"`
	TenantID  string    `json:"tenant_id"`
	Roles     []string  `json:"roles"`
	ExpiresAt time.Time `json:"expires_at"`
	Token     string    `json:"token"`
}

// Action 授权动作枚举。
type Action string

const (
	ActionCreate    Action = "create"
	ActionRead      Action = "read"
	ActionWrite     Action = "write"
	ActionExecute   Action = "execute"
	ActionExport    Action = "export"
	ActionConfigure Action = "configure"
)

// MustCheckAction 是契约硬编码的四类必检操作：
// 通道派发、凭据读取、配置变更、数据导出——在策略中不可被绕过。
var MustCheckAction = []Action{ActionExecute, ActionRead, ActionConfigure, ActionExport}

// AuthorizeRequest 授权请求。
type AuthorizeRequest struct {
	Subject  string   `json:"subject"`
	Action   Action   `json:"action"`
	Resource string   `json:"resource"`
	Ctx      AuthzCtx `json:"ctx"`
}

// AuthzCtx 授权上下文（ABAC 属性来源）。
type AuthzCtx struct {
	TenantID  string `json:"tenant_id"`
	AgentID   string `json:"agent_id,omitempty"`
	Channel   string `json:"channel,omitempty"` // document | human | device | software
	DataScope string `json:"data_scope,omitempty"`
}

// Scope 定义 API 密钥的作用域。
type Scope string

const (
	ScopeInvoke   Scope = "invoke"
	ScopeRead     Scope = "read"
	ScopeWrite    Scope = "write"
	ScopeAdmin    Scope = "admin"
	ScopeDispatch Scope = "dispatch"
)

// APIKeyRequest 签发 API 密钥请求。
type APIKeyRequest struct {
	Subject string        `json:"subject"`
	Scopes  []Scope       `json:"scopes"`
	TTL     time.Duration `json:"ttl,omitempty"`
}

// APIKey 签发结果。Secret 仅此一次返回，之后不可再取回。
type APIKey struct {
	KeyID     string    `json:"key_id"`
	Secret    string    `json:"secret"`
	Scopes    []Scope   `json:"scopes"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Decision 授权判定结果。
type Decision struct {
	Allowed  bool   `json:"allowed"`
	Reason   string `json:"reason,omitempty"`
	PolicyID string `json:"policy_id"`
}

// Service 是 C26 的对外契约。
type Service interface {
	Authenticate(ctx context.Context, c Credential) (Session, error)
	// ValidateSession 只校验并读取既有会话，不轮换令牌。
	// 用户站点等入口不得另存一份会话来绕过它。
	ValidateSession(ctx context.Context, token string) (Session, error)
	// RegisterAccount 原子地「不存在才创建」，与 CreateAccount 的覆盖语义不同。
	RegisterAccount(ctx context.Context, username, password, tenantID string, roles []string) error
	Authorize(ctx context.Context, req AuthorizeRequest) (Decision, error)
	IssueAPIKey(ctx context.Context, req APIKeyRequest) (APIKey, error)
	Revoke(ctx context.Context, tokenOrKey string) error
	Refresh(ctx context.Context, token string) (Session, error)
	Health() health.Report
}

// 契约卡声明的阈值。
const (
	TimeoutAuthenticate = 3 * time.Second
	TimeoutAuthorize    = 10 * time.Millisecond
	DefaultSessionTTL   = 8 * time.Hour
	DefaultTokenTTL     = 15 * time.Minute
)

// 指标名。
const (
	MetricAuthTotal       = "aei_iam_auth_total"
	MetricAuthFailedTotal = "aei_iam_auth_failed_total"
	MetricDenyTotal       = "aei_iam_deny_total"
	MetricSessionActive   = "aei_iam_session_active"
	MetricAuthorizeLatMS  = "aei_iam_authorize_latency_ms"
)
