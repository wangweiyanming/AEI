package sqlcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// migrationsDirOfRepo 指向仓库里的真脚本目录（判据只认真的那一份）。
func migrationsDirOfRepo(t *testing.T, dialect string) string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "..", "..", "migrations", dialect)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("找不到 %s 的迁移目录：%v", dialect, err)
	}
	return dir
}

// TestSchemaVersionMatchesScripts 常量与脚本必须同版。
//
// 这条钉的是**两件事同时成立**：加迁移忘记改常量（构建以为只到旧版，
// 新表永远不会被要求就位）与改了常量没落脚本（安装时立刻报「脚本不完整」，
// 但那是运行时才发现）。两个方向都要在这一层红掉。
func TestSchemaVersionMatchesScripts(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		latest, err := LatestScriptVersion(migrationsDirOfRepo(t, dialect))
		if err != nil {
			t.Fatalf("%s LatestScriptVersion: %v", dialect, err)
		}
		if latest != SchemaVersion {
			t.Fatalf("%s 目录最高版本 %q，SchemaVersion 常量 %q——两者必须同版",
				dialect, latest, SchemaVersion)
		}
	}
}

// TestVerifyScriptsNamesMissingVersions 缺脚本时必须说清**缺哪一版**。
//
// 只报「脚本不完整」等于让运维去数文件；点名缺失版本才叫可诊断。
// 这一条同时是的判据：部署漏传新版脚本，安装必须当场失败，
// 而不是「迁到目录里最高的那一版」再报成功。
func TestVerifyScriptsNamesMissingVersions(t *testing.T) {
	// Lite 基线只有一条迁移（0001）：模拟目录里只有一条更旧的脚本、
	// 缺本版脚本的现场。
	dst := t.TempDir()
	for _, name := range []string{"0000_old.up.sql", "0000_old.down.sql"} {
		if err := os.WriteFile(filepath.Join(dst, name), []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatalf("写 %s：%v", name, err)
		}
	}
	t.Setenv("AEI_MIGRATIONS_DIR", dst)
	s := openMem(t)
	err := s.VerifyScripts()
	if err == nil {
		t.Fatalf("缺 %s 的脚本必须报错", SchemaVersion)
	}
	for _, w := range []string{SchemaVersion, "不完整"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("错误应含 %q，实得：%v", w, err)
		}
	}
}

// TestVerifyScriptsAcceptsCompleteDir 完整目录必须放行——否则上面那条
// 只是「永远报错」的假判据。
func TestVerifyScriptsAcceptsCompleteDir(t *testing.T) {
	t.Setenv("AEI_MIGRATIONS_DIR", migrationsDirOfRepo(t, "sqlite"))
	s := openMem(t)
	if err := s.VerifyScripts(); err != nil {
		t.Fatalf("完整脚本目录不该报错：%v", err)
	}
}

// TestVerifyScriptsRejectsEmptyDir 空目录是「装了个空壳」的另一种形态，
// 同样要在安装阶段就拦住。
func TestVerifyScriptsRejectsEmptyDir(t *testing.T) {
	t.Setenv("AEI_MIGRATIONS_DIR", t.TempDir())
	s := openMem(t)
	if err := s.VerifyScripts(); err == nil {
		t.Fatal("空脚本目录必须报错")
	}
}
