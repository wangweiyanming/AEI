//go:build !windows

package installer

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// 非 Windows 侧的两项系统信息采集。
//
// 内存读 `/proc/meminfo` 的 `MemAvailable`（Linux 3.14+）；macOS 没有 `/proc`，
// 于是取不到、返回错误，由上层转成 `skip`——**取不到不等于不足**，
// 把它判成故障会误伤所有 macOS 部署。
//
// 磁盘用 `Statfs`（Linux 与 macOS 都有），取 `Bavail`（非特权用户可用块数）
// 而不是 `Bfree`：装东西的是普通用户，管理员能用的空间不等于它能用的
func systemFreeMemory() (int64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			break
		}
		kb, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			return 0, err
		}
		return kb * 1024, nil
	}
	return 0, os.ErrNotExist
}

// diskFree 返回路径所在文件系统的可用字节数。
func diskFree(path string) (int64, error) {
	if path == "" {
		return 0, syscall.EINVAL
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
