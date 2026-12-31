package installer

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

// HostSnapshot 是本机环境的一次采集结果。
//
// **只放事实，不放结论**：阈值判定、修复建议、以及"这一项该不该算阻断"
// 全部留在 `precheck.go` 里。分开的理由是可测性——把判定写进采集之后，
// 「磁盘不足会阻断安装」这条只能靠真的把磁盘写满来验
type HostSnapshot struct {
	// Platform 平台（`linux` / `windows` / `darwin`）。
	Platform string
	// Arch 架构（已归一化为 `x86_64` / `arm64`，见 `normalizeArch`）。
	Arch string
	// MemAvailableBytes 系统可用内存；**0 表示取不到**（不是"没有内存"）。
	MemAvailableBytes int64
	// DataDirFreeBytes 数据目录所在文件系统的可用字节；**0 表示取不到**。
	DataDirFreeBytes int64
	// DataDirExists 数据目录是否已存在。
	DataDirExists bool
	// DataDirWritable 数据目录是否可写（不存在时看最近的已存在祖先）。
	DataDirWritable bool
	// PortFree 端口是否空闲。
	PortFree bool
}

// HostProbe 采集本机环境。
//
// 为什么是端口而不是直接调 `runtime.GOOS` / `os.Stat`：预检的每一项都要能在
// 测试里注入一个确定的答案。否则「`block` 会中止安装」这条验收标准，
// 只能靠把磁盘真的写满、把端口真的占掉来验——而那条测试没人会天天跑，
// 于是它等于没有
type HostProbe interface {
	Snapshot(ctx context.Context, dataDir string, port int) (HostSnapshot, error)
}

// LocalHost 是 `HostProbe` 的生产实现。
type LocalHost struct {
	// ProbeTimeout 端口探测的连接超时（默认 300ms）。
	//
	// 不设超时的话，一个被防火墙 DROP 的端口会让预检卡到 30s 整体的超时，
	// 而它其实只需要回答"有没有人在听"
	ProbeTimeout time.Duration
}

// Snapshot 采集本机环境。
//
// 三项采集互相独立、互不阻断：某一项取不到时只把对应字段留零并记录在
// `Detail` 里（由 `precheck.go` 转成 `skip`），**不让采集失败变成一次
// 采集不了任何东西的失败**——预检要的是全量报告，不是第一个错就停
func (h LocalHost) Snapshot(ctx context.Context, dataDir string, port int) (HostSnapshot, error) {
	snap := HostSnapshot{
		Platform: runtime.GOOS,
		Arch:     normalizeArch(runtime.GOARCH),
	}

	// 内存：取不到就留 0（→ skip），不当故障
	if v, err := systemFreeMemory(); err == nil {
		snap.MemAvailableBytes = v
	}

	// 目录：存在性 → 可写性（不存在时向上找最近的已存在祖先）
	dir := filepath.Clean(dataDir)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		snap.DataDirExists = true
		snap.DataDirWritable = dirWritable(dir)
	} else {
		snap.DataDirWritable = dirWritable(nearestExisting(dir))
	}
	// 磁盘：优先问数据目录，目录不存在时问它最近的已存在祖先
	if v, err := diskFree(dir); err == nil {
		snap.DataDirFreeBytes = v
	} else if v, err := diskFree(nearestExisting(dir)); err == nil {
		snap.DataDirFreeBytes = v
	}

	// 端口：不设 port 视为不检查
	snap.PortFree = portFree(ctx, port, h.ProbeTimeout)
	return snap, nil
}

// normalizeArch 把 Go 的架构名归一化为 6.9.7 安装包矩阵里的写法。
//
// 矩阵写的是 `x86_64` / `arm64`，而 `runtime.GOARCH` 给的是 `amd64` / `arm64`。
// 不归一化的话，预检会在一台完全支持的机器上报"架构不支持"——
// 因为它在拿 `amd64` 去比一张写着 `x86_64` 的表
func normalizeArch(a string) string {
	switch a {
	case "amd64", "x86_64":
		return "x86_64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return a
	}
}

// dirWritable 判断目录是否可写（按"能不能在里面建一个临时文件"判）。
//
// 不用 `os.Access`：Windows 上没有这个语义，而且"权限位说可写"与
// "真的能写进去"在容器挂载、只读文件系统、配额耗尽这三种情况下会分叉
func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	f, err := os.CreateTemp(dir, ".aei-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// nearestExisting 向上找最近的已存在目录（到根为止）。
func nearestExisting(dir string) string {
	for {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir || parent == "" {
			return dir
		}
		dir = parent
	}
}

// portFree 判断端口空闲。
//
// **只探测、不占用**：`Listen` 之后立刻关掉。这中间有一个极短的空窗，
// 但安装器不处理并发抢端口——那由服务注册后的首次启动去撞，
// 而那时失败是确凿的、会走回滚
func portFree(ctx context.Context, port int, timeout time.Duration) bool {
	if port <= 0 {
		return true
	}
	if timeout <= 0 {
		timeout = 300 * time.Millisecond
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err == nil {
		_ = conn.Close()
		return false // 有人在听 → 被占用
	}
	return true
}
