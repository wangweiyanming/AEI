package boot_test

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/boot"
)

// TestSystemStorageFacts 断言 `System.Storage` 真的反映了装配期的选择。
//
// 这一条的意义在于**它不是测试替身**：走的是完整的 `boot.New`，
// 拿到的是真装配出来的那个 System。这一缺口之所以能藏那么久，
// 就是因为「配了什么」与「用了什么」从来没有在同一个地方并列出现过——
// 探针看环境变量，运行时看代码里写死的那一行 `Open`。
func TestSystemStorageFacts(t *testing.T) {
	sys := newSystem(t)
	f := sys.Storage()
	if f.RDBMS != "sqlite" {
		t.Fatalf("默认形态的关系库应为 sqlite，实得 %q", f.RDBMS)
	}
	if f.Cache != "memory" || f.Object != "fs" {
		t.Fatalf("默认形态应为进程内缓存 + 本地 fs，实得 cache=%q object=%q", f.Cache, f.Object)
	}
	if f.RDBMSHint == "" || f.ObjectHint == "" {
		t.Fatalf("提示不能为空，否则 doctor 里这一行看不出东西：%+v", f)
	}
	if f.RDBMSFrom != "默认" {
		t.Fatalf("未配置时依据应记为「默认」，实得 %q", f.RDBMSFrom)
	}
}

// TestSystemFollowsPostgresEnv 断言**配了 DSN，整套系统就真建在 PostgreSQL 上**。
//
// 用的是一个不可达但可解析的 DSN。装配期要真连上去读迁移台账
// （readSchemaVersion 不再吞错），于是「库连不上」必须 fail-closed：boot
// 拒绝起，而不是起来一个空账号集的假系统。判据因此比旧版**更强**——
// 报错里必须点名配置的那个地址：这句 dial 只可能出自被
// 选中的 postgres 实现，配置不仅改了选择，还被真的用上了。
//
// 口令不泄漏的判据在 storage_internal_test.go 的 TestSanitizeDSN，此处不重复。
func TestSystemFollowsPostgresEnv(t *testing.T) {
	t.Setenv(boot.EnvPostgresDSN, "postgres://aei:pw@127.0.0.1:1/aei?sslmode=disable&connect_timeout=1")
	sys, err := boot.New(boot.Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err == nil {
		sys.Close()
		t.Fatal("配置的 PostgreSQL 不可达时装配必须失败（fail-closed），不该起来一个空账号集的假系统")
	}
	// 报错必须点名配置的地址：证明选中的实现真的拨了那个 DSN。
	if !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("装配失败必须出自对配置 DSN 的真实连接尝试（127.0.0.1:1），实际：%v", err)
	}
	// 且是存储层的失败（IAM 账号加载包着 RDS-503-004），不是别处顺手红。
	if !strings.Contains(err.Error(), "RDS-503-004") {
		t.Fatalf("应报存储不可用（RDS-503-004），实际：%v", err)
	}
}
