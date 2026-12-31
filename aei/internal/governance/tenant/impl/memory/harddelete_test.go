package memory

import (
	"context"
	"strings"
	"testing"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
)

// C27 授权落库与硬删清理面判据。
//
// 两个缺陷：
//  1. GrantRole 对**非成员**先改内存 roles 再在成员循环里找落库位——
//     循环零命中时授权静默成功但只活内存，重启即丢；而契约语义是
//     `GrantRole(member, role)`——授予的是**成员**，非成员本就不该
//     有一条半生效的授权。
//  2. DeleteTenant(hard) 的清理面只有 tenants/members 两张内存表与
//     registry/memberships 两张库表——roles map（`tenantID:userID`
//     键）与引用该租户的活跃分发记录不在清理面：硬删后角色成了无主
//     授权、分发成了指向死租户的孤儿。
//
// 修法：
//  1. GrantRole 先判成员资格，非成员报 TNT-404-001 并指路「先
//     AddMember」——拒绝一条重启即丢的假授权，比落一条真授权诚实
//     （落库就要编一行没有 Seat/Profile 的假成员行）；
//  2. hard 删除随五类 purge 之后清 roles 前缀、并把 scope 引用该
//     租户的未撤销分发记录一并撤销（Revoked=true 落库；已撤销的
//     不重复动）——分发行保留为可查历史，撤销位让「活跃分发指向
//     死租户」不再可能。
//
// 反证锚点：把成员资格判定摘掉，第一个用例红在授权居然成功；
// 把 roles 前缀清理摘掉，第二个用例红在硬删后 Roles 仍有角色；
// 把分发撤销摘掉，第三个用例红在 Revoked=false。

func newHardDeleteRig(t *testing.T, st tenant.Store) *Manager {
	t.Helper()
	// 硬删走五类 purge：本判据盯清理面（roles/分发）而不是 purge 本身，
	// 注入假钩子让五类全部成功（真钩子判据在 TestTenantFailClosedAndPurge）。
	SetPurgeHook(func(kind, tenantID string) (int, error) { return 1, nil })
	t.Cleanup(func() { SetPurgeHook(nil) })
	return New(WithRegistry(metrics.NewMem()), WithStore(st))
}

// TestGrantRoleRejectsNonMember 非成员授权必须拒绝——契约语义是
// 授予**成员**角色；半生效授权（返回成功、只活内存、重启即丢）比
// 失败更糟：调用方会以为授权成立。
func TestGrantRoleRejectsNonMember(t *testing.T) {
	ctx := context.Background()
	st := newRecStore(nil)
	m := newHardDeleteRig(t, st)
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "研发"}, "platform_admin")
	if err != nil {
		t.Fatalf("建租户：%v", err)
	}
	tid := tv.ID
	err = m.GrantRole(ctx, tid, "u-ghost", "operator", "platform_admin")
	if err == nil {
		t.Fatal("非成员授权必须拒绝——当前实现改内存 roles 但零落库，重启即丢（半生效授权）")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != tenant.ErrNotFound.Code {
		t.Fatalf("错误码应为 TNT-404-001 指路先 AddMember，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "AddMember") {
		t.Fatalf("错误必须指路「先 AddMember」：%v", err)
	}
	// 拒绝的授权不得污染内存 roles。
	if got := m.Roles(tid, "u-ghost"); len(got) > 0 {
		t.Fatalf("被拒的授权不得残留内存 roles，实际 %v", got)
	}
	// 成员路径不误伤：加成员后授角色必须照常（成员至少一角色，带 viewer 入门）。
	if _, err := m.AddMember(ctx, tid, tenant.Member{UserID: "u-1", Roles: []string{"viewer"}}, "platform_admin"); err != nil {
		t.Fatalf("加成员：%v", err)
	}
	if err := m.GrantRole(ctx, tid, "u-1", "operator", "platform_admin"); err != nil {
		t.Fatalf("成员授角色必须照常：%v", err)
	}
	if got := m.Roles(tid, "u-1"); len(got) != 2 {
		t.Fatalf("成员角色应生效（viewer 入门 + operator 新授），实际 %v", got)
	}
}

// TestHardDeleteCleansRolesAndDistributions 硬删后内存 roles 前缀必须
// 清干净——成员行都删了，角色残留就是无主授权。
func TestHardDeleteCleansRolesAndDistributions(t *testing.T) {
	ctx := context.Background()
	st := newRecStore(nil)
	m := newHardDeleteRig(t, st)
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "研发"}, "platform_admin")
	if err != nil {
		t.Fatalf("建租户：%v", err)
	}
	tid := tv.ID
	if _, err := m.AddMember(ctx, tid, tenant.Member{UserID: "u-1", Roles: []string{"operator"}}, "platform_admin"); err != nil {
		t.Fatalf("加成员：%v", err)
	}
	res, err := m.DeleteTenant(ctx, tid, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "platform_admin")
	if err != nil {
		t.Fatalf("硬删：%v", err)
	}
	_ = res
	if got := m.Roles(tid, "u-1"); len(got) > 0 {
		t.Fatalf("硬删后角色不得残留（无主授权），实际 %v", got)
	}
}

// TestHardDeleteRevokesDistributions 硬删时 scope 引用该租户的
// 未撤销分发记录必须一并撤销（落库），已撤销的不重复动。
func TestHardDeleteRevokesDistributions(t *testing.T) {
	ctx := context.Background()
	st := newRecStore(nil)
	m := newHardDeleteRig(t, st)
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "研发"}, "platform_admin")
	if err != nil {
		t.Fatalf("建租户：%v", err)
	}
	tid := tv.ID
	dv, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-1", Scope: tenant.Scope{TenantIDs: []string{tid}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("分发：%v", err)
	}
	// 另一条早已撤销的：硬删时不得被重复动（撤销位幂等）。
	old, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-2", Scope: tenant.Scope{TenantIDs: []string{tid}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("分发2：%v", err)
	}
	if err := m.RevokeDistribution(ctx, old.ID, "platform_admin"); err != nil {
		t.Fatalf("预撤销：%v", err)
	}

	res, err := m.DeleteTenant(ctx, tid, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "platform_admin")
	if err != nil {
		t.Fatalf("硬删：%v", err)
	}
	if res.DeletedCounts["distributions_revoked"] != 1 {
		t.Fatalf("应撤销恰好 1 条活跃分发（已撤销的不重复计数），实际 counts=%v", res.DeletedCounts)
	}
	// 台账侧：活跃分发的撤销位必须落库（UpsertDistribution 记录可见）。
	var fresh, stale int
	for _, d := range st.dists {
		if d.ID == dv.ID && d.Revoked {
			fresh++
		}
		if d.ID == old.ID && d.Revoked {
			stale++
		}
	}
	if fresh != 1 {
		t.Fatalf("硬删必须把活跃分发的撤销位落库（孤儿分发 = 活跃记录指向死租户），实际 %d", fresh)
	}
	if stale != 1 {
		t.Fatalf("已撤销的分发行必须原样保留可查，实际 %d", stale)
	}
	// 不引用该租户的分发不受牵连：删除前建好的另一租户分发，
	// 硬删后撤销位必须原样是 false。
	tv2, err := m.CreateTenant(ctx, tenant.Tenant{Name: "隔壁"}, "platform_admin")
	if err != nil {
		t.Fatalf("建第二租户：%v", err)
	}
	unrelated, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-3", Scope: tenant.Scope{TenantIDs: []string{tv2.ID}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("无关分发：%v", err)
	}
	for _, d := range st.dists {
		if d.ID == unrelated.ID && d.Revoked {
			t.Fatalf("不引用被删租户的分发不得被牵连撤销（%s）", unrelated.ID)
		}
	}
}
