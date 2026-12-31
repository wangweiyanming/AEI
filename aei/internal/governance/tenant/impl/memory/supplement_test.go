package memory

import (
	"context"
	"strings"
	"testing"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestTenantWithRegistry 覆盖装配选项：注入的注册中心必须接管指标。
func TestTenantWithRegistry(t *testing.T) {
	reg := metrics.NewMem()
	m := New(WithRegistry(reg))
	if m.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	tv, err := m.CreateTenant(context.Background(),
		tenant.Tenant{Name: "acme", Quota: tenant.Quota{Seats: 1}}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if _, err := m.ListTenants(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(m.Roles(tv.ID, "u1")) != 0 {
		t.Fatal("未加入的成员不应有角色")
	}
}

// TestTenantResumePending 覆盖 Resume 的三条分支：无待清理项 / 全部清理成功 / 仍有残留。
//
// 契约依据：DeleteTenant(hard) 中断时保留待清理清单并告警；保留之后必须有可恢复的入口，
// 否则清单会永久悬空，残留数据无从清理。
func TestTenantResumePending(t *testing.T) {
	ctx := context.Background()
	m := New()

	// ① 无待清理项：直接返回。
	res, err := m.Resume(ctx, "t-none")
	if err != nil || len(res.Pending) != 0 {
		t.Fatalf("无待清理项应直接返回：%#v err=%v", res, err)
	}

	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme", Quota: tenant.Quota{Seats: 1}}, "platform_admin")
	if err != nil {
		t.Fatal(err)
	}

	// ② 全部清理成功：清单清空，健康态回到 healthy。计数必须来自钩子的
	// 真实返回：断言 3 与 0，而不是「成功几类就是几」
	// 的硬编码——后者正是「报删 1 条实际零清理」的自证判据。
	SetPurgeHook(func(kind, tenantID string) (int, error) {
		if kind == "agents" {
			return 3, nil
		}
		return 0, nil
	})
	t.Cleanup(func() { SetPurgeHook(nil) })
	m.pending[tv.ID] = []string{"agents", "documents"}
	res, err = m.Resume(ctx, tv.ID)
	if err != nil {
		t.Fatalf("重跑失败：%v", err)
	}
	if len(res.Pending) != 0 {
		t.Fatalf("应全部清理完成：%#v", res)
	}
	if res.DeletedCounts["agents"] != 3 || res.DeletedCounts["documents"] != 0 {
		t.Fatalf("计数必须是钩子的真实返回数（3 与 0）：%#v", res.DeletedCounts)
	}
	if _, ok := m.pending[tv.ID]; ok {
		t.Fatal("清单应被清空")
	}
	if rep := m.Health(); rep.Status == "degraded" {
		t.Fatal("清理完成后不应再是 degraded")
	}

	// ③ 部分清理失败：剩余项继续留在清单里，且报错。
	blocked := "documents"
	SetPurgeHook(func(kind, tenantID string) (int, error) {
		if kind == blocked {
			return 0, aerrors.New(tenant.ErrSeatOrRole.Code, "清理失败："+kind)
		}
		return 1, nil
	})
	m.pending[tv.ID] = []string{"agents", "documents", "expertise"}
	res, err = m.Resume(ctx, tv.ID)
	if err == nil {
		t.Fatal("仍有待清理项应报错")
	}
	if len(res.Pending) != 1 || res.Pending[0] != blocked {
		t.Fatalf("剩余项应为被阻塞的那一项：%#v", res.Pending)
	}
	if res.DeletedCounts["agents"] != 1 || res.DeletedCounts["expertise"] != 1 {
		t.Fatalf("成功的类别应按钩子返回数计入：%#v", res.DeletedCounts)
	}
	if rep := m.Health(); rep.Status != "degraded" {
		t.Fatalf("仍有残留应为 degraded，实际 %s", rep.Status)
	}
	// 重新放开后再次重跑，清单清空。
	SetPurgeHook(func(kind, tenantID string) (int, error) { return 2, nil })
	res, err = m.Resume(ctx, tv.ID)
	if err != nil || len(res.Pending) != 0 {
		t.Fatalf("二次重跑应清空清单：%#v err=%v", res, err)
	}
	if _, ok := m.pending[tv.ID]; ok {
		t.Fatal("清单应被清空")
	}
}

// TestTenantDefaultPurgeHook 覆盖默认清理钩子：空 tenantID 应报错；
// 未注入即 fail-loud，注入后复位回到默认实现。
func TestTenantDefaultPurgeHook(t *testing.T) {
	if _, err := defaultPurgeHook("agents", ""); err == nil {
		t.Fatal("空 tenantID 应报错")
	}
	if _, err := defaultPurgeHook("agents", "t1"); err == nil {
		t.Fatal("默认钩子（未注入）必须报错：没有任何数据被真正删除")
	} else if !strings.Contains(err.Error(), "清理实现未注入") {
		t.Fatalf("默认钩子应点名装配缺口：%v", err)
	}
	// 注入后复位：purgeTenantResource 必须回到默认实现，避免跨用例污染。
	SetPurgeHook(func(kind, tenantID string) (int, error) { return 0, nil })
	SetPurgeHook(nil)
	if _, err := purgeTenantResource("agents", ""); err == nil {
		t.Fatal("复位后应回到默认钩子（空 tenantID 报错）")
	}
}

// TestTenantHardDeleteWithoutHookRefuses 未注入真实清理实现时，硬删必须
// 拒绝：默认钩子 fail-loud——不报清理成功、
// 不编造 DeletedCounts，全部类别挂入待清理清单并把装配缺口带进原因。
func TestTenantHardDeleteWithoutHookRefuses(t *testing.T) {
	ctx := context.Background()
	m := New()
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme2", Quota: tenant.Quota{Seats: 1}}, "platform_admin")
	if err != nil {
		t.Fatal(err)
	}
	SetPurgeHook(nil)
	t.Cleanup(func() { SetPurgeHook(nil) })
	res, err := m.DeleteTenant(ctx, tv.ID, tenant.DeleteRequest{Mode: tenant.DeleteHard}, "tenant_admin")
	if err == nil {
		t.Fatal("未注入清理实现时硬删必须失败，不得报清理成功")
	}
	if len(res.DeletedCounts) != 0 {
		t.Fatalf("零清理不得编造计数：%#v", res.DeletedCounts)
	}
	if len(res.Pending) != len(tenantPurgeKinds) {
		t.Fatalf("全部类别（%d 类）应挂入待清理清单，实际 %#v", len(tenantPurgeKinds), res.Pending)
	}
	if !strings.Contains(err.Error(), "清理实现未注入") {
		t.Fatalf("拒绝原因必须点名装配缺口：%v", err)
	}
	// 租户本体未被删：清单挂着，等待注入后重试。
	if tvs, err := m.ListTenants(ctx); err != nil || len(tvs) == 0 {
		t.Fatalf("中断后租户本体应仍在：%v %v", tvs, err)
	}
}

// TestAdminRolesSingleSource 管理员名单全系统唯一：
// 以前 adminconsole 另持一份 {admin, tenant_admin}，与本组件这份差一个
// platform_admin——授了平台管理员的人过不了控制台门槛。现在控制台引用
// 这一份，三种管理员在这里必须全部过门槛。
func TestAdminRolesSingleSource(t *testing.T) {
	for _, r := range tenant.AdminRoles {
		if err := requireAdmin(r); err != nil {
			t.Fatalf("管理员角色 %q 应过 C27 门槛：%v", r, err)
		}
	}
	for _, r := range []string{"operator", "member", ""} {
		if err := requireAdmin(r); err == nil {
			t.Fatalf("非管理员角色 %q 必须被拒", r)
		}
	}
	// 名单内容钉死：控制台引用同一份，漂移在这里就会红。
	want := []string{"admin", "tenant_admin", "platform_admin"}
	if len(tenant.AdminRoles) != len(want) {
		t.Fatalf("AdminRoles = %v，应为 %v", tenant.AdminRoles, want)
	}
	for i, r := range want {
		if tenant.AdminRoles[i] != r {
			t.Fatalf("AdminRoles = %v，应为 %v", tenant.AdminRoles, want)
		}
	}
}
