package boot_test

// 存储配置双源合并的端到端。
//
// 这一批要钉住的形状只有一个：**报告与运行必须是同一份事实**。
// 「文件写了什么」「环境变量说了什么」「装配真的选了谁」三者在
// StorageFacts.From 里对齐——两源冲突、文件坏、维护态，三种情形
// 的走向都要在真装配里走一遍，替身测试给不出这三条。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/boot"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
	"github.com/alicebob/miniredis/v2"
)

// writeStorageJSON 把一段 storage.json 落到 `<data_dir>/config/` 下。
func writeStorageJSON(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, boot.StorageConfigRel), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestStorageFileSelectsRedis 文件单独说了算：redis 槽写入文件后，
// 装配真的选中 Redis 实现，From 记文件字段——不是只把文件读进来。
func TestStorageFileSelectsRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"`+mr.Addr()+`"}}`)

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer sys.Close()
	f := sys.Storage()
	if f.Cache != "redis" {
		t.Fatalf("文件写了 redis 槽却仍选 %s——配了没生效", f.Cache)
	}
	if f.CacheFrom != "storage.json:redis.addr" {
		t.Fatalf("依据应记文件字段，实得 %q", f.CacheFrom)
	}
	if f.CacheHint != mr.Addr() {
		t.Fatalf("提示应记目标地址，实得 %q", f.CacheHint)
	}
	// 真的能用（不是名字对了）：对真 Redis 做一次 Acquire。
	if _, err := sys.Cache.Acquire(ctx(), cachecontract.AcquireRequest{
		Key: "aei:e2e-fence", TTL: time.Second, Owner: "storage-e2e",
	}); err != nil {
		t.Fatalf("文件选中的 Redis 实现不可用：%v", err)
	}
}

// TestStorageConflictBlocksBoot 两源各说各话 ⇒ 启动拒绝。
//
// 允许环境变量悄悄赢，就是把「配了 A 用了 B」重新引进来——那正是这一缺口的形状，只是这次两个来源都是配置。
func TestStorageConflictBlocksBoot(t *testing.T) {
	t.Setenv(boot.EnvRedisAddr, "127.0.0.1:6379")
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"10.0.0.9:6379"}}`)

	if _, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
		t.Fatal("两源冲突必须启动失败")
	} else if !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("冲突错误应说明两源，实得：%v", err)
	}

	// 维护态必须能跑（doctor / uninstall 不能死在配置上），按环境变量走。
	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:", Maintenance: true})
	if err != nil {
		t.Fatalf("维护态在冲突现场必须能装配：%v", err)
	}
	defer sys.Close()
	if f := sys.Storage(); f.Cache != "redis" || f.CacheFrom != boot.EnvRedisAddr {
		t.Fatalf("维护态冲突按环境变量走，实得 %+v", f)
	}
}

// TestStorageEnvAndFileAgree 两源同一承诺：用环境变量的，From 记环境变量名。
func TestStorageEnvAndFileAgree(t *testing.T) {
	mr := miniredis.RunT(t)
	t.Setenv(boot.EnvRedisAddr, mr.Addr())
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"`+mr.Addr()+`"}}`)

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("同一承诺不该判冲突：%v", err)
	}
	defer sys.Close()
	if f := sys.Storage(); f.CacheFrom != boot.EnvRedisAddr {
		t.Fatalf("两源一致时依据应记环境变量名，实得 %q", f.CacheFrom)
	}
}

// TestStorageBadFileBlocksBoot 文件读不懂 ⇒ serve 拒启；维护态装配绕开文件，
// 但 InspectStorageConfig 必须把问题原样交回（doctor 靠它报出来）。
func TestStorageBadFileBlocksBoot(t *testing.T) {
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":`)

	if _, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
		t.Fatal("读不懂的 storage.json 必须让 serve 拒启")
	}
	// 维护态照常装配。
	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:", Maintenance: true})
	if err != nil {
		t.Fatalf("维护态必须能装配：%v", err)
	}
	sys.Close()
	// 读路径三态：err（读不懂）必须与 problems（校验不过）分开。
	if _, _, ierr := boot.InspectStorageConfig(dir); ierr == nil {
		t.Fatal("Inspect 必须把读不懂报成 err 而不是吞掉")
	}
}

// TestStorageInvalidContentBlocksBoot 内容校验不过（redis.addr 不是 host:port）⇒ 拒启。
func TestStorageInvalidContentBlocksBoot(t *testing.T) {
	dir := t.TempDir()
	writeStorageJSON(t, dir, `{"redis":{"addr":"not-a-hostport"}}`)

	if _, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"}); err == nil {
		t.Fatal("校验不过的 storage.json 必须拒启")
	}
	sc, problems, err := boot.InspectStorageConfig(dir)
	if err != nil || sc == nil || len(problems) != 1 {
		t.Fatalf("Inspect 应把内容问题交回：sc=%v problems=%v err=%v", sc, problems, err)
	}
}

// TestStorageFileOpenBoxHonest 开箱：没有文件是默认形态，From 记「默认」。
func TestStorageFileOpenBoxHonest(t *testing.T) {
	t.Setenv(boot.EnvRedisAddr, "")
	dir := t.TempDir()
	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer sys.Close()
	f := sys.Storage()
	if f.RDBMSFrom != "默认" || f.CacheFrom != "默认" || f.ObjectFrom != "默认" {
		t.Fatalf("开箱形态三槽依据应全为默认，实得 %+v", f)
	}
	if sc, _, err := boot.InspectStorageConfig(dir); err != nil || sc != nil {
		t.Fatalf("开箱 Inspect 应回诚实值 (nil,nil,nil)：%v %v", sc, err)
	}
}

// ctx 给 Acquire 调用凑一个 context，不引入 testing 之外的依赖。
func ctx() context.Context { return context.Background() }
