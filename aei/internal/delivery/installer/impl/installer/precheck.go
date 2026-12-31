package installer

import (
	"context"
	"fmt"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
	"github.com/aei/aei/internal/platform/preflight"
)

// 预检阈值。
//
// 取这两档的理由：单机形态的完整安装（二进制 + SQLite + 本地对象存储）
// 在 2 GiB 内存、5 GiB 磁盘下能跑起来并留出索引空间；低于此值不是
// "跑得慢"，是"装完就会因为写不进去而失败"，而那种失败发生在安装之后，
// 用户看到的是"装好了但用不了"
const (
	// MinMemoryBytes 可用内存基线 2 GiB。
	MinMemoryBytes int64 = 2 << 30
	// MinDiskBytes 可用磁盘基线 5 GiB。
	MinDiskBytes int64 = 5 << 30
)

// platformPkg 平台 → 6.9.7 安装包矩阵里的形态说明（用于预检详情）。
//
// **这张表的键就是平台白名单**，而 6.9.7 的矩阵只有三行。新增平台要先改
// 矩阵再改这里，顺序反过来会得到一个"预检说支持、但没有安装包"的平台
var platformPkg = map[string]string{
	"linux":   "deb / rpm / AppImage / 单文件 shell 安装器",
	"windows": "exe 安装向导 / MSI",
	"darwin":  "pkg / dmg（含签名与公证）",
}

// archOK 6.9.7 矩阵支持的架构。
var archOK = map[string]bool{
	"x86_64": true, // Linux / Windows / macOS 的 x86_64
	"arm64":  true, // Linux arm64、Apple Silicon
}

// Precheck 跑一轮环境预检（契约入口一）。
//
// 两次调用之间的差别必须只来自环境：同一入参在同一台机器上连跑两次，
// `Checks` 的 `Name` 顺序必须完全一致，只有 `Detail` / `CheckedAt` 可以不同。
// 顺序固定是刻意设计的——安装日志里的报告要能与人手里那份逐行 diff。
//
// 返回 error 对应 6.9.3 的退出码 3（命令自身执行失败），**不得被读成通过**。
func (s *Service) Precheck(ctx context.Context, req contract.PrecheckRequest) (contract.Report, error) {
	mode, ok := contract.ParseMode(string(req.Mode))
	if !ok {
		return contract.Report{}, contract.ErrBadTarget.Clone().WithDetail("field", "mode").WithDetail("value", string(req.Mode))
	}
	dataDir := strings.TrimSpace(req.DataDir)
	if dataDir == "" {
		return contract.Report{}, contract.ErrBadTarget.Clone().WithDetail("field", "data_dir")
	}
	port := req.Port
	if port <= 0 {
		port = contract.DefaultPort
	}

	pctx, cancel := context.WithTimeout(ctx, contract.PrecheckTimeout)
	defer cancel()

	// 本机采集失败 = 命令自身没跑完 = 退出码 3。
	// **绝不能当成"检查通过"**：一台采集不到任何信息的机器会因此被判成
	// 环境健康，然后装上、然后启动失败，而失败原因与"采集失败"毫无关系
	if s.host == nil {
		return contract.Report{}, contract.ErrPortUnavailable.Clone().WithDetail("port", "host")
	}
	snap, err := s.host.Snapshot(pctx, dataDir, port)
	if err != nil {
		return contract.Report{}, contract.ErrPrecheckUnavailable.Clone().WithDetail("cause", err.Error())
	}

	checks := localChecks(mode, dataDir, port, snap)
	checks = append(checks, s.externalChecks(pctx, mode)...)

	rep := contract.Report{
		Checks:    checks,
		Verdict:   contract.VerdictOf(checks),
		Mode:      mode,
		CheckedAt: s.now(),
	}
	// 自检报告本身也要合格：block 必须带修复建议。
	// 缺建议是**本组件的缺陷**，不是环境问题——所以它在这里就被拦下，
	// 而不是等用户拿着一份无处下手的报告来问
	if err := rep.Validate(); err != nil {
		s.warn(ctx, "预检产出了缺少修复建议的阻断项", "verdict", string(rep.Verdict))
		return rep, err
	}
	return rep, nil
}

// localChecks 产出本地检查项。
//
// 顺序固定：平台 → 架构 → 内存 → 磁盘 → 端口 → 数据目录。
// 前两项是"这台机器根本不是目标平台"，应当最先看到；目录可写放最后，
// 因为它是唯一一项**会被其它项影响**的（磁盘满了也会写不进）
func localChecks(mode contract.Mode, dataDir string, port int, snap HostSnapshot) []contract.Check {
	out := make([]contract.Check, 0, 6)

	// ① 平台
	if pkg, ok := platformPkg[snap.Platform]; ok {
		out = append(out, contract.Check{
			Name:   contract.CheckPlatform,
			Level:  contract.LevelOK,
			Detail: fmt.Sprintf("%s（安装包形态：%s）", snap.Platform, pkg),
		})
	} else {
		out = append(out, contract.Check{
			Name:   contract.CheckPlatform,
			Level:  contract.LevelBlock,
			Detail: fmt.Sprintf("不支持的平台：%s", snap.Platform),
			Advice: "AEI Framework 的一键安装文件只覆盖 Linux / Windows / macOS；" +
				"其它平台请用容器镜像或从源码构建（6.9.7）",
		})
	}

	// ② 架构
	if archOK[snap.Arch] {
		out = append(out, contract.Check{
			Name:   contract.CheckArch,
			Level:  contract.LevelOK,
			Detail: snap.Arch,
		})
	} else {
		out = append(out, contract.Check{
			Name:   contract.CheckArch,
			Level:  contract.LevelBlock,
			Detail: fmt.Sprintf("不支持的架构：%s", snap.Arch),
			Advice: "安装包矩阵只覆盖 x86_64 与 arm64；" +
				"其它架构请从源码构建（6.1 单二进制硬约束，无 cgo 依赖）",
		})
	}

	// ③ 内存
	switch {
	case snap.MemAvailableBytes <= 0:
		// 取不到不等于不足：macOS 没有 /proc、部分容器屏蔽了 meminfo。
		// 判成故障会误伤所有这类部署，而连通性与磁盘仍能确证
		out = append(out, contract.Check{
			Name:   contract.CheckMemory,
			Level:  contract.LevelSkip,
			Detail: "无法取得可用内存（macOS 与部分容器不暴露 meminfo），跳过容量基线",
		})
	case snap.MemAvailableBytes < MinMemoryBytes:
		out = append(out, contract.Check{
			Name:  contract.CheckMemory,
			Level: contract.LevelBlock,
			Detail: fmt.Sprintf("可用内存 %s，低于基线 %s",
				humanBytes(snap.MemAvailableBytes), humanBytes(MinMemoryBytes)),
			Advice: "关闭占用内存的进程或扩容后重试；" +
				"低于基线时装完能启动，但索引与推理会在运行期因内存不足失败",
		})
	default:
		out = append(out, contract.Check{
			Name:  contract.CheckMemory,
			Level: contract.LevelOK,
			Detail: fmt.Sprintf("可用 %s（基线 %s）",
				humanBytes(snap.MemAvailableBytes), humanBytes(MinMemoryBytes)),
		})
	}

	// ④ 磁盘
	switch {
	case snap.DataDirFreeBytes <= 0:
		out = append(out, contract.Check{
			Name:   contract.CheckDisk,
			Level:  contract.LevelWarn,
			Detail: fmt.Sprintf("无法取得 %s 的可用空间", dataDir),
			Advice: "确认数据目录所在文件系统可访问（网络盘、只读挂载常见此情形）",
		})
	case snap.DataDirFreeBytes < MinDiskBytes:
		out = append(out, contract.Check{
			Name:  contract.CheckDisk,
			Level: contract.LevelBlock,
			Detail: fmt.Sprintf("%s 可用 %s，低于基线 %s", dataDir,
				humanBytes(snap.DataDirFreeBytes), humanBytes(MinDiskBytes)),
			Advice: fmt.Sprintf("清理 %s 所在文件系统或改用 --data-dir 指向空间充足的卷"+
				"（基线 %s）", dataDir, humanBytes(MinDiskBytes)),
		})
	default:
		out = append(out, contract.Check{
			Name:  contract.CheckDisk,
			Level: contract.LevelOK,
			Detail: fmt.Sprintf("%s 可用 %s（基线 %s）", dataDir,
				humanBytes(snap.DataDirFreeBytes), humanBytes(MinDiskBytes)),
		})
	}

	// ⑤ 端口
	//
	// **占用判 warn 而不是 block**：安装时占用端口的多半是本实例自己
	// （升级、重装、服务已注册但未停）。判成 block 会让升级永远装不上，
	// 而那个失败是确定的、可自愈的误判——比放过一个真冲突糟得多。
	// 真冲突会在首次启动自检（步骤⑥ `doctor`）里以"启动失败"的形式暴露，
	// 那时它是确凿的
	if snap.PortFree {
		out = append(out, contract.Check{
			Name:   contract.CheckPort,
			Level:  contract.LevelOK,
			Detail: fmt.Sprintf("端口 %d 空闲", port),
		})
	} else {
		out = append(out, contract.Check{
			Name:   contract.CheckPort,
			Level:  contract.LevelWarn,
			Detail: fmt.Sprintf("端口 %d 已被占用", port),
			Advice: fmt.Sprintf("若占用者是本实例正在运行的服务，无需处理；"+
				"否则请用 --port 换一个端口，或停掉占用 %d 的进程", port),
		})
	}

	// ⑥ 数据目录可写
	if snap.DataDirWritable {
		detail := dataDir + " 可写"
		if !snap.DataDirExists {
			detail = dataDir + " 尚不存在，其最近的可写上级已确认（安装时创建）"
		}
		out = append(out, contract.Check{
			Name:   contract.CheckDataDir,
			Level:  contract.LevelOK,
			Detail: detail,
		})
	} else {
		out = append(out, contract.Check{
			Name:   contract.CheckDataDir,
			Level:  contract.LevelBlock,
			Detail: dataDir + " 不可写",
			Advice: "确认目录存在、当前用户对其有写权限，或用 --data-dir 指向可写目录；" +
				"容器内常见原因是挂载为只读",
		})
	}
	return out
}

// externalChecks 产出外部服务检查项（顺序固定：redis → postgres → object）。
//
// **单机形态也照跑**：未配置的服务由探针自己报 `skip`。
// 这样报告里始终能看到"这一项考虑过了，只是不适用"，
// 而不是让它从列表里消失——消失的项会被读成"没检查"，
// 而没检查与检查通过在下一次排障时是两件事
func (s *Service) externalChecks(ctx context.Context, mode contract.Mode) []contract.Check {
	if len(s.probes) == 0 {
		return nil
	}
	rep := preflight.Run(ctx, s.probes)
	out := make([]contract.Check, 0, len(rep.Checks))
	for _, r := range rep.Checks {
		c := mapPreflight(r)
		// 标准 / 规模化形态下"服务没配"是配置缺失，不是不适用：
		// 这两种形态本来就要求三类外部服务在场。
		// 单机形态反之——把它判成缺失等于逼用户去违反零外部依赖
		if mode.NeedsExternalServices() && c.Level == contract.LevelSkip {
			c.Level = contract.LevelWarn
			c.Detail = strings.TrimSpace(c.Detail + "（当前形态需要该服务，未配置）")
			if c.Advice == "" {
				c.Advice = fmt.Sprintf("为 %s 形态配置 %s，或改用 --profile single", mode, r.Name)
			}
		}
		out = append(out, c)
	}
	return out
}

// mapPreflight 把平台层自检结论映射成本组件的检查项。
//
// **一对一，不做任何折叠**：`skip` 不能变 `ok`（那是"没查过也记成通过"），
// `error` 不能变 `warn`（那是把"不得启动"降级成"可以启动"）。
// 映射是纯函数，因此这两条能被单测钉死；写成内联分支之后就只剩注释在守
func mapPreflight(r preflight.Result) contract.Check {
	c := contract.Check{
		Name:   r.Kind,
		Detail: r.Detail,
		Advice: r.Advice,
	}
	switch r.Status {
	case preflight.StatusOK:
		c.Level = contract.LevelOK
	case preflight.StatusWarn:
		c.Level = contract.LevelWarn
	case preflight.StatusSkip:
		c.Level = contract.LevelSkip
	default:
		// 含 StatusError 与任何未定义取值：一律按最坏处理
		c.Level = contract.LevelBlock
		if strings.TrimSpace(c.Advice) == "" {
			c.Advice = "检查 " + r.Name + " 的连通性与配置（连接串、凭据、网络策略）后重试"
		}
	}
	if v := strings.TrimSpace(r.Version); v != "" && c.Level == contract.LevelOK {
		c.Detail = strings.TrimSpace(c.Detail + "（" + v + "）")
	}
	if t := strings.TrimSpace(r.Target); t != "" {
		// Target 由探针自行脱敏，这里只做拼接
		c.Detail = strings.TrimSpace(c.Detail + " @ " + t)
	}
	return c
}

// humanBytes 把字节数转成便于阅读的单位（保留一位小数）。
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
