package boot_test

// Lite 版外部测试公共夹具（替代随删除模块一并移除的旧夹具）。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aei/aei/internal/boot"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// newSystem 起一台内存库整机（Lite 无部署前置投放）。
func newSystem(t *testing.T) *boot.System {
	t.Helper()
	if abs, err := filepath.Abs(filepath.Join("..", "..", "migrations", "sqlite")); err == nil {
		t.Setenv("AEI_MIGRATIONS_DIR", abs)
	}
	sys, err := boot.New(boot.Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)
	return sys
}

// wantCode 断言错误码。
func wantCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实得 nil", want)
	}
	e, ok := perrors.As(err)
	if !ok {
		t.Fatalf("期望错误码 %s，实得非契约错误：%v", want, err)
	}
	if string(e.Code) != want {
		t.Fatalf("错误码 = %s，期望 %s（%v）", e.Code, want, err)
	}
}

// writeModels 把一份 models.json 写进数据目录。
func writeModels(t *testing.T, dir, content string) {
	t.Helper()
	path := boot.ModelConfigPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("写 models.json 失败：%v", err)
	}
}
