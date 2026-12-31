package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
)

// TestAddMemberCarriesSkillsAndZones 加成员时就带上技能/区域，不必再调一次 SetMemberProfile。
//
// 分两步设会造出一段"加进来了但还没打标签"的中间态，而这段时间里派发侧
// 看到的是一个**无法按技能挑的人**——它不报错，只是静默退回按标识排序。
func TestAddMemberCarriesSkillsAndZones(t *testing.T) {
	ctx := context.Background()
	m := New()
	tv, err := m.CreateTenant(ctx, tenant.Tenant{Name: "acme"}, "platform_admin")
	if err != nil {
		t.Fatalf("创建租户失败：%v", err)
	}
	_, err = m.AddMember(ctx, tv.ID, tenant.Member{
		UserID: "u-1", Roles: []string{"approver"},
		Skills: []string{"electric"}, Zones: []string{"north"},
	}, "tenant_admin")
	if err != nil {
		t.Fatalf("加成员失败：%v", err)
	}
	got, lerr := m.ListMembers(ctx, tv.ID)
	if lerr != nil {
		t.Fatalf("列成员失败：%v", lerr)
	}
	if len(got) != 1 || len(got[0].Skills) != 1 || got[0].Skills[0] != "electric" {
		t.Fatalf("技能应随加成员一起落档：%+v", got)
	}
	if len(got[0].Zones) != 1 || got[0].Zones[0] != "north" {
		t.Fatalf("区域应随加成员一起落档：%+v", got)
	}
	// 从没设过排班 ⇒ DutySet 必须是 false。
	// 默认 true 会让每个新部署看起来"全员确认在岗"，
	// 默认 false 而同时声称核过排班，则是另一种谎。
	if got[0].DutySet {
		t.Fatalf("没设过排班时 DutySet 应为 false：%+v", got[0].Duty)
	}
}

// TestSetMemberProfileIsOverwriteAndCopy 覆盖语义，且交出去的是副本。
func TestSetMemberProfileIsOverwriteAndCopy(t *testing.T) {
	ctx := context.Background()
	m, tid := lmSetup(t, "u-1")
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: []string{"a", "b"}, Zones: []string{"z1"}}, "tenant_admin"); err != nil {
		t.Fatalf("设置技能失败：%v", err)
	}
	// 覆盖语义：第二次给什么就是什么，旧的 "a"/"b" 不许残留。
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: []string{"c"}}, "tenant_admin"); err != nil {
		t.Fatalf("再次设置失败：%v", err)
	}
	got, err := m.ListMembers(ctx, tid)
	if err != nil {
		t.Fatalf("列成员失败：%v", err)
	}
	if len(got[0].Skills) != 1 || got[0].Skills[0] != "c" {
		t.Fatalf("应为覆盖语义（只剩 c），实际 %v", got[0].Skills)
	}
	if len(got[0].Zones) != 0 {
		t.Fatalf("Zone 也被覆盖成空，实际 %v", got[0].Zones)
	}
	// 改返回值不得改到台账——这里守的是 ListMembers 的复制，
	// 上一条已守过 Roles / UserID，这里补 Skills / Zones 两位。
	got[0].Skills[0] = "hacked"
	again, _ := m.ListMembers(ctx, tid)
	if again[0].Skills[0] != "c" {
		t.Fatalf("Tags 不是副本：台账被改成 %q", again[0].Skills[0])
	}
}

// TestSetMemberProfileRejectsOversizeTags 标签超限报参数错，不截断。
//
// **截断是更坏的选择**：调用方以为设进去了，派发侧却按一个被砍过的标签
// 永远匹配不上——而两边都不会报错。
func TestSetMemberProfileRejectsOversizeTags(t *testing.T) {
	ctx := context.Background()
	m, tid := lmSetup(t, "u-1")
	many := make([]string, 0, tenant.MaxTags+1)
	for i := 0; i <= tenant.MaxTags; i++ {
		many = append(many, "s"+string(rune('a'+i%26)))
	}
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: many}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrBadParam.Code) {
		t.Fatalf("标签数量超限应报 TNT-400-001，实际 %v", err)
	}
	long := strings.Repeat("技", tenant.MaxTagLen+1)
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Zones: []string{long}}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrBadParam.Code) {
		t.Fatalf("单个标签超长应报 TNT-400-001，实际 %v", err)
	}
	blank := []string{"ok", "  "}
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: blank}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrBadParam.Code) {
		t.Fatalf("空标签应报 TNT-400-001，实际 %v", err)
	}
	// 三次都被拒 ⇒ 台账必须还是空的（拒绝不许留半截）。
	got, _ := m.ListMembers(ctx, tid)
	if len(got[0].Skills) != 0 || len(got[0].Zones) != 0 {
		t.Fatalf("被拒的写入不许留半截：%v / %v", got[0].Skills, got[0].Zones)
	}
}

// TestSetMemberProfileGuards 非管理员、冻结期、成员不存在三条路各自报准码。
func TestSetMemberProfileGuards(t *testing.T) {
	ctx := context.Background()
	m, tid := lmSetup(t, "u-1")
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: []string{"a"}}, "someone"); !hasCodeTNT(err, tenant.ErrNotAdmin.Code) {
		t.Fatalf("非管理员应报 TNT-403-002，实际 %v", err)
	}
	if err := m.SetMemberProfile(ctx, tid, "ghost",
		tenant.MemberProfile{Skills: []string{"a"}}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrNotFound.Code) {
		t.Fatalf("成员不存在应报 TNT-404-003，实际 %v", err)
	}
	if err := m.SetMemberProfile(ctx, "no-such-tenant", "u-1",
		tenant.MemberProfile{Skills: []string{"a"}}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrNotFound.Code) {
		t.Fatalf("租户不存在应报 TNT-404-003，实际 %v", err)
	}
	m.Freeze()
	if err := m.SetMemberProfile(ctx, tid, "u-1",
		tenant.MemberProfile{Skills: []string{"a"}}, "tenant_admin"); err == nil {
		t.Fatal("冻结期间写操作应被拒")
	}
}

// TestSetDutyFlipsDutySet 调用一次即置 DutySet，并把 Until 归一到 UTC。
//
// **"设过"与"设成不在岗"必须分得开**：一个从没排过班的部署，
// 与一个明确把所有人排成休息的部署，在候选人名单上看起来一样（都不在岗），
// 但前者是"这一维没有来源"、后者是"来源说现在不该派"。压成一态，
// 从没配过排班的部署就会全员不可派、一条指令也发不出去。
func TestSetDutyFlipsDutySet(t *testing.T) {
	ctx := context.Background()
	m, tid := lmSetup(t, "u-1")
	until := time.Date(2026, 11, 2, 18, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if err := m.SetDuty(ctx, tid, "u-1", tenant.Duty{OnDuty: false, Until: until}, "tenant_admin"); err != nil {
		t.Fatalf("设置排班失败：%v", err)
	}
	got, err := m.ListMembers(ctx, tid)
	if err != nil {
		t.Fatalf("列成员失败：%v", err)
	}
	if !got[0].DutySet {
		t.Fatal("调用 SetDuty 之后 DutySet 必须为 true")
	}
	if got[0].Duty.OnDuty {
		t.Fatal("设成不在岗之后 OnDuty 应保持 false")
	}
	// 时区必须归一：跨时区比较时刻，本地时区写进来的值会让
	// `now.Before(Until)` 的结论随部署机器变。
	if got[0].Duty.Until.Location() != time.UTC {
		t.Fatalf("Until 应归一到 UTC，实际 %v", got[0].Duty.Until.Location())
	}
	if !got[0].Duty.Until.Equal(until) {
		t.Fatalf("归一不该改时刻：期望 %v，实际 %v", until, got[0].Duty.Until)
	}
	// 再设一次在岗：DutySet 保持 true，OnDuty 翻过来。
	if err := m.SetDuty(ctx, tid, "u-1", tenant.Duty{OnDuty: true}, "tenant_admin"); err != nil {
		t.Fatalf("再次设置排班失败：%v", err)
	}
	got, _ = m.ListMembers(ctx, tid)
	if !got[0].DutySet || !got[0].Duty.OnDuty {
		t.Fatalf("应改为在岗且仍有来源：%+v", got[0].Duty)
	}
	if !got[0].Duty.Until.IsZero() {
		t.Fatalf("不设截止时应是零值，实际 %v", got[0].Duty.Until)
	}
}

// TestSetDutyGuards 非管理员与成员不存在两条路。
func TestSetDutyGuards(t *testing.T) {
	ctx := context.Background()
	m, tid := lmSetup(t, "u-1")
	if err := m.SetDuty(ctx, tid, "u-1", tenant.Duty{OnDuty: true}, ""); !hasCodeTNT(err, tenant.ErrNotAdmin.Code) {
		t.Fatalf("非管理员应报 TNT-403-002，实际 %v", err)
	}
	if err := m.SetDuty(ctx, tid, "ghost", tenant.Duty{OnDuty: true}, "tenant_admin"); !hasCodeTNT(err, tenant.ErrNotFound.Code) {
		t.Fatalf("成员不存在应报 TNT-404-003，实际 %v", err)
	}
}
