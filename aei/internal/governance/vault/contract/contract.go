// Package contract 定义 **C20 凭据库**（Vault）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。安全强制项之一。
//
//   - 职责：集中存放账号密钥与外部系统凭据，配置与代码中只引用 `vault://…`，禁止明文
//   - 接口：Resolve(ref) / Store(ref, secret) / Rotate(ref) -> version / Revoke(ref)；
//     均为同步；轮换发出 credential.rotated 事件
//   - 错误码：VLT-401-001 调用方未通过身份认证／VLT-403-002 组件无权访问该路径／
//     VLT-404-003 ref 不存在／VLT-503-004 后端 KMS / OpenBao 不可用
//   - 超时：解析 500ms 重试 2 次；Store/Revoke 不重试（需幂等键）；
//     **轮换不可自动重试**——须人工确认后重发
//   - 降级：后端不可用时解析失败并**阻断依赖它的操作**，绝不降级为明文、空凭据或默认值；
//     已租用的凭据在 TTL 内继续可用；TTL 过期后由解析**自动续租**；解析失败计入 C21 审计
//   - 指标：aei_vault_resolve_total / aei_vault_resolve_denied_total /
//     aei_vault_rotate_total / aei_vault_lease_active / aei_vault_lease_renew_total；
//     **任何指标不得携带凭据标识明文**
//   - 版本：契约 v1；`vault://` 引用格式冻结；信封加密格式（数据密钥 + AES-256-GCM）
//     变更须提供迁移路径
package contract

import (
	"context"
	"encoding/json"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C20"

// Domain 错误码域。
const Domain = "VLT"

// 契约卡定义的错误码。
var (
	// ErrUnauthenticated 调用方未通过身份认证。
	ErrUnauthenticated = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 1), "调用方未通过身份认证")
	// ErrDenied 组件无权访问该路径。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "组件无权访问该路径")
	// ErrNotFound ref 不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "ref 不存在")
	// ErrBackendUnavailable 后端 KMS / OpenBao 不可用。
	ErrBackendUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 4), "后端 KMS / OpenBao 不可用")
	// ErrUnauthorized 凭据读取未获主体授权。
	//
	// 凭据读取是 C26 四类必检操作之一（read + `vault://` 前缀）：deny 基线
	// 匹配所有人，只有显式授权（管理员级，或限定了 `vault://` 前缀的显式
	// 策略，如运行时组件的 `credential_runtime` 角色）才放行。判定不可用
	// （未装配 / 判定器故障）同样报它——fail-closed，「判不了」永远不能
	// 翻译成「没人拦就是可以读」。与 `VLT-403-002`（组件无权访问该路径）
	// 分开：那一条判的是**组件**对**路径**的授权（前缀 ACL），这一条判的
	// 是**主体**的读取资格——两个维度缺一不可，谁也替不了谁
	ErrUnauthorized = errors.New(errors.NewCode(Domain, errors.Forbidden, 5),
		"凭据读取未获主体授权（C26）")
	// ErrIdemConflict 同一幂等键携带不同内容。
	//
	// 幂等键的意义是「同一个动作只发生一次」：同键同内容重放返回原版本；
	// 同键**换内容**说明调用方把两个不同的写操作挂在了同一个键上——
	// 静默返回旧版本会让调用方以为新内容已生效（实际库里还是旧的），
	// 静默执行新写入又会让「一次」变成「两次」。只能报错交回调用方。
	ErrIdemConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 6),
		"同一幂等键携带不同内容")
)

// RefPrefix 是凭据引用的固定前缀，格式冻结。
const RefPrefix = "vault://"

// StoreRequest 写入凭据。
type StoreRequest struct {
	Ref            string            `json:"ref"`
	Value          []byte            `json:"value"`
	TTL            time.Duration     `json:"ttl,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	IdempotencyKey string            `json:"idempotency_key"`
}

// RotateRequest 轮换凭据。
type RotateRequest struct {
	Ref            string         `json:"ref"`
	Strategy       RotateStrategy `json:"strategy"`
	GracePeriod    time.Duration  `json:"grace_period,omitempty"`
	IdempotencyKey string         `json:"idempotency_key"`
}

// RotateStrategy 轮换策略。
type RotateStrategy string

const (
	RotateImmediate RotateStrategy = "immediate"
	RotateGraceful  RotateStrategy = "graceful"
)

// ResolveRequest 解析凭据。
type ResolveRequest struct {
	Ref     string `json:"ref"`
	Caller  string `json:"caller"`  // 调用方组件编号，用于**路径前缀 ACL**（哪类组件碰哪类凭据）
	Subject string `json:"subject"` // 判定主体：**谁在要这把凭据**。
	// TenantID 租户：授权判定（C26）与审计（C21）都以租户为隔离维度。
	//
	// 运行时组件读**部署资产**（模型 API key、外部系统连接凭据）时，
	// Subject 就是那个组件编号、租户取平台租户——凭据明文只进传输与签名
	// 计算、人从头到尾不接触，这是 6.5.4 的原意；「代某个用户读他名下的
	// 凭据」目前不存在这样的资产形态，出现那天再谈用户主体
	TenantID string `json:"tenant_id,omitempty"`
}

// Handle 是凭据的内存句柄。
//
// 契约要求：**明文值永不出现在任何返回值、日志或序列化结果中**。
// 因此 Handle 的 MarshalJSON 只输出元数据，明文只能经 Reveal 显式取出，
// 且 Reveal 的调用点必须被 C21 审计记录。
type Handle struct {
	ref         string
	value       []byte
	Version     string    `json:"version"`
	LeasedUntil time.Time `json:"leased_until"`
}

// NewHandle 构造句柄。
func NewHandle(ref string, value []byte, version string, leasedUntil time.Time) Handle {
	return Handle{ref: ref, value: value, Version: version, LeasedUntil: leasedUntil}
}

// Ref 返回引用（不含明文）。
func (h Handle) Ref() string { return h.ref }

// Reveal 取明文。调用方必须把该调用计入 C21 审计。
func (h Handle) Reveal() []byte { return h.value }

// MarshalJSON 只输出元数据——保证明文不被任何序列化路径带出。
func (h Handle) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Ref         string `json:"ref"`
		Version     string `json:"version"`
		LeasedUntil string `json:"leased_until"`
		Secret      string `json:"secret"`
	}{
		Ref:         h.ref,
		Version:     h.Version,
		LeasedUntil: h.LeasedUntil.UTC().Format(time.RFC3339),
		Secret:      "[protected]",
	})
}

// String 同样只输出元数据。
func (h Handle) String() string { return "vault.Handle{ref:" + h.ref + ", version:" + h.Version + "}" }

// Vault 是 C20 的对外契约。
type Vault interface {
	Resolve(ctx context.Context, req ResolveRequest) (Handle, error)
	Store(ctx context.Context, req StoreRequest) (string, error)
	Rotate(ctx context.Context, req RotateRequest) (string, error)
	Revoke(ctx context.Context, ref string, idempotencyKey string) error
	Health() health.Report
}

// StoredCredential 落库的凭据条目：**只有密文与封装件**——明文值与
// 数据密钥明文永不出现在任何序列化结果里（Handle 的契约语义同样适用
// 于持久化形态）。Prev 是 graceful 轮换宽限期内的旧版本（可为 nil）。
type StoredCredential struct {
	Ref        string            `json:"ref"`
	WrappedDK  []byte            `json:"wrapped_dk"` // 数据密钥密文（经主密钥封装）
	NonceDK    []byte            `json:"nonce_dk"`
	Ciphertext []byte            `json:"ciphertext"`
	NonceVal   []byte            `json:"nonce_val"`
	Version    string            `json:"version"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	LeaseUntil time.Time         `json:"lease_until"`
	// LeaseTTL 租约窗口：到期后自动续租按它重开窗口，
	// 不落库的话续租只能回默认值——调用方自定义的长租约会在第一次续租
	// 被悄悄缩到 15 分钟。零值表示及更早的行，续租回默认窗口。
	LeaseTTL time.Duration     `json:"lease_ttl,omitempty"`
	Revoked  bool              `json:"revoked"`
	Prev     *StoredCredential `json:"prev,omitempty"`
}

// IdempotencyEntry 幂等台账条目：幂等键必须绑定「写到哪、写了什么」
// Sum 是写入
// 内容的 SHA-256 十六进制——它是指纹不是内容，落库不违反「明文永不
// 落库」；丢了它同键重放就判不出「换内容」。
type IdempotencyEntry struct {
	Version string `json:"version"`
	Ref     string `json:"ref"`
	Sum     string `json:"sum"`
}

// Store 凭据台账持久化端口。
//
// 凭据与幂等台账此前只存进程内：serve 重启后 Store 过的凭据全部消失
// ——配好的模型 API key、外部系统连接凭据在跨进程口径下从未成立。
// 注入后写路径**先库后内存**（库写不进去即失败——凭据写入是管理动作，
// 不套 WAL 降级）；启动时 Load 重建凭据与幂等台账。
//
// 主密钥不在本端口：凭据的可解封性 = 密文 + 主密钥两半，密文落库而
// 主密钥每次启动随机生成，重启后照样全部解不开——主密钥持久化由装配
// 层负责（显式密钥 / 单机密钥文件，规模化形态迁 OpenBao / 云 KMS），
// 信封格式冻结（契约 v1）。
type Store interface {
	// UpsertCredential 覆盖写一条凭据（Store / Rotate / Revoke 共用：
	// 整条含 Prev 覆盖，同 ref 冲突只更新业务列）。
	UpsertCredential(ctx context.Context, c StoredCredential) error
	// SaveIdempotency 记幂等台账（同键覆盖）。
	SaveIdempotency(ctx context.Context, key string, e IdempotencyEntry) error
	// LoadCredentials 全量读出凭据（按写入序）。
	LoadCredentials(ctx context.Context) ([]StoredCredential, error)
	// LoadIdempotency 全量读出幂等台账。
	LoadIdempotency(ctx context.Context) (map[string]IdempotencyEntry, error)
}

// Authorizer 凭据读取授权。
//
// 直接复用 C26 的请求 / 判定类型（与旧C31 受派人资质、旧C30—旧C33 派发授权
// 同一手法）：凭据读取是必检操作，不是本组件自定的概念。另立一套
// 「读取白名单」会让同一个主体在两处有两条授权口径。**不可为 nil 而放行**：
// 未装配时 `Resolve` 报 `VLT-403-005`（fail-closed）。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// 契约卡声明的阈值。
const (
	TimeoutResolve = 500 * time.Millisecond
	TimeoutStore   = 2 * time.Second
	DefaultLease   = 15 * time.Minute
)

// 指标名（均不得携带凭据标识明文）。
const (
	MetricResolveTotal  = "aei_vault_resolve_total"
	MetricResolveDenied = "aei_vault_resolve_denied_total"
	MetricRotateTotal   = "aei_vault_rotate_total"
	MetricLeaseActive   = "aei_vault_lease_active"
	// MetricLeaseRenewTotal 到期自动续租次数。
	// 与 resolve_total 的差值就是「靠续租活下来的解析」的规模——
	// 持续增长说明租约窗口对负载偏短。
	MetricLeaseRenewTotal = "aei_vault_lease_renew_total"
)
