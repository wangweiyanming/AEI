// Package contract 定义 **C32 管理控制台**（Admin Console）的接口契约。
//
// 契约来源：设计文档 5.19（C32 契约卡）+ 6.15.1（控制台能力）+
// 6.15.3（与 C15 / C33 的边界）+ 6.15.4（认证、授权、越权与审计）。
//
//   - 职责：面向系统管理员的后台站点——实时运行态势、全量管理动作、
//     系统全部配置项的可视化变更、审计与决策链检索
//   - 对外接口：Metrics / Act / SetConfig / SearchAudit；工程补充 Confirm 与 Health
//   - 错误码：ADC-401-007 缺会话令牌或凭据无效（未登录）；ADC-403-001 非管理员或未授权；
//     ADC-422-002 配置值越界或未通过校验；
//     ADC-409-003 配置项被安全强制锁定（只可开不可关）；ADC-404-004 目标不存在；
//     ADC-503-005 指标源不可用
//   - 超时：页面与查询 5s；配置写入 15s；批量动作 300s（异步）。
//     管理动作不自动重试——须由人重新发起；写操作一律携带幂等键
//   - 降级：指标源不可用展示「数据暂不可用」，绝不展示假数据或旧值冒充实时；
//     配置写入失败一律回滚到旧值；安全强制项在界面上锁定为不可关闭；
//     高危动作须 confirm_token 二次确认并留痕
//
// # 五条边界，决定了本组件的全部形状
//
// 一、**C32 不复制任何本体**。指标实时问 6.8 指标源（不在本站缓存成第二份
// 时序）、配置本体在旧C38、审计本体在 C21、租户与成员本体在 C27、Agent 本体在
// C31。自有 Store 只有两样别处没有的事实：幂等记录与高危动作的确认令牌。
//
// 二、**站点不做自己的鉴权逻辑**。主体与租户只从 C26.ValidateSession
// 取；管理员角色门槛（admin / tenant_admin）与每个动作的授权都问 C26；
// 判定失败即拒绝，绝不 fail-open。请求里没有可自报身份的字段。
//
// 三、**指标绝不造假**。指标源返回错误即 ADC-503-005，由界面展示
// 「数据暂不可用」；绝不展示编造的数字，也不拿上一时刻的旧值冒充实时值。
// 指标口径与 6.8 完全一致，本站只做窗口与粒度的校验与透传。
//
// 四、**配置只有一条写入通道**。SetConfig 与 CLI / API 走同一条旧C38 通道，
// 结果与留痕完全一致；不存在「只有站点能改」的配置项。安全强制项锁定表在本
// 组件冻结（SafetyLockedPaths）：锁定项只可开不可关，关闭一律 ADC-409-003。
//
// 五、**高危动作双重确认**。Confirm 入口签发单次令牌（绑动作 + 目标 + 参数
// 指纹 + 主体，五分钟有效），Act 消费令牌后才执行；令牌本体不落盘，自有
// Store 只存散列。全部管理动作进 C21（ActionAdminConsole），靠
// Details["op"] 区分入口；Metrics / SearchAudit 是只读视图，不写审计，
// 只打 aei_admin_view_latency_ms——否则每一次翻页都会淹掉真正要取证的动作。
package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C32"

// Domain 错误码域。
const Domain = "ADC"

// 契约卡声明的阈值与指标。
const (
	TimeoutQuery  = 5 * time.Second
	TimeoutConfig = 15 * time.Second
	TimeoutBatch  = 300 * time.Second

	MetricActionTotal       = "aei_admin_action_total"
	MetricConfigChangeTotal = "aei_admin_config_change_total"
	MetricDeniedTotal       = "aei_admin_denied_total"
	MetricViewLatencyMS     = "aei_admin_view_latency_ms"

	DefaultListLimit       = 50
	MaxListLimit           = 200
	MaxIdempotencyKeyBytes = 256
	MaxConfigPathLen       = 256
	MaxConfigValueBytes    = 8192
	MaxReasonLen           = 500

	// MaxParamEdits 一次批量发布的叶子改动上限。
	//
	// 参数目录一共八项，给到 64 是留给「把整页改一遍再发布」的余量；
	// 同时挡住「拿参数页当配置导入通道」的用法——一次发布是一个版本号，
	// 几百条叶子挤进一个版本之后，回滚就成了全有或全无。
	MaxParamEdits = 64

	// ConfirmTokenTTL 高危动作确认令牌的有效期。
	// 二次确认是「人刚刚看过后果」的证据，拖得越久证据越弱。
	ConfirmTokenTTL = 5 * time.Minute
)

// 契约卡定义的错误码（五枚）。
var (
	// ErrDenied 非管理员角色或缺少该动作授权；判定失败即拒绝，绝不 fail-open。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 1), "非管理员角色或缺少该动作授权").AsRetryable(false)
	// ErrConfigInvalid 配置值越界或未通过校验（含 旧C38 的 dry-run 未通过）。
	ErrConfigInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "配置值越界或未通过校验").AsRetryable(false)
	// ErrSafetyLocked 配置项被安全强制锁定：可见、可查看、只可开不可关。
	ErrSafetyLocked = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "配置项被安全强制锁定（只可开不可关）").AsRetryable(false)
	// ErrTargetNotFound 管理动作的目标不存在。
	ErrTargetNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 4), "目标不存在").AsRetryable(false)
	// ErrMetricsUnavailable 指标源不可用。绝不展示假数据或旧值冒充实时。
	ErrMetricsUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 5), "指标源不可用，数据暂不可用").AsRetryable(true)
)

// 工程补充错误码（六枚）。
//
// 注意与契约码的分工：005 专指指标源不可用；010 专指必需端口未装配；
// 011 是其他下游依赖故障。三者不可混用——混了就不知道是该修指标源、
// 补装配，还是去叫醒某个下游组件。
var (
	// ErrBadRequest 请求形状或参数非法。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 6), "请求非法").AsRetryable(false)
	// ErrBadCredential 凭据无效或会话过期。
	// 缺失 session_token **也走本码**：管理台只有「未登录」一个出口，
	// 前端拿到 401 一律回登录页，不需要区分「没带」与「已失效」。只在
	// C33 细分（缺失另立 `USP-401-012`），本域码面保持冻结——改一枚码要连带
	// 改管理台前端与全部契约判据，而实测清单未报此处缺陷。
	ErrBadCredential = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 7), "凭据无效或会话过期").AsRetryable(false)
	// ErrIdempotencyConflict 同一主体把同一幂等键用于不同内容。
	ErrIdempotencyConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 8), "幂等键已用于不同内容").AsRetryable(false)
	// ErrConfirmInvalid 确认令牌无效、已过期、已使用或与动作/目标/参数不匹配。
	ErrConfirmInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 9), "确认令牌无效或不匹配").AsRetryable(false)
	// ErrPortUnavailable 必需端口未装配，Details["port"] 必须点名。
	ErrPortUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 10), "必需端口未装配").AsRetryable(true)
	// ErrDependencyUnavailable 其他必需依赖不可用。
	ErrDependencyUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 11), "依赖服务不可用").AsRetryable(true)
	// ErrConflictingState 操作与现有状态冲突（如删除仍被模型引用的厂商）。
	//
	// 与 ErrConfigInvalid 的分工：那个是「内容本身不合法」（写给文件的这一份
	// 过不了校验），这个是「内容合法，但与现状撞了」——拒绝的类目是语义的
	// 一部分，混报会让操作者去改一个根本没有写错的东西。
	ErrConflictingState = errors.New(errors.NewCode(Domain, errors.Conflict, 12), "操作与现有状态冲突").AsRetryable(false)
)

// ---- 冻结枚举 ----

// Window 态势窗口（四值，冻结）。
type Window string

const (
	Window5m  Window = "5m"
	Window1h  Window = "1h"
	Window24h Window = "24h"
	Window7d  Window = "7d"
)

// Valid 是否为合法窗口。
func (w Window) Valid() bool {
	switch w {
	case Window5m, Window1h, Window24h, Window7d:
		return true
	}
	return false
}

// Granularity 采样粒度（四值，冻结）。
// raw 表示不按窗口再聚合，直接回带指标源当前值——单机形态下的诚实口径：
// 指标源没有时间序列时，不编造一条看似平滑的曲线。
type Granularity string

const (
	GranularityRaw        Granularity = "raw"
	GranularityPerMinute  Granularity = "1m"
	GranularityPer5Minute Granularity = "5m"
	GranularityPerHour    Granularity = "1h"
)

// Valid 是否为合法粒度。
func (g Granularity) Valid() bool {
	switch g {
	case GranularityRaw, GranularityPerMinute, GranularityPer5Minute, GranularityPerHour:
		return true
	}
	return false
}

// AdminAction 管理动作目录（九值，冻结）。
//
// 每个动作的必填参数见 RequiredParams；高危子集见 HighRisk。
// 新增动作是契约变更：动作级授权、审计与界面入口都以此为唯一目录。
type AdminAction string

const (
	ActionTenantCreate   AdminAction = "tenant.create"
	ActionTenantDelete   AdminAction = "tenant.delete"
	ActionMemberAdd      AdminAction = "member.add"
	ActionMemberRole     AdminAction = "member.grant_role"
	ActionAgentRetire    AdminAction = "agent.retire"
	ActionAgentTransit   AdminAction = "agent.transit"
	ActionImportExecute  AdminAction = "import.execute"
	ActionImportRollback AdminAction = "import.rollback"
	ActionConfigRollback AdminAction = "config.rollback"
)

// Valid 是否为目录内的动作。
func (a AdminAction) Valid() bool {
	switch a {
	case ActionTenantCreate, ActionTenantDelete, ActionMemberAdd, ActionMemberRole,
		ActionAgentRetire, ActionAgentTransit,
		ActionImportExecute, ActionImportRollback, ActionConfigRollback:
		return true
	}
	return false
}

// HighRisk 是否高危动作（须 confirm_token 二次确认）。
//
// 判据：动作不可逆或影响面超出一个对象——删除租户、退役 Agent、
// 回滚导入、回滚配置。查询与新增不算高危。
func (a AdminAction) HighRisk() bool {
	switch a {
	case ActionTenantDelete, ActionAgentRetire, ActionImportRollback, ActionConfigRollback:
		return true
	}
	return false
}

// RequiredParams 每个动作的必填参数键（冻结）。
// 校验发生在请求门口，缺参不触达任何下游。
func RequiredParams(a AdminAction) []string {
	switch a {
	case ActionTenantCreate:
		return []string{"name"}
	case ActionTenantDelete:
		return []string{"mode"}
	case ActionMemberAdd:
		return []string{"user_id", "role"}
	case ActionMemberRole:
		return []string{"user_id", "role"}
	case ActionAgentRetire:
		return []string{"reason"}
	case ActionAgentTransit:
		return []string{"to", "reason"}
	case ActionImportExecute:
		return []string{"kind", "source_ref", "strategy"}
	case ActionImportRollback:
		return []string{"rollback_ref"}
	case ActionConfigRollback:
		return []string{"target_version", "reason"}
	}
	return nil
}

// targetPrefixOf 是 TargetPrefix 的取值表：**只有真按 target 定位的动作才在表里**，
// 表外的动作一律不消费 target（理由见 TargetPrefix）。
//
// 写成 map 而不是 switch，是为了让 `console/scripts/check-ui-contract.mjs`
// 能逐条解析出来，与 impl 的字面前缀、界面的显示表三向对齐。
var targetPrefixOf = map[AdminAction]string{
	ActionTenantDelete: "tenant",
	ActionMemberAdd:    "tenant",
	ActionMemberRole:   "tenant",
	ActionAgentRetire:  "agent",
	ActionAgentTransit: "agent",
}

// TargetPrefix 动作靠哪种前缀定位目标（"tenant" / "agent" / ""）。
//
// 空串 = **这个动作不消费 target**：创建类动作的对象 ID 由下游生成、只从回执
// 回来；导入与回滚类从 params 取输入（source_ref / rollback_ref /
// target_version）。契约里 Target 字段照旧保留（回执要回带，幂等指纹也用它），
// 但**不再要求请求方填**——要求一个没有任何分支读取的字段，界面就只能让人造
// 一串假 ID 填进去：`tenant.create` 的目标框曾经收的就是 `uitest-x` 这种东西，
// 而它从来不是真 ID。
//
// 这张表必须与 impl 里真正调 `targetID` 的动作逐字一致：门禁三向比对
// （本表 / act.go 的字面前缀 / admin.ts 的界面表），任何一边单方面改动都会红。
func TargetPrefix(a AdminAction) string {
	return targetPrefixOf[a]
}

// AdminRoles 管理员角色门槛（冻结）：**引用 C27 的唯一名单**。以前这里另写一份 {admin, tenant_admin}，与 C27 的
// {tenant_admin, platform_admin} 各差一截——授 platform_admin 的平台管理员
// 过不了控制台门槛，持 admin 的引导管理员过得了门槛、动作却会被 C27 拒。
// 动作级权限仍逐次问 C26，这张表只回答「能不能进控制台」。
var AdminRoles = tenantcontract.AdminRoles

// IsAdminRole 判定角色是否迈得过控制台门槛。
func IsAdminRole(role string) bool {
	for _, r := range AdminRoles {
		if r == role {
			return true
		}
	}
	return false
}

// SafetyLockedPaths 安全强制项锁定表（冻结）。
//
// 与 5.13「只能开不能关」一致：七项安全强制加防护类组件，在界面上可见、
// 可查看、不可改。值是给人看的说明，键是唯一判据；锁定项只可开不可关。
var SafetyLockedPaths = map[string]string{
	"safety.throttle.enabled":       "限幅",
	"safety.interlock.enabled":      "互锁",
	"safety.forbidden_ops.enabled":  "禁操作",
	"safety.vault.required":         "凭据（C20）",
	"safety.idempotency.required":   "幂等",
	"safety.audit.required":         "审计（C21）",
	"safety.masking.required":       "脱敏（C28）",
	"safety.guard.enabled":          "防护词（C06）",
	"safety.decisionchain.required": "决策链（C19）",
	"safety.isolation.enabled":      "隔离（C22）",
	"safety.dryrun.required":        "干跑",
	"safety.iam.required":           "身份与访问（C26）",
}

// IsSafetyLocked 报告路径是否为安全强制锁定项。
func IsSafetyLocked(path string) bool {
	_, ok := SafetyLockedPaths[NormalizeConfigPath(path)]
	return ok
}

// IsOnValue 判定配置值是否为**明确开值**（五个，冻结）。
//
// 判定方向是反过来的：锁定项只认这五个开值，**其余一律按关处理**——
// 关值的写法数不完（disable / closed / 0.0 / 随便一个拼错的词），
// 用关值名单守门，名单外的一个变体就绕过去了；用开值名单守门，
// 名单外的值最坏是被误拒，而误拒一个安全项的「关」没有副作用。
func IsOnValue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "on", "enabled", "1", "yes":
		return true
	}
	return false
}

// IsOffValue 判定配置值是否按「关」处理。锁定项收到关值即 ADC-409-003。
//
// 它是 `!IsOnValue`：凡不是明确开值的都算关，包括根本不认识的值。
// 空值在 Validate 里先行拒绝，到不了这里。
func IsOffValue(value string) bool { return !IsOnValue(value) }

// restartPrefixes 变更后需要重启才生效的路径前缀（冻结）。
// 进程形态、存储引擎、网络监听与队列后端都不是热加载能安全切换的。
var restartPrefixes = []string{"server.", "network.", "storage.", "queue."}

// RequiresRestart 报告路径变更是否需要重启。
func RequiresRestart(path string) bool {
	p := NormalizeConfigPath(path)
	for _, prefix := range restartPrefixes {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// NormalizeConfigPath 归一化配置路径：去空白、转小写、压掉多余点号。
func NormalizeConfigPath(path string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(path)), ".")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}

// ConfigPathValid 校验路径形状：至少两段，段内只允许小写字母数字与下划线。
// 结构错误（空段、连续点号）在归一化之前判——归一化只负责大小写与空白，
// 不能悄悄把写坏的路径修成另一个配置项。
func ConfigPathValid(path string) bool {
	raw := strings.TrimSpace(path)
	for _, seg := range strings.Split(raw, ".") {
		if seg == "" {
			return false
		}
	}
	p := NormalizeConfigPath(raw)
	if p == "" || len(p) > MaxConfigPathLen {
		return false
	}
	segs := strings.Split(p, ".")
	if len(segs) < 2 {
		return false
	}
	for _, s := range segs {
		if s == "" {
			return false
		}
		for _, r := range s {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
				return false
			}
		}
	}
	return true
}

// Fingerprint 计算幂等或确认令牌的内容指纹。
// 调用方只传非敏感字段；口令、会话令牌与确认令牌本体绝不得传入。
func Fingerprint(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

// ParamsFingerprint 计算动作参数的稳定指纹：键排序后拼接。
// 同一份参数不因 map 遍历顺序不同而得到不同指纹。
func ParamsFingerprint(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		parts = append(parts, k, params[k])
	}
	return Fingerprint(parts...)
}

// EffectiveLimit 返回检索条数；超出上限截断而不是报错。
func EffectiveLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultListLimit
	case limit > MaxListLimit:
		return MaxListLimit
	}
	return limit
}

// ---- 认证 ----

// AuthRequest 是所有入口共有的认证信息。
// 主体与租户只从 C26 校验后的 Session 取，请求里没有 user_id / tenant_id 供调用方冒称。
type AuthRequest struct {
	SessionToken string `json:"session_token"`
	TraceID      string `json:"trace_id,omitempty"`
}

// Validate 缺失会话即拒绝——按「未登录」的 401 语义：
// 空令牌是「没拿凭据来」，不是「拿了对的凭据却越了权」；两者混在 403 里，
// 客户端就只能对每个 403 都做一次登出——多数情况下恰好没错，直到某天
// 有人把「该刷新会话」做成了「提示无权限」。
func (r AuthRequest) Validate() error {
	if strings.TrimSpace(r.SessionToken) == "" {
		return ErrBadCredential.Clone().WithDetail("field", "session_token")
	}
	return nil
}

// ---- 实时态势 ----

// MetricsRequest 查询运行态势。
type MetricsRequest struct {
	AuthRequest
	Window      Window      `json:"window,omitempty"`
	Granularity Granularity `json:"granularity,omitempty"`
}

// Validate 窗口与粒度必须在冻结枚举内；空值取默认（1h / raw）。
func (r MetricsRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if r.Window != "" && !r.Window.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "window").WithDetail("value", string(r.Window))
	}
	if r.Granularity != "" && !r.Granularity.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "granularity").WithDetail("value", string(r.Granularity))
	}
	return nil
}

// EffectiveWindow 返回生效窗口（默认 1h）。
func (r MetricsRequest) EffectiveWindow() Window {
	if r.Window == "" {
		return Window1h
	}
	return r.Window
}

// EffectiveGranularity 返回生效粒度（默认 raw）。
func (r MetricsRequest) EffectiveGranularity() Granularity {
	if r.Granularity == "" {
		return GranularityRaw
	}
	return r.Granularity
}

// ChannelEvidence 按通道拆开的包线证据计数。
//
// 四栏固定、与 3.5 的四类通道一一对应。不用 map：键集合一旦开放，
// 「名单外的通道进了哪一栏」就没有编译期答案了。
type ChannelEvidence struct {
	Device   int64 `json:"device"`
	Document int64 `json:"document"`
	Human    int64 `json:"human"`
	Software int64 `json:"software"`
}

// DegradedComponent 一个当前非健康的组件——**带原因，并且说清是哪一种**。
//
// 此前这里是一个 `[]string`（只有编号），于是界面只能列出「C15 C16 C33 …」。
// 实测中有个缺陷正是这件事：全新安装的态势页会列出一串编号，
// 既不告诉你为什么，也不区分「要处置」与「本形态就没有」。
type DegradedComponent struct {
	Component string        `json:"component"`
	Status    health.Status `json:"status"`
	// Reason 组件自己给出的原因（如 `embedder: 当前是 dev 替身…`）。
	// **空串是缺陷信号**：组件报了自己非健康，却说不出为什么，界面要如实标出来。
	Reason string `json:"reason,omitempty"`
	// Capability 为 true 表示「本形态按设计不具备」，不是故障。
	// 与 health.Kind 同源，本层只做投影（`health.KindCapability` 之外一律 false）。
	Capability bool `json:"capability,omitempty"`
}

// Snapshot 运行态势快照。指标口径与 6.8 完全一致。
//
// 本结构同时是指标源端口的返回类型：本站不在其上再做二次加工，
// 指标源给不出时整个入口报 ADC-503-005，绝不只隐去个别字段假装完整。
type Snapshot struct {
	Window           Window      `json:"window"`
	Granularity      Granularity `json:"granularity"`
	OnlineAgents     int         `json:"online_agents"`
	QPS              float64     `json:"qps"`
	SuccessRate      float64     `json:"success_rate"`
	TokenTotal       int64       `json:"token_total"`
	DispatchTotal    int64       `json:"dispatch_total"`
	ThrottleHits     int64       `json:"throttle_hits"`
	StorageUsedBytes int64       `json:"storage_used_bytes"`
	QueueDepth       int         `json:"queue_depth"`
	// UnclampedDispatchTotal 派发总数里**没有任何包线证据**的那一部分。
	//
	// 它要回答的问题很具体：这些指令的参数，有没有人看过它在不在界内。
	// 「没有证据」不是错误——装配答了 `limits: no` 的流程本来就不判；
	// 但没有证据的派发**一次都不该被说成判过了**，所以要有一个数能看见它有多大。
	//
	// **与 `DispatchTotal` 不同源**：那个数由各通道自己的计数器求和（通道侧
	// 收到几次），这个数由 C17 在拿到回执之后打点（引擎侧发出几次）。
	// 通道拒收会让两边差一次。因此二者的比值是**近似**的，不要在界面上
	// 直接把它当百分比画：真要精确，得让通道与引擎共用一套台账，那是另一件事。
	UnclampedDispatchTotal int64 `json:"unclamped_dispatch_total"`
	// UnclampedRequireMissTotal 要求过包线、却仍然没有证据的派发次数。
	//
	// **正常恒为 0**。它出现在这里不是为了好看，是因为一个恒为 0 的数
	// 变成正数时，只能靠它被发现：要求过包线的装配在生成期就被保证有落点，
	// 运行期要么判过要么停下——任何一条静默放行的路径都会让它从 0 变正。
	UnclampedRequireMissTotal int64 `json:"unclamped_require_miss_total"`
	// 上面两个数按通道的分列。
	//
	// 一个总数回答「有多大」，分列回答「在哪条通道」——落空数大于 0 时，
	// 排查的第一问就是哪条通道在漏。四栏固定、与 3.5 的四类通道一一对应；
	// 名单外的通道不进任何一栏（引擎侧不编名字），所以**四栏之和可以小于
	// 总数**——那一栏的缺口本身就是信号，不是舍入误差。
	UnclampedDispatchByChannel    ChannelEvidence     `json:"unclamped_dispatch_by_channel"`
	UnclampedRequireMissByChannel ChannelEvidence     `json:"unclamped_require_miss_by_channel"`
	DegradedComponents            []DegradedComponent `json:"degraded_components,omitempty"`
	// Since 这份态势的**统计起点**。
	//
	// 单机形态下指标是进程内累加器，只有「自启动以来的累计」，没有时间序列；
	// 这个字段就是那个「启动以来」的起点。界面要能说出「自 14:02 起累计」，
	// 而不是让读者自己去猜数字覆盖了多长时间。
	Since time.Time `json:"since"`
	// WindowApplied 这份数字有没有**按请求的窗口过滤过**。
	//
	// **单机形态恒为 false**，而且这是如实值，不是占位：指标源没有时间序列，
	// 请求里的 `window` / `granularity` 会被原样回填（让调用方知道自己问的是
	// 哪一段），但数字并不是那一段的。**为假时界面必须照它说话**——
	// 把累计值画在「近 5 分钟」的标题下，是本组件能犯的最不需要技术含量的错。
	WindowApplied bool      `json:"window_applied"`
	CollectedAt   time.Time `json:"collected_at"`
}

// ---- 管理动作 ----

// ActRequest 发起一个管理动作。
// Target 形如 tenant:<id> / user:<id> / agent:<id> / task:<id> / config:current。
type ActRequest struct {
	AuthRequest
	Action         AdminAction       `json:"action"`
	Target         string            `json:"target"`
	Params         map[string]string `json:"params,omitempty"`
	ConfirmToken   string            `json:"confirm_token,omitempty"`
	IdempotencyKey string            `json:"idempotency_key"`
}

// Validate 校验动作目录、目标、必填参数与幂等键。
// 高危动作的令牌有效性在 Confirm 端口判定，这里只查「给了没有」。
//
// target 只对**真按它定位**的动作必填（见 TargetPrefix）：给 `tenant.create`
// 也强要一个 target，等于让界面替用户编一个假 ID 交上来，而那个值没有任何
// 分支读取——它唯一的用处是让请求通过校验。
func (r ActRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Action.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "action").WithDetail("value", string(r.Action))
	}
	if p := TargetPrefix(r.Action); p != "" && strings.TrimSpace(r.Target) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "target").
			WithDetail("why", "该动作按 "+p+":<id> 定位目标，target 必填")
	}
	for _, k := range RequiredParams(r.Action) {
		if strings.TrimSpace(r.Params[k]) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "params."+k)
		}
	}
	if r.Action.HighRisk() && strings.TrimSpace(r.ConfirmToken) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "confirm_token").
			WithDetail("why", "高危动作必须携带 confirm_token 二次确认")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// ActResult 管理动作回执。异步动作（导入执行）回带 JobID 供进度查询。
type ActResult struct {
	Action  AdminAction `json:"action"`
	Target  string      `json:"target"`
	Outcome string      `json:"outcome"`
	JobID   string      `json:"job_id,omitempty"`
	// RollbackRef 回滚锚点（只有 `import.execute` 会填）。
	//
	// 它是 `import.rollback` 唯一合法的输入：旧C70 在第一次写入**之前**生成，
	// 只此一份、不可推导。控制台把它吞掉，等于把九动作之一的输入藏起来——
	// 操作者填不出 `rollback_ref`，那条高危动作就形同不存在。
	RollbackRef string    `json:"rollback_ref,omitempty"`
	Message     string    `json:"message,omitempty"`
	At          time.Time `json:"at"`
}

// ConfirmRequest 申请高危动作的确认令牌。
type ConfirmRequest struct {
	AuthRequest
	Action AdminAction       `json:"action"`
	Target string            `json:"target"`
	Params map[string]string `json:"params,omitempty"`
}

// Validate 只允许为高危动作申请令牌：给非危动作发令牌，
// 等于把「二次确认」的语义稀释成「随便什么都能确认一下」。
func (r ConfirmRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Action.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "action").WithDetail("value", string(r.Action))
	}
	if !r.Action.HighRisk() {
		return ErrBadRequest.Clone().WithDetail("field", "action").
			WithDetail("why", "只有高危动作需要确认令牌")
	}
	// 与 ActRequest 同一条规则：不按 target 定位的动作（import.rollback /
	// config.rollback 从 params 取输入）不要求它。令牌里绑空串是自洽的——
	// 签发与核销两边读的是同一个字段。
	if p := TargetPrefix(r.Action); p != "" && strings.TrimSpace(r.Target) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "target").
			WithDetail("why", "该动作按 "+p+":<id> 定位目标，target 必填")
	}
	for _, k := range RequiredParams(r.Action) {
		if strings.TrimSpace(r.Params[k]) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "params."+k)
		}
	}
	return nil
}

// ConfirmGrant 是确认令牌的唯一出口。令牌本体只在这里出现一次，
// 自有 Store 只存散列；过期或使用后无法再以任何方式取回。
type ConfirmGrant struct {
	Token     string      `json:"token"`
	Action    AdminAction `json:"action"`
	Target    string      `json:"target"`
	ExpiresAt time.Time   `json:"expires_at"`
}

// ---- 配置变更 ----

// SetConfigRequest 变更一个配置项。reason 必填：没有理由的变更不可回溯。
type SetConfigRequest struct {
	AuthRequest
	Path           string `json:"path"`
	Value          string `json:"value"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Validate 校验路径形状、值长度、理由与幂等键；
// 安全强制项的「只可开不可关」在门口判定，不触达 旧C38。
func (r SetConfigRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !ConfigPathValid(r.Path) {
		return ErrBadRequest.Clone().WithDetail("field", "path").WithDetail("value", r.Path)
	}
	if strings.TrimSpace(r.Value) == "" {
		return ErrConfigInvalid.Clone().WithDetail("field", "value").WithDetail("why", "配置值不能为空")
	}
	if len([]byte(r.Value)) > MaxConfigValueBytes {
		return ErrConfigInvalid.Clone().WithDetail("field", "value").WithDetail("max_bytes", MaxConfigValueBytes)
	}
	if IsSafetyLocked(r.Path) && IsOffValue(r.Value) {
		return ErrSafetyLocked.Clone().WithDetail("path", NormalizeConfigPath(r.Path)).
			WithDetail("why", "安全强制项只可开不可关")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由必填")
	}
	if len([]rune(r.Reason)) > MaxReasonLen {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由过长")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// ConfigResult 配置变更回执。
// RequiresRestart 由本组件的冻结前缀表判定；Fingerprint 与 Version 来自 旧C38，
// 与 CLI / API 走同一通道时完全一致。
type ConfigResult struct {
	Path            string `json:"path"`
	Old             string `json:"old"`
	New             string `json:"new"`
	Fingerprint     string `json:"fingerprint"`
	Version         string `json:"version"`
	RequiresRestart bool   `json:"requires_restart"`
}

// ---- 模块参数目录----

// ParamModules 参数页的模块名单（四值，冻结，顺序即界面顺序）。
//
// 四个模块各对应 `internal/<模块>` 一条功能链：专家技能（Expertise）、
// 输入（Input）、执行（Execution）、文档（Document）。名单之外的模块没有参数页——
// 参数页不是「配置项的另一个入口」，而是**这四个模块的生效值在界面上的策展视图**。
var ParamModules = []string{"expertise", "input", "execution", "document"}

// IsParamModule 判定模块名是否在名单内。
func IsParamModule(module string) bool {
	for _, m := range ParamModules {
		if m == module {
			return true
		}
	}
	return false
}

// ParamKind 参数值类型（四值）。
//
// **只收可校验的类型**：值必须能被这一层判定「在不在值域内」，否则策展表单
// 退化成自由文本，与之前的 path/value 通配表单没有区别。
type ParamKind string

const (
	// ParamInt 整数（十进制）。
	ParamInt ParamKind = "int"
	// ParamFloat 浮点数。
	ParamFloat ParamKind = "float"
	// ParamEnum 枚举：取值必须是 Options 之一（逐字比较）。
	ParamEnum ParamKind = "enum"
	// ParamList 枚举的**子集**：逗号分隔，逐项须是 Options 之一，至少一项、不得重复。
	//
	// 增（X5 七项传感器参数）：`input.sensor.allowed_kinds` 的值域是
	// 「八类里的一个子集」——用 enum 表达只能选一类，用 int / float 根本表达不了。
	// 三类原有类型都是**单值**的形状，缺的正是「多值且每项可校验」这一种；
	// 不收自由文本是因为「可校验」是这个字段存在的理由（见上）。
	ParamList ParamKind = "list"
)

// Valid 是否已知类型。
func (k ParamKind) Valid() bool {
	switch k {
	case ParamInt, ParamFloat, ParamEnum, ParamList:
		return true
	}
	return false
}

// SplitParamList 把 list 类型的值切成正正规矩的若干项。
//
// 逗号（半角与全角）都认，两侧空白与空项去掉；**不做去重也不做合法性判断**——
// 那两件事归 `ParamSpec.CheckValue`，切分只管"字符串怎么变成项"。
// 界面显示与写侧校验因此不会各切一套。
func SplitParamList(value string) []string {
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '，' })
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ParamSource 当前值的来源（两值）。
const (
	// ParamSourceConfig 值来自 旧C38 生效版本（操作者设过）。
	ParamSourceConfig = "config"
	// ParamSourceDefault 值来自参数目录声明的默认值（没设过，行为同本版之前）。
	ParamSourceDefault = "default"
)

// ParamSpec 一个参数的形状（部署侧知识，由装配层提供）。
//
// 这里刻意**不存 RequiresRestart**：它由 `RequiresRestart(path)` 现算。
// 存一份就有了两个真相，改前缀表的那天会有一半参数页说错话。
type ParamSpec struct {
	// Module 所属模块，必须在 ParamModules 内。
	Module string `json:"module"`
	// Path 配置路径；**首段必须等于 Module**——挂在文档页却写 input.* 的项
	// 会让「这页改的是哪个模块」变成不可判的事。
	Path string `json:"path"`
	// LabelKey 界面文案词条键（三语齐备由 i18n 门禁守）。
	LabelKey string `json:"label_key"`
	// ReaderKey 「谁读它」的词条键：这一项改完之后，**哪个模块在哪一步读它**。
	//
	// 必填且不得为空串，是本组件对 6.9 那条「配了要能指到读它的地方」的
	// 机器判据：填不出读取点的参数不允许进目录（空着通过等于自证）。
	ReaderKey string `json:"reader_key"`
	// Kind 值类型。
	Kind ParamKind `json:"kind"`
	// Default 默认值（字符串形态，与 旧C38 的叶子值同一种表示）。
	Default string `json:"default"`
	// Min / Max 数值值域（闭区间）；只对 int / float 有意义。
	Min float64 `json:"min,omitempty"`
	Max float64 `json:"max,omitempty"`
	// Options 枚举可选值；只对 enum 有意义。
	Options []string `json:"options,omitempty"`
}

// Validate 校验参数形状；目录里的每一条都要过这一关才能上页面。
func (p ParamSpec) Validate() error {
	if !IsParamModule(p.Module) {
		return ErrBadRequest.Clone().WithDetail("field", "module").WithDetail("value", p.Module)
	}
	if !ConfigPathValid(p.Path) {
		return ErrBadRequest.Clone().WithDetail("field", "path").WithDetail("value", p.Path)
	}
	if !strings.HasPrefix(NormalizeConfigPath(p.Path), p.Module+".") {
		return ErrBadRequest.Clone().WithDetail("field", "path").
			WithDetail("why", "路径首段必须是模块名").WithDetail("value", p.Path)
	}
	if strings.TrimSpace(p.LabelKey) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "label_key")
	}
	if strings.TrimSpace(p.ReaderKey) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reader_key").
			WithDetail("why", "参数必须能指到读它的地方")
	}
	if !p.Kind.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "kind").WithDetail("value", string(p.Kind))
	}
	switch p.Kind {
	case ParamEnum, ParamList:
		if len(p.Options) == 0 {
			return ErrBadRequest.Clone().WithDetail("field", "options").WithDetail("why", "枚举参数须列出可选值")
		}
		if p.Kind == ParamEnum {
			ok := false
			for _, o := range p.Options {
				if o == p.Default {
					ok = true
					break
				}
			}
			if !ok {
				return ErrBadRequest.Clone().WithDetail("field", "default").WithDetail("why", "默认值不在可选值内")
			}
		} else if err := p.CheckValue(p.Default); err != nil {
			// list 的默认值是一个子集：逐项都要在 Options 内（判据与写侧同一个）。
			return ErrBadRequest.Clone().WithDetail("field", "default").WithDetail("value", p.Default)
		}
	default:
		if p.Min >= p.Max {
			return ErrBadRequest.Clone().WithDetail("field", "min").
				WithDetail("why", "值域下界必须小于上界")
		}
		if err := p.CheckValue(p.Default); err != nil {
			return ErrBadRequest.Clone().WithDetail("field", "default").WithDetail("value", p.Default)
		}
	}
	return nil
}

// CheckValue 按参数形状校验一个候选值。
//
// 两处写侧（SetConfig 单点、PublishParams 批量）与目录自检共用这一个判据：
// 值域只在契约里写一次，界面提示、站点提交、装配层读取三处不会各说一套。
func (p ParamSpec) CheckValue(value string) error {
	v := strings.TrimSpace(value)
	if v == "" {
		return ErrConfigInvalid.Clone().WithDetail("field", "value").WithDetail("why", "配置值不能为空")
	}
	switch p.Kind {
	case ParamEnum:
		for _, o := range p.Options {
			if o == v {
				return nil
			}
		}
		return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
			WithDetail("why", "取值不在可选值内")
	case ParamList:
		items := SplitParamList(v)
		if len(items) == 0 {
			return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
				WithDetail("why", "至少要给一项")
		}
		seen := map[string]bool{}
		for _, it := range items {
			ok := false
			for _, o := range p.Options {
				if o == it {
					ok = true
					break
				}
			}
			if !ok {
				return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
					WithDetail("why", "取值不在可选值内").WithDetail("item", it)
			}
			if seen[it] {
				// 重复项不是「更严格」也不是「更宽松」，它只是把同一个值写了两遍；
				// 放过它，页面上就会出现「三类」而实际只开了两类。
				return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
					WithDetail("why", "同一项写了两次").WithDetail("item", it)
			}
			seen[it] = true
		}
		return nil
	case ParamInt:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
				WithDetail("why", "必须是整数")
		}
		return p.checkRange(float64(n))
	case ParamFloat:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
				WithDetail("why", "必须是数值")
		}
		return p.checkRange(f)
	}
	return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
		WithDetail("why", "未知参数类型")
}

func (p ParamSpec) checkRange(v float64) error {
	if v < p.Min || v > p.Max {
		// `why` 在这里不是装饰：改之前这条 422 只有
		// `path` / `value` / `min` / `max` 四个机器字段，界面与 CLI 拿到它
		// 只能说「这个值不行」，说不出「允许的范围是多少、你给的是多少」——
		// 而同时另一条通道（模型接入）的 422 是带 `why` 的，两套口径。
		return ErrConfigInvalid.Clone().WithDetail("path", NormalizeConfigPath(p.Path)).
			WithDetail("min", p.Min).WithDetail("max", p.Max).WithDetail("value", v).
			WithDetail("why", fmt.Sprintf("取值 %v 超出允许范围 %v—%v", v, p.Min, p.Max))
	}
	return nil
}

// ParamItem 目录里的一条 + 它此刻的生效值。
type ParamItem struct {
	ParamSpec
	// Current 当前值：设过就是设的值，没设过就是 Default。
	Current string `json:"current"`
	// Source 当前值来源（config / default）——界面必须照它说话，
	// 不能把「默认值」显示成「当前配置」。
	Source string `json:"source"`
	// RequiresRestart 改它要不要重启（由路径前缀表现算）。
	RequiresRestart bool `json:"requires_restart"`
}

// ParamCatalogResult 四个模块的参数目录 + 值的出处版本。
type ParamCatalogResult struct {
	Items []ParamItem `json:"items"`
	// ConfigVersion 生效版本号；空串表示「还没有任何生效版本」。
	// 它是界面上「我改的那一版到底生没生效」的唯一凭据。
	ConfigVersion string `json:"config_version"`
}

// ---- 参数批量发布----

// ParamEdit 一条叶子改动。
//
// **只有路径与值**：理由、操作者、幂等键都挂在请求上——一次发布是一个动作，
// 逐条带理由会让人以为「一条理由只对一行负责」，而实际上一版是一个整体。
type ParamEdit struct {
	// Path 配置路径；须是参数目录里的某一项。
	//
	// 归属与值域由实现层查目录（只有它握着 ParamCatalogSource），本层只管形状。
	Path string `json:"path"`
	// Value 目标值（字符串形态，与目录 Current、旧C38 叶子值同一种表示）。
	Value string `json:"value"`
}

// ParamPublishRequest 把参数页上的多处改动**一次发布**。
//
// 与 SetConfig 的关系：两者走同一条 旧C38 写通道，差别只在版本粒度——
// SetConfig 一个叶子一个版本，这里 N 个叶子**一个**版本。参数页要的正是后者：
// 把「输入模块的阈值」和「执行模块的并发」拆成两个版本存，回滚时会回出一个
// 谁都没打算要的中间状态。
//
// 没有 DryRun：界面上的「要不要重启」已由 ParamItem.RequiresRestart 逐条给出，
// 而 dry-run 能做的只有「校验不落」，校验在页面与提交两处各有一遍——
// 再加一条只校验不落的路径，就多一处必须永远与真路径同步的判据。
type ParamPublishRequest struct {
	AuthRequest
	// Edits 待发布的改动；非空、路径不重复。
	Edits []ParamEdit `json:"edits"`
	// Reason 本次发布的理由（必填）。
	Reason string `json:"reason"`
	// IdempotencyKey 幂等键，**一个请求一个**，所有叶子共用。
	IdempotencyKey string `json:"idempotency_key"`
}

// Validate 校验形状：条数、路径、值长度、重复路径、安全强制项、理由、幂等键。
//
// 这里**不判值域、不判是否在目录内**：那两件事的判据在 ParamSpec 上，
// 只有实现层握着目录。两层分工与 SetConfig 完全一致——契约层管「形状能不能收」，
// 实现层管「这个值对不对、这项存不存在」。
func (r ParamPublishRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if len(r.Edits) == 0 {
		return ErrBadRequest.Clone().WithDetail("field", "edits").WithDetail("why", "没有要发布的改动")
	}
	if len(r.Edits) > MaxParamEdits {
		return ErrBadRequest.Clone().WithDetail("field", "edits").
			WithDetail("max", MaxParamEdits).WithDetail("value", len(r.Edits))
	}
	seen := make(map[string]bool, len(r.Edits))
	for i, e := range r.Edits {
		if !ConfigPathValid(e.Path) {
			return ErrBadRequest.Clone().WithDetail("field", "edits.path").
				WithDetail("index", i).WithDetail("value", e.Path)
		}
		p := NormalizeConfigPath(e.Path)
		if seen[p] {
			// 同一路径在一个版本里出现两次，最终值就取决于遍历顺序——
			// 「一次发布」变成「最后一个赢的竞猜」，回执也说不清改成了什么。
			return ErrBadRequest.Clone().WithDetail("field", "edits.path").
				WithDetail("index", i).WithDetail("value", p).
				WithDetail("why", "同一路径重复提交")
		}
		seen[p] = true
		if strings.TrimSpace(e.Value) == "" {
			return ErrConfigInvalid.Clone().WithDetail("field", "edits.value").
				WithDetail("index", i).WithDetail("why", "配置值不能为空")
		}
		if len([]byte(e.Value)) > MaxConfigValueBytes {
			return ErrConfigInvalid.Clone().WithDetail("field", "edits.value").
				WithDetail("index", i).WithDetail("max_bytes", MaxConfigValueBytes)
		}
		if IsSafetyLocked(p) && IsOffValue(e.Value) {
			return ErrSafetyLocked.Clone().WithDetail("path", p).
				WithDetail("why", "安全强制项只可开不可关")
		}
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由必填")
	}
	if len([]rune(r.Reason)) > MaxReasonLen {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由过长")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// ParamChangeView 一条改动的结果。
//
// **只列真变了的**：值等于发布前生效值的编辑不产生变更、也不进回执。
// 回执要说的是「这一版把什么改了」，不是「你点了哪些行」——两句话在
// 「改了又改回去」的场景里正是相反的。
type ParamChangeView struct {
	Path string `json:"path"`
	Old  string `json:"old"`
	New  string `json:"new"`
	// RequiresRestart 改它要不要重启（由路径前缀表现算，与 SetConfig 同一份表）。
	RequiresRestart bool `json:"requires_restart"`
}

// ParamPublishResult 一次批量发布的回执。
//
// **Version 只有一个**：一次发布 = 一个版本号，这是本入口存在的全部理由。
// RequiresRestart 是「本次有没有条目要重启」的汇总——界面据此说一句
// 「重启后生效」还是「已立即生效」，不必自己遍历 Changes。
type ParamPublishResult struct {
	Version         string            `json:"version"`
	Fingerprint     string            `json:"fingerprint"`
	Changes         []ParamChangeView `json:"changes"`
	RequiresRestart bool              `json:"requires_restart"`
	// Replayed 本次是重投（同一幂等键此前已发布过）。
	//
	// 重投时 Version 是**那一次**的版本号，Changes 为空——服务端没有把改动明细
	// 存回去，硬凑一份等于编造「旧值」。界面据此说「此前已发布，版本 X」，
	// 而不是「发布成功，改了 0 项」。
	Replayed bool `json:"replayed,omitempty"`
	// Unchanged 这一批的值全部等于当前生效值，因此**没有产生新版本**。
	//
	// 与 Replayed 是两件事：Replayed 说「这个幂等键以前用过了」，Unchanged 说
	// 「这次真的什么都没改」。两种都不产生版本，但界面要说的话不同——
	// 前者是「此前已发布，版本 X」，后者是「与当前值相同，仍停在版本 X」。
	// 没有这个位，界面只能把「没改动」说成「发布了 0 项」或者干脆说谎。
	Unchanged bool `json:"unchanged,omitempty"`
}

// ---- 存储配置 ----

// StorageOp 存储配置操作目录（六值，冻结）。
//
// 存储落点是部署事实，不进 AdminAction 九值目录：写
// `<data_dir>/config/storage.json`、服务重启后生效，不热插。六个值按
// 三槽两动作排列：pg / redis / s3 各配 set 与 rm。
type StorageOp string

const (
	StorageOpPGSet        StorageOp = "storage.pg_set"
	StorageOpPGRemove     StorageOp = "storage.pg_rm"
	StorageOpRedisSet     StorageOp = "storage.redis_set"
	StorageOpRedisRemove  StorageOp = "storage.redis_rm"
	StorageOpObjectSet    StorageOp = "storage.s3_set"
	StorageOpObjectRemove StorageOp = "storage.s3_rm"
)

// Valid 是否目录内的操作。
func (o StorageOp) Valid() bool {
	switch o {
	case StorageOpPGSet, StorageOpPGRemove, StorageOpRedisSet, StorageOpRedisRemove,
		StorageOpObjectSet, StorageOpObjectRemove:
		return true
	}
	return false
}

// HighRisk 是否高危操作（须确认令牌二次确认）。
//
// **六个值全部高危**——与模型批的判据不同：模型删除类毁的是「一个对象」，
// 可从备份或重写恢复；存储切换改的是**整个部署的数据落点**，配错一次的
// 影响面是所有业务数据写去了哪里。连「新增类」都不例外：pg_set 配错，
// 重启后的每一次写入都进了错的库。半途而废的成本远高于多一次确认。
func (o StorageOp) HighRisk() bool { return o.Valid() }

// StorageSlotView 一个存储槽的运行时现状（doctor「运行时存储实现」那三行的站点版）。
//
// Impl/From 与装配期 StorageFacts 同源——「站点说的」与「装配选的」必须
// 是同一份事实，否则这里就会长出这一缺口的形状：报告对、结论错。
type StorageSlotView struct {
	Slot      string `json:"slot"`       // rdbms / cache / object
	Impl      string `json:"impl"`       // sqlite|postgres / memory|redis / fs|s3
	Hint      string `json:"hint"`       // 掩码后的定位信息，口令绝不出现
	From      string `json:"from"`       // 依据：环境变量名 / storage.json 字段 / 默认
	EnvLocked bool   `json:"env_locked"` // 环境变量已锁定该槽：站点只读，写路径按 409 拒
	Pending   bool   `json:"pending"`    // 文件里写了与运行中不同的值，重启后生效
}

// StoragePGView postgres 槽的文件投影。DSN 绝不原样回传：
// 只回掩码后的定位串与「是否内联口令」两个事实（与 ModelProviderView 同一条规矩）。
type StoragePGView struct {
	DSNHint       string `json:"dsn_hint"`
	HasInlineCred bool   `json:"has_inline_cred"`
}

// StorageRedisView redis 槽的文件投影（地址不含口令，可原样回；
// 凭据只报「有没有配」——与 S3 密钥同一口径，明文不出本站）。
type StorageRedisView struct {
	Addr        string `json:"addr"`
	UsernameSet bool   `json:"username_set"`
	PasswordSet bool   `json:"password_set"`
}

// StorageS3View s3 槽的文件投影。密钥只报「有没有配」，明文不出本站。
type StorageS3View struct {
	Endpoint     string `json:"endpoint"`
	Region       string `json:"region,omitempty"`
	PathStyle    bool   `json:"path_style"`
	AccessKeySet bool   `json:"access_key_set"`
	SecretKeySet bool   `json:"secret_key_set"`
}

// StorageFileView 存储配置文件的完整投影（读 + 校验一次完成）。
//
// Problems 非空即「文件可读但校验不过」——这份清单与 `aei storage check`
// 是同一份 validate，不分叉；此时三槽投影仍原样回带。Exists=false 是
// 未改过存储配置的诚实值，不是错误。
type StorageFileView struct {
	Path     string            `json:"path"`
	Exists   bool              `json:"exists"`
	Postgres *StoragePGView    `json:"postgres,omitempty"`
	Redis    *StorageRedisView `json:"redis,omitempty"`
	S3       *StorageS3View    `json:"s3,omitempty"`
	Problems []string          `json:"problems,omitempty"`
}

// StorageView 存储页的完整视图：文件（待生效）+ 运行时三槽。
type StorageView struct {
	File  StorageFileView   `json:"file"`
	Slots []StorageSlotView `json:"slots"`
}

// StoragePGInput postgres 槽的写入口。DSN 允许内联口令（与 models.json
// 的内联密钥同一条先例：明文可落盘 0600、绝不回传、绝不进指纹）。
type StoragePGInput struct {
	DSN string `json:"dsn"`
}

// StorageRedisInput redis 槽的写入口。
//
// 凭据：留空 = 不改这一项之外什么都不动？
// 不——**整槽覆写**（与 addr 同一语义）：Input 给什么就写什么，
// 留空即清空；口令允许内联落盘（0600，与 DSN 内联口令同一条先例）。
type StorageRedisInput struct {
	Addr     string `json:"addr"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// StorageS3Input s3 槽的写入口。
type StorageS3Input struct {
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
}

// StorageApplyOutcome 写操作预检与落盘的完整回执（由端口那侧产生）。
//
// Message 是人读的预检结论；AdminSecret 仅在 pg_set 新建首管理员时出现，
// 只经本次回执传出一次（与 `aei init` 的 AdminSecret 同一条通道纪律）。
type StorageApplyOutcome struct {
	Message      string   `json:"message"`
	MigratedTo   string   `json:"migrated_to,omitempty"`  // pg_set：迁移到的 schema 版本
	AdminCreated bool     `json:"admin_created"`          // pg_set：true=新建首管理员；false=已存在未重置
	AdminSecret  string   `json:"admin_secret,omitempty"` // 一次性初始口令
	Buckets      []string `json:"buckets,omitempty"`      // s3_set：预检修好/建出的桶
}

// StorageActRequest 执行一个存储写操作。
//
// 参数按 op 分槽：set 类恰好带一个内容槽，rm 类一个都不带。
// 全部操作高危 ⇒ ConfirmToken 恒必填。
type StorageActRequest struct {
	AuthRequest
	Op             StorageOp          `json:"op"`
	Postgres       *StoragePGInput    `json:"postgres,omitempty"`
	Redis          *StorageRedisInput `json:"redis,omitempty"`
	S3             *StorageS3Input    `json:"s3,omitempty"`
	ConfirmToken   string             `json:"confirm_token,omitempty"`
	Reason         string             `json:"reason"`
	IdempotencyKey string             `json:"idempotency_key"`
}

// Validate 校验操作目录、按 op 分槽的必填项、高危令牌、理由与幂等键。
// 语义校验（DSN 可解析、地址带端口、端点是 URL）在写路径判，门口只拦形状。
func (r StorageActRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Op.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "op").WithDetail("value", string(r.Op))
	}
	switch r.Op {
	case StorageOpPGSet:
		if r.Postgres == nil || strings.TrimSpace(r.Postgres.DSN) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "postgres.dsn").
				WithDetail("why", "storage.pg_set 必须携带 postgres.dsn")
		}
		if r.Redis != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.pg_set 只接受 postgres 一个内容槽")
		}
	case StorageOpRedisSet:
		if r.Redis == nil || strings.TrimSpace(r.Redis.Addr) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "redis.addr").
				WithDetail("why", "storage.redis_set 必须携带 redis.addr")
		}
		if r.Postgres != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.redis_set 只接受 redis 一个内容槽")
		}
	case StorageOpObjectSet:
		if r.S3 == nil || strings.TrimSpace(r.S3.Endpoint) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "s3.endpoint").
				WithDetail("why", "storage.s3_set 必须携带 s3.endpoint")
		}
		if r.Postgres != nil || r.Redis != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.s3_set 只接受 s3 一个内容槽")
		}
	case StorageOpPGRemove, StorageOpRedisRemove, StorageOpObjectRemove:
		if r.Postgres != nil || r.Redis != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "删除类操作不带内容槽")
		}
	}
	if r.Op.HighRisk() && strings.TrimSpace(r.ConfirmToken) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "confirm_token").
			WithDetail("why", "高危操作必须携带确认令牌二次确认")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由必填")
	}
	if len([]rune(r.Reason)) > MaxReasonLen {
		return ErrBadRequest.Clone().WithDetail("field", "reason").WithDetail("why", "变更理由过长")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// StorageActResult 存储写操作回执。
// RestartRequired 恒为 true：本接口的一切写都在文件里，运行中的进程看不到。
// AdminSecret 只在 pg_set 新建首管理员时非空，仅本次回执显示一次。
type StorageActResult struct {
	Op              StorageOp `json:"op"`
	Outcome         string    `json:"outcome"`
	Message         string    `json:"message,omitempty"`
	AdminSecret     string    `json:"admin_secret,omitempty"`
	At              time.Time `json:"at"`
	RestartRequired bool      `json:"restart_required"`
}

// StorageConfirmRequest 为高危存储操作申请确认令牌。
// 形状与 StorageActRequest 同源（缺幂等键与令牌）：令牌绑到这次要写的那份内容。
type StorageConfirmRequest struct {
	AuthRequest
	Op       StorageOp          `json:"op"`
	Postgres *StoragePGInput    `json:"postgres,omitempty"`
	Redis    *StorageRedisInput `json:"redis,omitempty"`
	S3       *StorageS3Input    `json:"s3,omitempty"`
}

// Validate 签发侧与执行侧同一份形状校验（缺幂等键与令牌两项），
// 不然「申请到了、执行时说形状不对」。
func (r StorageConfirmRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Op.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "op").WithDetail("value", string(r.Op))
	}
	switch r.Op {
	case StorageOpPGSet:
		if r.Postgres == nil || strings.TrimSpace(r.Postgres.DSN) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "postgres.dsn")
		}
		if r.Redis != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.pg_set 只接受 postgres 一个内容槽")
		}
	case StorageOpRedisSet:
		if r.Redis == nil || strings.TrimSpace(r.Redis.Addr) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "redis.addr")
		}
		if r.Postgres != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.redis_set 只接受 redis 一个内容槽")
		}
	case StorageOpObjectSet:
		if r.S3 == nil || strings.TrimSpace(r.S3.Endpoint) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "s3.endpoint")
		}
		if r.Postgres != nil || r.Redis != nil {
			return ErrBadRequest.Clone().WithDetail("why", "storage.s3_set 只接受 s3 一个内容槽")
		}
	case StorageOpPGRemove, StorageOpRedisRemove, StorageOpObjectRemove:
		if r.Postgres != nil || r.Redis != nil || r.S3 != nil {
			return ErrBadRequest.Clone().WithDetail("why", "删除类操作不带内容槽")
		}
	}
	return nil
}

// StorageConfirmGrant 存储操作确认令牌的唯一出口。
// 语义与 ConfirmGrant / ModelConfirmGrant 完全一致：单次使用、五分钟、绑操作 + 主体。
type StorageConfirmGrant struct {
	Token     string    `json:"token"`
	Op        StorageOp `json:"op"`
	ExpiresAt time.Time `json:"expires_at"`
}

// StorageTestRequest 连接探针：三槽恰好给一个。
// 探针按参数真连接，不读环境变量、不写盘——它的用途就是「改之前先试一下」。
type StorageTestRequest struct {
	AuthRequest
	Postgres *StoragePGInput    `json:"postgres,omitempty"`
	Redis    *StorageRedisInput `json:"redis,omitempty"`
	S3       *StorageS3Input    `json:"s3,omitempty"`
}

// Validate 恰好一个内容槽：两个槽同时给内容，探针结果就没法解释了。
func (r StorageTestRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	given := 0
	if r.Postgres != nil {
		given++
	}
	if r.Redis != nil {
		given++
	}
	if r.S3 != nil {
		given++
	}
	if given != 1 {
		return ErrBadRequest.Clone().WithDetail("why", "连接探针必须恰好携带一个存储槽的参数")
	}
	switch {
	case r.Postgres != nil:
		if strings.TrimSpace(r.Postgres.DSN) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "postgres.dsn")
		}
	case r.Redis != nil:
		if strings.TrimSpace(r.Redis.Addr) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "redis.addr")
		}
	default:
		if strings.TrimSpace(r.S3.Endpoint) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "s3.endpoint")
		}
	}
	return nil
}

// StorageTestResult 探针结论。探针失败不是错误——探针的存在意义
// 就是把「连不上」作为正常结果报告出来，让操作者改完再试。
type StorageTestResult struct {
	Slot   string `json:"slot"` // postgres / redis / s3
	Ok     bool   `json:"ok"`
	Detail string `json:"detail"` // 人读结论；口令绝不出现
}

// StorageFingerprint 计算存储操作内容的稳定指纹。
//
// **明文口令绝不进指纹**（与 ModelPartsFingerprint 同一条先例）：
// DSN 先摘口令再算，密钥换成「是否已配」的标记——指纹要绑定的是
// 「这次改的是哪个槽、指向哪个目标」，不是口令本身。
func StorageFingerprint(op StorageOp, pg *StoragePGInput, redis *StorageRedisInput, s3 *StorageS3Input) string {
	parts := []string{string(op)}
	if pg != nil {
		parts = append(parts, "pg", sanitizeDSNForFingerprint(pg.DSN))
	}
	if redis != nil {
		parts = append(parts, "redis", strings.TrimSpace(redis.Addr))
	}
	if s3 != nil {
		parts = append(parts, "s3", s3.Endpoint, s3.Region, strconv.FormatBool(s3.PathStyle),
			strconv.FormatBool(s3.AccessKey != ""), strconv.FormatBool(s3.SecretKey != ""))
	}
	return Fingerprint(parts...)
}

// sanitizeDSNForFingerprint 把 DSN 里的口令摘掉再参与指纹。
// 简化处理即可：指纹只求稳定与无口令，不求人读——
// URL 形态取 user@host/path，key=value 形态把 password 值换 ***。
func sanitizeDSNForFingerprint(dsn string) string {
	if u, err := url.Parse(strings.TrimSpace(dsn)); err == nil && u.Host != "" {
		u.RawQuery = ""
		if u.User != nil {
			if _, hasPwd := u.User.Password(); hasPwd {
				u.User = url.User(u.User.Username())
			}
		}
		return u.String()
	}
	fields := strings.Fields(strings.TrimSpace(dsn))
	for i, f := range fields {
		if k, _, ok := strings.Cut(f, "="); ok && strings.EqualFold(strings.TrimSpace(k), "password") {
			fields[i] = k + "=***"
		}
	}
	return strings.Join(fields, " ")
}

// StorageProvisioner 是存储配置写路径与预检的端口。
//
// 实现在装配层（与 CLI `aei storage` 共用同一份读写函数）：端口后面就是
// `<data_dir>/config/storage.json`。错误已按本契约分类：
//   - 环境变量已锁定该槽（env 非空还来写）→ ErrConflictingState（409）
//   - 内容不合法（DSN 残缺等）→ ErrConfigInvalid（422）
//   - 预检失败（连不上 / 迁移失败 / 建管理员失败 / 建桶失败）→ ErrDependencyUnavailable（503）
//   - rm 类槽为空 → ErrTargetNotFound（404）
type StorageProvisioner interface {
	// Inspect 读文件投影与运行时三槽现状；文件不存在返回 Exists=false 空视图。
	Inspect(ctx context.Context) (StorageView, error)
	// Test 对给定参数做真连接探针（不读环境变量、不写盘、无副作用）。
	Test(ctx context.Context, req StorageTestRequest) (StorageTestResult, error)
	// ApplyPG 预检（连目标库→跑迁移→建首管理员）并写 postgres 槽；预检失败不落盘。
	ApplyPG(ctx context.Context, p StoragePGInput) (StorageApplyOutcome, error)
	// RemovePG 清 postgres 槽（重启后回 SQLite）；槽为空返回 ErrTargetNotFound。
	RemovePG(ctx context.Context) error
	// ApplyRedis 预检（ping）并写 redis 槽；预检失败不落盘。
	ApplyRedis(ctx context.Context, r StorageRedisInput) (StorageApplyOutcome, error)
	// RemoveRedis 清 redis 槽（重启后回进程内缓存）；槽为空返回 ErrTargetNotFound。
	RemoveRedis(ctx context.Context) error
	// ApplyObject 预检（连端点→建三桶）并写 s3 槽；预检失败不落盘。
	ApplyObject(ctx context.Context, o StorageS3Input) (StorageApplyOutcome, error)
	// RemoveObject 清 s3 槽（重启后回本地 fs）；槽为空返回 ErrTargetNotFound。
	RemoveObject(ctx context.Context) error
}

// ---- 审计检索 ----

// SearchAuditRequest 检索审计与决策链记录。
// Kind 直接复用 C21 的动作枚举（空 = 不限），本站不维护第二套动作分类。
type SearchAuditRequest struct {
	AuthRequest
	From   time.Time            `json:"from,omitempty"`
	To     time.Time            `json:"to,omitempty"`
	Actor  string               `json:"actor,omitempty"`
	Object string               `json:"object,omitempty"`
	Kind   auditcontract.Action `json:"kind,omitempty"`
	Limit  int                  `json:"limit,omitempty"`
	Cursor string               `json:"cursor,omitempty"`
}

// Validate 校验时间范围与条数。
func (r SearchAuditRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.From.IsZero() && !r.To.IsZero() && r.To.Before(r.From) {
		return ErrBadRequest.Clone().WithDetail("field", "to").WithDetail("why", "结束时间早于开始时间")
	}
	if r.Limit < 0 {
		return ErrBadRequest.Clone().WithDetail("field", "limit").WithDetail("why", "不能为负")
	}
	return nil
}

// AuditEntry 审计条目，直接复用 C21 的事件结构，不做字段裁剪——
// 管理控制台是取证入口，裁剪过的审计等于不是审计。
type AuditEntry = auditcontract.Event

// AuditPage 一页检索结果。
type AuditPage struct {
	Entries    []AuditEntry `json:"entries"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// ---- 自有存储形状 ----

// IdempotencyRecord 是一次管理动作的去重记录。
// Fingerprint 只由非敏感字段计算；RefID 指向动作回执或配置版本。
type IdempotencyRecord struct {
	TenantID    string    `json:"tenant_id"`
	Subject     string    `json:"subject"`
	Op          string    `json:"op"`
	Key         string    `json:"key"`
	Fingerprint string    `json:"fingerprint"`
	RefID       string    `json:"ref_id,omitempty"`
	Done        bool      `json:"done"`
	CreatedAt   time.Time `json:"created_at"`
}

// ConfirmToken 是确认令牌的落盘形状：只存散列，不存本体。
// 绑定动作、目标与参数指纹——同一枚令牌换不了别的动作，也换不了参数。
//
// Op 给模型接入令牌专用（model.rm / model.provider_rm）：经典动作令牌
// 用 Action 绑定，模型令牌 Action 为空、Op 非空——两个命名空间各看各的
// 字段，谁也不会被当成另一个。仍只落散列，明文与密钥不进任何字段。
type ConfirmToken struct {
	Hash        string      `json:"hash"`
	Action      AdminAction `json:"action"`
	Op          string      `json:"op,omitempty"`
	Target      string      `json:"target"`
	Fingerprint string      `json:"fingerprint"`
	Subject     string      `json:"subject"`
	TenantID    string      `json:"tenant_id"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Used        bool        `json:"used"`
	CreatedAt   time.Time   `json:"created_at"`
}

// Store 是 C32 自有持久化，只存幂等记录与确认令牌。
//
// ClaimIdempotency 必须原子：不存在则写入 pending 并返回 claimed=true；
// 同键同内容返回既有记录；同键异内容返回 ErrIdempotencyConflict。
// ConsumeConfirmToken 必须原子地「未使用则标记已用并返回记录」，
// 否则并发重放同一枚令牌会两次通过确认。
type Store interface {
	ClaimIdempotency(ctx context.Context, rec IdempotencyRecord) (existing IdempotencyRecord, claimed bool, err error)
	CompleteIdempotency(ctx context.Context, tenantID, subject, op, key, refID string) error
	ReleaseIdempotency(ctx context.Context, tenantID, subject, op, key string) error
	PutConfirmToken(ctx context.Context, tok ConfirmToken) error
	ConsumeConfirmToken(ctx context.Context, hash string) (ConfirmToken, bool, error)
}

// ---- 下游端口 ----

// Sessions 是 C26 的会话投影：每道入口的唯一主体来源。
type Sessions interface {
	ValidateSession(ctx context.Context, token string) (iam.Session, error)
}

// Authorizer 是 C26 的授权投影：动作级权限的唯一判定点。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// Tenants 是 C27 的投影；租户与成员本体不在本站。
type Tenants interface {
	CreateTenant(ctx context.Context, t tenantcontract.Tenant, operator string) (tenantcontract.TenantView, error)
	DeleteTenant(ctx context.Context, tenantID string, req tenantcontract.DeleteRequest, operator string) (tenantcontract.DeleteResult, error)
	AddMember(ctx context.Context, tenantID string, m tenantcontract.Member, operator string) (tenantcontract.MembershipView, error)
	GrantRole(ctx context.Context, tenantID, userID, role string, operator string) error
	ListTenants(ctx context.Context) ([]tenantcontract.TenantView, error)
}

// RoleBindings 是 C26 的角色写入投影。
//
// 为什么管理台必须同时写这一处：租户成员表（C27）回答「谁属于这个租户」，
// 而会话里的 `Roles` 来自 C26——两道门读的是**两处账**。只写 C27 的时候，
// 站点上授权返回 200、留痕也有，被授权的人重新登录仍是 `operator`，
// 进管理台 403。这不是"授权没生效"的错觉，而是
// **授权落到了没人读的那一处**。
//
// 本端口只做一件事：把角色写到会话真正读的地方。判断"该不该授"仍由
// C27 的成员关系与 C26 的角色目录各自负责，本站不重复判一遍。
type RoleBindings interface {
	GrantRole(ctx context.Context, subject, role string) error
}

// Agents 是 C31 的投影；Agent 本体与生命周期判定都在 C31。
//
// **有 ListAgents，但不是"列全库"**：清单的边界是**调用方
// 自己的租户**，由会话决定，请求里没有可自报的租户字段。C31 侧对应
// `ListTenant`（授权资源 `tenant:<id>`），而不是那条要求 `user_id` 的主体清单——
// 后者是用户站点的视角，拿它来当管理员视角等于替调用方挑一个"全能主体"。
//
// Get 用于动作前取当前装配版本（退役令牌绑版本）与存在性判定。
type Agents interface {
	Get(ctx context.Context, req agm.GetRequest) (agm.AgentDetail, error)
	Retire(ctx context.Context, req agm.RetireRequest) (agm.Result, error)
	Transit(ctx context.Context, req agm.TransitRequest) (agm.Result, error)
	// ListAgents 按租户列 Agent。
	ListAgents(ctx context.Context, req agm.TenantFilter) ([]agm.AgentSummary, error)
	// Progress 查退役 / 转态任务跑到哪一步（JobRequest 自带归属，C31 自己判）。
	Progress(ctx context.Context, req agm.JobRequest) (agm.Progress, error)
}

// ---- Agent 清单 ----

// AgentListRequest 按租户列 Agent。
//
// **没有租户字段**：列哪个租户由会话决定。让请求自报租户，等于把"能不能看
// 那个租户"交给调用方声明——5.19 口径 1 明确请求里不放可自报身份的字段，
// 这里照同一条规矩。多租户自助之后要看别的租户，那是一次带授权的显式动作，
// 不是给这个请求加一个可选参数。
type AgentListRequest struct {
	AuthRequest
	// States 只列这些生命周期状态（空 = 不限）。
	//
	// 收字符串而不是枚举：**生命周期的合法集只有一份**（C14 的八态，由 C31
	// 校验并回 `AGM-400-005`）。在这里再判一次，两处一旦不同就会出现
	// "控制台说这个状态非法、Agent 列表里明明有这个状态"。
	States []string `json:"states,omitempty"`
	// Keyword 名称或标识里的关键词。
	Keyword string `json:"keyword,omitempty"`
	// ExcludeTerminal 是否排除终态（`retired` / `discarded`）。
	ExcludeTerminal bool `json:"exclude_terminal,omitempty"`
	// Limit 本页最多几条（0 = 由 C31 取默认 50，上限同样由它截断）。
	Limit int `json:"limit,omitempty"`
}

// Validate 校验清单请求。
func (r AgentListRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if r.Limit < 0 {
		return ErrBadRequest.Clone().WithDetail("field", "limit").WithDetail("why", "不能为负")
	}
	if n := len([]rune(strings.TrimSpace(r.Keyword))); n > 64 {
		return ErrBadRequest.Clone().WithDetail("field", "keyword").
			WithDetail("length", n).WithDetail("why", "关键词超过 64 字：它是要去比对的，不是一句话")
	}
	return nil
}

// AgentListReply 一页 Agent 清单。
//
// **不报 `total`**：C31 的清单入口按"过滤后截断"返回，没有总数这个概念。
// 造一个「还有 N 条」需要一个额外的计数查询，而此刻没人需要它——
// 界面要的是"这一页有什么"，不是"一共有多少"。给不出的数字不编
// （要真做分页，那是 `ListTenant` 加游标的事，另立版）。
type AgentListReply struct {
	// TenantID 这一页属于哪个租户（会话租户，回给界面显示上下文）。
	TenantID string `json:"tenant_id"`
	// Items 清单行（C31 的摘要原样，字段来源见 `agm.AgentSummary`）。
	Items []agm.AgentSummary `json:"items"`
	// Limit 本页实际的条数上限（C31 的生效值）。
	Limit int `json:"limit"`
}

// ---- 异步动作的任务进度 ----

// TaskSource 任务来自哪个下游（两值冻结）。
//
// 任务标识是两个下游各自的命名空间，本站没有映射表——按「不复制任何本体」那条
// 边界，本组件不持有任务清单，所以「问谁」只能由调用方给出。给错不会越权：
// 下游照自己的归属判定回话，查不到就是查不到。
type TaskSource string

const (
	// TaskSourceAgent C31 Agent 管理器（退役 / 转态 / 复制）。
	TaskSourceAgent TaskSource = "agentmgr"
)

// Valid 是否两个已知下游之一。
func (s TaskSource) Valid() bool {
	return s == TaskSourceAgent
}

// ProgressRequest 查询一次异步管理动作的进度。
//
// 异步动作只有两个：导入执行（旧C70）与 Agent 退役 / 转态（C31）。两者的
// 回执都给了 `job_id`，但此前**没有任何入口能拿它去问**——回执交回的标识
// 没有对应的读取路径，管理员点了导入只能盯着一个字符串等到超时。
type ProgressRequest struct {
	AuthRequest
	// Source 任务来自哪个下游（见 TaskSource）。
	Source TaskSource `json:"source"`
	// JobID 下游回执里给的任务标识。
	JobID string `json:"job_id"`
}

// Validate 校验来源与任务标识。
func (r ProgressRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Source.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "source").WithDetail("value", string(r.Source)).
			WithDetail("why", "只接受 agentmgr 或 assetport")
	}
	if strings.TrimSpace(r.JobID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "job_id")
	}
	return nil
}

// ProgressView 一次异步动作的进度投影。
//
// **状态词原样回传，不翻译也不合并**：C31 的 `JobState` 与 旧C70 的 `JobState`
// 是两台不同的状态机（一个三值、一个四值）。替它们编一套共同词表，等于在
// 本站造第三个状态机——两家的语义哪天分化，这里就会给出一个谁都不认的中间态。
type ProgressView struct {
	// Source 任务来自哪个下游。
	Source TaskSource `json:"source"`
	// JobID 任务标识（下游原值）。
	JobID string `json:"job_id"`
	// Op 下游记录的动作名（`retire` / `transit` / `clone` / `import`，原样）。
	Op string `json:"op,omitempty"`
	// State 任务状态（**下游原词**）。
	State string `json:"state"`
	// Step 当前步骤（人可读）。
	Step string `json:"step,omitempty"`
	// Index / Total 进度计数，**只有 旧C70 有这个概念**。
	// 用指针而不是 0：`0/0` 会被读成「零步任务」，而真相是「这个下游不按步计数」。
	Index *int `json:"index,omitempty"`
	Total *int `json:"total,omitempty"`
	// AgentID 目标实例（C31 专有）。
	AgentID string `json:"agent_id,omitempty"`
	// NewAgentID 新建出来的实例（C31 的 `clone` 成功后才填）。
	NewAgentID string `json:"new_agent_id,omitempty"`
	// Terminal 下游是否已判该任务结束（`true` 之后不必再问）。
	//
	// **由下游的 `JobState.Terminal()` 给出**，不由本站比对状态词。两套状态机的
	// 词表不同（C31 三值、旧C70 四值），在本站写 `state == "succeeded" || state == "failed"`
	// 等于又造一份终态定义——下游哪天加一个 `cancelled` 或改一个词，
	// 这里会静默地把一个已经结束的任务当成还在跑。
	Terminal bool `json:"terminal"`
	// Message 进度说明或失败原因。
	Message string `json:"message,omitempty"`
	// UpdatedAt 下游记录的最后更新时刻。
	UpdatedAt time.Time `json:"updated_at"`
}

// ConfigChange 是经 旧C38 通道落配置的单点变更。
type ConfigChange struct {
	Path           string `json:"path"`
	Value          string `json:"value"`
	Reason         string `json:"reason"`
	Operator       string `json:"operator"`
	TenantID       string `json:"tenant_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
}

// ConfigReceipt 是 旧C38 通道的回执：旧值、新版本与指纹。
type ConfigReceipt struct {
	Old         string `json:"old"`
	New         string `json:"new"`
	Fingerprint string `json:"fingerprint"`
	Version     string `json:"version"`
}

// ConfigBatchReceipt 是批量发布的回执。
//
// **只有一个 Version / Fingerprint，不逐条重复**：N 条改动挤在同一个版本里
// 这件事必须在类型上看得出。若照 ConfigReceipt 的形状回带 N 份，读代码的人
// 会以为产生了 N 个版本——那恰好是这个批量入口要避免的事。
type ConfigBatchReceipt struct {
	Version     string `json:"version"`
	Fingerprint string `json:"fingerprint"`
	// Olds 各条改动**发布前**的旧值，与请求 changes 同序；空串 = 该叶子此前不存在。
	Olds []string `json:"olds"`
}

// ConfigChannel 是旧C38 通道的投影。
//
// 站点、CLI 与 API 共用这一条通道：端口后面就是旧C38，
// 不存在「只有站点能改」的配置项。Apply 失败即未生效——
// 调用方拿到的永远要么是完整回执，要么是一个错误。
type ConfigChannel interface {
	Get(ctx context.Context, path string) (string, bool, error)
	Apply(ctx context.Context, change ConfigChange) (ConfigReceipt, error)
	// ApplyBatch 把多条叶子改动**一次发布**：要么全成、要么全不成，且只产出一个版本号。
	//
	// 定为必选方法而不是可选断言：参数页「一次发布 = 一个版本」的语义全靠它。
	// 通道不支持批量时应当启动即失败，而不是让页面悄悄退化成 N 次单点 Apply——
	// 那种退化在界面上完全看不出来，只有事后数版本号才发现。
	//
	// changes 的 IdempotencyKey 必须全部相同（一个请求一个幂等键）：
	// 不一致即拒，否则「N 个版本伪装成 1 个」就无从发现。
	ApplyBatch(ctx context.Context, changes []ConfigChange) (ConfigBatchReceipt, error)
	// Rollback 回滚到指定版本（config.rollback 动作的唯一通道）。
	// Rollback 回滚到目标版。tenantID 必须由调用方带上：授权是租户隔离的，
	// 缺了它 C26 只能拒绝，旧C38 还会把那次拒绝误报成「授权服务不可用」。
	Rollback(ctx context.Context, targetVersion, reason, operator, tenantID, idempotencyKey string) (ConfigReceipt, error)
}

// ParamCatalogSource 参数目录来源（部署侧知识：有哪些项、默认值、值域）。
//
// 目录内容归装配层：默认值与值域来自各自组件的契约常量，只有装配层同时
// 认识四个模块。本组件只负责「按同一份 旧C38 通道读出当前值」并把它策展到界面上，
// 不自己攥一份参数表——两份表迟早会在某个默认值上分叉。
//
// 写侧（PublishParams）同样先问这份目录：**目录里没有的路径一律拒绝**。
// 参数页不是配置通配入口，能在这里改的只有目录列出来的那几项。
type ParamCatalogSource interface {
	ParamSpecs(ctx context.Context) ([]ParamSpec, error)
}

// MetricsSource 是 6.8 指标源的投影。
// 返回错误时本站必须整体报 ADC-503-005，绝不用部分字段拼一份「看起来完整」的态势。
type MetricsSource interface {
	Collect(ctx context.Context, window Window, granularity Granularity) (Snapshot, error)
}

// AuditSearch 是 C21 的检索投影。
type AuditSearch interface {
	Search(ctx context.Context, q auditcontract.SearchQuery) (auditcontract.SearchResult, error)
}

// Localizer 是 C29 的取词投影。
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
}

// Auditor 审计（C21）。方法名必须是 Emit。
type Auditor interface {
	Emit(ctx context.Context, e auditcontract.Event) error
}

// 供 旧C38 配置通道装配时引用，避免适配层拼错资源命名。
const ConfigResourcePrefix = "config:"

// ---- 对外服务 ----

// Service 是 C32 的对外契约。
//
// 所有入口共用判定起点：请求校验 → C26.ValidateSession → 管理员角色门槛 →
// 动作级授权（Act / SetConfig / SearchAudit 逐次问 C26）。
// 主体与租户不得从请求里的业务字段取得。
type Service interface {
	// Metrics 实时态势。指标源不可用整体报 ADC-503-005，绝不展示假数据。
	Metrics(ctx context.Context, req MetricsRequest) (Snapshot, error)
	// Act 执行管理动作；高危动作须先经 Confirm 取令牌。管理动作不自动重试。
	Act(ctx context.Context, req ActRequest) (ActResult, error)
	// SetConfig 走 旧C38 通道变更一个配置项；安全强制项只可开不可关。
	SetConfig(ctx context.Context, req SetConfigRequest) (ConfigResult, error)
	// ParamCatalog 读四个模块的参数目录与当前值。
	//
	// 读侧只有这一个入口；写侧有两条，但**判据只有一份**：
	// SetConfig 改单点、PublishParams 批量发布，两者都按目录的 ParamSpec
	// 校验值域，因此页面上显示的值域与提交时的判据同源。
	ParamCatalog(ctx context.Context, req AuthRequest) (ParamCatalogResult, error)
	// PublishParams 把参数页上的多处改动**一次发布**。
	//
	// 与 SetConfig 同一条旧C38 通道，差别只在版本粒度：这里 N 个叶子一个版本。
	// 目录归属（是不是这八项之一）与值域判据与 ParamCatalog / SetConfig 共用
	// 同一份 ParamSpec——页面只负责收窄输入，不判对错。
	//
	// 全部改动都等于当前值时拒绝发布：一个版本号必须对应一次真实变化，
	// 否则「回滚到上一版」会回出一个与当前完全相同的版本。
	PublishParams(ctx context.Context, req ParamPublishRequest) (ParamPublishResult, error)
	// Storage 读存储配置现状：文件投影（待生效）+ 运行时三槽。
	// DSN 与密钥绝不回传；环境变量锁定的槽只读。
	Storage(ctx context.Context, req AuthRequest) (StorageView, error)
	// StorageConfirm 为高危存储操作签发单次确认令牌（storage.* 命名空间，
	// 与经典动作、模型接入互不认领对方的令牌）。
	StorageConfirm(ctx context.Context, req StorageConfirmRequest) (StorageConfirmGrant, error)
	// StorageTest 连接探针：按参数真连接，不读环境变量、不写盘。
	StorageTest(ctx context.Context, req StorageTestRequest) (StorageTestResult, error)
	// StorageAct 执行一个存储写操作；预检不过不落盘，落盘即回执（重启后生效）。
	// pg_set 的新首管理员口令仅随本次回执显示一次。
	StorageAct(ctx context.Context, req StorageActRequest) (StorageActResult, error)
	// SearchAudit 检索审计与决策链记录；本站不裁剪字段、不缓存结果。
	SearchAudit(ctx context.Context, req SearchAuditRequest) (AuditPage, error)
	// Progress 查一次异步动作的进度（导入执行 / Agent 退役与转态）。
	//
	// 任务本体在下游，本站只做路由与转述：不缓存、不合并状态词、不替下游
	// 判断「这算完成了吗」。任务不存在一律 ADC-404-004。
	Progress(ctx context.Context, req ProgressRequest) (ProgressView, error)

	// ListAgents 按会话租户列 Agent。
	//
	// 判定顺序：**请求校验 → 会话 → 管理员门槛 → 动作级授权（read，
	// `admin:agents`）→ 委派 C31 的租户清单**。租户只来自会话。
	ListAgents(ctx context.Context, req AgentListRequest) (AgentListReply, error)

	// Confirm 为高危动作签发单次确认令牌（工程补充入口）。
	Confirm(ctx context.Context, req ConfirmRequest) (ConfirmGrant, error)
	// Services 读大模型与语音服务的当前配置（密钥只给来源，不给明文）。
	Services(ctx context.Context, req AuthRequest) (ServicesView, error)
	// ServiceTest 按表单参数真连一次大模型或语音服务，返回可用性与人读结论。
	ServiceTest(ctx context.Context, req ServiceTestRequest) (ServiceTestResult, error)
	// ServiceSave 保存大模型或语音服务配置并热重载（无需重启）。
	ServiceSave(ctx context.Context, req ServiceSaveRequest) (ServiceSaveResult, error)
	// Health 必需端口与软端口分别报告。
	Health() health.Report
}

func validateIdempotency(key string) error {
	k := strings.TrimSpace(key)
	if k == "" {
		return ErrBadRequest.Clone().WithDetail("field", "idempotency_key")
	}
	if len([]byte(k)) > MaxIdempotencyKeyBytes {
		return ErrBadRequest.Clone().WithDetail("field", "idempotency_key").WithDetail("why", "幂等键过长")
	}
	return nil
}
