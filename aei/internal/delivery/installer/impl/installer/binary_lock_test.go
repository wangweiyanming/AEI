package installer

// 判据：读「当前可执行文件」遇到**短暂**独占时要重试。
//
// 诊断来源：`go test ./internal/boot/` 整包偶发一条红（两次红在不同用例），
// 其中一次是 `TestInstallerUninstallKeepsData` 报
// `INS-404-004 离线包缺失或校验值不符`——查下去是 `placeBinary` 读
// **测试进程自己的 exe**（boot.test.exe）失败：Windows 上刚落盘的可执行
// 文件会被 Defender 短暂独占。同一用例单跑必绿，正是「另一个进程正拿着
// 这个文件」的形状，不是「包坏了」。
//
// 同一件事在真机上更贵：用户解压安装包、立刻 `aei init`，aei.exe 刚写出来
// 就被扫，用户看到「离线包缺失或校验值不符」，会去重新下载十次。
//
// 两条判据：① 短暂独占要能自愈；② 一直读不出来仍要如实报错（重试不是宽容）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// flakyReadStorage 对指定路径前 N 次 ReadFile 返回「拒绝访问」。
//
// 内嵌 *insStorage 复用其余全部行为——只改「读不出来」这一件事，
// 别的端口行为保持夹具原样（否则判据红的分不清是哪一处）。
type flakyReadStorage struct {
	*insStorage
	mu    sync.Mutex
	path  string
	left  int
	err   error
	reads int
}

func (f *flakyReadStorage) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == f.path {
		f.mu.Lock()
		f.reads++
		if f.left > 0 {
			f.left--
			f.mu.Unlock()
			return nil, f.err
		}
		f.mu.Unlock()
	}
	return f.insStorage.ReadFile(ctx, path)
}

func lockErr() error { return errors.New("Access is denied.") }

// TestPlaceBinaryRetriesTransientLock 前两次读被拒、第三次成功 ⇒ 安装照常完成。
//
// 反证方式（实测已跑）：把 `readFileRetry` 的 attempts 改成 1，本用例变红
// （INS-404-004），红的位置正是「装好的二进制」那一步。
func TestPlaceBinaryRetriesTransientLock(t *testing.T) {
	e := newInsEnv(t)
	flaky := &flakyReadStorage{insStorage: e.storage, path: "/usr/local/bin/aei",
		left: 2, err: lockErr()}
	e.svc.storage = flaky

	if _, err := e.svc.Install(context.Background(), contract.InstallRequest{Profile: e.profile()}); err != nil {
		t.Fatalf("短暂独占应当自愈，安装不该失败：%v", err)
	}
	if got := flaky.reads; got != 3 {
		t.Fatalf("应在第 3 次读成功（共读 3 次），实际读了 %d 次", got)
	}
	dst := installedBinaryPath(e.dataDir, "/usr/local/bin/aei")
	if string(e.storage.files[dst]) != "binary-body-2.71" {
		t.Fatalf("装进实例的二进制内容不对：%q", string(e.storage.files[dst]))
	}
}

// TestPlaceBinaryReportsPersistentLock 一直读不出来 ⇒ 仍报 INS-404-004，且带上原因。
//
// 「重试」最容易被写成「重试到成功为止」或「失败也当没事」。这条钉住反方向：
// 读不出来就是读不出来，而且要让人看见是**哪种**读不出来。
func TestPlaceBinaryReportsPersistentLock(t *testing.T) {
	e := newInsEnv(t)
	flaky := &flakyReadStorage{insStorage: e.storage, path: "/usr/local/bin/aei",
		left: 99, err: lockErr()}
	e.svc.storage = flaky

	_, err := e.svc.Install(context.Background(), contract.InstallRequest{Profile: e.profile()})
	if err == nil {
		t.Fatal("一直读不出来必须报错，不能当装好了")
	}
	if got := insCode(err); got != "INS-404-004" {
		t.Fatalf("应报 INS-404-004，实得 %s（%v）", got, err)
	}
	// 原因要能读到：只说「包坏了」的话，运维会去查包，而真相是文件被占用。
	// 走 Details 而不是 Error()——平台的 Error() 只带码与消息，
	// 详情（path / cause）是给调用方与排障用的那一层。
	if v, ok := insDetail(err, "cause"); !ok || !strings.Contains(fmt.Sprint(v), "Access is denied") {
		t.Fatalf("错误详情必须带读失败原因（否则运维只会看到「包坏了」），实得 cause=%v 存在=%v", v, ok)
	}
	if v, ok := insDetail(err, "path"); !ok || fmt.Sprint(v) != "/usr/local/bin/aei" {
		t.Fatalf("错误详情必须点名是哪个文件读不出来，实得 path=%v 存在=%v", v, ok)
	}
	if got := flaky.reads; got != 3 {
		t.Fatalf("重试次数应封顶在 3 次，实际读了 %d 次（无限重试会让安装挂死）", got)
	}
}

// TestReadFileRetryStopsOnCanceledContext 调用方不要了就别再试。
//
// 取消 / 超时不是文件锁：继续重试会把一次「用户点了取消」变成三次读盘 + 退避。
func TestReadFileRetryStopsOnCanceledContext(t *testing.T) {
	e := newInsEnv(t)
	flaky := &flakyReadStorage{insStorage: e.storage, path: "/usr/local/bin/aei",
		left: 99, err: lockErr()}
	e.svc.storage = flaky
	e.svc.sleep = func(time.Duration) {}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.svc.readFileRetry(ctx, "/usr/local/bin/aei"); err == nil {
		t.Fatal("读不出来必须报错")
	}
	if got := flaky.reads; got != 1 {
		t.Fatalf("上下文已取消时应只读一次，实际 %d 次", got)
	}
}
