package boot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	insp "github.com/aei/aei/internal/delivery/installer/contract"
	sqlcore "github.com/aei/aei/internal/storage/rdbms/impl/sqlcore"
)

// copyMigrationsExcept 把真脚本拷到临时目录，**故意漏掉某一版**以外全都拷齐。
//
// 用真脚本而不是手捏两个：判据要证明的是「部署漏传新版脚本」这件事，
// 手捏的假脚本连表名都不对，红绿都不说明问题。
func copyMigrationsExcept(t *testing.T, src, skipPrefix string) string {
	t.Helper()
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("读脚本目录：%v", err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		if strings.HasPrefix(e.Name(), skipPrefix) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatalf("读 %s：%v", e.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
			t.Fatalf("写 %s：%v", e.Name(), err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("夹具没拷到任何脚本，判据会空转")
	}
	return dst
}

// TestInstallRefusesIncompleteMigrationScripts 部署漏传新版脚本时，
// 安装必须**当场失败并点名缺哪一版**。
//
// 现场（2026-11-17 实测）：容器里只传了二进制，migrations 目录还是旧的
// 0014 上限 → `aei init` 迁到 0014 报「迁移成功」→ 服务照常起 →
// 创建 Agent 503、自动萃取 422。真正的问题不是那两条 503/422，
// 而是**安装阶段对「脚本不齐」一声不响**：故障被推到了业务路径上。
//
// **漏掉的那一版必须动态取 `sqlcore.SchemaVersion`，不写死版号**
// 写死 "0019" 时每加一条迁移本判据就腐烂一次——
// 目录里新脚本还在、SchemaVersion 已前移，`after(SchemaVersion,latest)`
// 不成立，安装放行，判据从「必红」变成「假绿」。sqlcore 的同类判据
// `TestVerifyScriptsNamesMissingVersions` 也是按 SchemaVersion 排除的。
func TestInstallRefusesIncompleteMigrationScripts(t *testing.T) {
	// Lite 基线只有一条迁移：在临时目录里放一条更旧的脚本，模拟缺本版。
	dst := t.TempDir()
	for _, name := range []string{"0000_old.up.sql", "0000_old.down.sql"} {
		if err := os.WriteFile(filepath.Join(dst, name), []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatalf("写 %s：%v", name, err)
		}
	}
	t.Setenv("AEI_MIGRATIONS_DIR", dst)

	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)

	_, err = sys.Installer.Service.Install(context.Background(), insp.InstallRequest{
		Profile: insp.Profile{
			Mode:    insp.ModeSingle,
			DataDir: filepath.Join(t.TempDir(), "aei-instance"),
			Port:    18082,
			Locale:  "zh-Hans",
		},
	})
	if err == nil {
		t.Fatal("脚本不齐时安装必须失败——报成功就是把故障推到业务路径上")
	}
	for _, w := range []string{sqlcore.SchemaVersion, "不完整"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("错误应含 %q（缺哪一版要点名），实得：%v", w, err)
		}
	}
}

// TestInstallAcceptsCompleteMigrationScripts 是上一条的反面：脚本齐了就必须装成功。
//
// 没有这条，上面那条也可能是「安装永远失败」换来的假绿。
func TestInstallAcceptsCompleteMigrationScripts(t *testing.T) {
	src, err := filepath.Abs(filepath.Join("..", "..", "migrations", "sqlite"))
	if err != nil {
		t.Fatalf("定位脚本目录：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", copyMigrationsExcept(t, src, "\x00no-such-prefix"))

	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)

	if _, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{
		Profile: insp.Profile{
			Mode:    insp.ModeSingle,
			DataDir: filepath.Join(t.TempDir(), "aei-instance"),
			Port:    18083,
			Locale:  "zh-Hans",
		},
	}); err != nil {
		t.Fatalf("脚本齐全时安装不该失败：%v", err)
	}
}
