package main

import (
	"errors"
	"testing"

	insp "github.com/aei/aei/internal/delivery/installer/contract"
)

// TestV271UpgradeExitCode 钉住 6.9.3「只判退出码」的分档：
// 跨代拒绝是 2（阻断），不是 1（warning）。包装脚本只读退出码，
// 把「明确不可做」报成 1 会让它以为装上了、只是有点降级。
func TestV271UpgradeExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"无错误", nil, exitOK},
		{"跨代拒绝", insp.ErrUpgradeRequiresReinstall.Clone(), exitError},
		{"同版本冲突", insp.ErrSameVersion.Clone(), exitWarning},
		{"预检阻断", insp.ErrPrecheckBlocked.Clone(), exitWarning},
		{"普通错误", errors.New("plain failure"), exitWarning},
	}
	for _, c := range cases {
		if got := upgradeExitCode(c.err); got != c.want {
			t.Errorf("%s：退出码实得 %d，期望 %d", c.name, got, c.want)
		}
	}
}
