// Package local 是 C22 的本地策略判定实现。
//
// 契约的核心要求在本实现中只有一条但必须绝对成立：
//
//	**fail-closed（判定失败 = 拒绝），绝不 fail-open**
//
// 因此本实现中任何"取不到判定依据""ctx 缺字段""实例不存在""实例已标记删除"
// 都返回 Denied，而不是放行。Purge 中断时保留待清理清单并告警，避免残留数据。
package local

import (
	"context"
	"sync"
	"time"

	isolation "github.com/aei/aei/internal/governance/isolation/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Policy 是隔离策略配置。
type Policy struct {
	// DedicatedTenants 中的租户使用专属数据边界（数据留在企业边界内）。
	DedicatedTenants map[string]bool
	// PlatformTenant 是平台级租户，仅在显式放行列表中使用。
	PlatformTenant string
	// AllowCrossAgentRead 是否允许同一租户内跨 Agent 读取（默认 false）。
	AllowCrossAgentRead bool
}

// Isolator 本地隔离器。
type Isolator struct {
	mu     sync.RWMutex
	policy Policy
	// instances 登记实例的所有者；缺失即视为不存在，一律拒绝。
	instances map[string]instance
	// purgePending 记录中断的清理，避免残留数据。
	purgePending map[string][]string

	reg       metrics.Registry
	denyTotal metrics.Counter
	checkLat  metrics.Histogram
	purgePend metrics.Gauge
	// store 是实例登记的持久化端口。
	// 判定始终走内存工作集；库只负责让登记活过重启。
	store InstanceStore
}

type instance struct {
	tenantID string
	deleted  bool
	boundary string
}

// Option 配置隔离器。
type Option func(*Isolator)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(i *Isolator) { i.reg = r } }

// New 创建隔离器。
func New(p Policy, opts ...Option) *Isolator {
	if p.DedicatedTenants == nil {
		p.DedicatedTenants = map[string]bool{}
	}
	i := &Isolator{
		policy:       p,
		instances:    map[string]instance{},
		purgePending: map[string][]string{},
		reg:          metrics.NewMem(),
	}
	for _, o := range opts {
		o(i)
	}
	i.denyTotal = i.reg.Counter(isolation.MetricDenyTotal)
	i.checkLat = i.reg.Histogram(isolation.MetricCheckLatencyMS)
	i.purgePend = i.reg.Gauge(isolation.MetricPurgePending)
	return i
}

// RegisterInstance 登记实例的所有者。未登记的实例一律判定为不存在并拒绝。
//
// 注入持久化端口后按「先库后内存」写穿——库写失败返回错误、
// 内存不动，绝不允许「内存说登记了、库里没有」。返回值不改变本方法
// 在既有调用处的用法（Go 允许丢弃返回值），但装配层的创建路径必须
// 把它透传出去：登记失败即创建失败，不能留一个 C22 眼里不存在的 Agent。
func (i *Isolator) RegisterInstance(instanceID, tenantID, boundary string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if boundary == "" {
		if i.policy.DedicatedTenants[tenantID] {
			boundary = "dedicated"
		} else {
			boundary = "shared"
		}
	}
	v := i.snapshotLocked(instanceID)
	v.InstanceID = instanceID
	v.TenantID = tenantID
	v.Boundary = boundary
	v.Deleted = false // 与内存版同语义：重新登记即清除删除标记
	if err := i.persistLocked(v); err != nil {
		return err
	}
	i.instances[instanceID] = instance{tenantID: tenantID, boundary: boundary}
	return nil
}

// MarkDeleted 标记实例删除；此后该实例上的一切动作均拒绝（ISO-409-003）。
func (i *Isolator) MarkDeleted(instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	v := i.snapshotLocked(instanceID)
	v.InstanceID = instanceID
	v.Deleted = true
	if err := i.persistLocked(v); err != nil {
		return err
	}
	inst := i.instances[instanceID]
	inst.deleted = true
	i.instances[instanceID] = inst
	return nil
}

// Scope 返回主体所处的作用域；ctx 缺 tenant_id 直接报错（fail-closed）。
func (i *Isolator) Scope(ctx context.Context, c isolation.Context) (isolation.TenantScope, error) {
	if c.TenantID == "" {
		return isolation.TenantScope{}, aerrors.New(isolation.ErrBadContext.Code, isolation.ErrBadContext.Message).
			WithDetail("missing", "tenant_id")
	}
	i.mu.RLock()
	inst, known := i.instances[c.AgentID]
	i.mu.RUnlock()
	boundary := "shared"
	if i.policy.DedicatedTenants[c.TenantID] {
		boundary = "dedicated"
	}
	if known && inst.boundary != "" {
		boundary = inst.boundary
	}
	if known && inst.tenantID != c.TenantID {
		// 主体租户与实例登记租户不一致：拒绝。
		i.denyTotal.Inc()
		return isolation.TenantScope{}, aerrors.New(isolation.ErrDenied.Code, isolation.ErrDenied.Message).
			WithDetail("agent_id", c.AgentID)
	}
	return isolation.TenantScope{
		TenantID:     c.TenantID,
		AgentID:      c.AgentID,
		DataBoundary: boundary,
		QuotaRef:     "tenant:" + c.TenantID,
	}, nil
}

// Enforce 判定是否允许。任何异常路径都返回 Denied——fail-closed。
func (i *Isolator) Enforce(ctx context.Context, c isolation.Context, r isolation.Resource, a isolation.Action) (isolation.Decision, error) {
	start := time.Now()
	decision, err := i.enforce(c, r, a)
	i.checkLat.Observe(float64(time.Since(start).Microseconds()) / 1000.0)
	if !decision.Allowed {
		i.denyTotal.Inc()
	}
	// 契约：判定失败即按拒绝处理。即使返回 error，也不允许调用方据此放行。
	if err != nil {
		return isolation.Decision{Allowed: false, Reason: err.Error(), PolicyID: "iso:fail-closed"}, err
	}
	return decision, nil
}

func (i *Isolator) enforce(c isolation.Context, r isolation.Resource, a isolation.Action) (isolation.Decision, error) {
	// 1) 入参完整性：缺字段即拒绝，绝不因"不知道"而放行。
	if c.TenantID == "" || c.Subject == "" {
		return denied("iso:missing-context", "ctx 缺 tenant_id 或 subject"),
			aerrors.New(isolation.ErrBadContext.Code, isolation.ErrBadContext.Message)
	}
	if r.Type == "" || r.ID == "" {
		return denied("iso:missing-resource", "resource 缺 type 或 id"),
			aerrors.New(isolation.ErrBadContext.Code, "resource 缺 type 或 id")
	}
	// action 与 resource.type 都是枚举：取值不在枚举内一律拒绝，绝不按"未知即放行"处理。
	switch a {
	case isolation.ActionRead, isolation.ActionWrite, isolation.ActionDelete, isolation.ActionExecute:
	default:
		return denied("iso:unknown-action", "未知动作类型"),
			aerrors.New(isolation.ErrBadContext.Code, "未知 action："+string(a))
	}
	switch r.Type {
	case isolation.ResourceMemory, isolation.ResourceDocument, isolation.ResourceExpertise,
		isolation.ResourceConnection, isolation.ResourceCredential, isolation.ResourceDecisionChain,
		// ResourceAgent（旧C70 的 `.aei` 资产）为后补值。**枚举加在契约里不等于
		// 这里就认**：漏掉这一行的话，导出一个 Agent 会被判"未知资源类型"而拒绝，
		// 而这条只有在接真系统时才暴露——替身的 `Enforce` 不看 resource.type
		isolation.ResourceAgent:
	default:
		return denied("iso:unknown-resource-type", "未知资源类型"),
			aerrors.New(isolation.ErrBadContext.Code, "未知 resource.type："+string(r.Type))
	}

	// 2) 资源归属：未登记归属一律拒绝（无人认领的资源不得被访问）。
	if r.OwnerTenant == "" {
		return denied("iso:unowned-resource", "资源未登记归属租户"),
			aerrors.New(isolation.ErrDenied.Code, "资源未登记归属租户")
	}

	// 3) 跨租户：一律拒绝。
	if r.OwnerTenant != c.TenantID {
		return denied("iso:cross-tenant", "跨租户访问被拒"),
			aerrors.New(isolation.ErrDenied.Code, isolation.ErrDenied.Message).
				WithDetail("resource_tenant", r.OwnerTenant).WithDetail("subject_tenant", c.TenantID)
	}

	// 4) 实例状态：主体所在实例不存在或已标记删除，一律拒绝（先于跨实例判定——
	//    实例都不存在时谈"跨实例"没有意义）。
	if c.AgentID != "" {
		i.mu.RLock()
		inst, known := i.instances[c.AgentID]
		i.mu.RUnlock()
		if !known {
			return denied("iso:unknown-instance", "实例不存在"),
				aerrors.New(isolation.ErrNotFound.Code, isolation.ErrNotFound.Message)
		}
		if inst.deleted {
			return denied("iso:instance-deleted", "实例已标记删除"),
				aerrors.New(isolation.ErrMarkedDeleted.Code, isolation.ErrMarkedDeleted.Message)
		}
	}

	// 5) 跨实例：同一租户内默认也拒绝读取，除非策略显式放开。
	if r.OwnerAgent != "" && c.AgentID != "" && r.OwnerAgent != c.AgentID {
		if !(a == isolation.ActionRead && i.policy.AllowCrossAgentRead) {
			return denied("iso:cross-instance", "跨实例访问被拒"),
				aerrors.New(isolation.ErrDenied.Code, "跨实例访问被拒")
		}
	}
	return isolation.Decision{Allowed: true, PolicyID: "iso:default"}, nil
}

// Purge 清理实例数据。中断时保留待清理清单并告警，避免残留数据。
func (i *Isolator) Purge(ctx context.Context, instanceID string) (isolation.PurgeResult, error) {
	if instanceID == "" {
		return isolation.PurgeResult{}, aerrors.New(isolation.ErrBadContext.Code, "instanceID 不能为空")
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	res := isolation.PurgeResult{
		InstanceID:    instanceID,
		DeletedCounts: map[string]int{},
		Pending:       append([]string(nil), i.purgePending[instanceID]...),
	}
	if len(res.Pending) > 0 {
		// 上次清理中断：先把待清理清单返回并要求重试，避免残留。
		i.purgePend.Set(float64(len(res.Pending)))
		return res, aerrors.New(isolation.ErrMarkedDeleted.Code, "上次清理未完，仍有待清理项")
	}
	// 逐类资源清理；任一类失败即把剩余写入待清理清单。
	//
	// **不含 `ResourceAgent`**：被清理的对象本身就是一个 Agent 实例，
	// "清理它自己名下的 agent 资源"没有意义——`agent` 这一类是判定用的
	// （能不能导出 / 导入这个 Agent 整体），不是实例持有的数据
	resources := []isolation.ResourceType{
		isolation.ResourceMemory, isolation.ResourceDocument, isolation.ResourceExpertise,
		isolation.ResourceConnection, isolation.ResourceCredential, isolation.ResourceDecisionChain,
	}
	for _, rt := range resources {
		n, err := purgeResource(string(rt), instanceID)
		if err != nil {
			for _, rest := range resources {
				i.purgePending[instanceID] = append(i.purgePending[instanceID], string(rest))
			}
			i.purgePend.Set(float64(len(i.purgePending[instanceID])))
			res.Pending = append([]string(nil), i.purgePending[instanceID]...)
			// 待清理清单是「没清干净」的唯一凭据：先写穿再返回。只在
			// 成功路径落库的话，中断后重启清单丢了，残留会被当成已清干净。
			if perr := i.persistLocked(i.snapshotLocked(instanceID)); perr != nil {
				return res, aerrors.Wrap(isolation.ErrMarkedDeleted.Code, "清理中断，待清理清单落库失败", perr)
			}
			return res, aerrors.Wrap(isolation.ErrMarkedDeleted.Code, "清理中断，已保留待清理清单", err)
		}
		// 记真实删除数：钩子说清了几条就是几条，
		// 0 也是诚实的 0——不再硬编码「1」把零清理报成已删。
		res.DeletedCounts[string(rt)] = n
	}
	next := i.snapshotLocked(instanceID)
	next.Deleted = true
	next.PurgePending = nil
	if err := i.persistLocked(next); err != nil {
		return res, aerrors.Wrap(isolation.ErrMarkedDeleted.Code, "清理结果落库失败", err)
	}
	inst := i.instances[instanceID]
	inst.deleted = true
	i.instances[instanceID] = inst
	delete(i.purgePending, instanceID)
	i.purgePend.Set(0)
	return res, nil
}

// Health 三态：有待清理清单为 degraded；其余 healthy（本地计算无外部依赖）。
func (i *Isolator) Health() health.Report {
	i.mu.RLock()
	pending := 0
	for _, v := range i.purgePending {
		pending += len(v)
	}
	instances := len(i.instances)
	i.mu.RUnlock()
	checks := []health.Check{
		{Name: "policy", Status: health.Healthy, Detail: "instances=" + itoa(instances)},
		{Name: "purge", Status: health.Healthy},
	}
	if pending > 0 {
		checks[1] = health.Check{Name: "purge", Status: health.Degraded,
			Detail: itoa(pending) + " 项待清理，存在残留风险"}
	}
	return health.Aggregate("C22", checks...)
}

// purgeResource 是清理钩子：由装配层注入真实存储清理逻辑。
// 返回值是**真实删除条数**——0 也是诚实的结果，只有装配层知道清了几条。
var purgeResource = defaultPurgeHook

// defaultPurgeHook 未注入真实清理实现时的默认钩子：
// **fail-loud**——骨架只校验参数，没有任何数据被真正删除，绝不能报清理成功。
// 返回 ISO-503-005 让 Purge 把全部类别挂进待清理清单，原因如实带出。
func defaultPurgeHook(kind, instanceID string) (int, error) {
	if instanceID == "" {
		return 0, aerrors.New(isolation.ErrBadContext.Code, "instanceID 不能为空")
	}
	return 0, aerrors.New(isolation.ErrPurgeUnimplemented.Code,
		"清理实现未注入：类别 "+kind+"（实例 "+instanceID+"）没有任何数据被真正删除"+
			"——装配层须 SetPurgeHook 接真实存储清理（C18/C11/C20/C19）")
}

// SetPurgeHook 供装配层注入真实的资源清理实现（接 C18 / C11 / C20 / C19）；
// 传 nil 复位为默认钩子。钩子返回真实删除条数（0 表示该类没有数据可清）。
func SetPurgeHook(fn func(kind, instanceID string) (int, error)) {
	if fn == nil {
		purgeResource = defaultPurgeHook
		return
	}
	purgeResource = fn
}

// ErrUnavailable 供上层识别"隔离器不可用"场景；本实现无外部依赖，仅作占位。
var ErrUnavailable = aerrors.New(isolation.ErrBadContext.Code, "隔离器不可用")

func denied(policyID, reason string) isolation.Decision {
	return isolation.Decision{Allowed: false, Reason: reason, PolicyID: policyID}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
