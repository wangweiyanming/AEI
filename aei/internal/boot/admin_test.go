package boot

import (
	"context"
	"slices"
	"strings"
	"testing"

	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
)

// addAdminSystem 与 seedSystem 同款夹具：真 C26、真策略。
func addAdminSystem(t *testing.T) *System {
	t.Helper()
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)
	return sys
}

func localCred(username, password string) iamcontract.Credential {
	return iamcontract.Credential{
		Type:    iamcontract.CredLocal,
		Payload: map[string]string{"username": username, "password": password},
	}
}

func mustAuthenticate(t *testing.T, sys *System, username, password string) iamcontract.Session {
	t.Helper()
	sess, err := sys.IAM.Authenticate(context.Background(), localCred(username, password))
	if err != nil {
		t.Fatalf("账号 %s 登录失败：%v", username, err)
	}
	return sess
}

// seedAuthorize 走 seed 起草/审批的同一条授权链：
// rulesetAuthorizer → C26 Authorize(ActionConfigure, ruleset:<id>…)。
// 角色字符串写得再对，过不了这条链，投放还是会被逐条拒绝。
func seedAuthorize(t *testing.T, sys *System, subject, resource string) bool {
	t.Helper()
	d, err := sys.IAM.Authorize(context.Background(), iamcontract.AuthorizeRequest{
		Subject:  subject,
		Action:   iamcontract.ActionConfigure,
		Resource: resource,
		Ctx:      iamcontract.AuthzCtx{TenantID: "default"},
	})
	if err != nil {
		t.Fatalf("Authorize(%s, %s)：%v", subject, resource, err)
	}
	return d.Allowed
}

// TestAddIAMAdminCreatesSecondAdmin：`aei seed` 需要两个都持有
// IAM tenant_admin 的账号且不得同人，而此前没有第二个 IAM 管理员的入口。
//
// 判据不是"角色字段里有字符串"，而是：① 账号真的能登录；② 会话角色里有
// tenant_admin；③ 过得了 seed 授权链（CanEdit / CanApprove 同一条 Authorize）。
func TestAddIAMAdminCreatesSecondAdmin(t *testing.T) {
	sys := addAdminSystem(t)
	ctx := context.Background()

	pwd, created, err := sys.AddIAMAdmin(ctx, "user02", "")
	if err != nil {
		t.Fatalf("AddIAMAdmin：%v", err)
	}
	if !created {
		t.Fatal("账号不存在时应当走创建路径（created=true）")
	}
	if strings.TrimSpace(pwd) == "" {
		t.Fatal("新建账号必须返回一次性口令——打印不出来的口令等于没有口令")
	}
	if !sys.IAM.HasAccount("user02") {
		t.Fatal("创建后 HasAccount 必须为真")
	}

	sess := mustAuthenticate(t, sys, "user02", pwd)
	if !slices.Contains(sess.Roles, "tenant_admin") {
		t.Fatalf("会话角色 %v 里没有 tenant_admin", sess.Roles)
	}
	if sess.TenantID != "default" {
		t.Fatalf("租户默认应为 default，实得 %q", sess.TenantID)
	}
	if !seedAuthorize(t, sys, "user02", "ruleset:flow-standard") {
		t.Fatal("seed 起草链拒绝了这个管理员：CanEdit 判不过")
	}
	if !seedAuthorize(t, sys, "user02", "ruleset:flow-standard:approve") {
		t.Fatal("seed 审批链拒绝了这个管理员：CanApprove 判不过")
	}
}

// TestAddIAMAdminPromotesWithoutResettingPassword 已存在账号只补授角色、
// 不碰口令——覆盖口令会把人锁在门外；补授后原口令必须仍然可用。
func TestAddIAMAdminPromotesWithoutResettingPassword(t *testing.T) {
	sys := addAdminSystem(t)
	ctx := context.Background()

	if err := sys.IAM.RegisterAccount(ctx, "user03", "orig-pass", "default", []string{"operator"}); err != nil {
		t.Fatalf("预置 operator 账号：%v", err)
	}
	pwd, created, err := sys.AddIAMAdmin(ctx, "user03", "other-tenant")
	if err != nil {
		t.Fatalf("AddIAMAdmin：%v", err)
	}
	if created {
		t.Fatal("已存在账号不得走创建路径——那样会覆盖口令")
	}
	if pwd != "" {
		t.Fatal("补授路径不生成口令：返回非空口令会让 CLI 打印一次不存在的口令")
	}

	sess := mustAuthenticate(t, sys, "user03", "orig-pass")
	if !slices.Contains(sess.Roles, "tenant_admin") || !slices.Contains(sess.Roles, "operator") {
		t.Fatalf("补授后角色应为 operator+tenant_admin，实得 %v", sess.Roles)
	}
	// 补授不换租户：传入的 tenant 只服务新建路径。
	if sess.TenantID != "default" {
		t.Fatalf("补授不得改租户，实得 %q", sess.TenantID)
	}
	if !seedAuthorize(t, sys, "user03", "ruleset:agent-standard:approve") {
		t.Fatal("补授后 seed 审批链仍拒绝")
	}
}

// TestAddIAMAdminIsIdempotent 重复执行同一命令必须安全：角色不翻倍、
// 口令不重置——运维脚本里重跑一次维护命令是常态，不是事故。
func TestAddIAMAdminIsIdempotent(t *testing.T) {
	sys := addAdminSystem(t)
	ctx := context.Background()

	pwd, created, err := sys.AddIAMAdmin(ctx, "user04", "default")
	if err != nil || !created {
		t.Fatalf("首次 AddIAMAdmin：created=%v err=%v", created, err)
	}
	if _, created, err = sys.AddIAMAdmin(ctx, "user04", "default"); err != nil {
		t.Fatalf("重复 AddIAMAdmin：%v", err)
	}
	if created {
		t.Fatal("重复执行不得再走创建路径")
	}
	sess := mustAuthenticate(t, sys, "user04", pwd)
	if n := len(sess.Roles); n != 1 || sess.Roles[0] != "tenant_admin" {
		t.Fatalf("角色应为恰好一个 tenant_admin，实得 %v", sess.Roles)
	}
}
