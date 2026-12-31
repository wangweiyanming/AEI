package memory

// C27 Store 端口的内存层判据。
//
// 三件事必须被钉住：
//  1. 注入后写路径**经端口**且携带完整的新态（整条 upsert）；
//  2. 库写不进去就**不提交内存**——静默成功的租户只活到下一次
//     重启，「配了没生效」比这次失败更难查（GrantRole 还必须把
//     内存预改回滚回去）；
//  3. Load 从台账重建四样状态，幂等键台账跟着租户回来。

import (
	"context"
	"errors"
	"strings"
	"testing"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// recStore 记录型 Store 替身：记录每类调用、可选定点失败。
type recStore struct {
	tenants   []tenant.StoredTenant
	members   []tenant.MembershipView
	dists     []tenant.DistributionView
	removed   []string
	failAt    map[string]int // 方法名 → 从第几次调用起失败（1 起）
	callCount map[string]int
}

func newRecStore(failAt map[string]int) *recStore {
	return &recStore{failAt: failAt, callCount: map[string]int{}}
}

func (r *recStore) tick(name string) bool {
	r.callCount[name]++
	return r.failAt[name] > 0 && r.callCount[name] >= r.failAt[name]
}

func (r *recStore) LoadTenants(ctx context.Context) ([]tenant.StoredTenant, error) {
	out := append([]tenant.StoredTenant(nil), r.tenants...)
	return out, nil
}

func (r *recStore) LoadMemberships(ctx context.Context) ([]tenant.MembershipView, error) {
	out := append([]tenant.MembershipView(nil), r.members...)
	return out, nil
}

func (r *recStore) LoadDistributions(ctx context.Context) ([]tenant.DistributionView, error) {
	out := append([]tenant.DistributionView(nil), r.dists...)
	return out, nil
}

func (r *recStore) UpsertTenant(ctx context.Context, t tenant.StoredTenant) error {
	if r.tick("tenant") {
		return errors.New("库不可用")
	}
	for i := range r.tenants {
		if r.tenants[i].ID == t.ID {
			r.tenants[i] = t
			return nil
		}
	}
	r.tenants = append(r.tenants, t)
	return nil
}

func (r *recStore) RemoveTenant(ctx context.Context, tenantID string) error {
	if r.tick("remove") {
		return errors.New("库不可用")
	}
	r.removed = append(r.removed, tenantID)
	kept := r.tenants[:0]
	for _, t := range r.tenants {
		if t.ID != tenantID {
			kept = append(kept, t)
		}
	}
	r.tenants = kept
	members := r.members[:0]
	for _, mv := range r.members {
		if mv.TenantID != tenantID {
			members = append(members, mv)
		}
	}
	r.members = members
	return nil
}

func (r *recStore) UpsertMembership(ctx context.Context, m tenant.MembershipView) error {
	if r.tick("member") {
		return errors.New("库不可用")
	}
	for i := range r.members {
		if r.members[i].TenantID == m.TenantID && r.members[i].UserID == m.UserID {
			r.members[i] = m
			return nil
		}
	}
	r.members = append(r.members, m)
	return nil
}

func (r *recStore) UpsertDistribution(ctx context.Context, d tenant.DistributionView) error {
	if r.tick("dist") {
		return errors.New("库不可用")
	}
	for i := range r.dists {
		if r.dists[i].ID == d.ID {
			r.dists[i] = d
			return nil
		}
	}
	r.dists = append(r.dists, d)
	return nil
}

// 编译期断言：替身符合端口形状。
var _ tenant.Store = (*recStore)(nil)

// TestTenantWritesGoThroughStorePort 注入后每条写路径必须经端口，
// 且携带整条新态（先库后内存的「库」那一半真的发生了）。
func TestTenantWritesGoThroughStorePort(t *testing.T) {
	ctx := context.Background()
	st := newRecStore(nil)
	m := New(WithRegistry(metrics.NewMem()), WithStore(st))

	tv, err := m.CreateTenant(ctx, tenant.Tenant{
		Name: "acme", IdempotencyKey: "idem-1",
		Quota: tenant.Quota{Seats: 5},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if len(st.tenants) != 1 || st.tenants[0].ID != tv.ID || st.tenants[0].IdempotencyKey != "idem-1" {
		t.Fatalf("UpsertTenant 未携带完整条目： %+v", st.tenants)
	}

	if _, err := m.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u1", Roles: []string{"member"}, Skills: []string{"go"},
	}, "platform_admin"); err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	if len(st.members) != 1 || st.members[0].UserID != "u1" {
		t.Fatalf("UpsertMembership 未发生： %+v", st.members)
	}
	if len(st.members[0].Roles) != 1 || st.members[0].Roles[0] != "member" {
		t.Fatalf("成员新态不完整： %+v", st.members[0])
	}

	if err := m.GrantRole(ctx, tv.ID, "u1", "lead", "platform_admin"); err != nil {
		t.Fatalf("授角色失败：%v", err)
	}
	if got := st.members[0].Roles; len(got) != 2 || got[1] != "lead" {
		t.Fatalf("授角色后整条新态必须落库： %+v", got)
	}

	dv, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-1", Scope: tenant.Scope{TenantIDs: []string{tv.ID}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("分发失败：%v", err)
	}
	if len(st.dists) != 1 || st.dists[0].ID != dv.ID {
		t.Fatalf("UpsertDistribution 未发生： %+v", st.dists)
	}
	if err := m.RevokeDistribution(ctx, dv.ID, "platform_admin"); err != nil {
		t.Fatalf("撤回失败：%v", err)
	}
	if !st.dists[0].Revoked {
		t.Fatal("撤销位必须整条落库")
	}
}

// TestTenantStoreFailureAbortsCommit 库写不进去就不提交内存；
// GrantRole 还必须把内存预改回滚回去。
func TestTenantStoreFailureAbortsCommit(t *testing.T) {
	ctx := context.Background()
	// UpsertMembership 第一次成功（AddMember），第二次起失败（GrantRole）。
	st := newRecStore(map[string]int{"member": 2})
	m := New(WithRegistry(metrics.NewMem()), WithStore(st))

	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme"}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if _, err := m.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u1", Roles: []string{"member"},
	}, "platform_admin"); err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	if err := m.GrantRole(ctx, tv.ID, "u1", "lead", "platform_admin"); err == nil {
		t.Fatal("库失败时 GrantRole 必须报错，不许静默成功")
	}
	if got := m.Roles(tv.ID, "u1"); len(got) != 1 || got[0] != "member" {
		t.Fatalf("库失败后内存预改必须回滚，实得 %+v", got)
	}

	// 库不可用时创建租户失败，内存里不能有半截租户。
	st2 := newRecStore(map[string]int{"tenant": 1})
	m2 := New(WithRegistry(metrics.NewMem()), WithStore(st2))
	if _, err := m2.CreateTenant(ctx, tenant.Tenant{Name: "ghost"}, "platform_admin"); err == nil {
		t.Fatal("库失败时 CreateTenant 必须报错")
	}
	tenants, _ := m2.ListTenants(ctx)
	if len(tenants) != 0 {
		t.Fatalf("库失败不提交内存：内存里不应有租户，实得 %d", len(tenants))
	}
}

// TestTenantLoadRebuildsFromStore 冷内存 + Load：四样状态全部从台账回来，
// 幂等键台账跟着租户回来（重放同键返回首次租户）。
func TestTenantLoadRebuildsFromStore(t *testing.T) {
	ctx := context.Background()
	st := newRecStore(nil)
	src := New(WithRegistry(metrics.NewMem()), WithStore(st))
	tv, err := src.CreateTenant(ctx, tenant.Tenant{
		Name: "acme", IdempotencyKey: "idem-1",
	}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if _, err := src.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u1", Roles: []string{"member"}, Skills: []string{"go"},
	}, "platform_admin"); err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	if err := src.GrantRole(ctx, tv.ID, "u1", "lead", "platform_admin"); err != nil {
		t.Fatalf("授角色失败：%v", err)
	}
	if err := src.SetDuty(ctx, tv.ID, "u1", tenant.Duty{OnDuty: false}, "platform_admin"); err != nil {
		t.Fatalf("排班失败：%v", err)
	}
	dv, err := src.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-1", Scope: tenant.Scope{TenantIDs: []string{tv.ID}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("分发失败：%v", err)
	}
	if err := src.RevokeDistribution(ctx, dv.ID, "platform_admin"); err != nil {
		t.Fatalf("撤回失败：%v", err)
	}

	// 冷内存重建。
	dst := New(WithRegistry(metrics.NewMem()), WithStore(st))
	if err := dst.Load(ctx); err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	got, err := dst.CreateTenant(ctx, tenant.Tenant{
		Name: "别的名字", IdempotencyKey: "idem-1",
	}, "platform_admin")
	if err != nil {
		t.Fatalf("幂等重放失败：%v", err)
	}
	if got.ID != tv.ID {
		t.Fatalf("幂等键重放必须返回首次租户 %s，实得 %s", tv.ID, got.ID)
	}
	if got.Name != "acme" {
		t.Fatalf("幂等重放返回的是首次租户的完整视图，实得名字 %q", got.Name)
	}
	if r := dst.Roles(tv.ID, "u1"); len(r) != 2 {
		t.Fatalf("角色必须从台账重建（member+lead），实得 %+v", r)
	}
	members, err := dst.ListMembers(ctx, tv.ID)
	if err != nil || len(members) != 1 {
		t.Fatalf("成员必须从台账重建：%v %+v", err, members)
	}
	if members[0].DutySet != true || members[0].Duty.OnDuty {
		t.Fatalf("排班必须从台账重建（DutySet=true, OnDuty=false）： %+v", members[0])
	}
	if len(members[0].Skills) != 1 || members[0].Skills[0] != "go" {
		t.Fatalf("技能必须从台账重建： %+v", members[0].Skills)
	}
	if err := dst.RevokeDistribution(ctx, dv.ID, "platform_admin"); err != nil {
		t.Fatalf("撤回态必须从台账重建（已撤销记录可见）：%v", err)
	}
}

// TestTenantHealthMarksPersisted 健康行必须说出持久化状态。
func TestTenantHealthMarksPersisted(t *testing.T) {
	m1 := New(WithRegistry(metrics.NewMem()))
	for _, c := range m1.Health().Checks {
		if c.Name == "store" {
			if strings.Contains(c.Detail, "persisted") {
				t.Fatalf("未注入 store 的健康行不应标 persisted：%q", c.Detail)
			}
		}
	}
	m2 := New(WithRegistry(metrics.NewMem()), WithStore(newRecStore(nil)))
	found := false
	for _, c := range m2.Health().Checks {
		if c.Name == "store" && strings.Contains(c.Detail, ",persisted") {
			found = true
		}
	}
	if !found {
		t.Fatal("注入 store 后健康行必须标 ,persisted")
	}
}
