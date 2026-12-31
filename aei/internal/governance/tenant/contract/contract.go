// Package contract 定义 **C27 租户与组织管理**（Tenant & Organization Manager）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。
//
//   - 职责：租户、成员、席位与角色的生命周期管理，以及领域创建模板的分发
//     ****
//   - 接口：CreateTenant / AddMember / GrantRole / DistributeTemplate /
//     RevokeDistribution / DeleteTenant / ListTenants / ListMembers
//     同步调用，写操作支持幂等键
//   - 错误码：TNT-400-001 参数非法／TNT-403-002 非管理员操作／
//     TNT-404-003 成员或模板不存在／TNT-409-004 席位超限或角色冲突
//   - 超时：本地事务操作，默认不重试；带幂等键的写操作可由调用方安全重放
//   - 降级：不可用→**禁止创建与变更（fail-closed）**，只读查询可继续；
//     DeleteTenant(hard) 中断时保留待清理清单并告警
//   - 指标：aei_tenant_total / aei_tenant_members_total /
//     aei_tenant_template_distribution_total / aei_tenant_delete_pending
//   - 版本：契约 v1；若未来纳入计量计费，须新增独立组件而非扩展本契约
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C27"

// Domain 错误码域。
const Domain = "TNT"

// 契约卡定义的错误码。
var (
	// ErrBadParam 参数非法。
	ErrBadParam = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "参数非法")
	// ErrNotAdmin 非管理员操作。
	ErrNotAdmin = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "非管理员操作")
	// ErrNotFound 成员或模板不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "成员或模板不存在")
	// ErrSeatOrRole 席位超限或角色冲突。
	ErrSeatOrRole = errors.New(errors.NewCode(Domain, errors.Conflict, 4), "席位超限或角色冲突")
	// ErrPurgeUnimplemented 租户资源清理实现未注入。
	//
	// 与 C22 同一口径：没有数据被真正删除就不得报清理成功——
	// 否则硬删返回「已清 N 类」，残留数据永久藏在假象后面。
	ErrPurgeUnimplemented = errors.New(errors.NewCode(Domain, errors.Unavailable, 5),
		"租户资源清理实现未注入：没有任何数据被真正删除")
)

// DataBoundary 数据边界。
type DataBoundary string

const (
	BoundaryShared    DataBoundary = "shared"
	BoundaryDedicated DataBoundary = "dedicated"
)

// Quota 资源配额（只描述配额，不涉及计量计费）。
type Quota struct {
	Seats        int   `json:"seats,omitempty"`      // 席位
	MaxAgents    int   `json:"max_agents,omitempty"` // Agent 实例上限
	MaxDocsBytes int64 `json:"max_docs_bytes,omitempty"`
}

// Tenant 租户。
type Tenant struct {
	// ID 指定租户标识。
	//
	// 留空即由系统生成（UUIDv7）——多租户形态一直如此。**只有单机形态的
	// 默认租户需要显式给**：IAM 的账号从安装那一刻起就挂在 `default` 上
	// （`aei init` 建的首个管理员、注册出来的 operator），而租户表是另一套账，
	// 它只认自己生成的 UUID。两套账对不上的直接后果是：站点上加成员
	// `target=tenant:default` 回「租户不存在」，而那个租户的账号明明能登录。
	//
	// 显式给标识的能力只在这一处用得上，因此不加别名、不做重命名：
	// 标识一经落库就是外部引用（审计、导出、成员表都指着它）。
	ID             string       `json:"tenant_id,omitempty"`
	Name           string       `json:"name"`
	DisplayName    string       `json:"display_name,omitempty"`
	Quota          Quota        `json:"quota,omitempty"`
	DataBoundary   DataBoundary `json:"data_boundary,omitempty"`
	IdempotencyKey string       `json:"idempotency_key"`
}

// TenantView 租户视图（含系统生成的标识）。
type TenantView struct {
	ID           string       `json:"tenant_id"`
	Name         string       `json:"name"`
	DisplayName  string       `json:"display_name,omitempty"`
	Quota        Quota        `json:"quota"`
	DataBoundary DataBoundary `json:"data_boundary"`
	CreatedAt    time.Time    `json:"created_at"`
}

// Member 成员。
type Member struct {
	UserID   string   `json:"user_id"`
	Roles    []string `json:"roles"`
	Seats    int      `json:"seats,omitempty"`
	TenantID string   `json:"tenant_id,omitempty"`
	// Skills 技能标签。
	//
	// 它决定"旧C31 的 `routing.by=skill` 按什么排序"。在此之前这一维
	// 全系统没有数据源，候选的技能一律为空，排序静默退化成按标识——
	// **没有数据时系统不会报错，它给一个看起来正常的顺序**。
	Skills []string `json:"skills,omitempty"`
	// Zones 所属区域，用途同上。
	Zones []string `json:"zones,omitempty"`
}

// MemberProfile 成员的技能与区域。
//
// **覆盖语义**：给什么就是什么，不给就是空。技能集合小、变更少，
// 覆盖是幂等的，也不需要处理"删一个本来没有的"这类分支。
type MemberProfile struct {
	Skills []string `json:"skills,omitempty"`
	Zones  []string `json:"zones,omitempty"`
}

// 标签上限。超了回 `ErrBadParam` 而不是截断——
// 截断会让"我明明写了五个技能"与"系统只认了三个"之间没有痕迹。
const (
	// MaxTags 技能 / 区域标签的单人上限。
	MaxTags = 32
	// MaxTagLen 单个标签的最大字符数（按 rune 计）。
	MaxTagLen = 64
)

// Validate 校验标签集合。
func (p MemberProfile) Validate() error {
	if err := validateTags(p.Skills); err != nil {
		return err
	}
	return validateTags(p.Zones)
}

func validateTags(tags []string) error {
	if len(tags) > MaxTags {
		// 新造实例再挂细节：`WithDetail` 是就地修改，
		// 挂在包级错误实例上会被并发调用互相污染。
		return errors.New(ErrBadParam.Code, "标签数量超过上限").
			WithDetail("max_tags", MaxTags)
	}
	for _, t := range tags {
		if strings.TrimSpace(t) == "" {
			return errors.New(ErrBadParam.Code, "标签不能为空")
		}
		if n := len([]rune(t)); n > MaxTagLen {
			return errors.New(ErrBadParam.Code, "标签过长").
				WithDetail("max_len", MaxTagLen).WithDetail("actual", n)
		}
	}
	return nil
}

// Duty 在岗状态。
//
// 不做班次表是**有意的**：这一版要解决的是"在岗这一维有没有真实来源"，
// 而不是把排班系统搬进来。一个布尔加一个截止时刻已经能表达
// "这周我值班到周五 18:00"这一级别的事实，而多出来的表结构
// 只会让第一个真实部署在把它填满之前就用不上。
type Duty struct {
	// OnDuty 是否在岗。
	OnDuty bool `json:"on_duty"`
	// Until 在岗状态的有效截止时刻（零值 = 不设截止）。
	//
	// 过了这个时刻即为不在岗——**排班过期的意思就是"现在不该派给他"**，
	// 不是"状态未知"。
	Until time.Time `json:"until,omitempty"`
}

// MembershipView 成员关系视图。
type MembershipView struct {
	ID        string    `json:"membership_id"`
	TenantID  string    `json:"tenant_id"`
	UserID    string    `json:"user_id"`
	Roles     []string  `json:"roles"`
	CreatedAt time.Time `json:"created_at"`
	// Skills 技能标签。
	Skills []string `json:"skills,omitempty"`
	// Zones 所属区域。
	Zones []string `json:"zones,omitempty"`
	// Duty 在岗状态。
	Duty Duty `json:"duty"`
	// DutySet 是否有排班数据。
	//
	// **这一位与 `Duty.OnDuty` 是两件事，必须分开**：`DutySet=false`
	// 表示这个部署没有给这个人排过班，"不在岗"这个概念对它不成立；
	// `DutySet=true && OnDuty=false` 才是"排过班，他这会儿不该接活"。
	// 合成一个布尔，就会让"从没配过排班的部署"在派发侧表现为
	// "全员不在岗"——一条指令也发不出去，而报出来的原因是错的。
	DutySet bool `json:"duty_set"`
}

// DistributeRequest 模板分发请求。
type DistributeRequest struct {
	TemplateID string `json:"template_id"`
	Scope      Scope  `json:"scope"`
}

// Scope 分发范围。
type Scope struct {
	TenantIDs   []string `json:"tenant_ids,omitempty"`
	Departments []string `json:"departments,omitempty"`
}

// DistributionView 分发记录。
type DistributionView struct {
	ID         string    `json:"distribution_id"`
	TemplateID string    `json:"template_id"`
	Scope      Scope     `json:"scope"`
	CreatedAt  time.Time `json:"created_at"`
	Revoked    bool      `json:"revoked"`
}

// DeleteMode 删除模式。
type DeleteMode string

const (
	DeleteSoft DeleteMode = "soft"
	DeleteHard DeleteMode = "hard"
)

// DeleteRequest 删除租户请求。
type DeleteRequest struct {
	Mode           DeleteMode `json:"mode"`
	IdempotencyKey string     `json:"idempotency_key"`
}

// DeleteResult 删除结果。
type DeleteResult struct {
	TenantID      string         `json:"tenant_id"`
	DeletedCounts map[string]int `json:"deleted_counts"`
	Pending       []string       `json:"pending,omitempty"`
}

// Manager 是 C27 的对外契约。
type Manager interface {
	CreateTenant(ctx context.Context, t Tenant, operator string) (TenantView, error)
	AddMember(ctx context.Context, tenantID string, m Member, operator string) (MembershipView, error)
	GrantRole(ctx context.Context, tenantID, userID, role string, operator string) error
	DistributeTemplate(ctx context.Context, req DistributeRequest, operator string) (DistributionView, error)
	RevokeDistribution(ctx context.Context, distributionID, operator string) error
	DeleteTenant(ctx context.Context, tenantID string, req DeleteRequest, operator string) (DeleteResult, error)
	ListTenants(ctx context.Context) ([]TenantView, error)
	// ListMembers 列出一个租户的成员。
	//
	// **它只答「谁属于这个租户」，不答「谁有电工证」「今天谁在班」。**
	// 后两样是组织模型与排班（技能标签、区域、在岗、当前负载），
	// 本组件的职责是「租户、成员、席位与角色的生命周期管理」，
	// 把它们塞进来的那天，本契约就有了一套自己既维护不全、
	// 又必须与真正的排班系统对齐的字段——而它没有那个数据源。
	//
	// 旧C31 的 `Roster` 端口要的正是「成员 + 技能 + 区域 + 在岗 + 负载」五样，
	// 所以那一侧由装配层拼：成员问这里，其余各处各问它的真值来源；
	// 没有来源的那几维如实标「未核验」，而不是在本契约里编一个默认值。
	//
	// 租户不存在时回 `ErrNotFound`（**不返回空列表**：空列表的意思是
	// 「这个租户一个人都没有」，与「没有这个租户」是两件事）。
	ListMembers(ctx context.Context, tenantID string) ([]MembershipView, error)
	// SetMemberProfile 更新成员的技能与区域。
	//
	// 覆盖语义：给什么就是什么。成员不存在回 `ErrNotFound`，
	// 非管理员回 `ErrNotAdmin`，标签超过 `MaxTags` 或单个标签超长回 `ErrBadParam`。
	SetMemberProfile(ctx context.Context, tenantID, userID string, p MemberProfile, operator string) error
	// SetDuty 设置成员的在岗状态。
	//
	// 调用一次之后该成员的 `DutySet` 即为 true——**"设过"与"设成不在岗"
	// 从此分得开**，而这正是派发侧唯一需要的信息：没设过 = 不受排班限制（可派、
	// 但如实标未核验），设成不在岗 = 现在不该派给他。
	SetDuty(ctx context.Context, tenantID, userID string, d Duty, operator string) error
	Health() health.Report
}

// 管理员角色：非管理员的写操作一律 TNT-403-002。
//
// 以前 adminconsole 另持一份 {admin, tenant_admin}，与这一份差一个
// platform_admin——授了平台管理员的人过不了控制台门槛、而持 admin
// 的引导管理员过得了门槛却过不了 C27。名单只写这一处，控制台引用它。
var AdminRoles = []string{"admin", "tenant_admin", "platform_admin"}

// StoredTenant 落库的租户条目：视图 + 创建时的幂等键（跨进程幂等重放的依据）。
type StoredTenant struct {
	TenantView
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Store 租户台账持久化端口。
//
// 租户、成员与分发记录此前只存进程内：serve 重启后租户全部消失，
// C26 的授权判定、旧C31 的候选名单、模板分发台账在跨进程口径下从未
// 成立。注入后写路径**先库后内存**（库写不进去就不提交内存——
// 管理写操作失败即失败，调用方重试，不像审计那样有 WAL 降级：
// 租户数据没有"禁止丢弃"的事件语义，但有"配了没生效"的静默错）。
// 启动时 Load 从库重建四样状态（租户、幂等台账、成员、分发）。
// 未注入时纯内存仍是合法的单机演练形态。
//
// 已知边界（本版挂账）：hard 删除中断留下的待清理清单（pending）
// 不落库——它是清理钩子失败时的中间态记录，重启后由运维核对现场
// 重发删除；把它也落库的收益抵不过一张只为极端降级态服务的表。
type Store interface {
	// LoadTenants 读出全部租户（含创建幂等键）。
	LoadTenants(ctx context.Context) ([]StoredTenant, error)
	// LoadMemberships 读出全部成员关系（含技能 / 区域 / 排班）。
	LoadMemberships(ctx context.Context) ([]MembershipView, error)
	// LoadDistributions 读出全部分发记录（含撤销位）。
	LoadDistributions(ctx context.Context) ([]DistributionView, error)
	// UpsertTenant 覆盖写一条租户（创建用；同键幂等）。
	UpsertTenant(ctx context.Context, t StoredTenant) error
	// RemoveTenant 删除租户连同其成员清单（hard 删除的落点；幂等——
	// 清理钩子已清完外部资源而库删除失败时，重发删除必须可重入）。
	RemoveTenant(ctx context.Context, tenantID string) error
	// UpsertMembership 覆盖写一条成员关系（加入 / 授角色 / 改技能 / 排班共用：
	// 成员的每个写路径都以整条记录 upsert，库里的最终态必须与内存一致）。
	UpsertMembership(ctx context.Context, m MembershipView) error
	// UpsertDistribution 覆盖写一条分发记录（分发与撤销共用）。
	UpsertDistribution(ctx context.Context, d DistributionView) error
}

// 指标名。
const (
	MetricTenantTotal       = "aei_tenant_total"
	MetricMembersTotal      = "aei_tenant_members_total"
	MetricDistributionTotal = "aei_tenant_template_distribution_total"
	MetricDeletePending     = "aei_tenant_delete_pending"
)
