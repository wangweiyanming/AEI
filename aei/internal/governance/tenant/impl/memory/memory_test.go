package memory

import (
	"context"
	"testing"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func TestTenantLifecycle(t *testing.T) {
	ctx := context.Background()
	m := New()

	if _, err := m.CreateTenant(ctx, tenant.Tenant{}, "tenant_admin"); err == nil {
		t.Fatal("空租户名应报错")
	}
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme", Quota: tenant.Quota{Seats: 3}}, "platform_admin")
	if err != nil || tv.DataBoundary != tenant.BoundaryShared {
		t.Fatalf("创建失败：%#v err=%v", tv, err)
	}
	if _, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme"}, "tenant_admin"); err == nil {
		t.Fatal("重名租户应报 TNT-409-004")
	}
	if _, err := m.AddMember(ctx, tv.ID, tenant.Member{UserID: "u1"}, "tenant_admin"); err == nil {
		t.Fatal("成员缺角色应报错")
	}
	if _, err := m.AddMember(ctx, "nope", tenant.Member{UserID: "u1", Roles: []string{"viewer"}}, "tenant_admin"); err == nil {
		t.Fatal("租户不存在应报 TNT-404-003")
	}
	mv, err := m.AddMember(ctx, tv.ID, tenant.Member{UserID: "u1", Roles: []string{"viewer"}}, "tenant_admin")
	if err != nil || mv.ID == "" {
		t.Fatalf("添加成员失败：%#v err=%v", mv, err)
	}
	if _, err := m.AddMember(ctx, tv.ID, tenant.Member{UserID: "u1", Roles: []string{"viewer"}}, "tenant_admin"); err == nil {
		t.Fatal("重复成员应报错")
	}
	if err := m.GrantRole(ctx, tv.ID, "u1", "operator", "tenant_admin"); err != nil {
		t.Fatalf("授予角色失败：%v", err)
	}
	if err := m.GrantRole(ctx, tv.ID, "u1", "operator", "tenant_admin"); err == nil {
		t.Fatal("重复授予应报错")
	}
	if got := m.Roles(tv.ID, "u1"); len(got) != 2 {
		t.Fatalf("角色未生效：%#v", got)
	}
	if _, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{}, "tenant_admin"); err == nil {
		t.Fatal("缺模板 ID 应报错")
	}
	dv, err := m.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl", Scope: tenant.Scope{TenantIDs: []string{tv.ID}, Departments: []string{"rd"}}}, "tenant_admin")
	if err != nil || dv.Revoked {
		t.Fatalf("分发失败：%#v err=%v", dv, err)
	}
	if err := m.RevokeDistribution(ctx, "nope", "tenant_admin"); err == nil {
		t.Fatal("撤回不存在的分发应报错")
	}
	if err := m.RevokeDistribution(ctx, dv.ID, "tenant_admin"); err != nil {
		t.Fatalf("撤回失败：%v", err)
	}
	if _, err := m.DeleteTenant(ctx, "nope", tenant.DeleteRequest{Mode: tenant.DeleteSoft}, "tenant_admin"); err == nil {
		t.Fatal("删除不存在租户应报错")
	}
	// soft 删除保留记录，不计入活跃租户。
	if _, err := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{Mode: tenant.DeleteSoft}, "tenant_admin"); err != nil {
		t.Fatalf("soft 删除失败：%v", err)
	}
	list, err := m.ListTenants(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("soft 删除后列表异常：%#v err=%v", list, err)
	}
}

func TestTenantFailClosedAndPurge(t *testing.T) {
	ctx := context.Background()
	m := New()
	tv, _ := m.CreateTenant(ctx, tenant.Tenant{Name: "acme"}, "tenant_admin")

	m.Freeze()
	for name, fn := range map[string]func() error{
		"CreateTenant": func() error { _, e := m.CreateTenant(ctx, tenant.Tenant{Name: "b"}, "tenant_admin"); return e },
		"AddMember": func() error {
			_, e := m.AddMember(ctx, tv.ID, tenant.Member{UserID: "u", Roles: []string{"viewer"}}, "tenant_admin")
			return e
		},
		"GrantRole": func() error { return m.GrantRole(ctx, tv.ID, "u", "x", "tenant_admin") },
		"Distribute": func() error {
			_, e := m.DistributeTemplate(ctx, tenant.DistributeRequest{TemplateID: "t"}, "tenant_admin")
			return e
		},
		"RevokeDist": func() error { return m.RevokeDistribution(ctx, "x", "tenant_admin") },
		"Delete":     func() error { _, e := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{}, "tenant_admin"); return e },
	} {
		if err := fn(); err == nil {
			t.Fatalf("%s 在组件不可用时应被拒（fail-closed）", name)
		}
	}
	// 只读查询不受影响。
	if _, err := m.ListTenants(ctx); err != nil {
		t.Fatalf("只读查询应仍可用：%v", err)
	}
	if rep := m.Health(); rep.Status != "down" {
		t.Fatalf("冻结后健康态应为 down，实际 %s", rep.Status)
	}
	m.Unfreeze()

	// hard 删除中断 → 保留待清理清单。
	SetPurgeHook(func(kind, tenantID string) (int, error) {
		return 0, aerrors.New(tenant.ErrBadParam.Code, "中断")
	})
	t.Cleanup(func() { SetPurgeHook(nil) })
	res, err := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "tenant_admin")
	if err == nil || len(res.Pending) == 0 {
		t.Fatalf("中断后应保留待清理清单：%#v err=%v", res, err)
	}
	if rep := m.Health(); rep.Status != "degraded" {
		t.Fatalf("有待清理项应为 degraded，实际 %s", rep.Status)
	}
	if _, err := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "tenant_admin"); err == nil {
		t.Fatal("再次删除应先返回待清理清单")
	}
	// 待清理清单必须有可恢复入口：Resume 跑完清单后才能继续删除。
	SetPurgeHook(func(kind, tenantID string) (int, error) { return 1, nil })
	rr, err := m.Resume(ctx, tv.ID)
	if err != nil || len(rr.Pending) != 0 {
		t.Fatalf("Resume 应清空待清理清单：%#v err=%v", rr, err)
	}
	if rr2, err := m.Resume(ctx, tv.ID); err != nil || len(rr2.Pending) != 0 {
		t.Fatalf("无待清理项时 Resume 应直接返回：%#v err=%v", rr2, err)
	}
	if _, err := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "tenant_admin"); err != nil {
		t.Fatalf("清单清空后删除应成功：%v", err)
	}
}

func TestTenantHelpers(t *testing.T) {
	m := New()
	if err := requireAdmin("viewer"); err == nil {
		t.Fatal("非管理员应报错")
	}
	if err := requireAdmin("platform_admin"); err != nil {
		t.Fatalf("平台管理员应放行：%v", err)
	}
	if itoa(0) != "0" || itoa(42) != "42" {
		t.Fatal("itoa 异常")
	}
	if rep := m.Health(); rep.Component != "C27" {
		t.Fatalf("组件编号错误：%s", rep.Component)
	}
}
