// Package contract 定义 **C33 用户站点**（User Portal）的接口契约。
//
// 契约来源：设计文档 5.19（C33 契约卡）+ 6.15.2（站点能力）+
// 6.15.3（与 C15 的边界）+ 6.15.4（认证、授权、越权与审计）。
//
//   - 职责：终端用户的注册登录、账号与偏好、Agent 清单与生命周期入口、
//     专家经验原始资料录入，以及三类资产的导入导出入口
//   - 对外接口：Register / Login；ListAssets；SubmitExperience；Portability；
//     SetPrefs；JobStatus。工程补充 Logout / StartCreate / AnswerCreate /
//     CommitCreate / RetireAgent / GetPrefs；
//     **补 `UpdateAgent` / `TransitAgent`**：C31 的
//     `Update`（命名 / 描述）与 `Transit`（启停）一直存在，用户站点此前
//     只暴露了 `Retire`——清单里的 Agent 能看、能退役，却不能起名、不能
//     停用再启用。补的是投影，不是新判据：状态机表仍在 C14、名字长度
//     上限仍在 C31，本站一个都不复制
//   - 错误码：USP-403-001 未登录或越权；USP-422-002 经验为空或超容量；
//     USP-415-003 媒体格式不支持；USP-409-004 注册冲突；USP-503-005 依赖不可用
//   - 超时：页面与查询 5s；经验录入 60s；导入导出 900s（异步）。
//     写操作不自动重试，提交类一律携带幂等键
//   - 降级：失败不清空调用方手中的草稿；语音转写不可用或失败时保留原件并标记
//     pending_transcript；资产归属判定失败即拒绝，绝不 fail-open
//
// # 四条边界，决定了本组件的全部形状
//
// 一、**C33 不持有第二套资产台账**。Agent 从 C31 读，经验从 C08 读，任务进度
// 从旧C70 / C31 读。本组件自有 Store 只保存三样别处没有的事实：语言偏好、
// 幂等记录、「谁通过本站提交了哪个任务」的绑定。任务状态不复制进绑定；
// 只有旧C70 的同步 Export 没有下游任务号，才由本站生成一个已完成 JobRef 投影。
//
// 二、**C33 不自建认证，也不复制会话**。注册、登录、注销、会话校验全部委派
// C26；注册成功只创建账号，不自动发会话，调用方随后显式 Login。注册角色冻结为
// operator，站点绝不授管理员角色。Accounts.RegisterAccount 必须具备原子的
// 「不存在才创建」语义：先 HasAccount 再 CreateAccount 在并发下会让后一次注册
// 覆盖前一次的口令，而两次调用看起来都可能成功。
//
// 三、**下游没有归属事实时，不猜**。C08 的记录按 Author + TenantID 过滤；
// 旧C70 / C31 的进度没有足够归属信息，因此先查本站 JobBinding，再查下游。
// C11 当前只有 List(mode, domain)，既没有按主体列包入口，PackageMeta 也没有
// 可用于安全判定的归属字段。因此 Assets.PackagesAvailable 本版恒为 false，
// Packages 为空并附 PackagesReason；绝不把全库包清单冒充成当前用户的资产。
//
// 四、**失败不清草稿，口令不留痕**。请求按值传入，失败后调用方仍持有原请求，
// 本站不另建第二套表单存储。口令、会话令牌与确认令牌不得进入错误详情、
// 审计 Details、JobBinding 或自有 Store。审计只记录动作、对象标识与结果。
//
// # 与 C15 / C31 / 旧C70 的分工
//
// C15 管「怎么用单个 Agent」，C33 管「怎么管我的账号与资产」。这里只提供
// C31 的创建与退役入口，不实现对话、执行、材料或决策链能力；导入只允许
// create，overwrite / merge 不由本站代为发起。退役要求调用方提供 C31 的
// confirm_token 并显式确认，本站不代发高危确认令牌。
package contract

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	ext "github.com/aei/aei/internal/expertise/distiller/contract"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ident"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Component 组件编号。
const Component = "C33"

// Domain 错误码域。
const Domain = "USP"

// 契约卡声明的阈值与指标。
const (
	TimeoutQuery       = 5 * time.Second
	TimeoutExperience  = 60 * time.Second
	TimeoutPortability = 15 * time.Minute

	MetricSignupTotal      = "aei_portal_signup_total"
	MetricExperienceTotal  = "aei_portal_experience_submit_total"
	MetricMediaUploadTotal = "aei_portal_media_upload_total"
	MetricDistillTotal     = "aei_portal_distill_total"
	MetricConfirmTotal     = "aei_portal_distill_confirm_total"
	MetricJobTotal         = "aei_portal_job_total"
	MetricDeniedTotal      = "aei_portal_denied_total"
	MetricLocaleActive     = "aei_portal_locale_active"
	DefaultListLimit       = 50
	MaxListLimit           = 200
	MinPasswordLength      = 12
	MaxPasswordLength      = 128
	MaxUsernameLength      = 128
	RegisterRole           = "operator"
	MaxIdempotencyKeyBytes = 256
)

// PackagesUnavailableReason 是 assets.packages 当前不可用的唯一说明。
//
// 这里故意写明「缺入口」而不是「暂无技能包」：前者是能力事实，后者是数据结论。
// 把两者混成一句，用户会以为自己真的没有包，而真相是系统无法安全地列出他的包。
//
// 文案里**不得出现组件编号**：这段字符串原样进
// API 响应（packages_reason），黑盒实测「C11」直接到了调用方手里。编号是
// 实现语言——管理台与日志拿它排查没问题，门户可见字段里出现只会让
// 用户去问「C11 是什么」。哪个组件缺入口，由本注释与实现层自己说。
const PackagesUnavailableReason = "技能包按主体列出的入口尚未提供；为避免泄露全库清单，本段不提供数据"

// 契约卡定义的错误码（五枚）。
var (
	// ErrDenied 未登录或越权访问他人资产。归属判定失败也走拒绝，绝不 fail-open。
	ErrDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 1), "未登录或越权访问他人资产").AsRetryable(false)
	// ErrExperienceInvalid 经验内容为空或超出 C08 的容量上限。
	// 容量上限直接复用 raw.MaxContentBytes，本包不另设第二套数值。
	ErrExperienceInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "经验内容为空或超出容量限制").AsRetryable(false)
	// ErrUnsupportedMedia 语音或文件格式不支持。Details["content_type"] 只带媒体类型。
	ErrUnsupportedMedia = errors.New(errors.NewCode(Domain, errors.UnsupportedMedia, 3), "语音或文件格式不支持").AsRetryable(false)
	// ErrRegisterConflict 注册信息冲突。账号是否已存在由 C26 的原子注册入口判定。
	ErrRegisterConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 4), "注册信息冲突（账号已存在）").AsRetryable(false)
	// ErrDependencyUnavailable 必需依赖不可用。不得用空清单或假默认值掩盖。
	ErrDependencyUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 5), "依赖服务不可用").AsRetryable(true)
)

// 工程补充错误码（七枚）。
var (
	// ErrBadRequest 请求形状或参数非法。
	ErrBadRequest = errors.New(errors.NewCode(Domain, errors.BadRequest, 6), "请求非法").AsRetryable(false)
	// ErrNotFound 对象不存在；他人的任务在归属判定时按 ErrDenied 拒绝。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 7), "对象不存在").AsRetryable(false)
	// ErrIdempotencyConflict 同一主体把同一幂等键用于不同内容。
	ErrIdempotencyConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 8), "幂等键已用于不同内容").AsRetryable(false)
	// ErrBadCredential 凭据无效、会话过期或已注销。缺失 session_token 走 ErrMissingSession。
	ErrBadCredential = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 9), "凭据无效或会话过期").AsRetryable(false)
	// ErrBadPreference locale 未登记、通知渠道非法或偏好补丁为空。
	ErrBadPreference = errors.New(errors.NewCode(Domain, errors.Unprocessable, 10), "偏好设置非法").AsRetryable(false)
	// ErrPortUnavailable 必需端口未装配，Details["port"] 必须点名。
	ErrPortUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 11), "必需端口未装配").AsRetryable(true)
	// ErrMissingSession 请求未携带会话令牌——「没拿凭据来」，不是「拿了对的凭据却无效」。
	//
	// 与 ErrBadCredential 分工：前者只需**引导登录**，
	// 后者要**提示会话已失效并清理本地令牌**；两者混成一枚，客户端就无法只对
	// 真失效做登出。码不跨组件域合并——`HTTP`/`USP` 各是组件域，收敛的是
	// **语义与文案**：本码与站点层 `HTTP-401-002` 同为「缺少会话令牌」。
	ErrMissingSession = errors.New(errors.NewCode(Domain, errors.Unauthenticated, 12), "缺少会话令牌").AsRetryable(false)
	// ErrConfirmStale 确认时看到的实例版本已经不是当前版本。
	//
	// 退役是终态：用户看到的是 v7、执行时已经是 v8，那个令牌回答的问题
	// （"你要退的是哪一版"）就答错了。这不是"令牌错了"，所以不复用
	// `ErrBadCredential`——前者该提示"刷新后重来"，后者该提示"重新登录"。
	ErrConfirmStale = errors.New(errors.NewCode(Domain, errors.Conflict, 13), "确认的内容与当前实例不符").AsRetryable(false)
)

// ExperienceKind 经验录入形态。
type ExperienceKind string

const (
	ExperienceText  ExperienceKind = "text"
	ExperienceVoice ExperienceKind = "voice"
)

// Valid 是否为合法录入形态。
func (k ExperienceKind) Valid() bool {
	switch k {
	case ExperienceText, ExperienceVoice:
		return true
	}
	return false
}

// NeedsMedia 该形态是否以 media_ref 为本体（即一切非文字形态）。
func (k ExperienceKind) NeedsMedia() bool { return k.Valid() && k != ExperienceText }

// JobState 站点任务状态（四值，冻结）。
//
// 旧C70 的 cancelled 在本视图中归入 failed，并保留原 Message；本站没有取消入口，
// 不虚构一个调用方无法产生的第五态。
type JobState string

const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
)

// Valid 是否为合法任务状态。
func (s JobState) Valid() bool {
	switch s {
	case JobQueued, JobRunning, JobSucceeded, JobFailed:
		return true
	}
	return false
}

// Terminal 是否终态。
func (s JobState) Terminal() bool { return s == JobSucceeded || s == JobFailed }

// TranscriptState 语音文本化状态（语音转写是否已完成）。
type TranscriptState string

const (
	TranscriptNotRequired TranscriptState = "not_required"
	TranscriptReady       TranscriptState = "ready"
	TranscriptPending     TranscriptState = "pending_transcript"
)

// JobSource 任务进度的权威来源。
type JobSource string

const (
	JobSourceAgentMgr JobSource = "agentmgr" // C31
)

// allowedMediaTypes 是媒体白名单的唯一落点。
// 文本与语音分开判，避免拿 text/plain 去上传一段录音。
var allowedMediaTypes = map[string]bool{
	"audio/mpeg":  true,
	"audio/wav":   true,
	"audio/x-wav": true,
	"audio/mp4":   true,
	"audio/webm":  true,
	"audio/ogg":   true,
}

// MediaTypeSupportedFor 按录入形态判媒体类型是否受支持。
// 只支持语音媒体：拿 image/png 或 text/plain 传语音都是同一种错。
func MediaTypeSupportedFor(kind ExperienceKind, contentType string) bool {
	if kind != ExperienceVoice {
		return false
	}
	return MediaTypeSupported(contentType)
}

// MediaTypeSupported 报告语音媒体类型是否受支持。
// 比较前去参数并转小写：audio/wav; codecs=1 与 audio/wav 是同一个容器类型。
func MediaTypeSupported(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return allowedMediaTypes[ct]
}

// NormalizeMediaType 返回用于比较与落盘的媒体类型。
func NormalizeMediaType(contentType string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
}

// Fingerprint 计算幂等请求的内容指纹。
// 调用方只传非敏感字段；口令、会话令牌与确认令牌绝不得传入。
func Fingerprint(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

// NormalizeUsername 归一化本地账号名：去首尾空白并转小写。
// C26 的账号键是字符串，本站统一在入口归一，避免 User 与 user 变成两个账号。
func NormalizeUsername(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// EffectiveLimit 返回清单条数；超出上限截断而不是报错。
func EffectiveLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultListLimit
	case limit > MaxListLimit:
		return MaxListLimit
	}
	return limit
}

// ---- 认证请求与视图 ----

// AuthRequest 是所有登录后入口共有的认证信息。
// 主体与租户只从 C26 校验后的 Session 取，请求里没有 user_id / tenant_id 供调用方冒称。
type AuthRequest struct {
	SessionToken string `json:"session_token"`
	TraceID      string `json:"trace_id,omitempty"`
}

// Validate 缺失会话即拒绝——按「未登录」的 401 语义：
// 空令牌是「没拿凭据来」，不是「拿了对的凭据却越了权」；两者混在 403 里，
// 客户端就只能对每个 403 都做一次登出——多数情况下恰好没错，直到某天
// 有人把「该刷新会话」做成了「提示无权限」。
//
// **再细分一层**：同样是 401，「没拿凭据来」与「拿的凭据
// 已失效」也要分开——前者引导登录即可，后者必须清掉本地那份失效令牌。空令牌
// 走 ErrMissingSession，令牌在但无效仍由 impl 层返回 ErrBadCredential。
func (r AuthRequest) Validate() error {
	if strings.TrimSpace(r.SessionToken) == "" {
		return ErrMissingSession.Clone().WithDetail("field", "session_token")
	}
	return nil
}

// RegisterRequest 注册本地账号。注册不自动登录。
type RegisterRequest struct {
	Username       string `json:"username"`
	Password       string `json:"password"`
	TenantID       string `json:"tenant_id"`
	IdempotencyKey string `json:"idempotency_key"`
	TraceID        string `json:"trace_id,omitempty"`
}

// Validate 校验注册请求；任何错误详情都不回带口令。
func (r RegisterRequest) Validate() error {
	u := NormalizeUsername(r.Username)
	if u == "" {
		return ErrBadRequest.Clone().WithDetail("field", "username").WithDetail("why", "账号名不能为空")
	}
	// 形态判据只有一份，在 platform/ident。
	//
	// 为什么要判：账号名会进审计的 `Subject`、导出件与集成面的 `username`。
	// 报告里的 `<script>xaad1</script>` 此前一路 201，还被原样回显在响应体里。
	// 判据放在 platform 而不是这里，是为了让 C26 的铸造口问同一句话——
	// 两处各写一份白名单，早晚分叉（教训 125）。
	if err := ident.AccountName(u); err != nil {
		return ErrBadRequest.Clone().WithDetail("field", "username").WithDetail("why", err.Error())
	}
	if len([]rune(r.Password)) < MinPasswordLength || len([]rune(r.Password)) > MaxPasswordLength {
		return ErrBadRequest.Clone().WithDetail("field", "password").
			WithDetail("why", "口令长度须在 12—128 个字符之间")
	}
	if strings.TrimSpace(r.TenantID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "tenant_id")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// Account 是注册结果；它不含会话，也不含任何口令或散列。
type Account struct {
	Username     string    `json:"username"`
	TenantID     string    `json:"tenant_id"`
	Roles        []string  `json:"roles"`
	RegisteredAt time.Time `json:"registered_at"`
}

// LoginRequest 登录。TenantID 可空；若给出，必须与 C26 会话租户一致。
type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TenantID string `json:"tenant_id,omitempty"`
	TraceID  string `json:"trace_id,omitempty"`
	// OIDCToken IdP 签发的 ID Token。给了它就走外部身份
	// （CredOIDC，Payload 键冻结为 `id_token`），username/password 不参与；
	// 没给则走本地口令。**二选一**：两者同给视为非法——同一请求里两套
	// 凭据不是兼容，是排障时不知道走了哪条路的形状。
	OIDCToken string `json:"oidc_token,omitempty"`
}

// Validate 校验登录请求。
func (r LoginRequest) Validate() error {
	if r.OIDCToken != "" {
		if r.Username != "" || r.Password != "" {
			return ErrBadCredential.Clone().WithDetail("why", "oidc_token 与用户名口令只能二选一")
		}
		return nil
	}
	if NormalizeUsername(r.Username) == "" || r.Password == "" {
		return ErrBadCredential.Clone().WithDetail("why", "用户名或口令为空")
	}
	return nil
}

// Session 是 C26 会话的站点投影。
type Session struct {
	Subject   string    `json:"subject"`
	TenantID  string    `json:"tenant_id"`
	Roles     []string  `json:"roles"`
	ExpiresAt time.Time `json:"expires_at"`
	Token     string    `json:"token"`
}

// LogoutRequest 注销当前会话。
type LogoutRequest struct{ AuthRequest }

// ---- 资产与 Agent 入口 ----

// AssetsRequest 查询当前主体的资产清单。
type AssetsRequest struct {
	AuthRequest
	Limit int `json:"limit,omitempty"`
	// RawCursor 原始资料清单的翻页游标，从上一页响应的
	// `raw_records_next_cursor` 原样带回。**只对原始资料有效**：
	// Agent 清单按 UpdatedAt 降序、排序键可变，键集游标做不到不丢不重，
	// 所以那边只提供 limit + has_more，不提供翻页。
	// 认不出的游标按 USP-400-006 拒——悄悄从第一页开始给，等于让调用方
	// 以为自己翻到了第二页。
	RawCursor string `json:"raw_cursor,omitempty"`
}

// Validate 校验清单请求。
func (r AssetsRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if r.Limit < 0 {
		return ErrBadRequest.Clone().WithDetail("field", "limit").WithDetail("why", "不能为负")
	}
	if r.RawCursor != "" {
		if _, _, ok := DecodeRawCursor(r.RawCursor); !ok {
			return ErrBadRequest.Clone().WithDetail("field", "raw_cursor").
				WithDetail("why", "游标认不出（只能从上一页的 raw_records_next_cursor 原样带回）")
		}
	}
	return nil
}

// ---- 原始资料清单的键集游标----
//
// 排序键是 (CreatedAt, ID)，与 C08 存储层的比较子**同向同序**（升序、
// 同刻按 id 升序、顺序稳定）。键集游标之所以在这里可行而在 Agent 清单上
// 不可行，是因为这份清单 append-only：新记录只会排到末尾，历史区间的
// 相对顺序永不变——翻页不丢不重靠的就是这一条。
//
// 游标里不装别的：装得越多，「下一页从哪开始」就越有两套说法。

// EncodeRawCursor 把「上一页最后一条」的位置编成游标。
func EncodeRawCursor(after time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(strconv.FormatInt(after.UnixNano(), 10) + "/" + id))
}

// DecodeRawCursor 解游标；任何一处不认都回 ok=false。
//
// 不返回 error 而返回 ok：调用方只有一个处置（400），错误文本给不出
// 比「认不出」更多的信息，给了也是编。
func DecodeRawCursor(s string) (after time.Time, id string, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", false
	}
	parts := strings.SplitN(string(raw), "/", 2)
	if len(parts) != 2 || parts[1] == "" {
		return time.Time{}, "", false
	}
	ns, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, "", false
	}
	return time.Unix(0, ns).UTC(), parts[1], true
}

// AgentScope 是本站持有的「Agent ↔ 经验归属域 ↔ 专业范围」投影。
//
// 为什么需要它：Agent 的显示名可以改、未命名助手的显示名还带创建时间，
// 拿名字当经验归属域会在改名后断链。这里在首次为某个 Agent 录经验时
// 固定它的 domain（人可读，不含机器标识），并把 agent_id 写进经验元数据；
// 改名、重启都不影响归属。专业范围标签也随这份投影持久化。
type AgentScope struct {
	AgentID            string    `json:"agent_id"`
	UserID             string    `json:"user_id"`
	TenantID           string    `json:"tenant_id,omitempty"`
	Domain             string    `json:"domain"`
	Specialties        []string  `json:"specialties,omitempty"`
	SpecialtySource    string    `json:"specialty_source,omitempty"` // llm | keyword
	SpecialtyUpdatedAt time.Time `json:"specialty_updated_at,omitempty"`
	ExperienceCount    int       `json:"experience_count"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Assets 是当前主体的资产视图，不是一份新台账。
type Assets struct {
	Agents      []agm.AgentSummary `json:"agents,omitempty"`
	AgentScopes []AgentScope       `json:"agent_scopes,omitempty"`
	Packages    []pkg.PackageMeta  `json:"packages,omitempty"`
	RawRecords  []raw.Record       `json:"raw_records,omitempty"`
	// RecordContents 本页经验的可读正文预览（按 record_id 索引，文字取原件、语音取转写）。
	// C08 的清单只给元数据，用户站点的「已录入经验」需要它才能显示具体内容。
	RecordContents map[string]string `json:"record_contents,omitempty"`

	// PackagesAvailable=false 时 Packages 必须为空，Reason 必须非空。
	// 不用空数组单独表达「没有包」，因为它同时也可能是「无法安全列包」。
	PackagesAvailable bool   `json:"packages_available"`
	PackagesReason    string `json:"packages_reason,omitempty"`

	// AgentsHasMore Agent 清单「按当前 limit 还有没有更多」。
	//
	// 三态：true=还有（调大 limit 可见）；false=没有了；**nil=探测不可达**——
	// limit 顶到 C31 的读取上限（MaxListLimit=200）时，下游给不出第 limit+1 条，
	// 这时写 false 是编一个「没有了」，所以留 nil（JSON 里字段缺席）。
	AgentsHasMore *bool `json:"agents_has_more,omitempty"`

	// RawRecordsHasMore 原始资料按当前 limit 还有没有更多。
	// 两态就够：C08 的 limit+1 探测在任何 limit 下都可达（它的 limit 不过上限闸）。
	RawRecordsHasMore bool `json:"raw_records_has_more"`
	// RawRecordsNextCursor 下一页的游标。**只在 HasMore 为真时给出**——
	// 没有下一页时不编一个游标。
	RawRecordsNextCursor string `json:"raw_records_next_cursor,omitempty"`
}

// StartCreateRequest 发起 C31 的对话式创建；没有任何装配字段。
type StartCreateRequest struct {
	AuthRequest
	Locale string `json:"locale,omitempty"`
	Intent string `json:"intent,omitempty"`
}

// Validate 校验创建请求。
func (r StartCreateRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	// 意图为空（含纯空白）即拒：界面那颗「开始
	// 创建」键在意图为空时是禁用的（CreateAgent.tsx），API 放行的话直连
	// 调用方就能造出「开了会话却一句话都没说」的空壳——界面拦了 API 不拦，
	// 两边迟早分叉。只拦本站入口、不动 agentmgr 的「intent 可空」：
	// C14 把空意图当合法开局（先提问再对话）是它自己的语义，站点不继承。
	if strings.TrimSpace(r.Intent) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "intent").WithDetail("why", "意图为空：创建入口只接受一句自然语言意图")
	}
	if len([]rune(r.Intent)) > 2000 {
		return ErrBadRequest.Clone().WithDetail("field", "intent").WithDetail("why", "意图超过 2000 字")
	}
	return nil
}

// AnswerCreateRequest 回答创建对话的一轮。
//
// 只有「会话 + 这一句」：没有槽位、没有模块、没有装配描述。
// 这一条是站点侧**不能有特权入口**的落点——界面能做的事，
// 与 C14 允许任何调用方做的事，是同一件事
type AnswerCreateRequest struct {
	AuthRequest
	SessionID string `json:"session_id"`
	// Utterance 用户这一轮的原话。
	Utterance string `json:"utterance,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
}

// Validate 只查本站自己的字段。
//
// 「话语与跳过二选一且不可同时」这一条**不在本站再写一遍**：
// `cre.AnswerRequest.Validate` 里已经有一份，两处各写一遍就是
// 一个判定两处实现，而两处迟早会在某个边界上分叉（例如这一处允许全空白、
// 那一处不允许）。本站查到「会话标识为空」即可，剩下的交给 C14 判
func (r AnswerCreateRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.SessionID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "session_id")
	}
	return nil
}

// CommitCreateRequest 提交创建（**用户确认位必填**）。
type CommitCreateRequest struct {
	AuthRequest
	SessionID string `json:"session_id"`
	Confirmed bool   `json:"confirmed"`
	// Bindings 装配输入（五类绑定）。空则用**部署形态的绑定**（见 impl 注释）。
	//
	// 为什么允许空：模型、模板这两件事是部署形态的事实，不是 C14 编的默认值
	// ——模型取本机当前配置的对话模型，没配才是单机开箱的 echo 占位；
	// 模板是 `aei seed` 投放的那一份。站点把这份事实原样交给 C14，并在审计里
	// 记下「绑定来自部署形态」——记下来源的默认值可核对，不记来源的默认值才叫「编」
	//
	// **部署绑定在每次提交时取值**：模型配置可热重载，
	// 若在构造期取一份值，配置改了、新建的 Agent 还是老模型。
	Bindings rtm.Bindings `json:"bindings,omitempty"`
	// Name 顺手给这个 Agent 起个名字。
	//
	// 为什么放在站点这一层而不是 C14 的 `CommitRequest` 里：名字**不是装配事实**。
	// C14 的十二槽描述的是「它做什么、拿什么做、做出什么、送到哪」，名字是身份标签，
	// 进了槽位模型就得跟着进 `MissingOptional`／预览／指纹——而名字改了不该让
	// 装配指纹变一次（那会让「改个名字」看起来像「重新装配」）。
	//
	// 所以这里是**站点自己的一次两步组合**：C14 建实例 → C31 写名字。
	// 两步之间没有事务，名字写失败时创建**不回滚**（回滚会让用户重试、
	// 建出第二个 Agent，比「名字没存上」坏得多），结果如实放在 `NameStatus` 里。
	Name    string `json:"name,omitempty"`
	TraceID string `json:"trace_id,omitempty"`
}

// 命名的三种结局。用状态位而不是一个 bool：
// 「没填名字」与「填了但没存上」在界面上是两件事，前者什么都不用说，
// 后者要给出原因与去处（资产页改名）。一个 bool 会把两件事压成一件。
const (
	// NameStatusNone 用户没填名字（照旧是「未命名」，去资产页补）。
	NameStatusNone = "none"
	// NameStatusSaved 名字已存上（清单里立刻能看到）。
	NameStatusSaved = "saved"
	// NameStatusFailed 创建成功、名字没存上（重名或下游不可用），原因在 `NameError`。
	NameStatusFailed = "failed"
)

// CreatedAgent 提交创建的回执。
//
// 嵌入 `cre.AgentInstance` 而不是逐字段抄一遍：那些字段的权威在 C14，
// 抄一份就意味着 C14 加一个字段时这里要跟着改，而漏改的表现是
// 「界面上少了一行，没人知道少了」。
type CreatedAgent struct {
	cre.AgentInstance
	// NameStatus 命名结局（none / saved / failed，见上面三个常量）。
	NameStatus string `json:"name_status"`
	// NameError 名字没存上时给人读的一句话（含「去资产页改名」的去处提示）。
	NameError string `json:"name_error,omitempty"`
}

// Validate 校验提交请求。
func (r CommitCreateRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.SessionID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "session_id")
	}
	if !r.Confirmed {
		return ErrBadRequest.Clone().WithDetail("field", "confirmed").
			WithDetail("why", "未确认不落实例：确认位必须为 true")
	}
	if name := agm.NormalizeName(r.Name); name != "" {
		// **长度用 C31 的同一个常量**（`agm.MaxNameLength`），不在这里写 64：
		// 两处各写一个数就是两份副本，改一处漏一处时，界面能填进去、
		// C31 一定拒（教训 116 的老形状）。规范化的规则也用 C31 的：
		// 空白折叠之后再数长度，否则「六十四个字加三个空格」在这里过、
		// 到 C31 超限，用户看到的是一个「提交了才知道」的 64 字上限。
		if len([]rune(name)) > agm.MaxNameLength {
			return ErrBadRequest.Clone().WithDetail("field", "name").
				WithDetail("why", fmt.Sprintf("名称过长（最多 %d 个字）", agm.MaxNameLength))
		}
	}
	return nil
}

// ConfirmRetireRequest 退役前的确认。
//
// 为什么需要这一步：退役要的令牌回答的是"你知道自己在退哪一版、清不清数据"，
// 而不是"你知道自己的口令"。在此之前，界面把一个 `type=password` 的输入框
// 标成"当前账号口令"、原样塞进 `confirm_token` ——它永远对不上 C31 的令牌，
// 于是**门户上没人退得掉自己的 Agent**（实测 `AGM-400-006`）。
type ConfirmRetireRequest struct {
	AuthRequest
	AgentID   string `json:"agent_id"`
	PurgeData bool   `json:"purge_data"`
}

// Validate 校验确认请求。
func (r ConfirmRetireRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	return nil
}

// ConfirmRetireReply 确认回执：把"你要退的是哪一版"摆到台面上。
//
// 令牌本身**不是秘密**（它由实例标识 + 版本 + 清理意图派生），所以可以直接
// 回给浏览器；它防的是"拿着一份过期的页面去执行终态动作"，不是防伪造。
type ConfirmRetireReply struct {
	Token     string    `json:"confirm_token"`
	AgentID   string    `json:"agent_id"`
	Name      string    `json:"name,omitempty"`
	Version   int       `json:"version"`
	PurgeData bool      `json:"purge_data"`
	ExpiresAt time.Time `json:"expires_at"`
}

// RetireAgentRequest 退役入口。
//
// **修正了这句话的含义**：令牌仍由 C31 的派生规则产生
// （实例 + 当前装配版本 + 是否清数据），但站点不再"什么都不做"——它经
// `PrepareRetire` 取当前版本、把令牌与版本一起交给界面，并在提交时核
// 这个令牌是不是**当前版本**该有的那个。原话"本站不代发确认令牌"曾被实现
// 理解成"界面随便填什么就转什么"，于是那个输入框里放的是账号口令。
type RetireAgentRequest struct {
	AuthRequest
	AgentID        string `json:"agent_id"`
	ConfirmToken   string `json:"confirm_token"`
	PurgeData      bool   `json:"purge_data"`
	Confirmed      bool   `json:"confirmed"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key"`
}

// Validate 高危动作必须同时带令牌与显式确认。
func (r RetireAgentRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if strings.TrimSpace(r.ConfirmToken) == "" || !r.Confirmed {
		return ErrBadRequest.Clone().WithDetail("field", "confirm_token").
			WithDetail("why", "退役必须同时提供 confirm_token 与 confirmed=true")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// UpdateAgentRequest 给 Agent 起名 / 改描述。
//
// 只透传 C31 `Update` 的身份与描述两个补丁位——**不接受 `config`**：
// 业务配置经旧C38 有自己的发布与回滚，站点把那份 JSON 原样递进来
// 等于替用户绕过了那道审批。名字与描述是本组件 Profile 的事，
// 不经任何审批、也构不成装配变更。
type UpdateAgentRequest struct {
	AuthRequest
	AgentID     string  `json:"agent_id"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	// Reason 变更原因（必填：与 Retire 同一条规矩——4.7 要求留痕含原因）。
	Reason  string `json:"reason"`
	TraceID string `json:"trace_id,omitempty"`
}

// Validate 只查本站自己的字段。
//
// 「名字长度上限」「补丁不能为空」都在 C31 的 `Patch.Validate` 里，
// 本站不复制那两份判据——复制的那天起，「站点放进去了、C31 拒掉」
// 与「站点提前拦了、报错码是 USP 的」两种行为就开始分叉。
func (r UpdateAgentRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason")
	}
	if r.Name == nil && r.Description == nil {
		return ErrBadRequest.Clone().WithDetail("field", "name").
			WithDetail("why", "至少给 name / description 之一")
	}
	return nil
}

// TransitAgentRequest 启动 / 停用。
//
// `to` 的合法值与「能不能从当前状态过去」都是 C14 那张唯一的表的事，
// 本站只查「给了没有」；`draft` 不是转换目标同样由 C31 转给 C14 判。
// **启动（to=active）要的试跑门禁不在本站**：`ready` 才是试跑的产物，
// active 的准入由 C14 状态机把着，本站不代跑也不收自报结论。
type TransitAgentRequest struct {
	AuthRequest
	AgentID string `json:"agent_id"`
	// To 目标状态（用户站点只开放 active / suspended 两值：界面上
	// 「启动 / 停用」两个动作对应的就是这两个目标；其余转换走各自的
	// 专属入口——ready 归创建试跑、retired 归退役）。
	To             string `json:"to"`
	Reason         string `json:"reason"`
	IdempotencyKey string `json:"idempotency_key"`
	DryRunPassed   *bool  `json:"dry_run_passed,omitempty"`
	TraceID        string `json:"trace_id,omitempty"`
}

// Validate 只查本站自己的字段；状态合法性交 C31 / C14 判。
func (r TransitAgentRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "agent_id")
	}
	// 站点只发这两个目标：别的值不是「不认识」，是「本站不提供那个动作」——
	// 与 C31 的八态枚举校验是两回事，这里拦的是调用面，不是状态机。
	if r.To != "active" && r.To != "suspended" {
		return ErrBadRequest.Clone().WithDetail("field", "to").
			WithDetail("value", r.To).
			WithDetail("why", "用户站点只提供启动（active）与停用（suspended）")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "reason")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// ---- 经验录入 ----

// ExperienceRequest 录入一条文字或语音经验。
// MediaRef 是已上传对象的引用；SourceRef 是来源说明，只进 metadata，不能替代媒体。
// AgentID 给出归属的 Agent；有它时 domain 由本站稳定投影决定，改名也不断链。
type ExperienceRequest struct {
	AuthRequest
	AgentID        string         `json:"agent_id,omitempty"`
	Kind           ExperienceKind `json:"kind"`
	Content        string         `json:"content,omitempty"`
	MediaRef       string         `json:"media_ref,omitempty"`
	SourceRef      string         `json:"source_ref,omitempty"`
	ContentType    string         `json:"content_type,omitempty"`
	Domain         string         `json:"domain"`
	IdempotencyKey string         `json:"idempotency_key"`
}

// Validate 按形态校验内容，容量直接沿用 C08。
func (r ExperienceRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Kind.Valid() {
		return ErrBadRequest.Clone().WithDetail("field", "kind").WithDetail("value", string(r.Kind))
	}
	if strings.TrimSpace(r.Domain) == "" && strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "domain")
	}
	if len(r.Domain) > raw.MaxDomainLen {
		return ErrExperienceInvalid.Clone().WithDetail("field", "domain")
	}
	if err := validateIdempotency(r.IdempotencyKey); err != nil {
		return err
	}
	switch r.Kind {
	case ExperienceText:
		if strings.TrimSpace(r.Content) == "" {
			return ErrExperienceInvalid.Clone().WithDetail("field", "content")
		}
		if r.MediaRef != "" {
			return ErrBadRequest.Clone().WithDetail("field", "media_ref").WithDetail("why", "文字经验不接受 media_ref")
		}
		if len([]byte(r.Content)) > raw.MaxContentBytes {
			return ErrExperienceInvalid.Clone().WithDetail("field", "content").
				WithDetail("max_bytes", raw.MaxContentBytes)
		}
		if ct := NormalizeMediaType(r.ContentType); ct != "" && ct != "text/plain" {
			return ErrUnsupportedMedia.Clone().WithDetail("content_type", ct)
		}
	case ExperienceVoice:
		if strings.TrimSpace(r.MediaRef) == "" {
			return ErrExperienceInvalid.Clone().WithDetail("field", "media_ref")
		}
		if !MediaTypeSupportedFor(r.Kind, r.ContentType) {
			return ErrUnsupportedMedia.Clone().WithDetail("content_type", NormalizeMediaType(r.ContentType))
		}
		// Content 对语音形态是「调用方自带的转写稿」，容量沿用 C08 的转写上限；
		// 为空则由站点尝试自动转写。
		if len([]byte(r.Content)) > raw.MaxTranscriptBytes {
			return ErrExperienceInvalid.Clone().WithDetail("field", "content").
				WithDetail("max_bytes", raw.MaxTranscriptBytes)
		}
	}
	return nil
}

// Ref 是经验归档回执。
type Ref struct {
	RecordID         string          `json:"record_id"`
	ArchivedAt       time.Time       `json:"archived_at"`
	Fingerprint      string          `json:"fingerprint"`
	TranscriptStatus TranscriptState `json:"transcript_status"`
	Degraded         bool            `json:"degraded,omitempty"`
	// DistillStatus / DistillDraftID / DistillReason 自动萃取结论。
	//
	// 「每录入一个新文件即全面扫描分析」的落点：归档成功后本站自动发起一次
	// 萃取，**只到草稿**——「绝不自动写入」是 C09 的硬边界，固化永远由本人
	// 显式确认（ConfirmDistill）。幂等重放的响应不带这三个字段：
	// 当时的萃取结论以首次响应为准，重放不编一份。
	DistillStatus  DistillState `json:"distill_status,omitempty"`
	DistillDraftID string       `json:"distill_draft_id,omitempty"`
	DistillReason  string       `json:"distill_reason,omitempty"`
	// DistillHint 本次失败的可判类别。
	//
	// 只回一个 `EXT-422-006`，用户既不知道该改配置还是该改正文，也分不清
	// 「模型没接」与「这次确实没萃出东西」——同一个码把三种完全不同的处置
	// 压在了一起。界面按这个键选提示语；**服务端不拼句子**：回执里的自然语言
	// 会绕开 C29，三语界面上就会出现一句只有中文的说明。
	DistillHint DistillHint `json:"distill_hint,omitempty"`
}

// ---- 经验萃取----
//
// 萃取的全部权威判定都在 C09：原料存在性、模型输出、冲突、确认权。
// 本站只做三件事：归属闸（原料与草稿都只能是本人的）、首次萃取前按部署事实
// 初始化目标包（走 C11 正式 Publish，不是凭空写存储）、把
// 「录入 → 自动出草稿 → 本人确认 → 固化」串成一条交付面走得完的链路。

// DistillState 自动萃取状态（五值，冻结）。
type DistillState string

const (
	// DistillNotRequired 未装配萃取端口或未配置目标包名——如实标出，不假装萃过。
	DistillNotRequired DistillState = "not_required"
	// DistillDrafted 草稿已产出，待本人确认（AI 自动固化不可用时的人工兜底）。
	DistillDrafted DistillState = "drafted"
	// DistillConfirmed 已由 AI 排解冲突并自动固化，用户只需录入。
	DistillConfirmed DistillState = "confirmed"
	// DistillFailed 归档成功但本次自动萃取失败；原因（错误码）在 DistillReason。
	DistillFailed DistillState = "failed"
	// DistillPendingTranscript 语音原件待转写：没变成文字的经验不能萃（C09 同一口径）。
	DistillPendingTranscript DistillState = "pending_transcript"
)

// DistillHint 自动萃取失败的可判类别。
//
// 分类依据是「谁该动手」：`model_output` 是部署方（接模型 / 升版本），
// `raw_not_textual` 是用户（先把语音转写、把附件文本化），
// `dependency` 是谁都不用动手（等）。三者的处置互不相通，
// 用同一个错误码表达等于把处置权藏进实现细节。
type DistillHint string

const (
	// DistillHintNone 没有可判类别（成功、跳过、或错误不在已知集合内）。
	DistillHintNone DistillHint = ""
	// DistillHintModelOutput 模型输出不可用：模型没接、
	// 或开发态替身认不出正文写法。
	DistillHintModelOutput DistillHint = "model_output"
	// DistillHintRawNotTextual 原料没有可萃取文本：
	// 转写或解析还没完成。
	DistillHintRawNotTextual DistillHint = "raw_not_textual"
	// DistillHintDependency 依赖不可用（503 / 429）：重试有意义。
	DistillHintDependency DistillHint = "dependency"
)

// DistillRequest 手动发起一次萃取。
//
// 原料只能是**本人的**记录且同属一个领域；目标包由站点按
// 「领域 + 部署事实包名」拼出——用户不需要知道包引用格式。
// 萃取选项（去重、冲突检测）是站点策略，恒开：冲突不被静默覆盖没有商量余地。
type DistillRequest struct {
	AuthRequest
	AgentID        string   `json:"agent_id,omitempty"`
	Domain         string   `json:"domain"`
	RawIDs         []string `json:"raw_ids"`
	IdempotencyKey string   `json:"idempotency_key"`
}

// Validate 校验萃取请求。
func (r DistillRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.Domain) == "" && strings.TrimSpace(r.AgentID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "domain")
	}
	if len(r.Domain) > raw.MaxDomainLen {
		return ErrExperienceInvalid.Clone().WithDetail("field", "domain")
	}
	if len(r.RawIDs) == 0 {
		return ErrBadRequest.Clone().WithDetail("field", "raw_ids")
	}
	if len(r.RawIDs) > ext.MaxRawRecords {
		return ErrBadRequest.Clone().WithDetail("field", "raw_ids").
			WithDetail("why", "一次萃取的原料不得超过 32 条")
	}
	seen := map[string]bool{}
	for _, id := range r.RawIDs {
		if strings.TrimSpace(id) == "" {
			return ErrBadRequest.Clone().WithDetail("field", "raw_ids").WithDetail("why", "含空值")
		}
		if seen[id] {
			return ErrBadRequest.Clone().WithDetail("field", "raw_ids").WithDetail("why", "重复："+id)
		}
		seen[id] = true
	}
	return validateIdempotency(r.IdempotencyKey)
}

// DraftRequest 查一份萃取草稿（只能查本人的）。
type DraftRequest struct {
	AuthRequest
	DraftID string `json:"draft_id"`
}

// Validate 校验草稿查询。
func (r DraftRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.DraftID) == "" {
		return ErrNotFound.Clone().WithDetail("field", "draft_id")
	}
	return nil
}

// AutoConfirmDraftRequest 让 AI 对已有草稿排解冲突并自动固化。
type AutoConfirmDraftRequest struct {
	AuthRequest
	DraftID string `json:"draft_id"`
}

// Validate 校验自动固化请求。
func (r AutoConfirmDraftRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.DraftID) == "" {
		return ErrNotFound.Clone().WithDetail("field", "draft_id")
	}
	return nil
}

// ConfirmDistillRequest 确认一份草稿并固化。
//
// 幂等键必填——与 C09 同一要求，键原样透传，重复确认由 C09 判重放；
// 决定项也原样透传，accept / reject / modify 的判定全在 C09。
type ConfirmDistillRequest struct {
	AuthRequest
	DraftID        string         `json:"draft_id"`
	Decisions      []ext.Decision `json:"decisions"`
	IdempotencyKey string         `json:"idempotency_key"`
}

// Validate 只查本站自己的字段；决定项的形态判定在 C09（两处各写一遍迟早分叉）。
func (r ConfirmDistillRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.DraftID) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "draft_id")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// ---- 导入导出与任务 ----

// JobRef 是站点统一任务视图。
type JobRef struct {
	JobID     string    `json:"job_id"`
	Status    JobState  `json:"status"`
	Progress  *float64  `json:"progress,omitempty"`
	Op        string    `json:"op"`
	Message   string    `json:"message,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// JobBinding 是本站必须自存的任务归属事实，不是第二套任务进度。
// Terminal 仅用于 旧C70 同步 Export：它没有下游任务号，本站保存已完成投影。
// 对 旧C70 / C31 的异步任务，Terminal 必须为空，进度永远实时问权威来源。
type JobBinding struct {
	JobID     string    `json:"job_id"`
	UserID    string    `json:"user_id"`
	TenantID  string    `json:"tenant_id"`
	Source    JobSource `json:"source"`
	Op        string    `json:"op"`
	CreatedAt time.Time `json:"created_at"`
}

// JobRequest 查询当前主体提交的任务。
type JobRequest struct {
	AuthRequest
	JobID string `json:"job_id"`
}

// Validate 校验任务查询。
func (r JobRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.JobID) == "" {
		return ErrNotFound.Clone().WithDetail("field", "job_id")
	}
	return nil
}

// ---- 偏好 ----

// PrefsRequest 修改语言偏好。
type PrefsRequest struct {
	AuthRequest
	Locale *string `json:"locale,omitempty"`
}

// Validate 校验偏好补丁。locale 是否已登记由 C29.ListLocales 判定。
func (r PrefsRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if r.Locale == nil {
		return ErrBadPreference.Clone().WithDetail("why", "没有任何要修改的偏好")
	}
	if strings.TrimSpace(*r.Locale) == "" {
		return ErrBadPreference.Clone().WithDetail("field", "locale")
	}
	return nil
}

// Prefs 是偏好读取结果。
type Prefs struct {
	Locale string `json:"locale"`
}

// ---- 自有存储形状 ----

// IdempotencyRecord 是一次提交的去重记录。
// Fingerprint 只由非敏感字段计算；RefID 指向账号、经验记录或 JobBinding。
type IdempotencyRecord struct {
	TenantID    string    `json:"tenant_id"`
	UserID      string    `json:"user_id"`
	Op          string    `json:"op"`
	Key         string    `json:"key"`
	Fingerprint string    `json:"fingerprint"`
	RefID       string    `json:"ref_id,omitempty"`
	Done        bool      `json:"done"`
	CreatedAt   time.Time `json:"created_at"`
}

// Store 是 C33 自有持久化，只存语言偏好、幂等记录与任务归属绑定。
//
// ClaimIdempotency 必须原子：不存在则写入 pending 并返回 claimed=true；
// 同键同内容返回既有记录；同键异内容返回 ErrIdempotencyConflict。
// 下游失败后 Release，成功后 Complete。这样并发重投不会穿透到下游做两次。
type Store interface {
	GetLocale(ctx context.Context, tenantID, userID string) (string, bool, error)
	PutLocale(ctx context.Context, tenantID, userID, locale string) error
	ClaimIdempotency(ctx context.Context, rec IdempotencyRecord) (existing IdempotencyRecord, claimed bool, err error)
	CompleteIdempotency(ctx context.Context, tenantID, userID, op, key, refID string) error
	ReleaseIdempotency(ctx context.Context, tenantID, userID, op, key string) error
	PutJob(ctx context.Context, b JobBinding) error
	GetJob(ctx context.Context, jobID string) (JobBinding, bool, error)
	// 媒体归属绑定：按 media_ref 存取——重放交回
	// 第一次的绑定靠它，"这个 media_ref 是谁的"也只有这里能答
	// （C25 没有用户维度）。
	PutMedia(ctx context.Context, b MediaBinding) error
	GetMedia(ctx context.Context, mediaRef string) (MediaBinding, bool, error)
	// Agent 归属与专业范围投影（以 Agent 为中心的经验链路）。
	PutAgentScope(ctx context.Context, s AgentScope) error
	GetAgentScope(ctx context.Context, tenantID, userID, agentID string) (AgentScope, bool, error)
	ListAgentScopes(ctx context.Context, tenantID, userID string) ([]AgentScope, error)
}

// ---- 媒体上传----
//
// 缺口的形状：`SubmitExperience` 收 `media_ref?`（语音/图片/
// 视频三形态以它为本体），而**站点从来没有一个入口能产出这个引用**——
// C25 的写口全在装配层内部，C15 的材料上传回的是 doc_id（知识库语义，
// 归旧C39—旧C43 管），经验录入的语音/图片/视频三形态在站点上走不通。
// 这一段补的正是「上传字节 → 拿到 media_ref」那一步。

// MaxMediaBytes 单个媒体对象解码后的字节上限（64 MiB）。
//
// 设计侧反代早有对应预留（6.9：`client_max_body_size 64m`，注释点名
// 「经验材料上传（语音/视频）会超过默认 1m」）。传输层同路由的上限
// 按 base64 膨胀（4/3）加余量放宽（见 siteserver 的 maxMediaJSONBody）；
// 与文档上传同一条规矩：**上限写在契约里**，让调用方在门口就知道
// 配了会发生什么，而不是撞传输层的墙后猜原因。
const MaxMediaBytes = 64 << 20 // 64 MiB

// MediaBinding 本站持有的媒体归属绑定——与 DocBinding 同一性质。
//
// 媒体本体在 C25（对象存储），这里只有"这个 media_ref 是谁在什么时候
// 上传的、什么形态"。它不是第二套媒体台账：上传入口的幂等重放靠它
// 交回第一次的结果（对象不重写），后续按主体列媒体的入口也靠它答
// "谁的"——C25 没有用户维度。
type MediaBinding struct {
	MediaRef    string    `json:"media_ref"`
	UserID      string    `json:"user_id"`
	TenantID    string    `json:"tenant_id"`
	Kind        string    `json:"kind"`
	ContentType string    `json:"content_type"`
	Bytes       int       `json:"bytes"`
	Checksum    string    `json:"checksum,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// MediaUpload 上传回执：`media_ref` 原样填进 `SubmitExperience` 即可。
type MediaUpload struct {
	MediaRef    string    `json:"media_ref"`
	Kind        string    `json:"kind"`
	ContentType string    `json:"content_type"`
	Bytes       int       `json:"bytes"`
	Checksum    string    `json:"checksum,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// UploadMediaRequest 上传一段语音原件（麦克风录入的第一步）。
//
// 字节以 base64 走 JSON——与文档上传、材料上传同一形态（全仓无
// multipart），只是这一路的解码上限放宽到 `MaxMediaBytes`。
type UploadMediaRequest struct {
	AuthRequest
	// Kind 媒体形态；当前只支持 voice（文字经验走 SubmitExperience 的 content，
	// 图片/视频不再作为经验录入形态），在这里出现就是请求写错了目标入口。
	Kind           ExperienceKind `json:"kind"`
	ContentType    string         `json:"content_type"`
	DataBase64     string         `json:"data_base64"`
	IdempotencyKey string         `json:"idempotency_key"`
	TraceID        string         `json:"trace_id,omitempty"`
}

// Validate 媒体族判据只在契约这一处：形态只接受 voice，content_type
// 必须属于语音族（跨族一律 415，`USP-415-003`）——拿 image/png 传语音，
// 与拿 text/plain 传录音是同一种错。
func (r UploadMediaRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if !r.Kind.NeedsMedia() {
		return ErrBadRequest.Clone().
			WithDetail("field", "kind").
			WithDetail("value", string(r.Kind)).
			WithDetail("why", "当前只支持语音媒体；文字经验走 experience 入口")
	}
	if strings.TrimSpace(r.ContentType) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "content_type")
	}
	if !MediaTypeSupportedFor(r.Kind, r.ContentType) {
		return ErrUnsupportedMedia.Clone().WithDetail("content_type", NormalizeMediaType(r.ContentType))
	}
	if strings.TrimSpace(r.DataBase64) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "data_base64")
	}
	return validateIdempotency(r.IdempotencyKey)
}

// TranscribeRequest 把一段已上传的语音原件转成文字（麦克风录入的第二步）。
//
// 与 SubmitExperience 的语音分支同源：字节已在 C25、归属已在Binding，
// 这里只做「取回原件 → 调外部转写服务 → 回文字」，不新归档、不落第二份台账。
// 转写结果要不要用、要不要改，由人决定；回执只是文字，不是判定。
type TranscribeRequest struct {
	AuthRequest
	MediaRef    string `json:"media_ref"`
	ContentType string `json:"content_type,omitempty"`
}

// Validate 校验会话与原件引用；媒体类型族由 UploadMedia 那一步已经把过关，
// 这里只认引用非空——不再复制一份白名单判据。
func (r TranscribeRequest) Validate() error {
	if err := r.AuthRequest.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.MediaRef) == "" {
		return ErrBadRequest.Clone().WithDetail("field", "media_ref")
	}
	return nil
}

// TranscribeResult 转写回执：只有文字，没有状态机。
//
// 空文字不上报成功：让调用方明确知道「这次没听清」，而不是拿一个空串
// 当作录入成功。转写失败是软端口失败，不阻断任何已归档的经验。
type TranscribeResult struct {
	Text string `json:"text"`
}

// MediaPut 写入一个媒体对象的全部要素。
//
// Name 由站点生成（不可猜），桶与前缀是**部署形态的事实**，由装配层
// 的适配器决定——契约不出现桶名，站点也不该知道媒体落在哪个桶。
type MediaPut struct {
	TenantID    string
	Subject     string
	Name        string
	ContentType string
	Body        []byte
}

// MediaStore 媒体写入口。功能端口：
// 缺失只让媒体上传入口不可用（明确报端口级错误），录入文字经验、
// 归档带外部 media_ref 的旧路径一概不受影响。
type MediaStore interface {
	Put(ctx context.Context, p MediaPut) (mediaRef string, err error)
}

// ---- 下游端口 ----

// Accounts 是 C26 的账号与会话投影。
// RegisterAccount 必须原子地「不存在才创建」，不得是覆盖语义；
// ValidateSession 是每道登录后入口的唯一主体来源。
type Accounts interface {
	RegisterAccount(ctx context.Context, username, password, tenantID string, roles []string) error
	Authenticate(ctx context.Context, c iam.Credential) (iam.Session, error)
	ValidateSession(ctx context.Context, token string) (iam.Session, error)
	Revoke(ctx context.Context, tokenOrKey string) error
}

// Authorizer 是 C26 的授权投影，用于 C08 经验、偏好与任务绑定等本站直接处理的资源。
// C31 / 旧C70 内部的授权仍由各自组件完成，本站不重复判一遍。
type Authorizer interface {
	Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error)
}

// Agents 是 C31 的投影；本站不读取 C14，也不另存 Agent 本体。
type Agents interface {
	List(ctx context.Context, f agm.Filter) ([]agm.AgentSummary, error)
	// Get 取单个实例的详情：退役令牌要绑"当前装配版本"，
	// 而这个版本只有 C31 的详情里有。归属仍由 C31 判（不可见即 404）。
	Get(ctx context.Context, req agm.GetRequest) (agm.AgentDetail, error)
	StartCreate(ctx context.Context, req agm.StartCreateRequest) (agm.SessionRef, error)
	Retire(ctx context.Context, req agm.RetireRequest) (agm.Result, error)
	// Update 命名 / 改描述；详见 UpdateAgentRequest。
	// 签名与 C31 端口一致：返回 `Result`（Version/State），不回读拼 AgentDetail——
	// 新名字的「生效」由调用方刷新清单（List 本身来自 C31）呈现，
	// 中间层不造第二个事实源。
	Update(ctx context.Context, req agm.UpdateRequest) (agm.Result, error)
	// Transit 启动 / 停用；详见 TransitAgentRequest。
	Transit(ctx context.Context, req agm.TransitRequest) (agm.Result, error)
	Progress(ctx context.Context, req agm.JobRequest) (agm.Progress, error)
}

// Creators 是 C14 创建对话的投影（**只对话、不装配**）。
//
// 为什么 C33 直接接 C14、不经 C31：C31 卡面写明「不设 `Answer` / `Commit` 入口」，
// 理由是「多一个入口，『只有对话式创建一种方式』就多一处需要各自守住的判据」。
// 那条理由今天仍然成立——所以这里也不新增判据：用户那一句原样转给 C14，
// 槽位怎么判、模块怎么选、实例怎么落，全在 C14 里。**C33 不读也不存装配事实。**
//
// `GetSession` 不是可选件：C14 的 `Answer` / `Commit` 只认会话标识，不校验调用者。
// 少了归属这一步，任何人拿到别人的 `session_id` 就能替别人把 Agent 建出来，
// 而审计会写成「用户自己建的」——这一层必须是站点守的，C14 守不到
type Creators interface {
	GetSession(ctx context.Context, sessionID string) (cre.Session, error)
	Answer(ctx context.Context, req cre.AnswerRequest) (cre.AnswerResult, error)
	Commit(ctx context.Context, req cre.CommitRequest) (cre.AgentInstance, error)
}

// Records 是 C08 Archive + Store.List 的只读投影。
type Records interface {
	Append(ctx context.Context, req raw.AppendRequest) (string, error)
	Get(ctx context.Context, req raw.GetRequest) (raw.Record, error)
	List(ctx context.Context, filter raw.ExportFilter, tenantID string, limit int) ([]raw.Record, error)
	// Content 按 source_ref 取回原始内容正文（文字经验的专业范围归纳要用）。
	Content(ctx context.Context, ref string) ([]byte, error)
}

// SpecialtyTagger 是「根据 Agent 下经验归纳专业范围」的软端口。
//
// 未装配或失败时本站降级为关键词抽取，绝不因为标签归纳失败而推翻经验归档。
type SpecialtyTagger interface {
	Tag(ctx context.Context, agentLabel string, materials []string) ([]string, error)
}

// AutoResolver 是 AI 自动排解决策软端口（Lite 口径：人只录入，AI 萃取、排解冲突、固化）。
//
// 返回的对每条草稿条目给出一条决定，直接交给 C09 的 Confirm——
// 冲突闸、确认权、评估与固化全部仍由 C09 判定，本站不绕开任何一道闸。
// 冲突条目只能给 modify（AI 写出合并后的新表述）或 reject（重复即丢弃），
// 绝不允许 accept；解析失败或模型不可用时的兜底是「冲突条目一律 reject」。
type AutoResolver interface {
	Resolve(ctx context.Context, draft ext.Draft) ([]ext.Decision, error)
}

// Localizer 是 C29 的投影；ListLocales 同时是 locale 是否可用的唯一判据。
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
	ListLocales(ctx context.Context) ([]l10n.LocaleMeta, error)
}

// Transcriber 是语音转写软端口。
// 未装配或失败都不阻断归档：原件先落 C08，结果标 pending_transcript。
type Transcriber interface {
	Transcribe(ctx context.Context, mediaRef, contentType string) (string, error)
}

// Distiller 是 C09 的投影。
//
// 萃取可长耗时（含模型调用）；确认同步。本站绝不直接写包内容——
// 写入只发生在 C09 的 Confirm 里，且 C09 自己还有一道确认权判定（C26），
// 两道的分工：本站判「是不是本人的草稿」，C09 判「是不是本域专家」。
type Distiller interface {
	Distill(ctx context.Context, req ext.DistillRequest) (ext.Draft, error)
	GetDraft(ctx context.Context, id string) (ext.Draft, error)
	Confirm(ctx context.Context, req ext.ConfirmRequest) (ext.ConfirmResult, error)
}

// Packages 是 C11 的投影：只为「首次萃取前确保目标包存在」。
//
// 初始包走 C11 的正式 Publish（幂等、留痕、版本化）——「凭空造包等于绕过
// 发布治理」指的是绕开这个入口直接写存储，而不是调用它。Fetch 用系统态。
type Packages interface {
	Fetch(ctx context.Context, ref string) (pkg.Package, error)
	Publish(ctx context.Context, req pkg.PublishRequest) (pkg.Version, error)
}

// Auditor 审计（C21）。方法名必须是 Emit。
type Auditor interface {
	Emit(ctx context.Context, e auditcontract.Event) error
}

// ---- 对外服务 ----

// Service 是 C33 的对外契约。
//
// 所有登录后入口共用判定起点：请求校验 → C26.ValidateSession → 本站授权或
// 委派下游授权。主体与租户不得从请求里的业务字段取得。
type Service interface {
	// Register 原子注册 operator 账号；不发会话。顺序：校验 → 幂等 → C26 注册 → 审计。
	Register(ctx context.Context, req RegisterRequest) (Account, error)
	// Login 委派 C26.Authenticate；给定 tenant_id 时还必须与会话租户一致。
	Login(ctx context.Context, req LoginRequest) (Session, error)
	// Logout 先校验会话再委派 C26.Revoke，拒绝拿别人的令牌注销。
	Logout(ctx context.Context, req LogoutRequest) error
	// ListAssets 从 C31 与 C08 实时读取；packages 段按当前 C11 能力如实标不可用。
	ListAssets(ctx context.Context, req AssetsRequest) (Assets, error)
	// StartCreate 只把自然语言意图交给 C31，返回创建会话；不接装配描述。
	StartCreate(ctx context.Context, req StartCreateRequest) (agm.SessionRef, error)
	// AnswerCreate 把一轮回答原样转给 C14（**先校验会话归属**），返回下一问或预览。
	AnswerCreate(ctx context.Context, req AnswerCreateRequest) (cre.AnswerResult, error)
	// CommitCreate 在归属校验与确认位之后委派 C14.Commit，产出实例。
	//
	// 回执换成 `CreatedAgent`（嵌实例 + 命名结局）：创建与命名是**两步**，
	// 名字没写进去时创建照样成立，那件事必须能出现在回执里，不能只在日志里。
	CommitCreate(ctx context.Context, req CommitCreateRequest) (CreatedAgent, error)
	// PrepareRetire 取当前实例版本并派生退役确认令牌。
	//
	// 界面必须在**打开退役对话框时**调它一次：那一刻用户看到的是第几版，
	// 令牌绑的就是第几版。提交时若实例已经变过版本，`RetireAgent` 会以
	// `ErrConfirmStale` 拒绝，而不是把过期页面上的确认执行成终态动作。
	PrepareRetire(ctx context.Context, req ConfirmRetireRequest) (ConfirmRetireReply, error)
	// RetireAgent 校验显式确认后委派 C31，并登记任务归属。
	//
	// 提交前本站会再核一次令牌与当前版本是否匹配（见 `ErrConfirmStale`）；
	// 账号口令在不再进入这条链路。
	RetireAgent(ctx context.Context, req RetireAgentRequest) (JobRef, error)
	// UpdateAgent 命名 / 改描述：校验后同步委派 C31.Update，
	// 回 C31 的 Result；无任务号。详见 UpdateAgentRequest。
	UpdateAgent(ctx context.Context, req UpdateAgentRequest) (agm.Result, error)
	// TransitAgent 启动 / 停用：站点只开放
	// active/suspended 两个目标（见 TransitAgentRequest），同步委派 C31.Transit。
	TransitAgent(ctx context.Context, req TransitAgentRequest) (agm.Result, error)
	// UploadMedia 上传一个经验媒体原件：
	// 解码 → 幂等占用 → 经 MediaStore 落 C25 → 登记归属绑定；回 media_ref。
	UploadMedia(ctx context.Context, req UploadMediaRequest) (MediaUpload, error)
	// Transcribe 把已上传的语音原件转成文字（麦克风录入的第二步）。
	// 只认本人的原件；转写端口缺失或失败都如实上抛，由界面决定怎么提示。
	Transcribe(ctx context.Context, req TranscribeRequest) (TranscribeResult, error)
	// SubmitExperience 先保留原件再尝试转写；转写失败只影响状态，不丢归档。
	// 归档成功后自动萃取 → AI 排解冲突 → 自动固化；失败不推翻归档，如实标状态。
	SubmitExperience(ctx context.Context, req ExperienceRequest) (Ref, error)
	// AutoConfirmDraft 让 AI 对已有草稿排解冲突并自动固化（人工兜底入口）。
	AutoConfirmDraft(ctx context.Context, req AutoConfirmDraftRequest) (ext.ConfirmResult, error)
	// DistillExperience 手动发起萃取：归属闸 → 逐条校验原料 → 委派 C09。
	DistillExperience(ctx context.Context, req DistillRequest) (ext.Draft, error)
	// GetDistillDraft 查一份草稿；他人的草稿按越权拒绝，不做存在性探针。
	GetDistillDraft(ctx context.Context, req DraftRequest) (ext.Draft, error)
	// ConfirmDistill 本人确认后固化；C09 的确认权判定（C26）仍在前方。
	ConfirmDistill(ctx context.Context, req ConfirmDistillRequest) (ext.ConfirmResult, error)
	// SetPrefs locale 经 C29 校验后写本站用户属性。
	SetPrefs(ctx context.Context, req PrefsRequest) (Prefs, error)
	// GetPrefs 语言读本站，未设置时回落 C29 默认语言。
	GetPrefs(ctx context.Context, req AuthRequest) (Prefs, error)
	// JobStatus 先查 JobBinding 归属，再向 C31 取实时进度。
	JobStatus(ctx context.Context, req JobRequest) (JobRef, error)
	// Health 必需端口与软端口分别报告，不把软端口缺失伪装成整体不可用。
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
