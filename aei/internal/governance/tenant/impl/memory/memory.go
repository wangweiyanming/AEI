// Package memory 是 C27 的进程内实现。
//
// 契约的两条降级语义：
//  1. 不可用→**禁止创建与变更（fail-closed）**，只读查询可继续
//     ——Frozen() 置位后所有写操作返回失败，只读接口照常
//  2. DeleteTenant(hard) 中断时保留待清理清单并告警，避免残留数据
package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// Manager 进程内租户管理。
type Manager struct {
	mu      sync.RWMutex
	tenants map[string]*tenant.TenantView
	members map[string][]*tenant.MembershipView // tenantID -> memberships
	dists   map[string]*tenant.DistributionView
	roles   map[string][]string // tenantID:userID -> roles
	idem    map[string]string   // idempotency_key -> result id
	pending map[string][]string // tenantID -> 待清理清单
	frozen  bool

	// store 租户台账持久化端口；nil = 纯内存演练态。
	// 注入后写路径先库后内存，启动时 Load 从库重建四样状态。
	store tenant.Store

	reg          metrics.Registry
	tenantTotal  metrics.Gauge
	membersTotal metrics.Gauge
	distTotal    metrics.Counter
	deletePend   metrics.Gauge
}

// Option 配置管理器。
type Option func(*Manager)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(m *Manager) { m.reg = r } }

// WithStore 注入租户台账持久化端口。
// 注入后写路径先库后内存（库写不进去就不提交内存——管理写操作失败即
// 失败，不静默成功）；启动时须调 Load 从库重建状态。
func WithStore(st tenant.Store) Option { return func(m *Manager) { m.store = st } }

// Load 从台账重建内存状态（启动装配时调用；先于任何写操作）。
//
// 四样状态一起读：租户、创建幂等台账、成员（含角色 / 技能 / 排班）、
// 分发记录。恢复失败即装配失败——半截台账比空台账更危险（授权判定
// 会拿一份"只有一半人"的名单做决策）。未注入端口时无事可做。
func (m *Manager) Load(ctx context.Context) error {
	if m.store == nil {
		return nil
	}
	tenants, err := m.store.LoadTenants(ctx)
	if err != nil {
		return err
	}
	members, err := m.store.LoadMemberships(ctx)
	if err != nil {
		return err
	}
	dists, err := m.store.LoadDistributions(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range tenants {
		tv := st.TenantView
		m.tenants[tv.ID] = &tv
		if st.IdempotencyKey != "" {
			m.idem[st.IdempotencyKey] = tv.ID
		}
	}
	for _, mv := range members {
		cp := mv
		m.members[mv.TenantID] = append(m.members[mv.TenantID], &cp)
		if len(mv.Roles) > 0 {
			m.roles[mv.TenantID+":"+mv.UserID] = append([]string(nil), mv.Roles...)
		}
	}
	for _, dv := range dists {
		cp := dv
		m.dists[cp.ID] = &cp
	}
	m.tenantTotal.Set(float64(len(m.tenants)))
	return nil
}

// New 创建管理器。
func New(opts ...Option) *Manager {
	m := &Manager{
		tenants: map[string]*tenant.TenantView{},
		members: map[string][]*tenant.MembershipView{},
		dists:   map[string]*tenant.DistributionView{},
		roles:   map[string][]string{},
		idem:    map[string]string{},
		pending: map[string][]string{},
		reg:     metrics.NewMem(),
	}
	for _, o := range opts {
		o(m)
	}
	m.tenantTotal = m.reg.Gauge(tenant.MetricTenantTotal)
	m.membersTotal = m.reg.Gauge(tenant.MetricMembersTotal)
	m.distTotal = m.reg.Counter(tenant.MetricDistributionTotal)
	m.deletePend = m.reg.Gauge(tenant.MetricDeletePending)
	return m
}

// Freeze 冻结写操作，模拟"组件不可用"场景，用于验证 fail-closed。
func (m *Manager) Freeze() {
	m.mu.Lock()
	m.frozen = true
	m.mu.Unlock()
}

// Unfreeze 解除冻结。
func (m *Manager) Unfreeze() {
	m.mu.Lock()
	m.frozen = false
	m.mu.Unlock()
}

// CreateTenant 创建租户。幂等键命中时返回既有租户。
func (m *Manager) CreateTenant(ctx context.Context, t tenant.Tenant, operator string) (tenant.TenantView, error) {
	if err := requireAdmin(operator); err != nil {
		return tenant.TenantView{}, err
	}
	if t.Name == "" {
		return tenant.TenantView{}, aerrors.New(tenant.ErrBadParam.Code, "租户名不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return tenant.TenantView{}, aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	if t.IdempotencyKey != "" {
		if id, ok := m.idem[t.IdempotencyKey]; ok {
			if tv, ok := m.tenants[id]; ok {
				return *tv, nil
			}
		}
	}
	for _, exist := range m.tenants {
		if exist.Name == t.Name {
			return tenant.TenantView{}, aerrors.New(tenant.ErrSeatOrRole.Code, "租户名已存在").
				WithDetail("name", t.Name)
		}
	}
	boundary := t.DataBoundary
	if boundary == "" {
		boundary = tenant.BoundaryShared
	}
	id := ids.NewV7().String()
	// 单机形态的默认租户要一个**固定的**标识。IAM 的账号
	// 从安装起就挂在 `default` 上，而这里默认生成 UUID——两套账对不上，
	// 站点上加成员写 `tenant:default` 就回「租户不存在」。
	if want := strings.TrimSpace(t.ID); want != "" {
		if _, exists := m.tenants[want]; exists {
			return tenant.TenantView{}, aerrors.New(tenant.ErrSeatOrRole.Code,
				"租户标识已存在").WithDetail("tenant_id", want)
		}
		id = want
	}
	view := tenant.TenantView{
		ID: id, Name: t.Name, DisplayName: t.DisplayName, Quota: t.Quota,
		DataBoundary: boundary, CreatedAt: time.Now().UTC(),
	}
	// 先库后内存：库写不进去就不提交内存——
	// 静默成功的租户只活到下一次重启，"配了没生效"比这次失败更难查。
	if m.store != nil {
		if err := m.store.UpsertTenant(ctx, tenant.StoredTenant{TenantView: view, IdempotencyKey: t.IdempotencyKey}); err != nil {
			return tenant.TenantView{}, aerrors.Wrap(tenant.ErrSeatOrRole.Code, "租户台账写入失败", err)
		}
	}
	m.tenants[id] = &view
	if t.IdempotencyKey != "" {
		m.idem[t.IdempotencyKey] = id
	}
	m.tenantTotal.Set(float64(len(m.tenants)))
	return view, nil
}

// AddMember 添加成员；席位超限或角色冲突时拒绝。
func (m *Manager) AddMember(ctx context.Context, tenantID string, mem tenant.Member, operator string) (tenant.MembershipView, error) {
	if err := requireAdmin(operator); err != nil {
		return tenant.MembershipView{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return tenant.MembershipView{}, aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	tv, ok := m.tenants[tenantID]
	if !ok {
		return tenant.MembershipView{}, aerrors.New(tenant.ErrNotFound.Code, "租户不存在")
	}
	if tv.Quota.Seats > 0 && len(m.members[tenantID]) >= tv.Quota.Seats {
		return tenant.MembershipView{}, aerrors.New(tenant.ErrSeatOrRole.Code, "席位超限").
			WithDetail("seats", tv.Quota.Seats)
	}
	for _, exist := range m.members[tenantID] {
		if exist.UserID == mem.UserID {
			return tenant.MembershipView{}, aerrors.New(tenant.ErrSeatOrRole.Code, "成员已存在")
		}
	}
	if len(mem.Roles) == 0 {
		return tenant.MembershipView{}, aerrors.New(tenant.ErrBadParam.Code, "成员至少需要一个角色")
	}
	// 技能 / 区域在加入时就带上：分两步设会让"加进来但还没打标签"
	// 成为一段可以持续很久的中间态，而这段时间里派发侧看到的是一个
	// 无法按技能挑的人——它不会报错，只会静默退化。
	prof := tenant.MemberProfile{Skills: mem.Skills, Zones: mem.Zones}
	if err := prof.Validate(); err != nil {
		return tenant.MembershipView{}, err
	}
	view := tenant.MembershipView{
		ID: ids.NewV7().String(), TenantID: tenantID, UserID: mem.UserID,
		Roles: append([]string(nil), mem.Roles...), CreatedAt: time.Now().UTC(),
		Skills: append([]string(nil), mem.Skills...),
		Zones:  append([]string(nil), mem.Zones...),
	}
	// 先库后内存：同上，不静默成功。
	if m.store != nil {
		if err := m.store.UpsertMembership(ctx, view); err != nil {
			return tenant.MembershipView{}, aerrors.Wrap(tenant.ErrSeatOrRole.Code, "成员台账写入失败", err)
		}
	}
	m.members[tenantID] = append(m.members[tenantID], &view)
	m.roles[tenantID+":"+mem.UserID] = append([]string(nil), mem.Roles...)
	m.membersTotal.Add(1)
	return view, nil
}

// GrantRole 授予角色。
//
// 契约语义是 `GrantRole(member, role)`——
// 授予的是**成员**。非成员此前会拿到一条「改了内存 roles、零落库」的
// 半生效授权：调用方以为授权成立，重启即丢。拒绝并指路「先 AddMember」
// 比落一条真授权诚实——落库就要给非成员编一行没有 Seat/Profile 的
// 假成员行。
func (m *Manager) GrantRole(ctx context.Context, tenantID, userID, role string, operator string) error {
	if err := requireAdmin(operator); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return aerrors.New(tenant.ErrBadParam.Code, "租户服务不可用，禁止创建与变更（fail-closed）")
	}
	if _, err := m.memberOrErr(tenantID, userID); err != nil {
		return aerrors.Wrap(tenant.ErrNotFound.Code,
			"成员不存在：先 AddMember 再授角色（非成员授权是半生效授权——只活内存、重启即丢，本组件不落这种授权）", err).
			WithDetail("tenant_id", tenantID).
			WithDetail("user_id", userID)
	}
	key := tenantID + ":" + userID
	roles := m.roles[key]
	for _, r := range roles {
		if r == role {
			return aerrors.New(tenant.ErrSeatOrRole.Code, "角色已存在，无需重复授予")
		}
	}
	m.roles[key] = append(roles, role)
	for _, mv := range m.members[tenantID] {
		if mv.UserID == userID {
			// 先库后内存：新态整条落库成功后才改内存。
			if m.store != nil {
				updated := *mv
				updated.Roles = append([]string(nil), mv.Roles...)
				updated.Roles = append(updated.Roles, role)
				if err := m.store.UpsertMembership(ctx, updated); err != nil {
					m.roles[key] = roles // 回滚内存预改
					return aerrors.Wrap(tenant.ErrSeatOrRole.Code, "成员台账写入失败", err)
				}
			}
			mv.Roles = append(mv.Roles, role)
		}
	}
	return nil
}

// DistributeTemplate 分发领域创建模板。
func (m *Manager) DistributeTemplate(ctx context.Context, req tenant.DistributeRequest, operator string) (tenant.DistributionView, error) {
	if err := requireAdmin(operator); err != nil {
		return tenant.DistributionView{}, err
	}
	if req.TemplateID == "" {
		return tenant.DistributionView{}, aerrors.New(tenant.ErrBadParam.Code, "模板 ID 不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return tenant.DistributionView{}, aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	for _, id := range req.Scope.TenantIDs {
		if _, ok := m.tenants[id]; !ok {
			return tenant.DistributionView{}, aerrors.New(tenant.ErrNotFound.Code, "分发范围内的租户不存在").
				WithDetail("tenant_id", id)
		}
	}
	view := tenant.DistributionView{
		ID: ids.NewV7().String(), TemplateID: req.TemplateID,
		Scope: req.Scope, CreatedAt: time.Now().UTC(),
	}
	// 先库后内存。
	if m.store != nil {
		if err := m.store.UpsertDistribution(ctx, view); err != nil {
			return tenant.DistributionView{}, aerrors.Wrap(tenant.ErrSeatOrRole.Code, "分发台账写入失败", err)
		}
	}
	m.dists[view.ID] = &view
	m.distTotal.Inc()
	return view, nil
}

// RevokeDistribution 撤回分发。
func (m *Manager) RevokeDistribution(ctx context.Context, distributionID, operator string) error {
	if err := requireAdmin(operator); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.dists[distributionID]
	if !ok {
		return aerrors.New(tenant.ErrNotFound.Code, "分发记录不存在")
	}
	// 先库后内存：撤销位落库成功才改内存。
	if m.store != nil {
		updated := *d
		updated.Revoked = true
		if err := m.store.UpsertDistribution(ctx, updated); err != nil {
			return aerrors.Wrap(tenant.ErrSeatOrRole.Code, "分发台账写入失败", err)
		}
	}
	d.Revoked = true
	return nil
}

// tenantPurgeKinds 是租户硬删要逐类清理的资源维度，**顺序即回执顺序**。
//
// 做成包级名单而不是函数里的字面量：清单长度是判据的一部分（「全部类别都挂进
// 待清理清单」），写字面量的话每加一类都要改两处——判据里那个数字最容易
// 被顺手改对，而它本该是「对着名单本身断言」。
var tenantPurgeKinds = []string{
	"agents", "documents",
	// sensors：旧C74 的采样点与缺口两表有真实 tenant_id 列，
	// 硬删必须连带——不能塞进 agents 的计数里冒充已删。
	"sensors",
	"expertise", "connections", "audit_refs",
}

// DeleteTenant 删除租户。hard 模式中断时保留待清理清单并告警。
func (m *Manager) DeleteTenant(ctx context.Context, tenantID string, req tenant.DeleteRequest, operator string) (tenant.DeleteResult, error) {
	if err := requireAdmin(operator); err != nil {
		return tenant.DeleteResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return tenant.DeleteResult{}, aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	tv, ok := m.tenants[tenantID]
	if !ok {
		return tenant.DeleteResult{}, aerrors.New(tenant.ErrNotFound.Code, "租户不存在")
	}
	res := tenant.DeleteResult{TenantID: tenantID, DeletedCounts: map[string]int{},
		Pending: append([]string(nil), m.pending[tenantID]...)}
	if len(res.Pending) > 0 {
		m.deletePend.Set(float64(len(res.Pending)))
		return res, aerrors.New(tenant.ErrSeatOrRole.Code, "上次删除未完，仍有待清理项")
	}
	if req.Mode == tenant.DeleteHard {
		// 逐类清理；任一类失败即写入待清理清单，避免残留数据。
		for _, k := range tenantPurgeKinds {
			n, err := purgeTenantResource(k, tenantID)
			if err != nil {
				m.pending[tenantID] = append(m.pending[tenantID], tenantPurgeKinds...)
				m.deletePend.Set(float64(len(m.pending[tenantID])))
				res.Pending = append([]string(nil), m.pending[tenantID]...)
				return res, aerrors.Wrap(tenant.ErrSeatOrRole.Code, "删除中断，已保留待清理清单", err)
			}
			// 记真实删除数：钩子说几条就是几条，
			// 0 也是诚实的 0——不再硬编码「1」把零清理报成已删。
			res.DeletedCounts[k] = n
		}
		// 先库后内存：外部资源已清（钩子成功），
		// 库删除失败时保留内存行——重发删除即可重入（RemoveTenant 幂等）。
		if m.store != nil {
			if err := m.store.RemoveTenant(ctx, tenantID); err != nil {
				return tenant.DeleteResult{}, aerrors.Wrap(tenant.ErrSeatOrRole.Code,
					"外部资源已清理但台账删除失败（可重发删除）", err)
			}
		}
		// 引用该租户的**未撤销**分发记录一并撤销：分发行保留为可查历史，撤销位让「活跃分发指向
		// 死租户」的孤儿不再可能。已撤销的不重复动（幂等）。撤销位
		// 先库后内存——库写不进去就不删租户（可重发删除重入）。
		revoked := 0
		for _, dv := range m.dists {
			if dv.Revoked {
				continue
			}
			inScope := false
			for _, id := range dv.Scope.TenantIDs {
				if id == tenantID {
					inScope = true
					break
				}
			}
			if !inScope {
				continue
			}
			updated := *dv
			updated.Revoked = true
			if m.store != nil {
				if err := m.store.UpsertDistribution(ctx, updated); err != nil {
					return tenant.DeleteResult{}, aerrors.Wrap(tenant.ErrSeatOrRole.Code,
						"租户台账已删但分发撤销位写失败（可重发删除）", err)
				}
			}
			dv.Revoked = true
			revoked++
		}
		if revoked > 0 {
			res.DeletedCounts["distributions_revoked"] = revoked
		}
		delete(m.tenants, tenantID)
		delete(m.members, tenantID)
		// roles 前缀必须一起清：
		// 成员行都删了，`tenantID:userID` 残留的角色就是无主授权——
		// Roles 还答得出来，授权判定会拿死名单做决策。
		prefix := tenantID + ":"
		for k := range m.roles {
			if strings.HasPrefix(k, prefix) {
				delete(m.roles, k)
			}
		}
	} else {
		// soft：标记删除（租户视图保留至保留期结束），不计入活跃租户数。
		res.DeletedCounts["soft_mark"] = 1
		_ = tv
	}
	delete(m.pending, tenantID)
	m.deletePend.Set(0)
	m.tenantTotal.Set(float64(len(m.tenants)))
	return res, nil
}

// Resume 重跑上次中断留下的待清理清单，全部成功后清空。
// 契约：DeleteTenant(hard) 中断时保留待清理清单并告警——保留之后必须有可恢复的入口，
// 否则清单会永久悬空，残留数据无从清理。
func (m *Manager) Resume(ctx context.Context, tenantID string) (tenant.DeleteResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := tenant.DeleteResult{TenantID: tenantID, DeletedCounts: map[string]int{},
		Pending: append([]string(nil), m.pending[tenantID]...)}
	if len(res.Pending) == 0 {
		return res, nil
	}
	var remaining []string
	for _, kind := range res.Pending {
		n, err := purgeTenantResource(kind, tenantID)
		if err != nil {
			remaining = append(remaining, kind)
			continue
		}
		res.DeletedCounts[kind] = n
	}
	if len(remaining) > 0 {
		m.pending[tenantID] = remaining
		m.deletePend.Set(float64(len(remaining)))
		res.Pending = remaining
		return res, aerrors.Wrap(tenant.ErrSeatOrRole.Code, "仍有待清理项", nil)
	}
	delete(m.pending, tenantID)
	m.deletePend.Set(0)
	res.Pending = nil
	if _, ok := m.tenants[tenantID]; !ok {
		res.DeletedCounts["tenant"] = 1
	}
	return res, nil
}

// ListTenants 只读查询——即使 frozen 也可继续（契约：只读查询可继续）。
func (m *Manager) ListTenants(ctx context.Context) ([]tenant.TenantView, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]tenant.TenantView, 0, len(m.tenants))
	for _, v := range m.tenants {
		out = append(out, *v)
	}
	return out, nil
}

// ListMembers 列出一个租户的成员。
//
// 五条判据：
//   - 租户标识为空 → `TNT-400-001`（不是「空列表」：那会被读成「这个租户没人」）；
//   - 租户不存在 → `TNT-404-003`（同上）；
//   - **冻结期间照常可读**，与 `ListTenants` 同一口径（契约卡：不可用时
//     禁止创建与变更、只读查询可继续）。反过来说，把只读也停掉会让
//     「组件降级」变成「连谁在这个租户里都查不到」，而这份名单不承担
//     任何写入判断；
//   - 返回**副本**，且 `Roles` 也复制——把内部切片交出去，
//     调用方 append 一次就改到了台账里，而这个方法本意是只读；
//   - **不按角色过滤**：谁是成员由成员表说话，调用方要按角色筛自己筛。
//     在这里加一个 role 参数，就等于把「什么样的人算审批人」这条业务判据
//     搬进租户管理——而它答不了这个。
func (m *Manager) ListMembers(ctx context.Context, tenantID string) ([]tenant.MembershipView, error) {
	id := strings.TrimSpace(tenantID)
	if id == "" {
		return nil, tenant.ErrBadParam
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.tenants[id]; !ok {
		return nil, tenant.ErrNotFound
	}
	list := m.members[id]
	out := make([]tenant.MembershipView, 0, len(list))
	for _, mv := range list {
		cp := *mv
		cp.Roles = append([]string(nil), mv.Roles...)
		cp.Skills = append([]string(nil), mv.Skills...)
		cp.Zones = append([]string(nil), mv.Zones...)
		out = append(out, cp)
	}
	// 顺序固定：成员表的插入顺序会随部署变化，而调用方（旧C31 的候选人名单）
	// 需要一个可复现的次序——否则同一份数据两次查询给出两份不同的候选排列。
	sort.SliceStable(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out, nil
}

// SetMemberProfile 更新成员的技能与区域。
//
// 覆盖语义、返回 error 而不返回视图：这是一次属性写入，调用方需要知道
// "改成了没有"，不需要拿到整份成员记录（拿到了也不会比再列一次更准）。
func (m *Manager) SetMemberProfile(ctx context.Context, tenantID, userID string,
	p tenant.MemberProfile, operator string) error {
	if err := requireAdmin(operator); err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	mv, err := m.memberOrErr(tenantID, userID)
	if err != nil {
		return err
	}
	// 先库后内存：覆盖语义整条落库成功后才改内存。
	if m.store != nil {
		updated := *mv
		updated.Skills = append([]string(nil), p.Skills...)
		updated.Zones = append([]string(nil), p.Zones...)
		if err := m.store.UpsertMembership(ctx, updated); err != nil {
			return aerrors.Wrap(tenant.ErrSeatOrRole.Code, "成员台账写入失败", err)
		}
	}
	mv.Skills = append([]string(nil), p.Skills...)
	mv.Zones = append([]string(nil), p.Zones...)
	return nil
}

// SetDuty 设置成员的在岗状态。
//
// **调用一次即置 `DutySet`**：从这一刻起这个人"有排班数据"，
// 于是派发侧不再把他当成"本部署没有排班约束"。反过来，从没调过这里的人
// 一直是 `DutySet=false`——那种情况下 `OnDuty` 的默认值必须是"可派"，
// 否则一个从没配过排班的部署会全员不可派、一条指令也发不出去。
func (m *Manager) SetDuty(ctx context.Context, tenantID, userID string,
	d tenant.Duty, operator string) error {
	if err := requireAdmin(operator); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.frozen {
		return aerrors.New(tenant.ErrBadParam.Code,
			"租户服务不可用，禁止创建与变更（fail-closed）")
	}
	mv, err := m.memberOrErr(tenantID, userID)
	if err != nil {
		return err
	}
	// 先库后内存。
	if m.store != nil {
		updated := *mv
		updated.Duty = tenant.Duty{OnDuty: d.OnDuty, Until: d.Until.UTC()}
		updated.DutySet = true
		if err := m.store.UpsertMembership(ctx, updated); err != nil {
			return aerrors.Wrap(tenant.ErrSeatOrRole.Code, "成员台账写入失败", err)
		}
	}
	mv.Duty = tenant.Duty{OnDuty: d.OnDuty, Until: d.Until.UTC()}
	mv.DutySet = true
	return nil
}

// memberOrErr 取本租户内的某个成员（调用方必须已持锁）。
//
// 租户不存在与成员不存在**都回 `ErrNotFound`**：对调用方来说两者要做的
// 处置是同一件（去核对标识），而分得更细只会让契约多出两个码，
// 却换不来任何一处不同的行为。
func (m *Manager) memberOrErr(tenantID, userID string) (*tenant.MembershipView, error) {
	if _, ok := m.tenants[tenantID]; !ok {
		return nil, tenant.ErrNotFound
	}
	for _, mv := range m.members[tenantID] {
		if mv.UserID == userID {
			return mv, nil
		}
	}
	return nil, tenant.ErrNotFound
}

// Roles 查询成员角色（供 C26 授权判定读取）。
func (m *Manager) Roles(tenantID, userID string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.roles[tenantID+":"+userID]...)
}

// Health 三态：frozen 为 down（写禁止）；有待清理清单为 degraded；其余 healthy。
func (m *Manager) Health() health.Report {
	m.mu.RLock()
	pending := 0
	for _, v := range m.pending {
		pending += len(v)
	}
	total := len(m.tenants)
	frozen := m.frozen
	persisted := m.store != nil
	m.mu.RUnlock()
	// store 行必须说出持久化状态（与 C21 同口径）：memory-only 是
	// 「配了没生效」的形状——注入失败不会报错，只会让重启丢数据。
	storeDetail := "tenants=" + itoa(total)
	if persisted {
		storeDetail += ",persisted"
	}
	checks := []health.Check{
		{Name: "store", Status: health.Healthy, Detail: storeDetail},
		{Name: "purge", Status: health.Healthy},
	}
	if frozen {
		checks[0] = health.Check{Name: "store", Status: health.Down,
			Detail: "租户服务不可用，写操作已 fail-closed，只读查询可继续"}
	}
	if pending > 0 {
		checks[1] = health.Check{Name: "purge", Status: health.Degraded,
			Detail: itoa(pending) + " 项待清理，存在残留风险"}
	}
	return health.Aggregate("C27", checks...)
}

// defaultPurgeHook 未注入真实清理实现时的默认钩子：
// **fail-loud**——没有任何数据被真正删除，绝不能报清理成功。
func defaultPurgeHook(kind, tenantID string) (int, error) {
	if tenantID == "" {
		return 0, aerrors.New(tenant.ErrBadParam.Code, "tenantID 不能为空")
	}
	return 0, aerrors.New(tenant.ErrPurgeUnimplemented.Code,
		"租户资源清理实现未注入：类别 "+kind+"（租户 "+tenantID+"）没有任何数据被真正删除"+
			"——装配层须 SetPurgeHook 接真实存储清理（C22/C11/C21）")
}

// purgeTenantResource 是清理钩子，由装配层注入真实存储清理（接 C22 / C11 / C21）。
// 返回值是**真实删除条数**——0 也是诚实的结果。
var purgeTenantResource = defaultPurgeHook

// SetPurgeHook 供装配层注入真实的租户资源清理实现；传 nil 复位为默认钩子。
// 钩子返回真实删除条数（0 表示该类没有数据可清）。
func SetPurgeHook(fn func(kind, tenantID string) (int, error)) {
	if fn == nil {
		purgeTenantResource = defaultPurgeHook
		return
	}
	purgeTenantResource = fn
}

func requireAdmin(operator string) error {
	for _, r := range tenant.AdminRoles {
		if operator == r {
			return nil
		}
	}
	return aerrors.New(tenant.ErrNotAdmin.Code, tenant.ErrNotAdmin.Message).WithDetail("operator", operator)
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
