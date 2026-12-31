package envelope

// C20 租约自愈判据。
//
// 缺陷形状：幂等键绑内容 + 台账落库，两项正确修复联合
// 放大——重启后 Load 重建的是过期的 leaseUntil，boot 重新种入命中
// 幂等键又不重写，租约被钉死在首次种入时刻：15 分钟后全模型链路断
// 重启也不恢复。
//
// 修复口径：租约是**活跃度信号**，不是可用性开关——未吊销的凭据在
// Resolve 时到期自动续租（按 leaseTTL 重开窗口）并重写台账；吊销态
// 永不续租。判据全部先红后绿：把 Resolve 的续租分支还原成
// 「租约已过期」拒绝，以下用例必须红在 VLT-404-003。

import (
	"context"
	"sync"
	"testing"
	"time"

	vault "github.com/aei/aei/internal/governance/vault/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// leaseAuditSink 收集审计事件的替身 sink。
type leaseAuditSink struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (s *leaseAuditSink) record(_ context.Context, ev AuditEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
}

func (s *leaseAuditSink) has(action string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Action == action {
			return true
		}
	}
	return false
}

// leaseVault 带审计 sink 的装配（本文件专用）。
func leaseVault(t *testing.T, rs *recStore, sink *leaseAuditSink) *Vault {
	t.Helper()
	if rs == nil {
		rs = newRecStore()
	}
	opts := []Option{WithAuthorizer(allowAuthz{}), WithStore(rs), WithAuditor(sink.record)}
	v, err := New(masterKey(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("llm/", "C01")
	return v
}

// storeForLease 写入一条指定窗口的凭据。
func storeForLease(t *testing.T, v *Vault, ref string, ttl time.Duration) string {
	t.Helper()
	ver, err := v.Store(context.Background(), vault.StoreRequest{
		Ref: ref, Value: []byte("sk-test"), IdempotencyKey: "idem-" + ref, TTL: ttl})
	if err != nil {
		t.Fatalf("Store %s 失败：%v", ref, err)
	}
	return ver
}

// TestLeaseRenewsOnExpiry 判据①（修复本体）：租约过期的凭据 Resolve
// 自动续租并成功——旧口径在这里报「租约已过期」VLT-404-003。
//
// 反证锚点：把 Resolve 的续租分支还原成拒绝分支，本用例红。
func TestLeaseRenewsOnExpiry(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	reg := metrics.NewMem()
	sink := &leaseAuditSink{}
	v, err := New(masterKey(), WithRegistry(reg), WithAuthorizer(allowAuthz{}),
		WithStore(rs), WithAuditor(sink.record))
	if err != nil {
		t.Fatal(err)
	}
	v.Grant("llm/", "C01")
	storeForLease(t, v, "vault://llm/main", time.Minute)

	// 推到过去：等价于「15 分钟已过」。
	v.mu.Lock()
	v.items["vault://llm/main"].leaseUntil = time.Now().Add(-time.Second)
	v.mu.Unlock()

	h, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/main", Caller: "C01", Subject: "C01", TenantID: "platform"})
	if err != nil {
		t.Fatalf("过期租约应自动续租而非拒绝：%v", err)
	}
	if string(h.Reveal()) != "sk-test" {
		t.Fatalf("续租后明文不符：%q", string(h.Reveal()))
	}
	if !h.LeasedUntil.After(time.Now()) {
		t.Fatalf("续租后句柄租期必须在未来，实际 %v", h.LeasedUntil)
	}
	// 续租走审计与指标：renew 事件 + aei_vault_lease_renew_total ≥ 1。
	if !sink.has("renew") {
		t.Fatal("续租必须计入审计（action=renew）")
	}
	if got := reg.Counter(vault.MetricLeaseRenewTotal).Value(); got < 1 {
		t.Fatalf("aei_vault_lease_renew_total 应 ≥1，实际 %.0f", got)
	}
	// 窗口内第二次解析不再续租（活跃度信号，不是每次解析都写库）。
	h2, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/main", Caller: "C01", Subject: "C01", TenantID: "platform"})
	if err != nil {
		t.Fatalf("续租后的第二次解析失败：%v", err)
	}
	if h2.LeasedUntil != h.LeasedUntil {
		t.Fatalf("窗口内的解析不应再次续租：%v vs %v", h2.LeasedUntil, h.LeasedUntil)
	}
}

// TestLeaseRenewRewritesLedger 判据②：续租必须重写台账——不重写的话
// 重启后 Load 重建的还是过期时刻，自愈只活一个进程。
//
// 反证锚点：删掉 renewLease 的 UpsertCredential，本用例红在替身行
// 的 LeaseUntil 还在过去。
func TestLeaseRenewRewritesLedger(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v := leaseVault(t, rs, &leaseAuditSink{})
	storeForLease(t, v, "vault://llm/main", time.Minute)

	v.mu.Lock()
	past := time.Now().Add(-time.Hour)
	v.items["vault://llm/main"].leaseUntil = past
	v.mu.Unlock()

	if _, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/main", Caller: "C01", Subject: "C01", TenantID: "platform"}); err != nil {
		t.Fatalf("续租解析失败：%v", err)
	}
	rs.mu.Lock()
	row, ok := rs.creds["vault://llm/main"]
	rs.mu.Unlock()
	if !ok {
		t.Fatal("台账行必须存在")
	}
	if !row.LeaseUntil.After(time.Now()) {
		t.Fatalf("续租必须重写台账行，替身行租期还在过去：%v", row.LeaseUntil)
	}
}

// TestLeaseRenewUsesStoredTTL 判据③：续租按凭据自己的窗口重开——
// 自定义长租约（1 小时）不能在续租时被缩回默认 15 分钟；LeaseTTL
// 随台账落库、跨 Load 回读。
//
// 反证锚点：把 renewLease 的 ttl 选择改成固定 DefaultLease，或删掉
// StoredCredential.LeaseTTL 的落库/回读，本用例红。
func TestLeaseRenewUsesStoredTTL(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v := leaseVault(t, rs, &leaseAuditSink{})
	storeForLease(t, v, "vault://llm/long", time.Hour)

	// 落库行带窗口。
	rs.mu.Lock()
	rowTTL := rs.creds["vault://llm/long"].LeaseTTL
	rs.mu.Unlock()
	if rowTTL != time.Hour {
		t.Fatalf("台账行应记 LeaseTTL=1h，实际 %v", rowTTL)
	}

	v.mu.Lock()
	v.items["vault://llm/long"].leaseUntil = time.Now().Add(-time.Second)
	v.mu.Unlock()
	if _, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/long", Caller: "C01", Subject: "C01", TenantID: "platform"}); err != nil {
		t.Fatalf("续租解析失败：%v", err)
	}
	// 续租窗口 ≈ 1 小时：判「至少 30 分钟后」防边界抖动，足以区分 15 分钟默认。
	v.mu.RLock()
	got := v.items["vault://llm/long"].leaseUntil
	v.mu.RUnlock()
	if got.Sub(time.Now()) < 30*time.Minute {
		t.Fatalf("自定义租约的续租窗口应按 leaseTTL=1h 重开，实际只剩 %v", got.Sub(time.Now()))
	}

	// 跨 Load 回读：冷实例重建后窗口语义仍在。
	v2, err := New(masterKey(), WithAuthorizer(allowAuthz{}), WithStore(rs))
	if err != nil {
		t.Fatal(err)
	}
	v2.Grant("llm/", "C01")
	if err := v2.Load(ctx); err != nil {
		t.Fatalf("Load 重建失败：%v", err)
	}
	v2.mu.Lock()
	v2.items["vault://llm/long"].leaseUntil = time.Now().Add(-time.Second)
	v2.mu.Unlock()
	if _, err := v2.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/long", Caller: "C01", Subject: "C01", TenantID: "platform"}); err != nil {
		t.Fatalf("冷实例续租解析失败：%v", err)
	}
	v2.mu.RLock()
	got2 := v2.items["vault://llm/long"].leaseUntil
	v2.mu.RUnlock()
	if got2.Sub(time.Now()) < 30*time.Minute {
		t.Fatalf("跨 Load 的续租窗口应仍是 1h 档，实际只剩 %v", got2.Sub(time.Now()))
	}
}

// TestLeaseRenewPersistFailureDoesNotBlock 判据④：续租台账写失败不
// 阻断解析（续租是活跃度信号不是管理动作），失败走审计可见。
//
// 反证锚点：把 renewLease 改成落库失败即返回错误，本用例红在解析
// 竟然失败——那会把的断链换成库抖动时的间歇断链。
func TestLeaseRenewPersistFailureDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	sink := &leaseAuditSink{}
	v := leaseVault(t, rs, sink)
	storeForLease(t, v, "vault://llm/main", time.Minute)

	v.mu.Lock()
	v.items["vault://llm/main"].leaseUntil = time.Now().Add(-time.Second)
	v.mu.Unlock()

	rs.fail("UpsertCredential")
	h, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/main", Caller: "C01", Subject: "C01", TenantID: "platform"})
	if err != nil {
		t.Fatalf("续租落库失败不应阻断解析：%v", err)
	}
	if string(h.Reveal()) != "sk-test" {
		t.Fatal("续租落库失败时明文仍必须正确")
	}
	if !sink.has("renew_persist_failed") {
		t.Fatal("续租落库失败必须计入审计（action=renew_persist_failed）")
	}
	// 库恢复后的下一次到期续租会重写台账。
	rs.unfailAll()
}

// TestLeaseRevokedNeverRenews 判据⑤：吊销态永不续租——自愈只救
// 「没被吊销」的凭据，吊销必须在续租口径下保持死刑。
//
// 反证锚点：把续租挪到 revoked 判定之前，本用例红在吊销凭据复活。
func TestLeaseRevokedNeverRenews(t *testing.T) {
	ctx := context.Background()
	v := leaseVault(t, newRecStore(), &leaseAuditSink{})
	storeForLease(t, v, "vault://llm/gone", time.Minute)
	if err := v.Revoke(ctx, "vault://llm/gone", "idem-rev"); err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	v.items["vault://llm/gone"].leaseUntil = time.Now().Add(-time.Second)
	v.mu.Unlock()
	_, err := v.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/gone", Caller: "C01", Subject: "C01", TenantID: "platform"})
	if err == nil {
		t.Fatal("吊销且过期的凭据必须拒绝，续租不得复活它")
	}
}

// TestLeaseRenewHealsAcrossRestart 判据⑥（现场场景的判据形态）：
// 台账里的过期行 + 冷实例 Load 重建 + 解析——必须靠续租自愈，而不是
// 依赖「重启前刚好有人解析过」。这是「15 分钟后全链断、重启也不恢复」
// 的直接反例。
//
// 反证锚点：还原「租约已过期」拒绝分支，本用例红在冷实例解析报
// VLT-404-003。
func TestLeaseRenewHealsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	v1 := leaseVault(t, rs, &leaseAuditSink{})
	storeForLease(t, v1, "vault://llm/main", time.Minute)

	// 实例一从不解析；台账里躺着一条「到期时刻在过去」的行
	// （等价于 实测的：种入后 15 分钟无解析，然后重启）。
	rs.mu.Lock()
	row := rs.creds["vault://llm/main"]
	row.LeaseUntil = time.Now().Add(-time.Hour)
	rs.creds["vault://llm/main"] = row
	rs.mu.Unlock()

	// 实例二：冷内存 + 同台账重建（重启）。
	v2, err := New(masterKey(), WithAuthorizer(allowAuthz{}), WithStore(rs))
	if err != nil {
		t.Fatal(err)
	}
	v2.Grant("llm/", "C01")
	if err := v2.Load(ctx); err != nil {
		t.Fatalf("Load 重建失败：%v", err)
	}
	h, err := v2.Resolve(ctx, vault.ResolveRequest{
		Ref: "vault://llm/main", Caller: "C01", Subject: "C01", TenantID: "platform"})
	if err != nil {
		t.Fatalf("重启后解析过期凭据必须靠续租自愈：%v", err)
	}
	if string(h.Reveal()) != "sk-test" {
		t.Fatalf("自愈后明文不符：%q", string(h.Reveal()))
	}
	// 自愈还把台账行的过期时刻重写了（下一个重启不再依赖续租）。
	rs.mu.Lock()
	row2 := rs.creds["vault://llm/main"]
	rs.mu.Unlock()
	if !row2.LeaseUntil.After(time.Now()) {
		t.Fatalf("自愈必须重写台账行租期，仍在过去：%v", row2.LeaseUntil)
	}
}

// TestRotateKeepsCustomLease 判据⑦：轮换沿用凭据自己的租约窗口——
// 自定义长租约不能在轮换时被缩回默认 15 分钟。
//
// 反证锚点：把 rotateInPlace 的新租约还原成固定 DefaultLease，本用例红。
func TestRotateKeepsCustomLease(t *testing.T) {
	ctx := context.Background()
	v := leaseVault(t, newRecStore(), &leaseAuditSink{})
	storeForLease(t, v, "vault://llm/long", time.Hour)

	if _, err := v.Rotate(ctx, vault.RotateRequest{
		Ref: "vault://llm/long", Strategy: vault.RotateImmediate,
		IdempotencyKey: "rot-1"}); err != nil {
		t.Fatalf("轮换失败：%v", err)
	}
	v.mu.RLock()
	got := v.items["vault://llm/long"].leaseUntil
	ttl := v.items["vault://llm/long"].leaseTTL
	v.mu.RUnlock()
	if ttl != time.Hour {
		t.Fatalf("轮换不得改写租约窗口，实际 %v", ttl)
	}
	if got.Sub(time.Now()) < 30*time.Minute {
		t.Fatalf("轮换后的新租约应按自定义窗口 1h 开，实际只剩 %v", got.Sub(time.Now()))
	}
}
