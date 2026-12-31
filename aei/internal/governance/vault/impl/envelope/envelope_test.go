package envelope

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	vault "github.com/aei/aei/internal/governance/vault/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func masterKey() []byte {
	return []byte("0123456789abcdef0123456789abcdef")
}

func TestEnvelopeACLAndLease(t *testing.T) {
	ctx := context.Background()
	v, err := New(masterKey(), WithAuthorizer(allowAuthz{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("主密钥非 32 字节应报错")
	}
	v.Grant("db/", "C19")
	v.Grant("ai/", "*")

	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/main",
		Value: []byte("s1"), IdempotencyKey: "k1"}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 通配授权：任何组件都可访问 ai/ 路径。
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://ai/key",
		Caller: "C99", Subject: "u1"}); err == nil {
		t.Fatal("ai/ 下尚无凭据，应报 404 而非 403")
	}
	// 未在 ACL 内的路径 → 拒绝。
	if _, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://other/x",
		Caller: "C19", Subject: "u1"}); err == nil {
		t.Fatal("未授权路径应被拒")
	} else if e, ok := aerrors.As(err); !ok || e.Code != vault.ErrDenied.Code {
		t.Fatalf("错误码应为 VLT-403-002，实际 %v", err)
	}
	// 租约过期自动续租：过期不再是拒绝分支，
	// 未吊销的凭据在使用时续租——细节判据见 lease_test.go。
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/short",
		Value: []byte("s2"), TTL: time.Nanosecond, IdempotencyKey: "k2"}); err != nil {
		t.Fatal(err)
	}
	h, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/short",
		Caller: "C19", Subject: "u1"})
	if err != nil {
		t.Fatalf("租约过期应自动续租：%v", err)
	}
	if !h.LeasedUntil.After(time.Now()) {
		t.Fatalf("续租后的租期必须在未来：%v", h.LeasedUntil)
	}
	// 审计回调在拒绝时被触发。
	denied := 0
	v.Auditor = func(ctx context.Context, ev AuditEvent) {
		if ev.Denied {
			denied++
		}
	}
	_, _ = v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://other/x", Caller: "C19", Subject: "u1"})
	if denied == 0 {
		t.Fatal("拒绝时未计入审计")
	}
}

func TestEnvelopeRotateAndRevoke(t *testing.T) {
	ctx := context.Background()
	v, _ := New(masterKey(), WithAuthorizer(allowAuthz{}))
	v.Grant("db/", "C19")
	if _, err := v.Store(ctx, vault.StoreRequest{Ref: "vault://db/main",
		Value: []byte("secret-1"), IdempotencyKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	// 立即轮换：版本变化但明文不变。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateImmediate, IdempotencyKey: "r1"}); err != nil {
		t.Fatalf("轮换失败：%v", err)
	}
	h, err := v.Resolve(ctx, vault.ResolveRequest{Ref: "vault://db/main", Caller: "C19", Subject: "u"})
	if err != nil || string(h.Reveal()) != "secret-1" {
		t.Fatalf("轮换后解析异常：%v err=%v", h.Reveal(), err)
	}
	// 缺幂等键 / 非法 ref / 不存在的 ref 均拒绝。
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main"}); err == nil {
		t.Fatal("Rotate 缺幂等键应拒绝")
	}
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "bad", IdempotencyKey: "x"}); err == nil {
		t.Fatal("非法 ref 应拒绝")
	}
	if _, err := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://nope",
		IdempotencyKey: "x"}); err == nil {
		t.Fatal("不存在的 ref 应报 VLT-404-003")
	}
	if err := v.Revoke(ctx, "vault://db/main", ""); err == nil {
		t.Fatal("Revoke 缺幂等键应拒绝")
	}
	if err := v.Revoke(ctx, "vault://nope", "x"); err == nil {
		t.Fatal("吊销不存在 ref 应报错")
	}
	// 幂等：重复 Rotate 同键返回同版本。
	nv, _ := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateImmediate, IdempotencyKey: "r2"})
	again, _ := v.Rotate(ctx, vault.RotateRequest{Ref: "vault://db/main",
		Strategy: vault.RotateImmediate, IdempotencyKey: "r2"})
	if nv != again {
		t.Fatal("幂等键未生效")
	}
}

func TestEnvelopeHandleSerialization(t *testing.T) {
	h := vault.NewHandle("vault://db/main", []byte("top-secret"), "v1", time.Now().UTC())
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "top-secret") {
		t.Fatalf("明文泄漏到序列化结果：%s", b)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if m["secret"] != "[protected]" {
		t.Fatalf("序列化应标记 secret 为受保护：%#v", m)
	}
	if h.Ref() != "vault://db/main" || !strings.Contains(h.String(), "vault.Handle") {
		t.Fatalf("句柄元信息异常：%s", h.String())
	}
}

func TestEnvelopeHealthAndHelpers(t *testing.T) {
	v, _ := New(masterKey())
	if rep := v.Health(); rep.Component != "C20" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	v.BackendFailure = true
	if rep := v.Health(); rep.Status != "down" || !strings.Contains(rep.Reason, "阻断") {
		t.Fatalf("后端不可用应为 down：%#v", rep)
	}
	v.BackendFailure = false
	// AES-GCM 封解封往返。
	ct, nonce, err := seal(masterKey(), []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := open(masterKey(), ct, nonce)
	if err != nil || string(out) != "payload" {
		t.Fatalf("解封失败：%q err=%v", out, err)
	}
	if _, err := open(masterKey()[:8], ct, nonce); err == nil {
		t.Fatal("错误密钥应解封失败")
	}
	// 环境变量主密钥。
	os.Setenv("AEI_MASTER_KEY", hex.EncodeToString(masterKey()))
	t.Cleanup(func() { os.Unsetenv("AEI_MASTER_KEY") })
	if _, err := NewFromEnv(); err != nil {
		t.Fatalf("从环境变量构造失败：%v", err)
	}
	os.Setenv("AEI_MASTER_KEY", "zz")
	if _, err := NewFromEnv(); err == nil {
		t.Fatal("非法 hex 应报错")
	}
	os.Unsetenv("AEI_MASTER_KEY")
	if _, err := NewFromEnv(); err == nil {
		t.Fatal("未设置环境变量应报错")
	}
	// 路径脱敏：指标维度不得出现明文路径。
	if hp := HashRef("vault://db/main"); len(hp) != 16 || strings.Contains(hp, "db") {
		t.Fatalf("HashRef 异常：%s", hp)
	}
	if pathOnly("vault://a/b") != "a/b" {
		t.Fatal("pathOnly 异常")
	}
	if itoa(0) != "0" || itoa(5) != "5" {
		t.Fatal("itoa 异常")
	}
}
