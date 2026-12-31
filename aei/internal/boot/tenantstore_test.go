package boot

// C27 租户台账跨装配实例持久化的端到端判据。
//
// 缺陷形状：租户、成员与分发记录只存进程内——serve 重启后全部消失，
// C26 的授权判定（角色查无此人）、旧C31 的候选名单（成员消失）、
// 模板分发台账（撤回状态丢失）全部回到「从未成立」。
// 与 auditstore_test 同一条纪律：同一个库文件装配两个 System 实例
// 替代「两个进程」；库由真迁移脚本建出。注入样串必须原样存取。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	tenantmem "github.com/aei/aei/internal/governance/tenant/impl/memory"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedTenantDB 建一个已迁移到 0006 的库文件（对应 aei init）。
func openMigratedTenantDB(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("打开库失败：%v", err)
	}
	if _, err := st.Migrate(context.Background(), rdbmscontract.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关库失败：%v", err)
	}
}

// tenantHealthDetail 取 C27 健康面 store 行的明细。
func tenantHealthDetail(sys *System) string {
	for _, c := range sys.Tenant.Health().Checks {
		if c.Name == "store" {
			return c.Detail
		}
	}
	return ""
}

// withoutDefaultTenant 去掉装配期登记的默认租户。
//
// 每个实例装配时都会幂等登记一行 `default`——它是部署事实，
// 不是这些用例要核的账（这些用例核的是「我创建的那个租户活过进程没有」）。
// 不滤掉它，判据就从「我的租户还在」悄悄退化成「表里恰好有几行」。
func withoutDefaultTenant(views []tenant.TenantView) []tenant.TenantView {
	out := make([]tenant.TenantView, 0, len(views))
	for _, v := range views {
		if v.ID == defaultTenantID {
			continue
		}
		out = append(out, v)
	}
	return out
}

// TestTenantRegistrySurvivesAcrossInstances 写侧（实例一）完成全套治理
// 写操作，读侧（实例二，冷内存）必须全部可见：租户、幂等键、角色、
// 技能、排班、分发与撤销位。注入样串必须原样存取。
func TestTenantRegistrySurvivesAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedTenantDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	// 健康面必须把持久化状态说出来（memory-only 是「配了没生效」的形状）。
	if d := tenantHealthDetail(sys1); !strings.Contains(d, ",persisted") {
		t.Fatalf("C27 store 健康行应标 ,persisted，实际 %q", d)
	}

	// 注入样串进租户名：值里出现引号、分号、DROP 语句也必须原样存取。
	injName := "acme'; DROP TABLE tenant_registry; --"
	tv, err := sys1.Tenant.CreateTenant(ctx, tenant.Tenant{
		Name: injName, IdempotencyKey: "idem-e2e", Quota: tenant.Quota{Seats: 3},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if _, err := sys1.Tenant.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u-e2e", Roles: []string{"member"}, Skills: []string{"go"},
	}, "platform_admin"); err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	if err := sys1.Tenant.GrantRole(ctx, tv.ID, "u-e2e", "lead", "platform_admin"); err != nil {
		t.Fatalf("授角色失败：%v", err)
	}
	if err := sys1.Tenant.SetDuty(ctx, tv.ID, "u-e2e",
		tenant.Duty{OnDuty: false, Until: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		"platform_admin"); err != nil {
		t.Fatalf("排班失败：%v", err)
	}
	dv, err := sys1.Tenant.DistributeTemplate(ctx, tenant.DistributeRequest{
		TemplateID: "tpl-e2e", Scope: tenant.Scope{TenantIDs: []string{tv.ID}},
	}, "platform_admin")
	if err != nil {
		t.Fatalf("分发失败：%v", err)
	}
	if err := sys1.Tenant.RevokeDistribution(ctx, dv.ID, "platform_admin"); err != nil {
		t.Fatalf("撤回失败：%v", err)
	}

	// 台账真相直查（第三个连接）：撤销位必须已落库。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	dists, err := tenantStore{db: raw}.LoadDistributions(ctx)
	if err != nil {
		t.Fatalf("直查分发台账失败：%v", err)
	}
	if len(dists) != 1 || !dists[0].Revoked || dists[0].TemplateID != "tpl-e2e" {
		t.Fatalf("撤销位必须落库： %+v", dists)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}

	// 实例二：冷内存，四样状态只在库里。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	tenants, err := sys2.Tenant.ListTenants(ctx)
	if err != nil {
		t.Fatalf("跨实例列租户失败：%v", err)
	}
	tenants = withoutDefaultTenant(tenants)
	if len(tenants) != 1 || tenants[0].Name != injName {
		t.Fatalf("租户必须活过进程且注入样串原样存取，实得 %+v", tenants)
	}
	if tenants[0].ID != tv.ID {
		t.Fatalf("租户 ID 往返失真：%s vs %s", tenants[0].ID, tv.ID)
	}

	// 幂等键台账必须活过进程：同键重放返回首次租户。
	replay, err := sys2.Tenant.CreateTenant(ctx, tenant.Tenant{
		Name: "other", IdempotencyKey: "idem-e2e",
	}, "platform_admin")
	if err != nil {
		t.Fatalf("幂等重放失败：%v", err)
	}
	if replay.ID != tv.ID || replay.Name != injName {
		t.Fatalf("幂等键重放必须返回首次租户，实得 %+v", replay)
	}

	if r := sys2.Tenant.Roles(tv.ID, "u-e2e"); len(r) != 2 || r[1] != "lead" {
		t.Fatalf("角色必须从台账重建（member+lead），实得 %+v", r)
	}
	members, err := sys2.Tenant.ListMembers(ctx, tv.ID)
	if err != nil || len(members) != 1 {
		t.Fatalf("成员必须从台账重建：%v %+v", err, members)
	}
	if members[0].DutySet != true || members[0].Duty.OnDuty {
		t.Fatalf("排班必须从台账重建（DutySet=true, OnDuty=false）： %+v", members[0])
	}
	if len(members[0].Skills) != 1 || members[0].Skills[0] != "go" {
		t.Fatalf("技能必须从台账重建： %+v", members[0].Skills)
	}
	// 分发记录必须从台账重建（撤销后再撤不报「不存在」）。
	if err := sys2.Tenant.RevokeDistribution(ctx, dv.ID, "platform_admin"); err != nil {
		t.Fatalf("分发台账必须活过进程：%v", err)
	}

	// 表还在（注入串没有被执行过）：再建一个租户照常入库。
	if _, err := sys2.Tenant.CreateTenant(ctx, tenant.Tenant{Name: "beta"}, "platform_admin"); err != nil {
		t.Fatalf("注入样串之后台账必须还能写：%v", err)
	}
}

// TestTenantHardDeleteSurvivesAcrossInstances hard 删除跨实例：实例一删掉
// 租户（真清理钩子），实例二冷内存必须查无此租户——成员清单连带删除，
// 不许留下「租户没了、成员还在」的无主名单。
func TestTenantHardDeleteSurvivesAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedTenantDB(t, dbPath)

	ctx := context.Background()
	// 真清理钩子替身：允许 hard 删除走完（真实清理的装机判据在 C22/旧C43
	// 等组件侧，这里只验台账删除这一半）。
	tenantmem.SetPurgeHook(func(kind, tenantID string) (int, error) { return 0, nil })
	defer tenantmem.SetPurgeHook(nil)

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	tv, err := sys1.Tenant.CreateTenant(ctx, tenant.Tenant{Name: "gone"}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	if _, err := sys1.Tenant.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u-del", Roles: []string{"member"},
	}, "platform_admin"); err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	if _, err := sys1.Tenant.DeleteTenant(ctx, tv.ID,
		tenant.DeleteRequest{Mode: tenant.DeleteHard, IdempotencyKey: "del-1"},
		"platform_admin"); err != nil {
		t.Fatalf("hard 删除失败：%v", err)
	}

	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	tenants, err := sys2.Tenant.ListTenants(ctx)
	if err != nil {
		t.Fatalf("跨实例列租户失败：%v", err)
	}
	// 只核「我删掉的那个」：装配期登记的默认租户属于部署事实，
	// 这条用例不替它记账。
	if rest := withoutDefaultTenant(tenants); len(rest) != 0 {
		t.Fatalf("hard 删除必须活过进程：不应有租户，实得 %d", len(rest))
	}
	if _, err := sys2.Tenant.ListMembers(ctx, tv.ID); err == nil {
		t.Fatal("成员清单必须连带删除：租户已删，ListMembers 必须报不存在")
	}
	// 台账真相直查：成员行必须连带删掉——留一半的后果是「租户没了、
	// 成员还在」，重建出无主名单。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	left, err := tenantStore{db: raw}.LoadMemberships(ctx)
	if err != nil {
		t.Fatalf("直查成员台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	if len(left) != 0 {
		t.Fatalf("成员行必须连带删除，实得残留 %d 行", len(left))
	}
}
