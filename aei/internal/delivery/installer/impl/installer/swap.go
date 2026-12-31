package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// installedBinaryPath 是二进制在**实例内**的稳定落点。
//
// 不能继续指向 `s.binaryPath`：那是当前进程所在解压包里的路径。
// 用户删掉解压目录、换一台机器从另一个包跑 `aei upgrade`，服务定义就
// 指到一个不存在的文件——升级报告全是 ok，重启后服务起不来。
// 落到数据目录内，备份、回滚、卸载的边界才和「这个实例」一致。
func installedBinaryPath(dataDir, binaryPath string) string {
	name := filepath.Base(binaryPath)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "aei"
	}
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(name), ".exe") {
		name += ".exe"
	}
	return filepath.Join(dataDir, "bin", name)
}

// readFileRetry 读一个刚被写出（或刚被解压出来）的文件，容忍**短暂**的独占。
//
// 为什么需要重试：
//   - Windows 上刚落盘的 exe 会被杀毒软件短暂独占（Defender 实测：`go test`
//     跑出来的 boot.test.exe 读自己时就偶发「拒绝访问」，同一用例单跑必绿）；
//   - 装机现场正好是这个时刻：用户解压安装包、立刻 `aei init`，aei.exe
//     刚写出来就被扫。用户拿到的是
//     `INS-404-004 离线包缺失或校验值不符`——把「文件被别的进程拿着」
//     说成「你的包是坏的」，他会去重新下载十次。
//
// 三次、退避 50/100ms：扫描窗口实测几十到几百毫秒。
// **只吃「读不出来」这一种**：读出来是空的、内容不对，一律照旧报错——
// 重试是承认「另一个进程可能正拿着它」，不是对坏包宽容。
func (s *Service) readFileRetry(ctx context.Context, path string) ([]byte, error) {
	const attempts = 3
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			s.sleep(time.Duration(i) * 50 * time.Millisecond)
		}
		b, err := s.storage.ReadFile(ctx, path)
		if err == nil {
			return b, nil
		}
		lastErr = err
		// 调用方已经不要了（取消 / 超时）就别再试：那不是文件锁。
		if ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// placeBinary 把当前二进制落到实例内的稳定路径，返回落点、字节数与摘要。
//
// 顺序不可挪动：读源 → 写临时 → **读回校验** → 旧文件让位 → 原子替换。
// 写成功不等于落地：「写了一半」「写进了别处」都会让服务指向一个坏文件，
// 而安装/升级报告看不出区别。
//
// Windows 上正在运行的 exe 不能直接覆盖，所以先把旧文件改名让位；
// 这一步同时留下 `.previous` 作为回滚锚点（不依赖备份是否开启）。
func (s *Service) placeBinary(ctx context.Context, dataDir string) (string, int, [32]byte, error) {
	var zero [32]byte
	if strings.TrimSpace(s.binaryPath) == "" {
		return "", 0, zero, contract.ErrPortUnavailable.Clone().
			WithDetail("port", "binary-path").
			WithDetail("why", "当前可执行文件路径未装配，不能只写版本标记就报装好 / 升好")
	}
	src, err := s.readFileRetry(ctx, s.binaryPath)
	if err != nil {
		return "", 0, zero, contract.ErrBundleInvalid.Clone().
			WithDetail("path", s.binaryPath).
			WithDetail("cause", redact(err.Error()))
	}
	if len(src) == 0 {
		return "", 0, zero, contract.ErrBundleInvalid.Clone().
			WithDetail("path", s.binaryPath).
			WithDetail("cause", "当前可执行文件为空，拒绝把空文件当成实例二进制")
	}
	sum := sha256.Sum256(src)

	dst := installedBinaryPath(dataDir, s.binaryPath)
	tmp := dst + ".new"
	prev := dst + ".previous"
	if err := s.storage.EnsureDir(ctx, filepath.Dir(dst), 0o750); err != nil {
		return "", 0, zero, err
	}
	if err := s.storage.WriteFile(ctx, tmp, src, 0o755); err != nil {
		return "", 0, zero, err
	}
	back, err := s.readFileRetry(ctx, tmp)
	if err != nil {
		return "", 0, zero, err
	}
	if !bytes.Equal(back, src) {
		return "", 0, zero, contract.ErrBundleInvalid.Clone().
			WithDetail("path", tmp).
			WithDetail("cause", "写回的二进制与源文件逐字节不一致，拒绝替换")
	}

	_, exists, err := s.storage.Stat(ctx, dst)
	if err != nil {
		return "", 0, zero, err
	}
	if exists {
		// 只在上一轮确实留下旧副本时才清：无条件 Remove 会让「升级不删数据」
		// 的判据把一次无害清理当成清除数据，也会让首次升级平白多一条删除记录。
		_, prevExists, err := s.storage.Stat(ctx, prev)
		if err != nil {
			return "", 0, zero, err
		}
		if prevExists {
			if err := s.storage.Remove(ctx, prev); err != nil {
				return "", 0, zero, err
			}
		}
		if err := s.storage.Rename(ctx, dst, prev); err != nil {
			return "", 0, zero, err
		}
	}
	if err := s.storage.Rename(ctx, tmp, dst); err != nil {
		// 替换失败必须把旧二进制放回原位，不能把实例留在没有可执行文件的状态。
		if exists {
			_ = s.storage.Rename(ctx, prev, dst)
		}
		return "", 0, zero, err
	}
	return dst, len(src), sum, nil
}

// stepSwapBinary 把当前二进制**原地替换**到数据目录，再写版本标记。
//
// 之前这一步叫 stepSwapVersion：只写一个 version 文件，注释里明确
// 写着「本实现不迁移二进制本体」。于是 `aei upgrade` 报成功，机器上跑的
// 还是解压包里的旧路径——「配了不生效」的完好样本。
// 任何一步失败都由 `rollbackUpgrade` 把 `.previous` 换回去。
func (s *Service) stepSwapBinary(r *run, dataDir, target string) error {
	return r.step(contract.StepSwapBinary, func(ctx context.Context) (string, error) {
		dst, n, sum, err := s.placeBinary(ctx, dataDir)
		if err != nil {
			return "", err
		}
		verPath := filepath.Join(dataDir, versionFile)
		if err := s.storage.WriteFile(ctx, verPath, []byte(target+"\n"), 0o644); err != nil {
			return "", err
		}
		return fmt.Sprintf("二进制已原地替换到 %s（%d 字节 / sha256 %s…）；版本标记 %s；旧二进制留在 %s 供回滚",
			dst, n, hex.EncodeToString(sum[:12]), target, dst+".previous"), nil
	})
}

// restorePreviousBinary 把 `.previous` 换回正式落点（升级失败回滚时调用）。
//
// 它不依赖备份是否开启：`--no-backup` 时 `backups.Restore` 会失败，
// 但二进制这一处仍要能退回去，否则「回滚成功」之后机器上跑的还是新包。
func (s *Service) restorePreviousBinary(ctx context.Context, dataDir string) error {
	dst := installedBinaryPath(dataDir, s.binaryPath)
	prev := dst + ".previous"
	_, exists, err := s.storage.Stat(ctx, prev)
	if err != nil {
		return err
	}
	if !exists {
		return nil // 首次替换（升级前没有 bin 目录）本就没有旧二进制
	}
	if err := s.storage.Remove(ctx, dst); err != nil {
		return err
	}
	return s.storage.Rename(ctx, prev, dst)
}

// restoreVersionMarker 把版本标记写回升级前的版本（回滚时调用）。
//
// stepSwapBinary 把它写成目标版本；只把台账退回而不改这个文件，
// 下一轮启动读到的仍是「已经升上去了」——回滚在台账里成立、在盘上不成立。
func (s *Service) restoreVersionMarker(ctx context.Context, dataDir, version string) error {
	return s.storage.WriteFile(ctx, filepath.Join(dataDir, versionFile), []byte(version+"\n"), 0o644)
}

// dropPreviousBinary 升级成功后清掉旧二进制副本。
//
// **只在有备份时清**：备份目录里已经有一份旧的 bin/aei，`--no-backup`
// 时 `.previous` 是唯一的退路，删掉等于把回滚能力一起删了。
func (s *Service) dropPreviousBinary(ctx context.Context, dataDir string) {
	_ = s.storage.Remove(ctx, installedBinaryPath(dataDir, s.binaryPath)+".previous")
}
