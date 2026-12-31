//go:build windows

package installer

import (
	"syscall"
	"unsafe"
)

// Windows 侧的两项系统信息采集：可用物理内存与磁盘可用空间。
//
// 为什么用 syscall 而不是引入第三方库：6.1 的「单二进制硬约束」要求
// **免 cgo**、零外部依赖。这里调的两个都是 kernel32 的稳定导出，
// 与 cgo 无关，也不进依赖树
var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetDiskFreeSpaceExW  = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// memoryStatusEx 对应 MEMORYSTATUSEX（共 64 字节）。
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// systemFreeMemory 返回可用物理内存字节数。
func systemFreeMemory() (int64, error) {
	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	if r == 0 {
		return 0, err
	}
	return int64(m.AvailPhys), nil
}

// diskFree 返回路径所在卷的可用字节数。
//
// 用 `GetDiskFreeSpaceExW` 而不是 `GetDiskFreeSpaceW`：后者受 2GB/簇 限制，
// 在容量大的卷上会给出错误结果
func diskFree(path string) (int64, error) {
	if path == "" {
		return 0, syscall.EINVAL
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var freeForCaller, totalBytes, totalFree uint64
	r, _, err := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeForCaller)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		return 0, err
	}
	return int64(freeForCaller), nil
}
