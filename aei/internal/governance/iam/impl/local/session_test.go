package local

// 会话生命周期、注册的「只创建」语义、结构性角色「只写内存」三条判据。
//
// 为什么单独一个文件：这三件事在实现里都**已经写好了**，但此前没有任何一条
// 判据能因为「它们被改坏」而变红——`ValidateSession` 的过期/停用分支、
// `Refresh` 的成功路径、`RegisterAccount` 的「库说已存在而内存不知道」、
// `GrantStructuralRole` 整条函数，在包级 profile 上都是 0 或半覆盖。
// 安全组件的失败路径没有判据，等于「现在是对的」这句话没人替它保鲜
// （教训 68：阈值绿了断言就没人回头看）。

import (
	"context"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// localCred 拼一个本地口令凭据。
func localCred(user, pass string) iam.Credential {
	return iam.Credential{Type: iam.CredLocal,
		Payload: map[string]string{"username": user, "password": pass}}
}

// TestValidateSessionRejectsExpiredAndDisabled 会话校验：合法会话原样通过且**不续期**，
// 过期与主体停用一律拒绝，并从会话表里删掉。
//
// 「删掉」本身是判据的一半：只拒绝不删除，会让一张已经不可用的令牌永远躺在
// 表里被反复扫到，sessGauge 也就永远虚高——管理员看活跃会话数会看到死人。
func TestValidateSessionRejectsExpiredAndDisabled(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "u1", "pw", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Authenticate(ctx, localCred("u1", "pw"))
	if err != nil {
		t.Fatalf("本地口令认证应成功：%v", err)
	}
	if sess.Token == "" {
		t.Fatal("认证成功必须带令牌")
	}

	// ① 合法会话：通过，且 TTL 与角色原样返回。ValidateSession 不是 Refresh，
	//    读一次就把有效期往后推一次，等于令牌永不过期。
	got, err := s.ValidateSession(ctx, sess.Token)
	if err != nil {
		t.Fatalf("合法会话应通过校验：%v", err)
	}
	if !got.ExpiresAt.Equal(sess.ExpiresAt) {
		t.Fatalf("ValidateSession 不得改变有效期：原 %v 现 %v", sess.ExpiresAt, got.ExpiresAt)
	}
	if got.Subject != "u1" || got.TenantID != "t1" || len(got.Roles) != 1 || got.Roles[0] != "operator" {
		t.Fatalf("会话内容失真：%#v", got)
	}

	// ② 主体停用后会话立刻失效：停用是安全动作，不能等 TTL 到期才生效。
	if err := s.Disable(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ValidateSession(ctx, sess.Token); err == nil {
		t.Fatal("主体停用后会话必须失效")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrBadCredential.Code {
		t.Fatalf("停用会话应报 %s，实际 %v", iam.ErrBadCredential.Code, err)
	}
	if len(s.sessions) != 0 {
		t.Fatalf("失效会话必须从表里删除，实际还剩 %d 条", len(s.sessions))
	}

	// ③ 过期会话：直接注入一条已过期的（不 sleep），同样拒绝且删除。
	s.sessions["stale"] = &sessionState{Subject: "u1", TenantID: "t1", ExpiresAt: time.Now().Add(-time.Minute)}
	if _, err := s.ValidateSession(ctx, "stale"); err == nil {
		t.Fatal("过期会话必须失效")
	}
	if _, ok := s.sessions["stale"]; ok {
		t.Fatal("过期会话必须从表里删除")
	}

	// ④ 从未签发过的令牌。
	if _, err := s.ValidateSession(ctx, "never-issued"); err == nil {
		t.Fatal("未知令牌必须失效")
	}
}

// TestRefreshRotatesToken 刷新：换发新令牌，**旧令牌当场作废**。
//
// 旧令牌不作废的话，一次泄露就是永久有效——攻击者手里那份不受任何
// 后续改口令/停用以外的手段影响，而运维看到的是「已刷新」。
func TestRefreshRotatesToken(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "u1", "pw", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Authenticate(ctx, localCred("u1", "pw"))
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.Refresh(ctx, sess.Token)
	if err != nil {
		t.Fatalf("刷新合法会话应成功：%v", err)
	}
	if next.Token == sess.Token || next.Token == "" {
		t.Fatalf("刷新必须换发新令牌，实际仍是 %q", next.Token)
	}
	if next.Subject != "u1" || next.TenantID != "t1" || len(next.Roles) != 1 || next.Roles[0] != "operator" {
		t.Fatalf("刷新后会话内容失真：%#v", next)
	}
	if !next.ExpiresAt.IsZero() && next.ExpiresAt.Before(sess.ExpiresAt) {
		t.Fatalf("刷新后有效期不得回退：原 %v 现 %v", sess.ExpiresAt, next.ExpiresAt)
	}
	if _, ok := s.sessions[sess.Token]; ok {
		t.Fatal("旧令牌必须作废：不作废则一次泄露永久有效")
	}
	if _, err := s.ValidateSession(ctx, sess.Token); err == nil {
		t.Fatal("旧令牌刷新后不得再通过校验")
	}
	if _, err := s.ValidateSession(ctx, next.Token); err != nil {
		t.Fatalf("新令牌应通过校验：%v", err)
	}

	// ② 「刷新把有效期重置到 now+TTL」这条**不能**用两次 time.Now() 相减去钉：
	//    本机时钟粒度下两次读数可能完全相同（实测同毫秒），于是实现在做、判据
	//    却随机假红。改成注入一条明显短的会话（1 分钟后到期），刷新后必须直接
	//    跳到接近 8 小时后——量的是「重置到了什么」，不是「比刚才大」。
	s.sessions["short"] = &sessionState{Subject: "u1", TenantID: "t1",
		Roles: []string{"operator"}, ExpiresAt: time.Now().Add(time.Minute)}
	renewed, err := s.Refresh(ctx, "short")
	if err != nil {
		t.Fatalf("未过期的会话应可刷新：%v", err)
	}
	if left := time.Until(renewed.ExpiresAt); left < iam.DefaultSessionTTL-time.Minute {
		t.Fatalf("刷新必须把有效期重置到 now+%v，实际只剩 %v", iam.DefaultSessionTTL, left)
	}

	// ③ 过期会话不可刷新（不做宽限放行），并从表里删掉。
	s.sessions["stale"] = &sessionState{Subject: "u1", TenantID: "t1", ExpiresAt: time.Now().Add(-time.Minute)}
	if _, err := s.Refresh(ctx, "stale"); err == nil {
		t.Fatal("过期会话不得刷新")
	}
	if _, ok := s.sessions["stale"]; ok {
		t.Fatal("过期会话刷新失败后必须从表里删除")
	}
}

// TestRegisterAccountNeverOverwrites 注册的「不存在才创建」语义。
//
// 与 CreateAccount 的覆盖语义刻意分开：两个并发请求不能都先看到不存在、
// 再分别覆盖口令（后到的那个会把先到的人锁在门外）。
func TestRegisterAccountNeverOverwrites(t *testing.T) {
	ctx := context.Background()

	// ① 同进程重复注册 → 冲突码，且原口令不被覆盖。
	s := New()
	if err := s.RegisterAccount(ctx, "u1", "pw1", "t1", []string{"operator"}); err != nil {
		t.Fatalf("首次注册应成功：%v", err)
	}
	err := s.RegisterAccount(ctx, "u1", "pw2", "t1", nil)
	if err == nil {
		t.Fatal("重复注册必须冲突，不能静默覆盖")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrAccountExists.Code {
		t.Fatalf("重复注册应报 %s，实际 %v", iam.ErrAccountExists.Code, err)
	}
	if _, err := s.Authenticate(ctx, localCred("u1", "pw1")); err != nil {
		t.Fatalf("重复注册不得覆盖原口令：%v", err)
	}

	// ② 孤儿形态（教训 42）：库说已存在，而本进程内存不知道——另一个进程建过。
	//    此时必须如实拒绝，且**不得**把本地算出的散列补进内存：那一份不是库里
	//    的那一份口令，补进去就是让内存认一个库里不存在的凭据。真值在库，
	//    本进程要拿到它只能走 LoadPersisted（下次装配）。
	st := newFakeStore()
	st.accounts["u2"] = StoredAccount{Username: "u2", TenantID: "t1", Hash: "库里那份散列"}
	s2 := New(WithAccountStore(st))
	err = s2.RegisterAccount(ctx, "u2", "pw", "t1", nil)
	if err == nil {
		t.Fatal("库说已存在时必须拒绝注册")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrAccountExists.Code {
		t.Fatalf("应报 %s，实际 %v", iam.ErrAccountExists.Code, err)
	}
	if _, ok := s2.accounts["u2"]; ok {
		t.Fatal("库说已存在时内存不得凭空补一条——本地散列与库里那份不是同一个口令")
	}
	if st.accounts["u2"].Hash != "库里那份散列" {
		t.Fatalf("库里的账号被改写了：%q", st.accounts["u2"].Hash)
	}

	// ③ 库写失败：错误透传，内存不留下半个账号（先库后内存的顺序判据）。
	st3 := newFakeStore()
	st3.fail = true
	s3 := New(WithAccountStore(st3))
	if err := s3.RegisterAccount(ctx, "u3", "pw", "t1", nil); err == nil {
		t.Fatal("库写失败必须报错，不能只写内存就宣布成功")
	}
	if _, ok := s3.accounts["u3"]; ok {
		t.Fatal("库写失败后内存不得留下账号——重启即失，用户会以为自己注册过")
	}

	// ④ 成功路径：角色切片与调用方入参隔离（调用方事后改自己那份不影响服务）。
	st4 := newFakeStore()
	s4 := New(WithAccountStore(st4))
	roles := []string{"operator"}
	if err := s4.RegisterAccount(ctx, "u4", "pw", "t1", roles); err != nil {
		t.Fatal(err)
	}
	roles[0] = "tenant_admin"
	if got := s4.roles["u4"]; len(got) != 1 || got[0] != "operator" {
		t.Fatalf("角色切片必须拷贝隔离：%#v", got)
	}
	if got := st4.roles["u4"]; len(got) != 1 || got[0] != "operator" {
		t.Fatalf("库里的角色也必须是拷贝：%#v", got)
	}
}

// TestGrantStructuralRoleStaysInMemory 结构性角色**只写内存**，用户角色**必须**写穿。
//
// 两个方向都要钉（教训 41）：只钉「结构性角色不落库」，把 GrantRole 也改成
// 只写内存照样通过；只钉「用户角色落库」，把结构性角色改成写穿也照样通过。
//
// 为什么结构性角色不能落库：它的授权事实由装配物自身保证（每次装配重授），
// 落库会多出一份**可被单独改动、与装配真相脱钩**的副本——在库里删掉 C01 的
// 角色既不会生效、也说不清该不该生效；且装配可能发生在未迁移的库上
// （`aei init` 先装配后迁移），写穿会让装配本身死在「表不存在」。
func TestGrantStructuralRoleStaysInMemory(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	s := New(WithAccountStore(st))

	// ① 授予真能生效（不是「写进 map 就算」，而是授权判定真的放行）。
	req := iam.AuthorizeRequest{Subject: "c1", Action: iam.ActionRead,
		Resource: "vault://db/main", Ctx: iam.AuthzCtx{TenantID: "t1"}}
	if d, _ := s.Authorize(ctx, req); d.Allowed {
		t.Fatal("未授予前不应能读凭据")
	}
	s.GrantStructuralRole("c1", RoleCredentialRuntime)
	if d, err := s.Authorize(ctx, req); err != nil || !d.Allowed {
		t.Fatalf("授予 %s 后应能读 vault://：%#v err=%v", RoleCredentialRuntime, d, err)
	}

	// ② 幂等：每次装配都重授，重授不能让角色清单变长。
	s.GrantStructuralRole("c1", RoleCredentialRuntime)
	if got := s.roles["c1"]; len(got) != 1 || got[0] != RoleCredentialRuntime {
		t.Fatalf("重授不得产生重复项：%#v", got)
	}

	// ③ 一条都不许落库。
	if len(st.roles) != 0 {
		t.Fatalf("结构性角色不得落库，实际库里有：%#v", st.roles)
	}

	// ④ 反向：用户角色「先库后内存」，必须写穿，失败还要让人看见。
	if err := s.GrantRole(ctx, "u1", "operator"); err != nil {
		t.Fatal(err)
	}
	if got := st.roles["u1"]; len(got) != 1 || got[0] != "operator" {
		t.Fatalf("用户角色必须写穿到库：%#v", st.roles)
	}
	st.fail = true
	if err := s.GrantRole(ctx, "u1", "viewer"); err == nil {
		t.Fatal("库写失败时 GrantRole 必须报错，不能只改内存")
	}
	if got := s.roles["u1"]; len(got) != 1 || got[0] != "operator" {
		t.Fatalf("库写失败后内存角色不得改变：%#v", got)
	}
}

// TestAuthLocalSameAnswerForUnknownUserAndWrongPassword 两种失败对外必须是同一句话。
//
// 分开报会把登录口变成账号枚举器：先问出「这个用户存在」，再针对性地试口令。
func TestAuthLocalSameAnswerForUnknownUserAndWrongPassword(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "u1", "pw", "t1", nil); err != nil {
		t.Fatal(err)
	}
	_, unknown := s.Authenticate(ctx, localCred("ghost", "pw"))
	_, wrongPw := s.Authenticate(ctx, localCred("u1", "bad"))
	if unknown == nil || wrongPw == nil {
		t.Fatal("不存在的账号与错口令都必须认证失败")
	}
	for name, err := range map[string]error{"不存在的账号": unknown, "错口令": wrongPw} {
		if ae, ok := aerrors.As(err); !ok || ae.Code != iam.ErrBadCredential.Code {
			t.Fatalf("%s 应报 %s，实际 %v", name, iam.ErrBadCredential.Code, err)
		}
	}
	if unknown.Error() != wrongPw.Error() {
		t.Fatalf("两种失败对外文案必须一致，否则登录口成了账号枚举器：\n不存在=%q\n错口令=%q",
			unknown.Error(), wrongPw.Error())
	}
}
