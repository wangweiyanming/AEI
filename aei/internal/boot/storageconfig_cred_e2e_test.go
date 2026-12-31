package boot_test

// 缓存槽凭据的端到端。
//
// 要钉住的形状：**storage.json 里的口令必须真的喂到 Redis 客户端**，
// 并且**绝不进 Facts**。替身结构断言给不出这两条——只有对着带
// RequireAuth 的真 Redis 做一次 Acquire，才能证明口令走通了；
// 只有翻遍 Facts 的投影，才能证明口令没漏出去。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/boot"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	"github.com/alicebob/miniredis/v2"
)

// TestRedisPasswordWiredEndToEnd 文件带口令 ⇒ 装配出的 Redis 实现真的能通过鉴权。
func TestRedisPasswordWiredEndToEnd(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("pw-e2e")
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"`+mr.Addr()+`","password":"pw-e2e"}}`)

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("带口令装配失败：%v", err)
	}
	defer sys.Close()
	f := sys.Storage()
	if f.Cache != "redis" {
		t.Fatalf("文件写了 redis 槽却仍选 %s", f.Cache)
	}
	// 口令不进 Facts：投影里搜得到明文就是泄漏。
	if proj := fmt.Sprintf("%+v", f); strings.Contains(proj, "pw-e2e") {
		t.Fatalf("口令泄漏进 Facts：%s", proj)
	}
	// 真的能用：带鉴权的 Acquire 必须通过（口令没接通时这里 NOAUTH）。
	if _, err := sys.Cache.Acquire(ctx(), cachecontract.AcquireRequest{
		Key: "aei:e2e-cred", TTL: time.Second, Owner: "cred-e2e",
	}); err != nil {
		t.Fatalf("带口令的 Redis 实现不可用（口令没接通）：%v", err)
	}
}

// TestRedisPasswordMissingFailsLoud 反证：服务端要求口令而配置没给 ⇒
// Acquire 必须红（NOAUTH），不允许静默成功或静默降级。
func TestRedisPasswordMissingFailsLoud(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("pw-e2e")
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "")
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"`+mr.Addr()+`"}}`)

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("懒连接形态下装配应成功（红点在首个真实操作）：%v", err)
	}
	defer sys.Close()
	if _, err := sys.Cache.Acquire(ctx(), cachecontract.AcquireRequest{
		Key: "aei:e2e-noauth", TTL: time.Second, Owner: "cred-e2e",
	}); err == nil {
		t.Fatal("服务端要求口令而配置没给，Acquire 必须失败（NOAUTH）——静默成功等于口令被吞")
	}
}

// TestRedisPasswordFromEnvFallbacksToNothing 环境变量口令单独成立：
// 文件只配地址、口令留在部署环境——「站点配地址、口令在 env」是合法组合。
func TestRedisPasswordFromEnvFallbacksToNothing(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("pw-env")
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "pw-env")
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"`+mr.Addr()+`"}}`)

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("env 口令形态装配失败：%v", err)
	}
	defer sys.Close()
	if _, err := sys.Cache.Acquire(ctx(), cachecontract.AcquireRequest{
		Key: "aei:e2e-envcred", TTL: time.Second, Owner: "cred-e2e",
	}); err != nil {
		t.Fatalf("env 口令没被读到（站点配地址、口令在 env 的形态断裂）：%v", err)
	}
}
