package boot

// 授权请求台账跨连接 / C27 判据。
//
// 缺陷形状：state 只存在进程内时，authorize 在节点 A、callback 在节点 B
// 的多节点部署（以及最简单的「serve 重启」）必然登录失败。0026 把
// consumed 单列，就是为了把「一次性」交给 SQL 条件更新的 Affected。
//
// 反证锚点：
//   - 拆掉 markConsumed 的 Where consumed=0 ⇒ 交错判据红在两个都成功
//   - 拆掉 affected==0 分支 ⇒ 交错判据红在两个都成功
//   - 拆掉 wireAuthCodeStore 的落库分支（改回内存）⇒ 跨连接判据红
//   - 摘掉 purgeTenantAuthCodeRequests ⇒ C27 判据红在行残留
//   - 摘掉 agents 分支累加 ⇒ 真实硬删判据红在残留 / 计数

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// ---------- 夹具 ----------

func authCodeDB(t *testing.T) (dir, dbPath string) {
	t.Helper()
	dir = t.TempDir()
	dbPath = filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath) // 全量迁移（含 0026 单表）
	return dir, dbPath
}

// authCodeStoreAt 开**独立连接**构造台账，模拟另一个进程／节点。
func authCodeStoreAt(t *testing.T, dbPath string) authCodeStore {
	t.Helper()
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开测试连接：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return authCodeStore{ledger: opsLedger{db: st, migration: authCodeMigration}}
}

func authCodeSeed(t *testing.T, dbPath, state, tenantID string, expiresAt int64) {
	t.Helper()
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开库铺数据：%v", err)
	}
	defer st.Close()
	// 列名按 0026 脚本真列，不猜（教训 14）。
	_, err = st.DB().Exec(
		"INSERT INTO oidc_auth_requests (state, tenant_id, verifier, nonce, redirect_uri, expires_at, consumed) VALUES (?,?,?,?,?,?,0)",
		state, tenantID, "v-"+state, "n-"+state, "https://aei.example/oauth2/callback", expiresAt)
	if err != nil {
		t.Fatalf("铺授权请求：%v", err)
	}
}

func authCodeCount(t *testing.T, dbPath, tenantID string) int {
	t.Helper()
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开库核数：%v", err)
	}
	defer st.Close()
	var n int
	if err := st.DB().QueryRow(
		"SELECT COUNT(*) FROM oidc_auth_requests WHERE tenant_id = ?", tenantID).Scan(&n); err != nil {
		t.Fatalf("查授权请求：%v", err)
	}
	return n
}

// ---------- 判据 ----------

// TestAuthCodeStoreStateSurvivesAcrossConnections 写读两侧在两个独立
// 连接上见过面，且 state 一次性。
func TestAuthCodeStoreStateSurvivesAcrossConnections(t *testing.T) {
	_, dbPath := authCodeDB(t)
	a := authCodeStoreAt(t, dbPath)
	b := authCodeStoreAt(t, dbPath)
	ctx := context.Background()
	req := oidc.AuthRequest{
		State: "s-cross", Verifier: "v-cross", Nonce: "n-cross",
		RedirectURI: "https://aei.example/oauth2/callback",
		ExpiresAt:   time.Now().Add(time.Minute).Unix(),
	}
	if err := a.Put(ctx, req); err != nil {
		t.Fatalf("落授权请求：%v", err)
	}
	got, ok, err := b.Consume(ctx, "s-cross", time.Now().Unix())
	if err != nil {
		t.Fatalf("另一连接消费：%v", err)
	}
	if !ok {
		t.Fatal("另一连接必须能消费到这枚 state（跨进程前提）")
	}
	if got.Verifier != "v-cross" || got.Nonce != "n-cross" || got.RedirectURI != req.RedirectURI {
		t.Errorf("读回的授权请求必须完整：%+v", got)
	}
	// 重放：换回原连接也拿不到，且不得再触发一次 token 交换。
	if _, ok, err := a.Consume(ctx, "s-cross", time.Now().Unix()); err != nil || ok {
		t.Errorf("已消费 state 重放必须被拒，实得 ok=%v err=%v", ok, err)
	}
}

// TestAuthCodeStoreSingleUseUnderInterleaving 确定性交错（教训 13/25）：
// 两个独立连接都先读到同一份未消费旧值，SQL 条件更新的 Affected 必须
// 只放行一个。真并发碰不出确定结果，所以钩子挂在读之后、更新之前。
func TestAuthCodeStoreSingleUseUnderInterleaving(t *testing.T) {
	_, dbPath := authCodeDB(t)
	a := authCodeStoreAt(t, dbPath)
	b := authCodeStoreAt(t, dbPath)
	ctx := context.Background()
	if err := a.Put(ctx, oidc.AuthRequest{
		State: "s-race", Verifier: "v-race", Nonce: "n-race",
		RedirectURI: "https://aei.example/oauth2/callback",
		ExpiresAt:   time.Now().Add(time.Minute).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	authCodeConsumeHook = func() {
		arrived <- struct{}{}
		<-release
	}
	t.Cleanup(func() { authCodeConsumeHook = nil })

	var wg sync.WaitGroup
	results := make([]bool, 2)
	stores := []authCodeStore{a, b}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, _ := stores[i].Consume(ctx, "s-race", time.Now().Unix())
			results[i] = ok
		}(i)
	}
	for i := 0; i < 2; i++ {
		<-arrived
	}
	close(release)
	wg.Wait()
	wins := 0
	for _, ok := range results {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("同一 state 只允许一个连接消费成功，实得 %d 个（%v）——条件更新的 Affected 分支没挡住第二个", wins, results)
	}
}

// TestAuthCodeStoreExpiredStateRejected 过期由消费侧判，不靠后台清扫。
func TestAuthCodeStoreExpiredStateRejected(t *testing.T) {
	_, dbPath := authCodeDB(t)
	a := authCodeStoreAt(t, dbPath)
	ctx := context.Background()
	now := time.Now().Unix()
	_ = a.Put(ctx, oidc.AuthRequest{State: "s-old", ExpiresAt: now - 1})
	_ = a.Put(ctx, oidc.AuthRequest{State: "s-fresh", ExpiresAt: now + 60})
	if _, ok, _ := a.Consume(ctx, "s-old", now); ok {
		t.Error("过期 state 必须消费失败")
	}
	if _, ok, _ := a.Consume(ctx, "s-fresh", now); !ok {
		t.Error("未过期 state 应可消费")
	}
}

// TestAuthCodeC64PurgeDeletesOnlyTenantRows 一个事务按 tenant_id 真删，
// 平台租户行（登录前状态）不在业务租户删除范围内。
func TestAuthCodeC64PurgeDeletesOnlyTenantRows(t *testing.T) {
	_, dbPath := authCodeDB(t)
	now := time.Now().Unix()
	authCodeSeed(t, dbPath, "s-biz", "t-biz", now+60)
	authCodeSeed(t, dbPath, "s-platform", PlatformTenant, now+60)
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开库：%v", err)
	}
	defer st.Close()
	sys := &System{RDBMS: st}
	n, err := sys.purgeTenantAuthCodeRequests(context.Background(), "t-biz")
	if err != nil {
		t.Fatalf("C27 清理：%v", err)
	}
	if n != 1 {
		t.Errorf("应只删业务租户那一行，实得 Affected=%d", n)
	}
	if got := authCodeCount(t, dbPath, "t-biz"); got != 0 {
		t.Errorf("业务租户行硬删后仍有残留：%d", got)
	}
	if got := authCodeCount(t, dbPath, PlatformTenant); got != 1 {
		t.Errorf("平台租户行不得被业务租户硬删带走：%d", got)
	}
}

// TestAuthCodePurgeHookAgentsBranch 走**真实 C27 硬删路径**验证 agents
// 分支真的累加了 0026 真删（不是只有清理函数存在）。
func TestAuthCodePurgeHookAgentsBranch(t *testing.T) {
	dir, dbPath := authCodeDB(t)
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配：%v", err)
	}
	defer sys.Close()
	ctx := context.Background()
	tv, err := sys.Tenant.CreateTenant(ctx, tenantcontract.Tenant{Name: "待删授权请求租户"}, "platform_admin")
	if err != nil {
		t.Fatalf("建租户：%v", err)
	}
	tid := tv.ID
	authCodeSeed(t, dbPath, "s-hook", tid, time.Now().Add(time.Minute).Unix())
	authCodeSeed(t, dbPath, "s-keep", PlatformTenant, time.Now().Add(time.Minute).Unix())
	res, err := sys.Tenant.DeleteTenant(ctx, tid,
		tenantcontract.DeleteRequest{Mode: tenantcontract.DeleteHard}, "platform_admin")
	if err != nil {
		t.Fatalf("硬删：%v", err)
	}
	if res.DeletedCounts["agents"] < 1 {
		t.Fatalf("agents 分支必须累加 0026 真删数：%v", res.DeletedCounts)
	}
	if got := authCodeCount(t, dbPath, tid); got != 0 {
		t.Fatalf("0026 授权请求行硬删后仍有残留：%d", got)
	}
	if got := authCodeCount(t, dbPath, PlatformTenant); got != 1 {
		t.Fatalf("平台租户行不得被业务租户硬删带走：%d", got)
	}
}
