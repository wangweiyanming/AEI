package userportal

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// Register 原子注册 operator 账号，不自动发会话。
func (s *Service) Register(ctx context.Context, req contract.RegisterRequest) (contract.Account, error) {
	if err := req.Validate(); err != nil {
		return contract.Account{}, err
	}
	if s.accounts == nil {
		return contract.Account{}, missing("accounts")
	}
	username := contract.NormalizeUsername(req.Username)
	// 租户是**部署事实**，不由请求自报（5.19 口径 1）。
	tenantID := s.tenantOfRegister(req)
	// 注册前没有会话；幂等记录的主体就是待注册账号本身，而不是一个可冒称的 user_id。
	principal := iam.Session{Subject: username, TenantID: tenantID, Roles: []string{contract.RegisterRole}}
	fingerprint := contract.Fingerprint("register", username, tenantID)
	rec, replay, err := s.claim(ctx, principal, "register", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.Account{}, err
	}
	if replay {
		return contract.Account{
			Username: username, TenantID: tenantID, Roles: []string{contract.RegisterRole}, RegisteredAt: rec.CreatedAt,
		}, nil
	}
	committed := false
	defer func() {
		if !committed {
			s.release(ctx, principal, "register", req.IdempotencyKey)
		}
	}()
	if err := s.accounts.RegisterAccount(ctx, username, req.Password, tenantID, []string{contract.RegisterRole}); err != nil {
		if e, ok := perrors.As(err); ok && e.Code == iam.ErrAccountExists.Code {
			s.emit(ctx, principal, "register", "account:"+username, auditcontract.ResultDenied, nil)
			return contract.Account{}, contract.ErrRegisterConflict.Clone().WithDetail("username", username)
		}
		return contract.Account{}, unavailable("accounts")
	}
	// 账号已创建，即使后续完成幂等记录失败也保留 pending 供对账，绝不释放后允许再注册。
	committed = true
	if err := s.complete(ctx, principal, "register", req.IdempotencyKey, username); err != nil {
		return contract.Account{}, err
	}
	s.meter.Counter(contract.MetricSignupTotal).Inc()
	s.emit(ctx, principal, "register", "account:"+username, auditcontract.ResultSuccess, map[string]any{
		"role": contract.RegisterRole,
	})
	return contract.Account{
		Username: username, TenantID: tenantID, Roles: []string{contract.RegisterRole}, RegisteredAt: s.now(),
	}, nil
}

// tenantOfRegister 决定新账号挂在哪个租户。
//
// 装配层给了 `defaultTenant`（整机形态）时，**它说了算**：请求里那个
// `tenant_id` 不再决定任何事。两种做法里选了"忽略"而不是"拒绝"，理由是——
//
//   - 单机形态只有一个租户，用户没有"选"这件事可做，拒绝只是把表单里的
//     一个装饰性字段变成一条 400，对用户没有信息量；
//   - 关键是**回执不再撒谎**：`Account.TenantID` 返回的是真正落库的那个值，
//     账号进了哪个租户，调用方与审计看到的就是哪个（不是请求里那个）。
//
// 若将来做成多租户自助注册，这条必须改回"拒绝"——那时租户是用户的选择，
// 忽略它就成了把账号塞错地方。
//
// 没给（单测与旧形态）时沿用请求里的值：那是**兼容**，不是功能。
// 请求里空、装配层也没给：让 C26 自己判（它会拒空租户）——这里不编默认值，
// 编出来的租户没有任何一行成员记录。
func (s *Service) tenantOfRegister(req contract.RegisterRequest) string {
	if s.defaultTenant != "" {
		return s.defaultTenant
	}
	return strings.TrimSpace(req.TenantID)
}

// Login 委派 C26 认证。若调用方声明的租户与会话不符，立即吊销刚签发的会话。
//
// （选 B）：OIDCToken 非空走外部身份（CredOIDC），否则走本地口令——
// 两条路在此分派，会话签发之后完全同构。错误翻译按路径区分：
//   - IdP 说不上话（IAM-503-007）→ 依赖不可用，port 写 `oidc-idp`——
//     挂的是 IdP 不是账号库，吞成 accounts 会让排障的人查错方向；
//   - 身份被拒 → 401，本地路径说「用户名或口令无效」，
//     外部路径说「未通过或未映射」——两句话指向不同的排查对象。
func (s *Service) Login(ctx context.Context, req contract.LoginRequest) (contract.Session, error) {
	if err := req.Validate(); err != nil {
		return contract.Session{}, err
	}
	if s.accounts == nil {
		return contract.Session{}, missing("accounts")
	}
	cred := iam.Credential{
		Type:    iam.CredLocal,
		Payload: map[string]string{"username": contract.NormalizeUsername(req.Username), "password": req.Password},
	}
	if req.OIDCToken != "" {
		cred = iam.Credential{Type: iam.CredOIDC, Payload: map[string]string{"id_token": req.OIDCToken}}
	}
	sess, err := s.accounts.Authenticate(ctx, cred)
	if err != nil {
		if e, ok := perrors.As(err); ok {
			if e.Code == iam.ErrIdPUnavailable.Code {
				return contract.Session{}, unavailable("oidc-idp")
			}
			if e.Code.Category() == perrors.Unavailable {
				return contract.Session{}, unavailable("accounts")
			}
		}
		why := "用户名或口令无效"
		if req.OIDCToken != "" {
			why = "外部身份验证未通过或未映射到本地账号"
		}
		return contract.Session{}, contract.ErrBadCredential.Clone().WithDetail("why", why)
	}
	// 部署租户存在时，请求里的 `tenant_id` 不再是一个可自报的
	// 声明——它是注册与登录都会带的表单字段，而真实租户由 IAM 的账号决定。
	// 不这样做的话，注册改挂到部署租户之后，登录侧会拿用户填的旧值把刚签发的
	// 会话吊销掉（表现为"注册成功、一登录就 403"）。
	if s.defaultTenant == "" && req.TenantID != "" && sess.TenantID != req.TenantID {
		_ = s.accounts.Revoke(ctx, sess.Token)
		return contract.Session{}, contract.ErrDenied.Clone().WithDetail("field", "tenant_id")
	}
	view := sessionView(sess)
	s.emit(ctx, sess, "login", "account:"+sess.Subject, auditcontract.ResultSuccess, nil)
	return view, nil
}

// Logout 只允许注销已经通过校验的当前会话。
func (s *Service) Logout(ctx context.Context, req contract.LogoutRequest) error {
	if err := req.AuthRequest.Validate(); err != nil {
		return err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return err
	}
	if err := s.accounts.Revoke(ctx, req.SessionToken); err != nil {
		return unavailable("accounts")
	}
	s.emit(ctx, sess, "logout", "account:"+sess.Subject, auditcontract.ResultSuccess, nil)
	return nil
}
