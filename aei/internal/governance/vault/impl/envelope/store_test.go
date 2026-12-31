package envelope

// C20 凭据台账持久化端口判据。
//
// 缺陷形状：凭据与幂等台账只存进程内——serve 重启后 Store 过的凭据
// 全部消失。注入 Store 端口后写路径**先库后内存**（库写不进去即失败，
// 凭据写入是管理动作不套 WAL 降级），启动 Load 重建。
//
// 与 boot 层 vaultstore_test.go 的分工：本文件钉**内存层语义**（写路径
// 经端口、失败不提交内存、回滚完整性）；跨进程两半（密文 + 主密钥）
// 由 boot 层钉。判据全部先红后绿：拆 WithStore 注入、拆回滚语句、
// 拆 Load 重建，对应用例必须红。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"

	vault "github.com/aei/aei/internal/governance/vault/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// recStore 记录并按方法名定点失败的持久化替身。
//
// 凭据行与幂等台账分开记录——Store 的落库序（凭据行先落、幂等台账
// 后落）在「只落了一半」时是否还站得住，要分别观察。
type recStore struct {
	mu    sync.Mutex
	fails map[string]bool
	creds map[string]vault.StoredCredential
	order []string
	idem  map[string]vault.IdempotencyEntry
}

func newRecStore() *recStore {
	return &recStore{
		fails: map[string]bool{},
		creds: map[string]vault.StoredCredential{},
		idem:  map[string]vault.IdempotencyEntry{},
	}
}

func (r *recStore) fail(method string) { r.fails[method] = true }
func (r *recStore) unfailAll()         { r.fails = map[string]bool{} }
func (r *recStore) UpsertCredential(_ context.Context, c vault.StoredCredential) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails["UpsertCredential"] {
		return aerrors.New(vault.ErrBackendUnavailable.Code, "凭据台账写入失败（替身）")
	}
	r.creds[c.Ref] = c
	found := false
	for _, ref := range r.order {
		if ref == c.Ref {
			found = true
		}
	}
	if !found {
		r.order = append(r.order, c.Ref)
	}
	return nil
}

func (r *recStore) SaveIdempotency(_ context.Context, key string, e vault.IdempotencyEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails["SaveIdempotency"] {
		return aerrors.New(vault.ErrBackendUnavailable.Code, "幂等台账写入失败（替身）")
	}
	r.idem[key] = e
	return nil
}

func (r *recStore) LoadCredentials(context.Context) ([]vault.StoredCredential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]vault.StoredCredential, 0, len(r.order))
	for _, ref := range r.order {
		out = append(out, r.creds[ref])
	}
	return out, nil
}

func (r *recStore) LoadIdempotency(context.Context) (map[string]vault.IdempotencyEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]vault.IdempotencyEntry, len(r.idem))
	for k, e := range r.idem {
		out[k] = e
	}
	return out, nil
}

// storeVault 带持久化替身与全放行授权的 Vault（本文件专用装配）。
func storeVault(t *testing.T, rs *recStore) *Vault {
	t.Helper()
	v, err := New(masterKey(), WithAuthorizer(allowAuthz{}), WithStore(rs))
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("db/", "C19")
	return v
}

func resolvePlain(t *testing.T, v *Vault, ref string) (string, string) {
	t.Helper()
	h, err := v.Resolve(context.Background(), vault.ResolveRequest{
		Ref: ref, Caller: "C19", Subject: "C19", TenantID: "platform"})
	if err != nil {
		t.Fatalf("解析 %s 失败：%v", ref, err)
	}
	return string(h.Reveal()), h.Version
}

// TestStoreWritesThroughPort 判据①：写路径经端口整条落库——凭据行
// 与幂等台账都要有，且台账里只有密文（明文永不落库）。
//
// 反证锚点：把 Store 的 store 分支删掉，本用例红在替身没收到行。
func TestStoreWritesThroughPort(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v := storeVault(t, rs)

	ver, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s3cr3t-value"),
		Metadata: map[string]string{"kind": "llm"}, IdempotencyKey: "k-1"})
	if err != nil {
		t.Fatalf("Store 失败：%v", err)
	}
	rs.mu.Lock()
	c, okC := rs.creds["vault://db/main"]
	e, okI := rs.idem["k-1"]
	rs.mu.Unlock()
	if !okC {
		t.Fatal("凭据行必须经端口落库（先库后内存）")
	}
	if !okI {
		t.Fatal("幂等台账必须经端口落库")
	}
	// 台账里只有密文与封装件：明文值一个字节都不许出现。
	if bytes.Contains(c.Ciphertext, []byte("s3cr3t-value")) ||
		bytes.Contains(c.WrappedDK, []byte("s3cr3t-value")) {
		t.Fatal("明文值不得出现在任何持久化形态里")
	}
	if len(c.Ciphertext) == 0 || len(c.WrappedDK) == 0 {
		t.Fatal("密文与封装件必须非空")
	}
	if c.Version != ver {
		t.Fatalf("落库版本必须与返回版本一致：%s vs %s", c.Version, ver)
	}
	if e.Version != ver || e.Ref != "vault://db/main" {
		t.Fatalf("幂等台账必须绑「写到哪、写了什么」：%+v", e)
	}
	wantSum := sum256([]byte("s3cr3t-value"))
	if e.Sum != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("幂等 Sum 应为明文 SHA-256 指纹，实得 %s", e.Sum)
	}
}

// TestStoreDBFailureNotCommitted 判据②：库写不进去即失败——内存不
// 提交（后续 Rotate 该 ref 必须报不存在，证明没进 items）。
//
// 反证锚点：把「先库后内存」改成「先内存后库」（或吞掉库错误），
// 本用例红在 Rotate 竟然找得到 ref。
func TestStoreDBFailureNotCommitted(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	rs.fail("UpsertCredential")
	v := storeVault(t, rs)

	_, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"})
	if err == nil {
		t.Fatal("库失败时 Store 必须失败（不静默成功）")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrBackendUnavailable.Code {
		t.Fatalf("错误码应为 VLT-503-004，实际 %v", err)
	}
	// 内存没提交：同 ref 的后续管理操作必须如实报不存在。
	if err := v.Revoke(ctx, "vault://db/main", "k-r"); err == nil {
		t.Fatal("库失败的 Store 不得提交内存（Revoke 竟然找得到 ref）")
	}
}

// TestStoreIdemFailureLeavesOrphanCredential 判据③：幂等台账后落——
// 台账写失败时凭据行已在库（孤儿凭据，设计内的安全半态），但内存
// 仍不提交。反序（先幂等后凭据）会让重放命中一个不存在的版本。
//
// 反证锚点：把 UpsertCredential 与 SaveIdempotency 两个调换顺序且
// 只回滚后者，本用例红在替身状态与「安全半态」不符。
func TestStoreIdemFailureLeavesOrphanCredential(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	rs.fail("SaveIdempotency")
	v := storeVault(t, rs)

	_, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"})
	if err == nil {
		t.Fatal("幂等台账写失败时 Store 必须失败")
	}
	rs.mu.Lock()
	_, orphan := rs.creds["vault://db/main"]
	rs.mu.Unlock()
	if !orphan {
		t.Fatal("凭据行应先落（孤儿凭据是安全半态：同键重发覆盖同 ref）")
	}
	// 但内存没提交：管理面看不到这条。
	if _, err := v.Rotate(ctx, vault.RotateRequest{
		Ref: "vault://db/main", Strategy: vault.RotateImmediate,
		IdempotencyKey: "k-r"}); err == nil {
		t.Fatal("幂等半态失败时内存不得提交（Rotate 竟然找得到 ref）")
	}
}

// TestRotateRollsBackOnDBFailure 判据④：轮换落库失败必须整体回滚——
// 版本回到原值（Resolve 的 Version 必须还是旧的），台账替身里的行
// 也不得被半截轮换污染。
//
// 反证锚点：删掉 Rotate 的 `*old = orig` 回滚，本用例红在 Resolve
// 的 Version 变成了新版本。
func TestRotateRollsBackOnDBFailure(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v := storeVault(t, rs)
	ver1, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, gotVer := resolvePlain(t, v, "vault://db/main")
	if gotVer != ver1 {
		t.Fatalf("基线版本不符：%s vs %s", gotVer, ver1)
	}

	rs.fail("UpsertCredential")
	if _, err := v.Rotate(ctx, vault.RotateRequest{
		Ref: "vault://db/main", Strategy: vault.RotateGraceful,
		GracePeriod: 100000000, IdempotencyKey: "k-rot"}); err == nil {
		t.Fatal("库失败时 Rotate 必须失败")
	}
	// 回滚完整性：内存版本必须还是原值。
	plain, gotVer := resolvePlain(t, v, "vault://db/main")
	if plain != "s1" {
		t.Fatalf("回滚后明文必须不变，实得 %q", plain)
	}
	if gotVer != ver1 {
		t.Fatalf("回滚后版本必须是原值 %s，实得 %s（回滚缺失）", ver1, gotVer)
	}
	// 台账替身也没被半截轮换污染：行版本仍是原值。
	rs.mu.Lock()
	rowVer := rs.creds["vault://db/main"].Version
	rs.mu.Unlock()
	if rowVer != ver1 {
		t.Fatalf("替身里的行必须未被半截轮换污染，行版本 %s", rowVer)
	}
	// 库恢复后重试（同键同内容）：必须照常轮换成功——失败不该留下
	// 「卡死」的幂等半态。
	rs.unfailAll()
	ver2, err := v.Rotate(ctx, vault.RotateRequest{
		Ref: "vault://db/main", Strategy: vault.RotateGraceful,
		GracePeriod: 100000000, IdempotencyKey: "k-rot"})
	if err != nil {
		t.Fatalf("库恢复后重试 Rotate 必须成功：%v", err)
	}
	if _, gotVer := resolvePlain(t, v, "vault://db/main"); gotVer != ver2 {
		t.Fatalf("重试轮换后版本必须是新值 %s，实得 %s", ver2, gotVer)
	}
}

// TestRevokeRollsBackOnDBFailure 判据⑤：吊销落库失败必须回滚——
// 内存不得留在 revoked（凭据还能解析），否则这次失败被静默吞掉。
//
// 反证锚点：删掉 Revoke 的 `it.revoked = false`，本用例红在 Resolve
// 在失败后竟然解析不出来。
func TestRevokeRollsBackOnDBFailure(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v := storeVault(t, rs)
	if _, err := v.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"}); err != nil {
		t.Fatal(err)
	}

	rs.fail("UpsertCredential")
	if err := v.Revoke(ctx, "vault://db/main", "k-r"); err == nil {
		t.Fatal("库失败时 Revoke 必须失败")
	}
	// 回滚：吊销没生效，凭据照常可解析。
	if plain, _ := resolvePlain(t, v, "vault://db/main"); plain != "s1" {
		t.Fatalf("回滚后凭据必须照常可解析，实得 %q", plain)
	}
	// 库恢复后重试：必须真吊销（Resolve 报不存在）。
	rs.unfailAll()
	if err := v.Revoke(ctx, "vault://db/main", "k-r"); err != nil {
		t.Fatalf("库恢复后重试 Revoke 必须成功：%v", err)
	}
	_, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://db/main", Caller: "C19", Subject: "C19", TenantID: "platform"})
	if err == nil {
		t.Fatal("吊销后 Resolve 必须报不存在")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrNotFound.Code {
		t.Fatalf("错误码应为 VLT-404-003，实际 %v", err)
	}
}

// TestLoadRebuildsFromStore 判据⑥：Load 从台账重建凭据与幂等台账
// ——冷内存实例重放同键同内容必须命中首次版本，换内容必须报幂等冲突。
//
// 反证锚点：删掉 Load 或其中的幂等重建，本用例红在冷实例把重放当
// 新写入 / 判不出换内容。
func TestLoadRebuildsFromStore(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v1 := storeVault(t, rs)
	ver1, err := v1.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"})
	if err != nil {
		t.Fatal(err)
	}

	// 冷内存实例二：同主密钥（信封解封的前提）+ 同台账替身。
	v2, err := New(masterKey(), WithAuthorizer(allowAuthz{}), WithStore(rs))
	if err != nil {
		t.Fatal(err)
	}
	v2.Grant("db/", "C19")
	if err := v2.Load(ctx); err != nil {
		t.Fatalf("Load 重建失败：%v", err)
	}
	// 凭据回来了：解析出原文与首版版本。
	if plain, gotVer := resolvePlain(t, v2, "vault://db/main"); plain != "s1" || gotVer != ver1 {
		t.Fatalf("重建后应解析出原文与首版版本，实得 %q / %s", plain, gotVer)
	}
	// 幂等台账回来了：同键同内容命中首次版本。
	got, err := v2.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("s1"), IdempotencyKey: "k-1"})
	if err != nil {
		t.Fatalf("同键重放应命中幂等：%v", err)
	}
	if got != ver1 {
		t.Fatalf("重放必须返回首次版本 %s，实得 %s", ver1, got)
	}
	// 同键换内容：幂等冲突。
	if _, err := v2.Store(ctx, vault.StoreRequest{
		Ref: "vault://db/main", Value: []byte("other"), IdempotencyKey: "k-1"}); err == nil {
		t.Fatal("同键换内容必须报幂等冲突")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != vault.ErrIdemConflict.Code {
		t.Fatalf("错误码应为 VLT-409-006，实际 %v", err)
	}
}

// TestHealthReportsPersisted 判据⑦：健康面必须说出持久化状态
// （memory-only 是「配了没生效」的形状）。
//
// 反证锚点：删掉 Health 的 persisted 分支，本用例红。
func TestHealthReportsPersisted(t *testing.T) {
	v0, _ := New(masterKey(), WithAuthorizer(allowAuthz{}))
	if backendDetail(v0) == "" || !hasCheckNamed(v0, "backend") {
		t.Fatalf("未注入 store 的健康面形状异常：%+v", v0.Health().Checks)
	}
	if d := backendDetail(v0); bytes.Contains([]byte(d), []byte(",persisted")) {
		t.Fatalf("未注入 store 不应标 ,persisted，实得 %q", d)
	}
	v1 := storeVault(t, newRecStore())
	if d := backendDetail(v1); d == "" || d[len(d)-len(",persisted"):] != ",persisted" {
		t.Fatalf("注入 store 后 backend 行必须标 ,persisted，实得 %q", d)
	}
}

// ---------- 本文件辅助 ----------

func sum256(b []byte) (out [32]byte) { return sha256.Sum256(b) }

func backendDetail(v *Vault) string {
	for _, c := range v.Health().Checks {
		if c.Name == "backend" {
			return c.Detail
		}
	}
	return ""
}

func hasCheckNamed(v *Vault, name string) bool {
	for _, c := range v.Health().Checks {
		if c.Name == name {
			return true
		}
	}
	return false
}
