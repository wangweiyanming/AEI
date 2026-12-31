package local

// API 密钥持久化端口的单元判据。
//
// 三条纪律各自要有用例钉住：
//   - 写穿「先库后内存」：库写失败时返回错误、内存不动——
//     绝不允许「内存说签发了、库里没有」；
//   - 吊销写失败时回滚内存位：「内存说吊了、库说没吊」的分叉
//     比这次调用失败本身危险（重启即复活）；
//   - 加载侧单条坏行（散列非 hex）跳过而不是拖垮整机。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// fakeKeyStore 测试替身：内存表 + 可注入的失败开关。
type fakeKeyStore struct {
	rows   map[string]StoredAPIKey
	failOn bool
}

func newFakeKeyStore() *fakeKeyStore { return &fakeKeyStore{rows: map[string]StoredAPIKey{}} }

func (f *fakeKeyStore) LoadAPIKeys(ctx context.Context) ([]StoredAPIKey, error) {
	if f.failOn {
		return nil, errors.New("库不可用")
	}
	out := make([]StoredAPIKey, 0, len(f.rows))
	for _, k := range f.rows {
		out = append(out, k)
	}
	return out, nil
}

func (f *fakeKeyStore) PutAPIKey(ctx context.Context, key StoredAPIKey) error {
	if f.failOn {
		return errors.New("库不可用")
	}
	f.rows[key.KeyID] = key
	return nil
}

// TestIssueAPIKeyStoreFailureLeavesMemoryUntouched 库写失败：签发报错且内存不进
// 这把密钥——「打印了成功、重启即失」的状态比报错难查得多。
func TestIssueAPIKeyStoreFailureLeavesMemoryUntouched(t *testing.T) {
	ctx := context.Background()
	s := New(WithAPIKeyStore(newFakeKeyStore()))
	if err := s.CreateAccount(ctx, "u1", "pwd-u1", "default", nil); err != nil {
		t.Fatalf("建账号：%v", err)
	}
	s.keyStore.(*fakeKeyStore).failOn = true
	if _, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{
		Subject: "u1", Scopes: []iam.Scope{iam.ScopeRead},
	}); err == nil {
		t.Fatal("库写失败时签发不该成功")
	}
	if keys := s.ListAPIKeys(); len(keys) != 0 {
		t.Fatalf("库写失败后内存不该留有密钥，实得 %d 把", len(keys))
	}
}

// TestRevokeStoreFailureRollsBack 吊销写失败：内存位回滚，密钥保持可用。
func TestRevokeStoreFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	st := newFakeKeyStore()
	s := New(WithAPIKeyStore(st))
	if err := s.CreateAccount(ctx, "u1", "pwd-u1", "default", nil); err != nil {
		t.Fatalf("建账号：%v", err)
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Subject: "u1", Scopes: []iam.Scope{iam.ScopeRead}})
	if err != nil {
		t.Fatalf("签发：%v", err)
	}
	st.failOn = true
	if err := s.Revoke(ctx, key.KeyID); err == nil {
		t.Fatal("库写失败时吊销不该成功")
	}
	// 密钥仍可用：内存位已回滚
	if _, err := s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": key.Secret},
	}); err != nil {
		t.Fatalf("吊销失败后密钥应保持可用（内存位回滚），实得 %v", err)
	}
}

// TestLoadPersistedAPIKeys 加载侧：好行照载、坏行跳过、吊销位如实。
func TestLoadPersistedAPIKeys(t *testing.T) {
	ctx := context.Background()
	st := newFakeKeyStore()
	// 一把好密钥：secret = "aei_sk_good"，sha256 摘要的 hex
	sum := sha256Hex("aei_sk_good")
	st.rows["k-good"] = StoredAPIKey{
		KeyID: "k-good", Subject: "u1", TenantID: "default",
		SecretHash: sum, Scopes: []iam.Scope{iam.ScopeRead},
		ExpiresAt: time.Now().Add(24 * time.Hour), Revoked: false,
	}
	// 一把已吊销的：Revoked 位如实加载
	st.rows["k-revoked"] = StoredAPIKey{
		KeyID: "k-revoked", Subject: "u1", TenantID: "default",
		SecretHash: sha256Hex("aei_sk_dead"), Scopes: []iam.Scope{iam.ScopeRead},
		ExpiresAt: time.Now().Add(24 * time.Hour), Revoked: true,
	}
	// 一把坏行：散列不是 hex——跳过而不是拖垮整机
	st.rows["k-bad"] = StoredAPIKey{
		KeyID: "k-bad", Subject: "u1", TenantID: "default",
		SecretHash: "不是hex", Scopes: []iam.Scope{iam.ScopeRead},
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	s := New(WithAPIKeyStore(st))
	if err := s.LoadPersisted(ctx); err != nil {
		t.Fatalf("加载：%v", err)
	}
	keys := s.ListAPIKeys()
	if len(keys) != 2 {
		t.Fatalf("应载入 2 把（坏行跳过），实得 %d", len(keys))
	}
	// 好密钥能换会话
	if _, err := s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": "aei_sk_good"},
	}); err != nil {
		t.Fatalf("加载的好密钥应能认证：%v", err)
	}
	// 已吊销的不能
	if _, err := s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": "aei_sk_dead"},
	}); err == nil {
		t.Fatal("已吊销密钥不该换到会话（吊销位加载不实等于没加载）")
	}
}

// TestIssueWithoutStoreStillWorks 未注入端口（演练态）行为与从前完全一致。
func TestIssueWithoutStoreStillWorks(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "u1", "pwd-u1", "default", nil); err != nil {
		t.Fatalf("建账号：%v", err)
	}
	key, err := s.IssueAPIKey(ctx, iam.APIKeyRequest{Subject: "u1", Scopes: []iam.Scope{iam.ScopeRead}})
	if err != nil {
		t.Fatalf("演练态签发应成功：%v", err)
	}
	if _, err := s.Authenticate(ctx, iam.Credential{
		Type: iam.CredAPIKey, Payload: map[string]string{"api_key": key.Secret},
	}); err != nil {
		t.Fatalf("演练态密钥应可用：%v", err)
	}
}

// sha256Hex 摘要的十六进制串（与生产写穿同一编码）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
