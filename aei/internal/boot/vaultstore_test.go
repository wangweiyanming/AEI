package boot

// C20 凭据台账跨装配实例持久化的端到端判据。
//
// 缺陷形状：凭据与幂等台账只存进程内 + 主密钥每次启动随机生成——
// serve 重启后 Store 过的凭据整路消失（记录没了），就算记录在库也
// 全解不开（密钥换了）。可解封性 = 密文 + 主密钥两半：密文在
// credential_registry（0009），主密钥在 dataDir/master.key——两半
// 必须一起在，缺一半本文件都能抓出来。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedVaultDB 建一个已迁移到 0009 的库文件（对应 aei init）。
func openMigratedVaultDB(t *testing.T, dbPath string) {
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

// vaultHealthDetail 取 C20 健康面 backend 行的明细。
func vaultHealthDetail(sys *System) string {
	for _, c := range sys.Vault.Health().Checks {
		if c.Name == "backend" {
			return c.Detail
		}
	}
	return ""
}

// resolveViaC1 以运行时组件主体（装配期已授 credential_runtime）解析
// 部署资产凭据——与 vault_credential_test.go 同一放行口径。
func resolveViaC1(t *testing.T, sys *System, ref string) (string, string) {
	t.Helper()
	h, err := sys.Vault.Resolve(context.Background(), vaultcontract.ResolveRequest{
		Ref: ref, Caller: mgw.Component, Subject: mgw.Component, TenantID: "platform"})
	if err != nil {
		t.Fatalf("实例解析 %s 失败：%v", ref, err)
	}
	return string(h.Reveal()), h.Version
}

// TestVaultCredentialsSurviveAcrossInstances 写侧（实例一）Store +
// Rotate(graceful) + Revoke，读侧（实例二，冷内存 + 从 master.key 复钥）
// 必须全部成立：明文可解封、版本是轮换后的、吊销态复活被拒、注入
// 样串原样往返、幂等台账活着。
func TestVaultCredentialsSurviveAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	if d := vaultHealthDetail(sys1); !strings.Contains(d, ",persisted") {
		t.Fatalf("C20 backend 健康行应标 ,persisted，实际 %q", d)
	}
	sys1.Vault.Grant("llm/", mgw.Component)

	// 三条凭据：常规 / 待吊销 / 注入样串。
	ver1, err := sys1.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/main", Value: []byte("sk-live"), IdempotencyKey: "idem-main"})
	if err != nil {
		t.Fatalf("Store 失败：%v", err)
	}
	inj := "v'; DROP TABLE credential_registry; --"
	if _, err := sys1.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/inj", Value: []byte(inj), IdempotencyKey: "idem-inj"}); err != nil {
		t.Fatalf("Store（注入样串）失败：%v", err)
	}
	if _, err := sys1.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/gone", Value: []byte("sk-gone"), IdempotencyKey: "idem-gone"}); err != nil {
		t.Fatalf("Store（待吊销）失败：%v", err)
	}
	// 轮换（graceful）：写侧生效后的版本必须跨进程可见。
	ver2, err := sys1.Vault.Rotate(ctx, vaultcontract.RotateRequest{
		Ref: "vault://llm/main", Strategy: vaultcontract.RotateGraceful,
		GracePeriod: 100000000, IdempotencyKey: "idem-rot"})
	if err != nil {
		t.Fatalf("Rotate 失败：%v", err)
	}
	if err := sys1.Vault.Revoke(ctx, "vault://llm/gone", "idem-rev"); err != nil {
		t.Fatalf("Revoke 失败：%v", err)
	}
	// 两半的密钥一半必须落盘。
	if _, err := os.Stat(filepath.Join(dir, "master.key")); err != nil {
		t.Fatalf("主密钥文件必须落盘：%v", err)
	}

	// 实例二：冷内存 + 从 master.key 复钥 + 从 0009 台账重建。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	sys2.Vault.Grant("llm/", mgw.Component)

	// 密文 + 主密钥两半都在：跨实例解封必须真通。
	plain, gotVer := resolveViaC1(t, sys2, "vault://llm/main")
	if plain != "sk-live" {
		t.Fatalf("跨实例解封明文不符：%q", plain)
	}
	if gotVer != ver2 {
		t.Fatalf("跨实例版本必须是轮换后的 %s，实得 %s", ver2, gotVer)
	}
	if gotVer == ver1 {
		t.Fatal("轮换跨进程丢失（读到的还是首版版本）")
	}
	// 注入样串经库与信封加解密：原样往返。
	if plain, _ := resolveViaC1(t, sys2, "vault://llm/inj"); plain != inj {
		t.Fatalf("注入样串必须原样解封，实得 %q", plain)
	}
	// 吊销态活过进程：Resolve 必须报不存在（凭据复活更危险）。
	_, err = sys2.Vault.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref: "vault://llm/gone", Caller: mgw.Component, Subject: mgw.Component, TenantID: "platform"})
	if err == nil {
		t.Fatal("吊销后的凭据不得复活")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vaultcontract.ErrNotFound.Code {
		t.Fatalf("错误码应为 VLT-404-003，实际 %v", err)
	}
	// 幂等台账活过进程：同键同内容命中首版版本。
	got, err := sys2.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/main", Value: []byte("sk-live"), IdempotencyKey: "idem-main"})
	if err != nil {
		t.Fatalf("同键重放应命中幂等：%v", err)
	}
	if got != ver1 {
		t.Fatalf("重放必须返回首版版本 %s，实得 %s", ver1, got)
	}
	// 同键换内容：幂等冲突。
	_, err = sys2.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/main", Value: []byte("sk-other"), IdempotencyKey: "idem-main"})
	if err == nil {
		t.Fatal("同键换内容必须报幂等冲突")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vaultcontract.ErrIdemConflict.Code {
		t.Fatalf("错误码应为 VLT-409-006，实际 %v", err)
	}
	// 台账真相直查：明文永不落库——payload 里一个明文字节都不许有。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	rows, err := vaultPersistStore{db: raw}.LoadCredentials(ctx)
	if err != nil {
		t.Fatalf("直查凭据台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	sawInj, sawGone := false, false
	for _, c := range rows {
		body := string(c.Ciphertext) + string(c.WrappedDK)
		if strings.Contains(body, "sk-live") || strings.Contains(body, inj) {
			t.Fatal("明文值不得出现在任何持久化形态里")
		}
		if c.Ref == "vault://llm/inj" {
			sawInj = true
		}
		if c.Ref == "vault://llm/gone" && c.Revoked {
			sawGone = true
		}
	}
	if !sawInj {
		t.Fatal("注入样串凭据行必须在台账里")
	}
	if !sawGone {
		t.Fatal("吊销行的 Revoked 必须落库")
	}
}

// TestVaultLeaseSelfHealsAcrossInstances 判据：台账里躺着到期时刻已过去的凭据行 + 冷实例（重启）从
// 台账重建——解析必须靠**到期自动续租**自愈，而不是报
// VLT-404-003「租约已过期」把全模型链路断掉。
//
// 实测形状：全新部署 seed 后一切正常，15 分钟后请教报
// WBP-503-004 → MGW-401-001 → VLT-404-003；重启也不恢复（Load
// 重建的就是过期时刻，boot 重种又命中幂等键不重写）。
//
// 反证锚点：把 envelope.Resolve 的续租分支还原成「租约已过期」
// 拒绝分支，本用例红在冷实例解析报 VLT-404-003。
func TestVaultLeaseSelfHealsAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	sys1.Vault.Grant("llm/", mgw.Component)
	// 种入一条**窗口极短**的部署凭据：写出后立刻到期——等价于
	// 「15 分钟无解析然后重启」，不用真等 15 分钟。
	if _, err := sys1.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref: "vault://llm/expired", Value: []byte("sk-exp"),
		IdempotencyKey: "idem-exp", TTL: time.Nanosecond}); err != nil {
		t.Fatalf("Store 失败：%v", err)
	}
	// 记下种入时的台账行租期（已在过去）：续租后的行必须比它新。
	stored := directVaultRow(t, dbPath, "vault://llm/expired")
	if !stored.Before(time.Now()) {
		t.Fatalf("前置失败：种入行租期应已过期，实际 %v", stored)
	}

	// 实例二（重启）：冷内存 + 同一 master.key + 从 0009 台账重建——
	// 重建出来的正是那条到期时刻已过去的行。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	sys2.Vault.Grant("llm/", mgw.Component)

	// 重启后的第一次解析必须自愈（续租），而不是断链。
	plain, _ := resolveViaC1(t, sys2, "vault://llm/expired")
	if plain != "sk-exp" {
		t.Fatalf("重启后自愈解析明文不符：%q", plain)
	}
	// 自愈必须把台账行的租期重写（窗口只有 1ns，判「值推进过」而不是
	// 「在未来」——续租写的 now+1ns 在断言前就又过期了）。
	renewed := directVaultRow(t, dbPath, "vault://llm/expired")
	if !renewed.After(stored) {
		t.Fatalf("自愈必须重写台账行租期：续租前 %v，续租后 %v", stored, renewed)
	}
}

// directVaultRow 直查凭据台账行的租期时刻。
func directVaultRow(t *testing.T, dbPath, ref string) time.Time {
	t.Helper()
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	defer raw.Close() //nolint:errcheck // 只读连接
	rows, err := vaultPersistStore{db: raw}.LoadCredentials(context.Background())
	if err != nil {
		t.Fatalf("直查凭据台账失败：%v", err)
	}
	for _, c := range rows {
		if c.Ref == ref {
			return c.LeaseUntil
		}
	}
	t.Fatalf("台账行 %s 不存在", ref)
	return time.Time{}
}

// TestMasterKeyBadFileRefusesSilentRekey 判据：master.key 读得出但内容
// 坏时装配必须拒绝——静默换钥会让既有凭据全部解不开，这件事必须让
// 人看见。反证锚点：把 loadOrCreateMasterKey 的坏文件分支改成
// 重新生成，本用例红在装配居然成功。
func TestMasterKeyBadFileRefusesSilentRekey(t *testing.T) {
	// 手动临时目录：New 失败路径不回收已开的库句柄，Windows 上
	// t.TempDir 的 RemoveAll 会因文件锁把测试判红——那是装配失败
	// 清理的既有形状，不是本判据要看的东西，清理失败可忽略。
	dir, err := os.MkdirTemp("", "aei-badkey-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // 失败路径句柄未释放，Windows 下清理失败可忽略
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath)
	if err := os.WriteFile(filepath.Join(dir, "master.key"), []byte("not-hex!"), 0o600); err != nil {
		t.Fatal(err)
	}
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err == nil {
		if sys != nil {
			sys.Close()
		}
		t.Fatal("主密钥文件坏时装配必须拒绝（拒绝静默换钥）")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != vaultcontract.ErrBackendUnavailable.Code {
		t.Fatalf("错误码应为 VLT-503-004，实际 %v", err)
	}
}
