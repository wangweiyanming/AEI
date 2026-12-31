package memory

import (
	"context"
	"testing"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// lmSetup 建一个租户并加好成员，返回管理器与租户标识。
func lmSetup(t *testing.T, users ...string) (*Manager, string) {
	t.Helper()
	m := New()
	tv, err := m.CreateTenant(context.Background(),
		tenant.Tenant{Name: "acme", Quota: tenant.Quota{Seats: len(users) + 2}}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	for _, u := range users {
		if _, err := m.AddMember(context.Background(), tv.ID,
			tenant.Member{UserID: u, Roles: []string{"viewer"}}, "tenant_admin"); err != nil {
			t.Fatalf("添加成员 %s 失败：%v", u, err)
		}
	}
	return m, tv.ID
}

// hasCodeTNT 判错误码是否等于 want。
func hasCodeTNT(err error, want aerrors.Code) bool {
	e, ok := aerrors.As(err)
	return ok && e.Code == want
}

// TestListMembersReturnsSortedCopies 列成员：按 UserID 排序，且返回的是副本。
//
// 排序不是洁癖：旧C31 拿这份名单当候选人列表，插入顺序会随部署变化，
// 两份查询给出两种排列会让"上次挑的是谁"这件事无法复现。
func TestListMembersReturnsSortedCopies(t *testing.T) {
	m, tid := lmSetup(t, "u-c", "u-a", "u-b")
	got, err := m.ListMembers(context.Background(), tid)
	if err != nil {
		t.Fatalf("列成员失败：%v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应有 3 名成员，实际 %d", len(got))
	}
	want := []string{"u-a", "u-b", "u-c"}
	for i, w := range want {
		if got[i].UserID != w {
			t.Fatalf("第 %d 位应为 %s，实际 %s（顺序不稳定）", i, w, got[i].UserID)
		}
	}
	if got[0].TenantID != tid {
		t.Fatalf("成员视图应带租户标识，实际 %q", got[0].TenantID)
	}
	// 改返回值不得影响台账：把 Roles 改掉再列一次，必须还是 viewer。
	got[0].Roles[0] = "platform_admin"
	got[0].UserID = "hacked"
	again, err := m.ListMembers(context.Background(), tid)
	if err != nil {
		t.Fatalf("再次列成员失败：%v", err)
	}
	if again[0].UserID != "u-a" || again[0].Roles[0] != "viewer" {
		t.Fatalf("返回值不是副本：台账被改成了 %q/%q", again[0].UserID, again[0].Roles[0])
	}
}

// TestListMembersRejectsBlankAndMissing 空标识与不存在的租户各自报准码。
//
// **不能都回空列表**：空列表的意思是「这个租户一个人都没有」，
// 而调用方（旧C31）拿到它以后只能判「没有候选受派人」——
// 那是另一个结论，且它会照着这个结论去拒一张本该派得出去的工单。
func TestListMembersRejectsBlankAndMissing(t *testing.T) {
	m := New()
	if _, err := m.ListMembers(context.Background(), "  "); !hasCodeTNT(err, tenant.ErrBadParam.Code) {
		t.Fatalf("空标识应报 TNT-400-001，实际 %v", err)
	}
	if _, err := m.ListMembers(context.Background(), "nope"); !hasCodeTNT(err, tenant.ErrNotFound.Code) {
		t.Fatalf("不存在的租户应报 TNT-404-003，实际 %v", err)
	}
}

// TestListMembersEmptyTenantReturnsEmptyNotError 存在的租户没有人 ⇒ 空列表 + 没有错误。
//
// 与上一条是同一件事的两侧：**「没人」是事实，「没有这个租户」是错误**。
// 把两者合成一个结果，就没法区分「这个租户还没加人」和「标识打错了」。
func TestListMembersEmptyTenantReturnsEmptyNotError(t *testing.T) {
	ctx := context.Background()
	m := New()
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "empty"}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	got, lerr := m.ListMembers(ctx, tv.ID)
	if lerr != nil {
		t.Fatalf("存在的空租户列成员不应报错：%v", lerr)
	}
	if len(got) != 0 {
		t.Fatalf("应为空列表，实际 %d 条", len(got))
	}
}

// TestListMembersReadableWhileFrozen 冻结期间照常可读（契约卡：只读查询可继续）。
//
// 反过来说，把只读也停掉会让「组件降级」变成「连谁在这个租户里都查不到」。
// 而这份名单不承担写入判断，停它换不来任何安全。
func TestListMembersReadableWhileFrozen(t *testing.T) {
	m, tid := lmSetup(t, "u-1")
	m.Freeze()
	got, err := m.ListMembers(context.Background(), tid)
	if err != nil {
		t.Fatalf("冻结期间只读应当照常：%v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应有 1 名成员，实际 %d", len(got))
	}
	// 写操作仍然停——两面都要看到，否则"冻结"这个词就没落点。
	if _, err := m.AddMember(context.Background(), tid,
		tenant.Member{UserID: "u-2"}, "tenant_admin"); err == nil {
		t.Fatal("冻结期间写操作应被拒")
	}
}
