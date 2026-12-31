// 判据：凭据读取接 C26 主体授权，
// 审计带真主体。
//
// 判据与被测层对应：fail-closed / 拒绝留痕 / 判定出错即拒在 impl 层
// （本文件）；「角色真授予后模型链路还通」在 boot 层另有端到端用例。
package envelope

import (
	"context"
	"testing"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	vault "github.com/aei/aei/internal/governance/vault/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// allowAuthz 全放行授权替身：旧用例（ACL / 租约 / 后端不可用）关注的
// 不是主体授权这一维，用它把 C26 的维度固定为「放行」，让原有判据
// 继续只对它们各自要红的那一层负责。
type allowAuthz struct{}

func (allowAuthz) Authorize(context.Context, iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{Allowed: true, PolicyID: "test:allow"}, nil
}

// denyAuthz 恒拒替身：模拟「主体没有 credential_runtime 这类显式授权」。
type denyAuthz struct{}

func (denyAuthz) Authorize(context.Context, iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{Allowed: false, Reason: "必检操作缺少显式授权"}, nil
}

// errAuthz 判定器故障替身：判不了不是放行理由。
type errAuthz struct{}

func (errAuthz) Authorize(context.Context, iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{}, aerrors.New(iam.ErrDenied.Code, "判定器故障")
}

// recAuthz 记录请求的替身：验证「问的问题」本身——动作必须是 read、
// 资源必须是 vault:// 全 ref、租户必须带（授权按租户隔离）。
type recAuthz struct {
	reqs []iam.AuthorizeRequest
}

func (r *recAuthz) Authorize(_ context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	r.reqs = append(r.reqs, req)
	return iam.Decision{Allowed: true, PolicyID: "test:rec"}, nil
}

func seededVault(t *testing.T, opts ...Option) *Vault {
	t.Helper()
	v, err := New(masterKey(), append([]Option{WithAuthorizer(allowAuthz{})}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("db/", "C19")
	if _, err := v.Store(context.Background(), vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "seed-k"}); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestResolveFailsClosedWithoutAuthorizer 判据①：未装配 C26 判定器时
// 凭据读取必须拒——VLT-403-005，绝不按「没人拦就是可以读」放行。
//
// 反证锚点：把 authorizeResolve 的 fail-closed 分支删掉（或改成放行），
// 本用例必须红。
func TestResolveFailsClosedWithoutAuthorizer(t *testing.T) {
	ctx := context.Background()
	v, err := New(masterKey())
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("db/", "C19")
	if _, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	var seen []AuditEvent
	v.Auditor = func(_ context.Context, ev AuditEvent) { seen = append(seen, ev) }
	_, err = v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "C19", TenantID: "platform"})
	if err == nil {
		t.Fatal("未装配授权时凭据读取必须 fail-closed，实际放行")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrUnauthorized.Code {
		t.Fatalf("错误码应为 VLT-403-005（未装配 fail-closed），实际 %v", err)
	}
	// 拒绝必须留痕，且带真主体。
	if len(seen) != 1 || !seen[0].Denied || seen[0].Actor != "C19" {
		t.Fatalf("fail-closed 拒绝应留痕且带真主体，实际 %#v", seen)
	}
}

// TestResolveDeniedWithoutSubjectGrant 判据②：deny 基线匹配所有人——
// 主体没有显式授权（如 credential_runtime）就拒，且留痕带真主体与租户。
func TestResolveDeniedWithoutSubjectGrant(t *testing.T) {
	ctx := context.Background()
	v, err := New(masterKey(), WithAuthorizer(denyAuthz{}))
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("db/", "C19")
	if _, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	var seen []AuditEvent
	v.Auditor = func(_ context.Context, ev AuditEvent) { seen = append(seen, ev) }
	// 注意主体故意换成一个「有 ACL 权限的人也没有角色」的名字：
	// 判据必须红在主体授权，而不是被 401（缺主体）/ 403-002（ACL）顶替。
	_, err = v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "u-1", TenantID: "t-1"})
	if err == nil {
		t.Fatal("主体无显式授权应被拒")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrUnauthorized.Code {
		t.Fatalf("错误码应为 VLT-403-005，实际 %v", err)
	}
	if len(seen) != 1 || !seen[0].Denied || seen[0].Actor != "u-1" ||
		seen[0].TenantID != "t-1" {
		t.Fatalf("拒绝留痕应带真主体与租户，实际 %#v", seen)
	}
}

// TestResolveAuthzErrorIsDenied 判据③：判定器故障按拒绝处理——
// 判不了永远不是放行理由。
func TestResolveAuthzErrorIsDenied(t *testing.T) {
	ctx := context.Background()
	v, err := New(masterKey(), WithAuthorizer(errAuthz{}))
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("db/", "C19")
	if _, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	var seen []AuditEvent
	v.Auditor = func(_ context.Context, ev AuditEvent) { seen = append(seen, ev) }
	if _, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "C19", TenantID: "platform"}); err == nil {
		t.Fatal("判定器故障应按拒绝处理")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrUnauthorized.Code {
		t.Fatalf("错误码应为 VLT-403-005（判定故障 fail-closed），实际 %v", err)
	}
	if len(seen) != 1 || !seen[0].Denied {
		t.Fatalf("判定故障拒绝应留痕，实际 %#v", seen)
	}
}

// TestResolveAsksRealQuestions 判据④：问的问题本身要对——动作是 read、
// 资源是完整 vault:// ref、租户从请求带出。
func TestResolveAsksRealQuestions(t *testing.T) {
	ctx := context.Background()
	authz := &recAuthz{}
	v := seededVault(t, WithAuthorizer(authz))
	if _, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "C19", TenantID: "t-9"}); err != nil {
		t.Fatal(err)
	}
	if len(authz.reqs) != 1 {
		t.Fatalf("应恰好发起一次授权判定，实际 %d 次", len(authz.reqs))
	}
	got := authz.reqs[0]
	if got.Subject != "C19" || got.Action != iam.ActionRead ||
		got.Resource != "vault://db/main" || got.Ctx.TenantID != "t-9" {
		t.Fatalf("授权判定入参不符：subject=%s action=%s resource=%s tenant=%s",
			got.Subject, got.Action, got.Resource, got.Ctx.TenantID)
	}
}

// TestResolveAuditCarriesRealActorAndTenant 判据⑤：成功路径的
// 留痕也必须带真主体与租户——不能只在拒绝时想起来。
func TestResolveAuditCarriesRealActorAndTenant(t *testing.T) {
	ctx := context.Background()
	var seen []AuditEvent
	v := seededVault(t, WithAuditor(func(_ context.Context, ev AuditEvent) {
		seen = append(seen, ev)
	}))
	if _, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "C19", TenantID: "t-9"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[len(seen)-1].Denied {
		t.Fatalf("成功解析应留痕 success，实际 %#v", seen)
	}
	last := seen[len(seen)-1]
	if last.Actor != "C19" || last.TenantID != "t-9" || last.Action != "resolve" {
		t.Fatalf("留痕主体/租户/动作不符：actor=%s tenant=%s action=%s",
			last.Actor, last.TenantID, last.Action)
	}
}

// TestRotateAuditFallsBackToComponent 判据⑥：Rotate 由实现自身发起，
// Actor 为空——装配层负责回落 C20；impl 层只须保证不把假名当真名带出。
func TestRotateAuditFallsBackToComponent(t *testing.T) {
	ctx := context.Background()
	var seen []AuditEvent
	v := seededVault(t, WithAuditor(func(_ context.Context, ev AuditEvent) {
		seen = append(seen, ev)
	}))
	if _, err := v.Rotate(ctx, vault.RotateRequest{
		Ref: "vault://db/main", Strategy: vault.RotateImmediate, IdempotencyKey: "r1"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 {
		t.Fatal("轮换应留痕")
	}
	if seen[len(seen)-1].Actor != "" {
		t.Fatalf("Rotate 的留痕主体应为空（由装配层回落 C20），实际 %q",
			seen[len(seen)-1].Actor)
	}
}
