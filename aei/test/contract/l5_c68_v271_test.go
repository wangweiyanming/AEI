package contract

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	insx "github.com/aei/aei/internal/delivery/installer/contract"
	inslocal "github.com/aei/aei/internal/delivery/installer/impl/local"
)

// 契约侧判据：用**真实本地实现**再验一遍。
// 实现层单测用的是内存替身，真盘上的「文件真的被换掉」必须在这里看。

func v271BinaryPath(e *insTEnv) string {
	name := filepath.Base(e.binaryPath)
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(name), ".exe") {
		name += ".exe"
	}
	return filepath.Join(e.root, "bin", name)
}

// TestC68V271LegacyInstanceRejectedOnRealDisk 0.9 老实例（1.0 之前）在真盘上被拒，
// 且目录一个字节都不许变（备份、迁移、换二进制都不许开始）。
func TestC68V271LegacyInstanceRejectedOnRealDisk(t *testing.T) {
	e := newInsTEnv(t)
	if err := os.MkdirAll(filepath.Join(e.root, "config"), 0o750); err != nil {
		t.Fatalf("造老实例目录失败：%v", err)
	}
	if err := e.store.Append(context.Background(), insx.Record{
		InstanceID:  "inst-legacy",
		Mode:        insx.ModeSingle,
		Version:     "0.9",
		DataDir:     e.root,
		State:       insx.StateInstalled,
		InstalledAt: time.Unix(1600000000, 0).UTC(),
	}); err != nil {
		t.Fatalf("铺老台账失败：%v", err)
	}
	st := inslocal.NewStorage()
	if err := st.WriteFile(context.Background(), filepath.Join(e.root, "version"), []byte("0.9\n"), 0o644); err != nil {
		t.Fatalf("铺老版本标记失败：%v", err)
	}
	before := countFiles(t, e.root)

	_, err := e.svc.Upgrade(context.Background(), insx.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.root,
	})
	insTFail(t, err, "INS-422-014")
	if after := countFiles(t, e.root); after != before {
		t.Errorf("跨代拒绝前后目录不得变化：%d → %d", before, after)
	}
}

// TestC68V271UpgradeReplacesRealBinaryOnDisk 安装与升级都把二进制真落到实例内。
func TestC68V271UpgradeReplacesRealBinaryOnDisk(t *testing.T) {
	e := newInsTEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	st := inslocal.NewStorage()
	dst := v271BinaryPath(e)
	b0, err := st.ReadFile(context.Background(), dst)
	if err != nil || string(b0) != "binary-body-2.71" {
		t.Fatalf("安装后实例内应有一份可执行的二进制，实得 %q / %v", b0, err)
	}
	if err := st.WriteFile(context.Background(), e.binaryPath, []byte("binary-body-2.71-NEW"), 0o755); err != nil {
		t.Fatalf("换源二进制失败：%v", err)
	}
	res, err := e.svc.Upgrade(context.Background(), insx.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.root,
	})
	if err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	b1, err := st.ReadFile(context.Background(), dst)
	if err != nil || string(b1) != "binary-body-2.71-NEW" {
		t.Errorf("升级后实例内二进制必须换成新版，实得 %q / %v", b1, err)
	}
	sw, ok := res.StepOf(insx.StepSwapBinary)
	if !ok || sw.Status != insx.StepSucceeded || !strings.Contains(sw.Detail, "二进制已原地替换") {
		t.Errorf("换二进制步骤必须如实报成功，实得 %+v", sw)
	}
	ver, err := st.ReadFile(context.Background(), filepath.Join(e.root, "version"))
	if err != nil || string(ver) != "2.71.0\n" {
		t.Errorf("升级后版本标记应为目标版本，实得 %q / %v", ver, err)
	}
}
