package envelope

import (
	"context"
	"strings"
	"testing"
	"time"

	vault "github.com/aei/aei/internal/governance/vault/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestEnvelopeOptions 覆盖装配选项：WithRegistry 与 WithAuditor 必须真正生效。
func TestEnvelopeOptions(t *testing.T) {
	reg := metrics.NewMem()
	var seen []string
	v, err := New(masterKey(), WithRegistry(reg),
		WithAuthorizer(allowAuthz{}),
		WithAuditor(func(ctx context.Context, ev AuditEvent) {
			seen = append(seen, ev.Action+":"+ev.Ref+":"+boolStr(ev.Denied))
		}))
	if err != nil {
		t.Fatal(err)
	}
	if v.reg != reg || v.Auditor == nil {
		t.Fatal("装配选项未生效")
	}
	v.Grant("db", "C20")
	if _, err := v.Store(context.Background(), vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s"), IdempotencyKey: "k1", TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}
	h, err := v.Resolve(context.Background(), vault.ResolveRequest{Ref: "vault://db/main", Caller: "C20", Subject: "u1"})
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if string(h.Reveal()) != "s" {
		t.Fatal("明文不符")
	}
	if len(seen) == 0 || !strings.Contains(seen[len(seen)-1], "resolve:db/main:false") {
		t.Fatalf("审计回调未记录解析：%#v", seen)
	}
}

// TestEnvelopeStoreValidation 覆盖 Store 的三条入参校验分支。
func TestEnvelopeStoreValidation(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey())
	bad := []vault.StoreRequest{
		{Ref: "db/main", Value: []byte("s"), IdempotencyKey: "k"},        // 缺 vault:// 前缀
		{Ref: "vault://db/main", Value: nil, IdempotencyKey: "k"},        // 空凭据
		{Ref: "vault://db/main", Value: []byte("s"), IdempotencyKey: ""}, // 缺幂等键
	}
	for i, req := range bad {
		if _, err := v.Store(ctx, req); err == nil {
			t.Fatalf("第 %d 个非法请求应被拒", i)
		}
	}
	// 主密钥长度非法。
	if _, err := New(make([]byte, 8)); err == nil {
		t.Fatal("主密钥非 32 字节应报错")
	}
}

// TestEnvelopeResolveDenials 覆盖 Resolve 的全部拒绝分支——每条都是阻断，绝不降级。
func TestEnvelopeResolveDenials(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey(), WithAuthorizer(allowAuthz{}))
	v.Grant("db", "C20")
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/main",
		Value: []byte("s"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}

	// ① 缺少调用方或主体 → VLT-401-001。
	for _, req := range []vault.ResolveRequest{
		{Ref: "vault://db/main", Subject: "u1"},
		{Ref: "vault://db/main", Caller: "C20"},
	} {
		if _, err := v.Resolve(ctx, req); err == nil {
			t.Fatal("缺少调用方/主体应报 VLT-401-001")
		} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrUnauthenticated.Code {
			t.Fatalf("错误码应为 VLT-401-001，实际 %v", err)
		}
	}
	// ② ref 前缀非法。
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "db/main", Caller: "C20", Subject: "u1"}); err == nil {
		t.Fatal("ref 前缀非法应报错")
	}
	// ③ 未授权调用方 → VLT-403-002。
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/main", Caller: "C99", Subject: "u1"}); err == nil {
		t.Fatal("未授权调用方应报 VLT-403-002")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrDenied.Code {
		t.Fatalf("错误码应为 VLT-403-002，实际 %v", err)
	}
	// ④ 凭据不存在。
	v.Grant("other", "C20")
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://other/x", Caller: "C20", Subject: "u1"}); err == nil {
		t.Fatal("不存在的凭据应报 VLT-404-003")
	}
	// ⑤ 已吊销。
	if err := v.Revoke(ctx, "vault://db/main", "rv-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/main", Caller: "C20", Subject: "u1"}); err == nil {
		t.Fatal("已吊销的凭据应报 VLT-404-003")
	}
	// ⑥ 租约过期：**自动续租**。续租细节由 lease_test.go 钉。
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/old",
		Value: []byte("s"), IdempotencyKey: "k2", TTL: time.Minute}); err != nil {
		t.Fatal(err)
	}
	v.items["vault://db/old"].leaseUntil = time.Now().Add(-time.Minute)
	h, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/old", Caller: "C20", Subject: "u1"})
	if err != nil {
		t.Fatalf("租约过期应自动续租而非拒绝：%v", err)
	}
	if !h.LeasedUntil.After(time.Now()) {
		t.Fatalf("续租后的句柄租期必须在未来，实际 %v", h.LeasedUntil)
	}
	// ⑦ 数据密钥解封失败：密文被破坏时阻断，绝不返回空凭据。
	it := v.items["vault://db/main"]
	it.revoked = false
	it.wrappedDK = []byte("broken")
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/main", Caller: "C20", Subject: "u1"}); err == nil {
		t.Fatal("解封失败应阻断")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrBackendUnavailable.Code {
		t.Fatalf("解封失败应报 VLT-503-004，实际 %v", err)
	}
}

// TestEnvelopeRotateEdges 覆盖 Rotate 的拒绝分支与宽限期保留旧版本。
func TestEnvelopeRotateEdges(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey())
	v.Grant("db", "C20")
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/main",
		Value: []byte("s"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	// ① ref 前缀非法。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "db/main", IdempotencyKey: "r1"}); err == nil {
		t.Fatal("ref 前缀非法应报错")
	}
	// ② 缺幂等键。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main"}); err == nil {
		t.Fatal("缺幂等键应报错")
	}
	// ③ 凭据不存在。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/missing", IdempotencyKey: "r2"}); err == nil {
		t.Fatal("不存在的凭据应报错")
	}
	// ④ 宽限期轮换：旧版本保留在 prev，已租用句柄继续可用。
	ver, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateGraceful, GracePeriod: 5 * time.Minute, IdempotencyKey: "r3"})
	if err != nil {
		t.Fatalf("宽限期轮换失败：%v", err)
	}
	if v.items["vault://db/main"].prev == nil {
		t.Fatal("宽限期轮换应保留旧版本")
	}
	// Rotate 返回的是轮换后的新版本号，prev 里保留的是轮换前的旧版本号。
	if v.items["vault://db/main"].prev.version == ver {
		t.Fatalf("prev 应保留旧版本号，不应等于新版本号 %s", ver)
	}
	if v.items["vault://db/main"].version != ver {
		t.Fatalf("当前版本号应为 %s，实际 %s", ver, v.items["vault://db/main"].version)
	}
	// ⑤ 幂等命中：重放必须逐项一致。
	if again, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateGraceful, GracePeriod: 5 * time.Minute, IdempotencyKey: "r3"}); err != nil || again != ver {
		t.Fatalf("幂等键未生效：%s vs %s err=%v", again, ver, err)
	}
	// ⑤b 同键换宽限期＝换内容：必须报 VLT-409-006，而不是静默重放。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateGraceful, GracePeriod: time.Minute, IdempotencyKey: "r3"}); err == nil {
		t.Fatal("同键换内容（宽限期不同）必须报冲突，不得静默重放")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrIdemConflict.Code {
		t.Fatalf("同键换内容应报 VLT-409-006，实际 %v", err)
	}
	// ⑥ 轮换失败：密文被破坏时阻断（不自动重试）。
	v.items["vault://db/main"].ciphertext = []byte("broken")
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main", IdempotencyKey: "r4"}); err == nil {
		t.Fatal("旧凭据解密失败应阻断")
	}
	// ⑦ 吊销的拒绝分支。
	if err := v.Revoke(ctx, "vault://db/main", ""); err == nil {
		t.Fatal("吊销缺幂等键应报错")
	}
	if err := v.Revoke(ctx, "vault://db/none", "rv-2"); err == nil {
		t.Fatal("吊销不存在的凭据应报错")
	}
}

// TestEnvelopeBackendFailureBlocks 覆盖"后端不可用即阻断"在解析路径上的落点。
func TestEnvelopeBackendFailureBlocks(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey(), WithAuthorizer(allowAuthz{}))
	v.Grant("db", "C20")
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/main",
		Value: []byte("s"), IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	v.BackendFailure = true
	h, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/main", Caller: "C20", Subject: "u1"})
	if err == nil {
		t.Fatalf("后端不可用必须阻断，实际返回句柄 %s", h.String())
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrBackendUnavailable.Code {
		t.Fatalf("错误码应为 VLT-503-004，实际 %v", err)
	}
	if h.Reveal() != nil {
		t.Fatal("失败时绝不应带出明文")
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// TestEnvelopeStoreIdemBindsContent Store 的幂等键必须绑定内容
// 同键同内容重放返回原版本；同键换内容必须报
// VLT-409-006——旧实现只记版本号，同键换内容会静默返回旧版本，
// 调用方以为新凭据已生效，库里其实还是旧的。
func TestEnvelopeStoreIdemBindsContent(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey(), WithAuthorizer(allowAuthz{}))
	ver, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/api-key",
		Value: []byte("secret-1"), IdempotencyKey: "idem-1"})
	if err != nil {
		t.Fatalf("首次写入失败：%v", err)
	}
	// 同键同内容：重放返回原版本。
	again, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/api-key",
		Value: []byte("secret-1"), IdempotencyKey: "idem-1"})
	if err != nil || again != ver {
		t.Fatalf("同键同内容应重放原版本：%s vs %s err=%v", again, ver, err)
	}
	// 同键换内容：必须报冲突，且库里的凭据不被改写。
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/api-key",
		Value: []byte("secret-2"), IdempotencyKey: "idem-1"}); err == nil {
		t.Fatal("同键换内容必须报 VLT-409-006，不得静默返回旧版本")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrIdemConflict.Code {
		t.Fatalf("同键换内容应报 VLT-409-006，实际 %v", err)
	}
	v.Grant("db", "C20")
	h, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/api-key",
		Caller: "C20", Subject: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(h.Reveal()) != "secret-1" {
		t.Fatalf("冲突被拒后库里的凭据必须保持原值，实际 %q", string(h.Reveal()))
	}
}
