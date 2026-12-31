// Package contract 定义 **C30 安装与部署管理器**（Installer & Deployment Manager）
// 的接口契约。
//
// 契约来源：设计文档 5.19（组件契约卡）+ 6.9+ 5.14（统一错误结构）。
//
//   - 职责：产出并承载**一键安装文件**：Linux（deb / rpm / AppImage / 单文件
//     shell）、Windows（exe 向导 / MSI）、macOS（pkg / dmg，含签名与公证）；
//     负责环境预检、目录与凭据初始化、可选资产下载、服务注册、首次启动引导；
//     同一入口支持 `single` / `standard` / `scale` 三种形态，并支撑离线交付
//   - 对外接口：`Precheck / Install / Upgrade / Uninstall / BundleExport /
//     BundleImport`；安装类为长任务，转异步 + 进度事件
//   - 错误码：`INS-400-001` 目标路径非法或不可写／`INS-422-002` 环境预检未通过／
//     `INS-409-003` 已存在安装实例且未指定升级／`INS-404-004` 离线包缺失或
//     校验值不符／`INS-503-005` 服务注册失败或依赖下载不可用
//   - 超时：预检 30s；安装 900s（离线导入 1800s）。**安装与升级绝不自动重试**
//     ——失败先回滚到已知状态，再由人确认；下载类可重试 3 次
//   - 降级：预检 `block` 一律中止并给出**可执行的修复建议**，不做带病安装；
//     安装中途失败按 `rollback_ref` 回滚，**不留半装状态**；升级前自动备份；
//     **卸载默认保留数据**；**安装过程不写任何明文凭据**
//   - 指标：aei_install_total / aei_install_fail_total / aei_install_duration_ms /
//     aei_install_rollback_total / aei_install_bundle_bytes
//   - 版本：契约 v1。三种形态共用同一份二进制与同一套配置模型；
//     安装包矩阵见 6.9.7；离线包格式与 `aei bundle` 一致
//
// # 三条边界，决定了本组件的全部形状
//
// 一、**C30 不持有第二套预检**。6.9.3 的自检内核已经在 `internal/platform/preflight`
// 里（三类外部服务探针 + 版本基线 + 退出码语义），C30 只做两件事：**补上本地检查项**
// （平台、架构、内存、磁盘、端口、目录可写）与**把结论聚合成一个 verdict**。
// 另写一套检查之后，「`aei doctor` 说能跑」与「安装器说能跑」就会是两份独立结论，
// 而它们不一致的那天，用户看到的是"装完了但启动不了"。
//
// 二、**安装不产生授权动作**。这条不能靠"我们没有写激活逻辑"来守——
// 那种守法的有效期只到下一个提需求的人。本组件把它落成一件可验证的事：
// **离线路径上一次出站请求都没有**。`Profile.Offline=true` 时实现不得触碰
// `Downloader`（见 `Profile` 的注释），而"完全离线也能装成功"本身就是
// "安装不依赖任何在线校验、激活或用量回传"的**充分证据**——只要有一处需要
// 联网确认，离线安装就必失败。
//
// 三、**打包工具链在构建期，不进运行时**（6.1 的「单二进制硬约束」）。
// `BundleExport` 产出的是**离线交付包**（制品 + 清单 + 校验值），不是平台安装包。
// 这条落成 `ArtifactKind` 的六个取值：`deb` / `msi` / `pkg` 根本不在枚举里，
// 因此"在运行时打安装包"不是被禁止，而是**没有对应的类型可以表达**。
//
// # 与 C33 的关系
//
// 安装完成后 6.9.7 步骤⑥要求"直接进入用户站点的注册 / 登录页"。C30 **不渲染任何页面**，
// 它只打印访问地址并交接给 C33——安装器一旦开始做界面，就会长出第二套注册流程。
package contract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C30"

// Domain 错误码域。
const Domain = "INS"

// 契约卡定义的错误码（五枚）。
var (
	// ErrBadTarget 目标路径非法或不可写。
	//
	// **必须排在整条判定链的最前面**：一个非法的 `data_dir` 会让后面的预检
	// 去 stat 一个不存在的目录，产出一份看起来很像"环境有问题"的报告——
	// 而真正的问题只是路径写错了。用户按那份报告的修复建议去改环境，
	// 改到天亮也不会成功。
	//
	// 这个码同时承担 `--purge` 缺二次确认的拒绝（见 `PurgeToken`）：
	// 两者都是"你给的参数不对"，且都必须在**动任何数据之前**生效
	ErrBadTarget = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "目标路径非法或不可写").AsRetryable(false)

	// ErrPrecheckBlocked 环境预检未通过（平台、架构、端口占用或依赖缺失）。
	//
	// **不做带病安装**：`verdict=block` 即中止。这条的价值不在"拦住"，
	// 而在"拦住之后给出的那份报告里，每一条 `block` 都带着可执行的修复建议"——
	// 没有建议的 block 只是把用户丢在原地（见 `ErrCheckWithoutAdvice`）
	ErrPrecheckBlocked = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "环境预检未通过").AsRetryable(false)

	// ErrInstanceExists 已存在安装实例且未指定升级。
	//
	// **409 而不是 400**：参数本身没错，是"这台机器上已经装过了"这个状态
	// 让这次调用不成立。409 指向的是 `Upgrade` 那条路，而 400 会让调用方
	// 以为改改参数就能再装一次——于是重复安装，而 6.9.7 的验收标准是
	// **重复安装不破坏既有数据**
	ErrInstanceExists = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "已存在安装实例且未指定升级").AsRetryable(false)

	// ErrBundleInvalid 离线包缺失或校验值不符。
	//
	// **不提供"跳过校验"的降级选项**。注意它与
	// `BundleImportRequest.VerifySignature=false` 不是同一件事：
	// 那个开关只放弃**签名**（离线环境未必有公钥），**校验值永远要验**。
	// 把两者合成一个开关是最自然的误读，而那个误读正好等于
	// 文档明令禁止的那个降级选项
	ErrBundleInvalid = errors.New(errors.NewCode(Domain, errors.NotFound, 4), "离线包缺失或校验值不符").AsRetryable(false)

	// ErrRegistrationFailed 服务注册失败或依赖下载不可用。
	//
	// **注册失败必须回滚**：注册是安装的最后一次写入，
	// 它失败之后系统里留下的是一个"文件都在、但开不了机"的目录。
	// 把它记成"装好了但没注册"等于把一个半装状态留给用户
	ErrRegistrationFailed = errors.New(errors.NewCode(Domain, errors.Unavailable, 5), "服务注册失败或依赖下载不可用").AsRetryable(true)
)

// 工程补充错误码（八枚）。
//
// 为什么补：五枚契约码只覆盖"用户会看到哪一类结论"，而 C30 有相当一部分职责是
// **区分"哪一种失败"**——实例不存在与实例已存在、版本相同与版本冲突、
// 回滚成功与回滚也失败，这些在排障时的处置完全不同，合成一码之后
// 安装日志里只会留下一句含糊的"安装失败"。
var (
	// ErrInstanceNotFound 没有可操作的安装实例。
	//
	// 与 `ErrInstanceExists` 成对：升级与卸载都要求"已经装过"，
	// 而在一台没装过的机器上跑 `Upgrade` 是照着别人的排障文档操作的常见结果。
	// 报"没有实例"能让他立刻意识到走错了机器，报"升级失败"只会让他继续查
	ErrInstanceNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 6), "没有可操作的安装实例").AsRetryable(false)

	// ErrSameVersion 目标版本与当前版本相同。
	//
	// 401 / 409 之争在这里又一次出现：这不是参数错误，是状态里已经满足了目标。
	// 报 400 会让脚本化的重复部署一直重试同一个动作
	ErrSameVersion = errors.New(errors.NewCode(Domain, errors.Conflict, 7), "目标版本与当前版本相同").AsRetryable(false)

	// ErrRollbackFailed 回滚失败——系统停在半装状态，须人工介入。
	//
	// **不可重试，尽管它是 503 类别**。类别默认可重试（`Unavailable` 的默认
	// 是可重试），但在这里重试的语义完全错了：重试就是在一个已经被回滚到
	// 一半的目录上再装一次。这正是 旧C65 那条"可重试性由最后一个结论决定、
	// 不由类别决定"的同一件事，因此这里显式覆盖为 false
	ErrRollbackFailed = errors.New(errors.NewCode(Domain, errors.Unavailable, 8), "回滚失败，系统停在半装状态，须人工介入").AsRetryable(false)

	// ErrPlaintextCredential 凭据不是 `vault://` 引用，本组件拒绝写入。
	//
	// 为什么是**拒绝**而不是"原样写进去并告警"：6.9.7 步骤③要求
	// **安装过程不落任何明文**，而安装日志会被打包进工单、贴进聊天窗口。
	// 告警之后继续写，泄露已经发生了
	ErrPlaintextCredential = errors.New(errors.NewCode(Domain, errors.Unprocessable, 9), "凭据必须是 vault:// 引用，明文本组件不写").AsRetryable(false)

	// ErrCheckWithoutAdvice 预检产出了 `block` 但没有给出修复建议。
	//
	// 这是**本组件自身的缺陷**，不是环境问题：6.9.3 要求 doctor 输出
	// 可执行的修复建议，而一条没有建议的 block 会把用户留在原地。
	// 单列一码的目的是——它出现在日志里时，应当被当成 C30 的 bug 来修，
	// 而不是被当成一次环境故障去排查
	ErrCheckWithoutAdvice = errors.New(errors.NewCode(Domain, errors.Unprocessable, 10), "预检结论缺少修复建议（本组件缺陷）").AsRetryable(false)

	// ErrTaskNotFound 进度任务不存在或已结束。
	ErrTaskNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 11), "进度任务不存在或已结束").AsRetryable(false)

	// ErrPrecheckUnavailable 预检无法完成（本机信息采集失败）。
	//
	// **对应 6.9.3 的退出码 3，且绝不可读成"检查通过"**：
	// 它与 `ErrPrecheckBlocked` 是两件完全不同的事——后者是"查了，环境不行"，
	// 前者是"压根没查成"。合成一句之后，一台采集不到磁盘信息的机器
	// 会被判成"环境健康"，然后装上、然后启动失败
	ErrPrecheckUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 12), "预检无法完成（命令自身执行失败，不得视为通过）").AsRetryable(false)

	// ErrPortUnavailable 必需端口未装配（detail 点名是哪一个）。
	//
	// 与 C16「每端口一枚 503」不同，这里只留一枚：C30 的端口全是
	// **本机能力**（台账、目录、凭据、账号、注册、备份），缺哪个的处置
	// 完全一样——装配没接好，先别装。逐项点名交给 `Detail` 与健康报告，
	// 而不是靠码的个数
	ErrPortUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 13), "必需端口未装配").AsRetryable(false)

	// ErrUpgradeRequiresReinstall 跨代升级不受支持（1.0 之前的实例）。
	//
	// **为什么单独一个码**：它既不是「环境不行」（修好环境就能重跑），
	// 也不是「实例不存在」（换个目录就行），而是**这套数据本身不能走连续迁移**。
	// 合成 INS-422-002 会让调用方拿着修环境的建议反复重试；合成 INS-503
	// 又会让「明确不可做」看起来像「暂时不可用、稍后再试」。
	// 拒绝必须发生在任何写入之前，且 `advice` 给的是导出数据后重装的路径。
	ErrUpgradeRequiresReinstall = errors.New(errors.NewCode(Domain, errors.Unprocessable, 14), "跨代升级不受支持，须导出数据后重装").AsRetryable(false)
)

// DefaultMode 是 6.9.7 步骤②要求的默认形态。
//
// **默认值不是"什么都不填"，而是"填了空等于填了 `single`"**：
// 前者无法被检查，后者能在 `Profile.Validate` 里被检查一次。
// 安装器的默认值会被无人值守脚本继承，一个"靠调用方自己填"的默认值
// 在批量分发时等于没有默认值。
const DefaultMode = ModeSingle

// FallbackLocale 是取词缺失时的兜底语言（C29 的默认语言同值）。
const FallbackLocale = "zh-Hans"

// 超时与重试。
const (
	// PrecheckTimeout 预检 30s（6.9 契约卡）。
	PrecheckTimeout = 30 * time.Second
	// InstallTimeout 安装 900s。
	InstallTimeout = 15 * time.Minute
	// BundleImportTimeout 离线导入 1800s。
	BundleImportTimeout = 30 * time.Minute
	// UpgradeTimeout 升级 900s（升级要让出时间给备份与迁移）。
	UpgradeTimeout = 15 * time.Minute
	// UninstallTimeout 卸载 300s。
	UninstallTimeout = 5 * time.Minute
	// QueryTimeout 查询类 2s。
	QueryTimeout = 2 * time.Second

	// DownloadRetries 下载类重试 3 次。
	//
	// **只有下载类可重试**。安装与升级的重试由人发起（6.9 契约卡）：
	// 两者都会写盘，自动重试等于在一个已知半装的目录上再写一次
	DownloadRetries = 3
)

// Mode 部署形态。
//
// **三种形态共用同一份二进制与同一套配置模型**——形态只改变"装哪些东西、
// 连哪些外部服务"，不改变二进制、不改变配置结构、也不改变预检内核。
// 一旦形态开始影响判定逻辑，就是第二个产品而不是同一产品的三种部署方式。
type Mode string

// 冻结枚举：三值。新增形态须走 5.12 的六步流程，不是加一个字符串常量。
const (
	// ModeSingle 单机模式：单二进制 + SQLite + 本地存储，**零外部依赖**。
	ModeSingle Mode = "single"
	// ModeStandard 标准模式：core + worker + PostgreSQL + Redis + 对象存储。
	ModeStandard Mode = "standard"
	// ModeScale 规模化模式：Kubernetes 部署，多副本、PVC、Ingress。
	ModeScale Mode = "scale"
)

// Valid 判定形态是否合法。
func (m Mode) Valid() bool {
	switch m {
	case ModeSingle, ModeStandard, ModeScale:
		return true
	default:
		return false
	}
}

// NeedsExternalServices 该形态是否依赖三类独立外部服务。
//
// 供预检取探针子集用。**子集只决定"查哪些"，不决定"怎么判"**——
// 聚合与退出码逻辑始终只有一份（见 `Report`）。
func (m Mode) NeedsExternalServices() bool {
	return m == ModeStandard || m == ModeScale
}

// ParseMode 解析形态；空串取默认值 `single`。
func ParseMode(s string) (Mode, bool) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return DefaultMode, true
	}
	m := Mode(t)
	return m, m.Valid()
}

// CheckLevel 是单项预检的结论。
//
// **四值而不是 `ok:bool`**：6.9.3 的自检有三个有意义的结论——
// 通过、警告（不影响启动）、不适用（单机形态下的外部服务），外加阻断。
// 用布尔表达时 `skip` 无处安放，而它一旦被折叠成 `true` 或 `false` 都会出错：
// 折叠成 `true` 是"没查过也记成通过"，
// 折叠成 `false` 是"把单机形态的零外部依赖判成故障"。
type CheckLevel string

// 冻结枚举：四值，与 `internal/platform/preflight.Status` 一一对应。
const (
	// LevelOK 通过。
	LevelOK CheckLevel = "ok"
	// LevelWarn 警告：不影响启动，须记录并在下次维护窗口处理（退出码 1）。
	LevelWarn CheckLevel = "warn"
	// LevelSkip 不适用（单机形态下的外部服务）。**不计入结论**。
	LevelSkip CheckLevel = "skip"
	// LevelBlock 阻断：不得启动 / 不得对外服务（退出码 2）。
	LevelBlock CheckLevel = "block"
)

// Severity 给出严重程度序，用于取"最坏结论"与聚合。
//
// `skip` 的序**低于** `ok`：它表示"这一项考虑过了、但不适用"，
// 在取最坏值时绝不能因为它而抬高结论。
func (l CheckLevel) Severity() int {
	switch l {
	case LevelSkip:
		return 0
	case LevelOK:
		return 1
	case LevelWarn:
		return 2
	case LevelBlock:
		return 3
	default:
		// 未定义的取值按最坏处理：宁可误报，不可漏报
		return 3
	}
}

// Verdict 是一轮预检的总结论（契约卡 `verdict*(ok|warn|block)`）。
type Verdict string

// 冻结枚举：三值。
const (
	// VerdictOK 全部通过（或仅有不适用项）。
	VerdictOK Verdict = "ok"
	// VerdictWarn 有警告但可安装。
	VerdictWarn Verdict = "warn"
	// VerdictBlock 有阻断项，**一律中止**。
	VerdictBlock Verdict = "block"
)

// Check 是一项预检结果。
type Check struct {
	// Name 检查项名（取值见 `CheckName*` 常量）。
	Name string `json:"name"`
	// Level 结论（四值）。
	Level CheckLevel `json:"level"`
	// Detail 人可读结论。**必须已脱敏**——
	// 它会进安装日志与工单，回显连接串里的口令即泄露。
	Detail string `json:"detail,omitempty"`
	// Advice 可执行的修复建议。
	//
	// **`LevelBlock` 时必填**：没有建议的阻断只是把用户丢在原地。
	// 这条由 `Report.Validate` 强制检查，缺一条即 `ErrCheckWithoutAdvice`
	Advice string `json:"advice,omitempty"`
}

// Blocking 这一项是否构成阻断。
//
// **必须先判 `skip`**：把不适用项读成阻断，单机形态在标准模式下永远装不上。
func (c Check) Blocking() bool {
	return c.Level == LevelBlock
}

// Report 是一轮预检的汇总（契约卡 `Report{ checks[], verdict* }`）。
type Report struct {
	// Checks 全部检查项，**顺序固定**（本地项在前、外部服务在后），
	// 让同一台机器两次运行的报告可以直接 diff。
	Checks []Check `json:"checks"`
	// Verdict 总结论。
	Verdict Verdict `json:"verdict"`
	// Mode 本轮预检针对的形态。
	Mode Mode `json:"mode,omitempty"`
	// CheckedAt 检查时刻。
	CheckedAt time.Time `json:"checked_at"`
}

// CountByLevel 统计各结论数量，供摘要行输出。
func (r Report) CountByLevel() map[CheckLevel]int {
	m := make(map[CheckLevel]int, 4)
	for _, c := range r.Checks {
		m[c.Level]++
	}
	return m
}

// Blockers 返回全部阻断项（顺序保持与 `Checks` 一致）。
func (r Report) Blockers() []Check {
	out := make([]Check, 0, 2)
	for _, c := range r.Checks {
		if c.Blocking() {
			out = append(out, c)
		}
	}
	return out
}

// ExitCode 把报告映射为 6.9.3 的退出码（0/1/2）。
//
// **退出码 3 不在这里**：它表示"doctor 自己没跑完"，由 `Precheck` 返回
// error 来表达。把"跑不动"和"检查不通过"混成一码，会让 CI 把一次
// 自检崩溃误判成环境健康——这是 6.9.3 专门写了一段来避开的事。
func (r Report) ExitCode() int {
	switch r.Verdict {
	case VerdictBlock:
		return 2
	case VerdictWarn:
		return 1
	default:
		return 0
	}
}

// VerdictOf 由检查项聚合出总结论。
//
// **聚合只看 `Level`，不看 `Blocking()`**：`Blocking()` 是给调用方判
// "要不要中止"用的便捷方法，聚合需要的是完整序。
func VerdictOf(checks []Check) Verdict {
	worst := 0
	for _, c := range checks {
		if s := c.Level.Severity(); s > worst {
			worst = s
		}
	}
	switch worst {
	case LevelBlock.Severity():
		return VerdictBlock
	case LevelWarn.Severity():
		return VerdictWarn
	default:
		return VerdictOK
	}
}

// Validate 检查报告的完整性。
//
// 唯一一条硬要求：**每一条 `block` 都必须带修复建议**。
// 这条被放进契约而不是实现，是因为它同时约束两处——C30 自己的本地检查项，
// 以及从 preflight 映射过来的外部服务项。只在一处检查，另一处迟早漏。
func (r Report) Validate() error {
	for _, c := range r.Checks {
		if c.Level == LevelBlock && strings.TrimSpace(c.Advice) == "" {
			return ErrCheckWithoutAdvice.WithDetail("check", c.Name)
		}
	}
	return nil
}

// 本地预检项名（固定取值，便于聚合与日志 diff）。
//
// **只列 C30 自己做的本地检查**：外部服务三项由 `preflight` 提供，
// 项名沿用它的 `Kind`（`redis` / `postgres` / `object`）。
const (
	// CheckPlatform 平台（linux / windows / darwin）。
	CheckPlatform = "platform"
	// CheckArch 架构（x86_64 / arm64）。
	CheckArch = "arch"
	// CheckMemory 可用内存。
	CheckMemory = "memory"
	// CheckDisk 可用磁盘。
	CheckDisk = "disk"
	// CheckPort 端口占用。
	CheckPort = "port"
	// CheckDataDir 数据目录可写。
	CheckDataDir = "data-dir"
)

// StepName 是安装流程里的步骤名（**冻结枚举，十五值**）。
//
// 为什么步骤名要冻结：`PlanUpgrade` / `PlanInstall` / `PlanUninstall` 都是
// 按名字挑步骤的，而"升级不能删数据"这条验收标准唯一能被结构化的做法是——
// **清除数据的步骤名根本不在升级的允许集合里**（见 `StepAllowed`）。
// 用自由字符串的话，写错一个名字就是一次静默跳过，或者更糟：
// 一次本不该出现在升级路径上的清除
type StepName string

// 冻结枚举：十五值。
const (
	// StepPrecheck 环境预检。
	StepPrecheck StepName = "precheck"
	// StepResolveInstance 判定安装实例（存在 / 不存在 / 半装）。
	StepResolveInstance StepName = "resolve-instance"
	// StepInitDirs 建数据目录。
	StepInitDirs StepName = "init-dirs"
	// StepInitSchema 初始化库并执行迁移。
	StepInitSchema StepName = "init-schema"
	// StepInitAdmin 生成首个管理员账号。
	StepInitAdmin StepName = "init-admin"
	// StepInitCredentials 凭据初始化（**只写 `vault://` 引用**）。
	StepInitCredentials StepName = "init-credentials"
	// StepFetchAssets 可选资产（嵌入模型等）。
	StepFetchAssets StepName = "fetch-assets"
	// StepRegisterService 服务注册并设为开机自启。
	StepRegisterService StepName = "register-service"
	// StepBackup 备份（升级前置）。
	StepBackup StepName = "backup"
	// StepSwapBinary 替换进程 / 二进制。
	StepSwapBinary StepName = "swap-binary"
	// StepMigrate 数据迁移。
	StepMigrate StepName = "migrate"
	// StepDoctor 首次启动自检。
	StepDoctor StepName = "doctor"
	// StepRollback 回滚到 `rollback_ref`。
	StepRollback StepName = "rollback"
	// StepUnregisterService 注销服务。
	StepUnregisterService StepName = "unregister-service"
	// StepPurgeData 清除数据（**只在卸载且 `purge_data=true` 时出现**）。
	StepPurgeData StepName = "purge-data"
)

// Op 是本组件支持的六类操作。
type Op string

// 冻结枚举：六值。
const (
	OpPrecheck     Op = "precheck"
	OpInstall      Op = "install"
	OpUpgrade      Op = "upgrade"
	OpUninstall    Op = "uninstall"
	OpBundleExport Op = "bundle-export"
	OpBundleImport Op = "bundle-import"
)

// StepAllowed 判定某个步骤能不能出现在某类操作的流程里。
//
// 这张表是本组件最重要的**结构性约束**之一，它把三条验收标准变成了
// 不可能被违反的类型关系：
//
//   - **升级不删数据**：`StepPurgeData` 不在 `OpUpgrade` 的允许集合里。
//     升级路径上根本没有一个"清除数据目录"的动作可以调
//   - **卸载默认保留数据**：`StepPurgeData` 只在 `OpUninstall` 下允许，
//     而 `UninstallRequest.PurgeData` 默认 `false`——两个条件同时成立才出现
//   - **安装不改既有数据**：`OpInstall` 不允许 `StepMigrate` / `StepSwapBinary`，
//     它只能建，不能改
//
// 回滚是唯一的跨操作步骤：三类写操作（安装 / 升级 / 卸载）都可能需要它。
func StepAllowed(op Op, name StepName) bool {
	switch op {
	case OpInstall:
		switch name {
		case StepPrecheck, StepResolveInstance, StepInitDirs, StepInitSchema,
			StepInitAdmin, StepInitCredentials, StepFetchAssets,
			StepRegisterService, StepDoctor, StepRollback:
			return true
		}
	case OpUpgrade:
		switch name {
		case StepPrecheck, StepResolveInstance, StepBackup, StepSwapBinary,
			StepMigrate, StepRegisterService, StepDoctor, StepRollback:
			return true
		}
	case OpUninstall:
		switch name {
		case StepPrecheck, StepResolveInstance, StepUnregisterService,
			StepPurgeData, StepRollback:
			return true
		}
	case OpBundleExport, OpBundleImport, OpPrecheck:
		// 离线包与预检不产生写步骤：它们要么只读，要么只搬文件。
		// 让它们也有"步骤"会诱使实现把解包写成安装
		return false
	}
	return false
}

// StepStatus 是单个步骤的状态。
type StepStatus string

// 冻结枚举：六值。
const (
	StepPending    StepStatus = "pending"
	StepRunning    StepStatus = "running"
	StepSucceeded  StepStatus = "succeeded"
	StepFailed     StepStatus = "failed"
	StepSkipped    StepStatus = "skipped"
	StepRolledBack StepStatus = "rolled_back"
)

// Terminal 是否为终态。
//
// **`failed` 是终态**：它在等回滚或等人，而不是在等下一次尝试——
// 安装器不自动重试（6.9 契约卡）。
func (s StepStatus) Terminal() bool {
	switch s {
	case StepSucceeded, StepFailed, StepSkipped, StepRolledBack:
		return true
	default:
		return false
	}
}

// Step 是一个执行步骤的结果。
type Step struct {
	// Name 步骤名（`StepName` 取值）。
	Name StepName `json:"name"`
	// Status 状态。
	Status StepStatus `json:"status"`
	// Detail 人可读说明。
	//
	// **不得拼接任何凭据内容**：安装日志会被打包进工单。
	// 首个管理员的初始口令只经 `Result.AdminSecret` 传出一次（见该字段）
	Detail string `json:"detail,omitempty"`
	// StartedAt / EndedAt 起止时刻（未执行时为零值）。
	StartedAt time.Time `json:"started_at,omitempty"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
	// Err 失败原因（已脱敏）；成功时为空。
	Err string `json:"error,omitempty"`
}

// Result 是一次安装 / 升级 / 卸载 / 导入的结果（契约卡
// `Result{ ok*, mode*, version*, steps[], rollback_ref? }`）。
type Result struct {
	// OK 是否成功。
	//
	// **恒等于 `err == nil`**：这是实现必须保证的一致性。把"部分成功"
	// 记成 `ok=true` 之后，调用方就没有任何字段能看出这次装坏了——
	// 而 `rollback_ref` 的存在恰恰说明"发生过写入、且可能需要回滚"
	OK bool `json:"ok"`
	// Op 本次操作。
	Op Op `json:"op"`
	// Mode 形态。
	Mode Mode `json:"mode,omitempty"`
	// Version 本次操作的版本（安装时为装入的版本，升级时为目标版本）。
	Version string `json:"version,omitempty"`
	// Steps 全部步骤（**含失败的与回滚的**）。
	//
	// 失败时也必须完整返回：排障要看的是"走到第几步、哪一步失败的"，
	// 只返回一个错误码等于让用户去翻日志
	Steps []Step `json:"steps"`
	// RollbackRef 回滚锚点（指向备份与迁移回滚脚本）。
	//
	// **必须在第一次写入之前生成**：等到失败时才生成，那时已经没有
	// "安装前的状态"可以指了
	RollbackRef string `json:"rollback_ref,omitempty"`
	// TaskID 进度任务标识（长任务用）。
	TaskID string `json:"task_id,omitempty"`
	// AdminSecret 首个管理员的初始口令——**只在此字段出现一次**。
	//
	// 为什么不放进 `Steps[].Detail`：步骤详情会进安装日志、进工单、
	// 进聊天窗口。6.9.7 步骤③要求"安装过程不落任何明文"，而
	// "展示一次给用户看"与"写进日志"是两件事：前者是必要的，后者是泄露。
	// 单列一个字段之后，脱敏规则就只需要照顾这一个点
	AdminSecret string `json:"admin_secret,omitempty"`
}

// StepOf 按名字取一个步骤（不存在时返回 false）。
func (r Result) StepOf(name StepName) (Step, bool) {
	for _, s := range r.Steps {
		if s.Name == name {
			return s, true
		}
	}
	return Step{}, false
}

// HasFailure 是否出现过失败步骤。
func (r Result) HasFailure() bool {
	for _, s := range r.Steps {
		if s.Status == StepFailed {
			return true
		}
	}
	return false
}

// Profile 是安装画像（契约卡
// `profile{ mode*, data_dir*, port?, locale?, offline?(bool), with_models?[] }`）。
type Profile struct {
	// Mode 形态；空串取 `single`（见 `ParseMode`）。
	Mode Mode `json:"mode"`
	// DataDir 数据目录（**必须绝对路径且可写**）。
	DataDir string `json:"data_dir"`
	// Port 对外端口；0 表示取默认（8080）。
	Port int `json:"port,omitempty"`
	// Locale 安装向导语言；空串取 `FallbackLocale`。
	Locale string `json:"locale,omitempty"`
	// Offline 是否离线安装。
	//
	// **这一位是本组件"不产生授权动作"的验证入口**：置 true 时实现
	// 不得触碰 `Downloader`（一次出站请求都不能有），且安装必须成功。
	// 如果安装过程里存在任何在线校验、激活或回传，离线安装就会失败——
	// 于是这条约束不需要任何人去"检查有没有激活逻辑"，
	// 它由"离线能不能装成功"这一条验收标准自然守住
	Offline bool `json:"offline,omitempty"`
	// WithModels 可选资产（嵌入模型等）；空表示不装。
	WithModels []string `json:"with_models,omitempty"`
}

// DefaultPort 是未指定端口时的默认值。
const DefaultPort = 8080

// Normalize 补齐默认值（**不改动入参**，返回副本）。
func (p Profile) Normalize() Profile {
	out := p
	if m, ok := ParseMode(string(p.Mode)); ok {
		out.Mode = m
	}
	if out.Port <= 0 {
		out.Port = DefaultPort
	}
	if strings.TrimSpace(out.Locale) == "" {
		out.Locale = FallbackLocale
	}
	out.DataDir = strings.TrimSpace(out.DataDir)
	return out
}

// Validate 校验画像。
//
// **只做"这条请求本身对不对"，不做环境判定**：目录能不能写属预检
// （`CheckDataDir`），不在这里。混进来之后，`Validate` 就会因为
// 一台机器上的磁盘状态而失败，而它本该是纯函数
func (p Profile) Validate() error {
	if !p.Mode.Valid() {
		return ErrBadTarget.WithDetail("field", "mode").WithDetail("value", string(p.Mode))
	}
	if strings.TrimSpace(p.DataDir) == "" {
		return ErrBadTarget.WithDetail("field", "data_dir")
	}
	if p.Port < 0 || p.Port > 65535 {
		return ErrBadTarget.WithDetail("field", "port")
	}
	return nil
}

// PrecheckRequest 一轮预检的入参。
type PrecheckRequest struct {
	// Mode 形态（决定外部服务探针子集）。
	Mode Mode `json:"mode"`
	// DataDir 数据目录。
	DataDir string `json:"data_dir"`
	// Port 预期端口。
	Port int `json:"port,omitempty"`
}

// InstallRequest 安装入参。
type InstallRequest struct {
	// Profile 安装画像。
	Profile Profile `json:"profile"`
	// PrecheckReport 调用方**已经跑过**的预检报告（可空）。
	//
	// **空不是"跳过预检"**：C30 无论如何都自己再跑一遍。
	// 这个字段的用途只有一个——让调用方把"我给用户看的那份报告"
	// 与本组件将要执行的那份对上号；对不上时以本组件的为准。
	// 允许调用方"送一份通过的报告来绕过预检"，等于把不做带病安装
	// 这条验收标准交给调用方自己去守
	PrecheckReport *Report `json:"precheck_report,omitempty"`
}

// UpgradeRequest 升级入参（契约卡 `Upgrade{ target_version*, backup*(bool) }`）。
type UpgradeRequest struct {
	// TargetVersion 目标版本。
	TargetVersion string `json:"target_version"`
	// Backup 升级前是否备份；**`nil` 表示未指定（默认备份）**。
	//
	// 为什么用指针：Go 的布尔零值无法区分"没填"与"填了 false"。
	// 用 `bool` 的话，要么"没填"被读成不备份（把默认值变成危险的那一侧），
	// 要么把 `false` 也读成备份（于是这个开关根本关不掉）。
	// 指针是唯一能表达三态的做法，而这里恰好需要三态：
	// 未指定 → 备份；显式 true → 备份；显式 false → 不备份且要大声记下来
	Backup *bool `json:"backup,omitempty"`
	// DataDir 数据目录（升级要知道原地在哪）。
	DataDir string `json:"data_dir"`
}

// Normalize 归一化字符串字段。
//
// 不再碰 `Backup`：三态由 `BackupEnabled` 解释，任何"在这里补默认值"的
// 写法都会把显式的 `false` 一起吃掉——而这个开关存在的唯一理由
// 就是有人明确不想备份
func (r UpgradeRequest) Normalize() UpgradeRequest {
	out := r
	out.TargetVersion = strings.TrimSpace(out.TargetVersion)
	out.DataDir = strings.TrimSpace(out.DataDir)
	return out
}

// BackupEnabled 本次升级是否要备份（未指定时默认为要）。
func (r UpgradeRequest) BackupEnabled() bool {
	return r.Backup == nil || *r.Backup
}

// Validate 校验升级入参。
func (r UpgradeRequest) Validate() error {
	if strings.TrimSpace(r.TargetVersion) == "" {
		return ErrBadTarget.WithDetail("field", "target_version")
	}
	if strings.TrimSpace(r.DataDir) == "" {
		return ErrBadTarget.WithDetail("field", "data_dir")
	}
	return nil
}

// UninstallRequest 卸载入参（契约卡
// `Uninstall{ purge_data?(bool，默认 false), confirm_token?（purge 时必填） }`）。
type UninstallRequest struct {
	// DataDir 数据目录（必须明确指向要卸载的那一份）。
	DataDir string `json:"data_dir"`
	// PurgeData 是否连同数据一起清除；**默认 false**。
	PurgeData bool `json:"purge_data"`
	// ConfirmToken 二次确认令牌（`PurgeData=true` 时必填）。
	//
	// 校验方式见 `PurgeToken`：**它不是"我确定"的勾选框，而是
	// "我知道我在删哪一份数据"的证据**
	ConfirmToken string `json:"confirm_token,omitempty"`
}

// Validate 校验卸载入参。
//
// **`purge_data` 的确认判定在这里、且必须是第一句**：`Uninstall` 一旦
// 走到清除那一步，回滚能救回来的只是"没删完"，删掉的部分回不来
func (r UninstallRequest) Validate(instanceID string) error {
	dir := strings.TrimSpace(r.DataDir)
	if dir == "" {
		return ErrBadTarget.WithDetail("field", "data_dir")
	}
	if !r.PurgeData {
		return nil
	}
	if strings.TrimSpace(r.ConfirmToken) == "" {
		return ErrBadTarget.WithDetail("field", "confirm_token").WithDetail("why", "purge_data=true 须二次确认")
	}
	if !strings.EqualFold(strings.TrimSpace(r.ConfirmToken), PurgeToken(instanceID, dir)) {
		return ErrBadTarget.WithDetail("field", "confirm_token").WithDetail("why", "令牌与目标实例不符")
	}
	return nil
}

// PurgeToken 派生清除数据的二次确认令牌。
//
// 语义：**它证明调用方知道自己在删哪一份数据**。令牌由实例标识与数据目录
// 共同派生，因此把 `--purge` 打在一个刚迁移过、或者根本不是这台机器上那个
// 实例的目录上时，令牌对不上、动作被拒。
//
// 这不是密钥，也不需要保密——它的作用是**把"手滑"变成一个必须显式计算的
// 值**，而不是防住一个有意清除数据的人（那样的人本来就有一万种办法）。
//
// 判据落在 `UninstallRequest.Validate` 第一句，且**在任何删除动作之前**。
func PurgeToken(instanceID, dataDir string) string {
	h := sha256.New()
	h.Write([]byte("aei-purge\x00"))
	h.Write([]byte(strings.TrimSpace(instanceID)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(dataDir)))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// BundleRequest 离线包导出入参。
type BundleRequest struct {
	// Dest 导出目标目录。
	Dest string `json:"dest"`
	// Version 版本（空取当前构建版本）。
	Version string `json:"version,omitempty"`
	// IncludeDocs 是否包含文档与 SBOM。
	IncludeDocs bool `json:"include_docs"`
}

// BundleImportRequest 离线包导入入参（`aei bundle import --from <path|uri>`）。
type BundleImportRequest struct {
	// Path 离线包路径。
	Path string `json:"path"`
	// VerifySignature 是否验签。
	//
	// **`false` 只放弃签名，不放弃校验值**。离线环境里未必有发布方公钥，
	// 因此签名可关；但校验值在同一台机器上就能算，没有关掉的正当理由。
	// 把两者合成一个开关是最自然的误读，而那个误读正好是文档禁止的降级
	VerifySignature bool `json:"verify_signature"`
	// DataDir 导入后生成配置的落地目录（空取离线包的默认布局）。
	DataDir string `json:"data_dir,omitempty"`
}

// ArtifactKind 离线交付包里允许出现的制品类型（**冻结枚举，六值**）。
//
// 六个取值之外没有第七个，尤其没有 `deb` / `rpm` / `msi` / `pkg` / `dmg`：
// 平台安装包由**构建期**的打包工具链产出（6.1「单二进制硬约束」明文
// "C30 的打包工具链在构建期，不进运行时"）。把它们放进枚举之后，
// 迟早有人会想"那导出一个 msi 也不难"，于是运行时里长出一个打包器——
// 它会带来一整套与运行时无关的依赖，而这些依赖会进 SBOM、进许可白名单
type ArtifactKind string

// 冻结枚举：六值。
const (
	// ArtifactBinary 二进制。
	ArtifactBinary ArtifactKind = "binary"
	// ArtifactImageList 依赖镜像清单。
	ArtifactImageList ArtifactKind = "image-list"
	// ArtifactCompose Docker Compose 文件。
	ArtifactCompose ArtifactKind = "compose"
	// ArtifactHelm Helm Chart。
	ArtifactHelm ArtifactKind = "helm"
	// ArtifactSBOM SBOM。
	ArtifactSBOM ArtifactKind = "sbom"
	// ArtifactDocs 文档。
	ArtifactDocs ArtifactKind = "docs"
)

// Valid 判定制品类型是否合法。
func (k ArtifactKind) Valid() bool {
	switch k {
	case ArtifactBinary, ArtifactImageList, ArtifactCompose, ArtifactHelm, ArtifactSBOM, ArtifactDocs:
		return true
	default:
		return false
	}
}

// Artifact 离线包里的一个制品。
type Artifact struct {
	// Kind 制品类型。
	Kind ArtifactKind `json:"kind"`
	// Name 文件名。
	Name string `json:"name"`
	// Size 字节数。
	Size int64 `json:"size_bytes"`
	// SHA256 校验值（**必填**：包里每一项都要能单独校验）。
	SHA256 string `json:"sha256"`
}

// Bundle 离线交付包。
type Bundle struct {
	// Path 包所在路径。
	Path string `json:"path"`
	// FormatVersion 包格式版本。
	//
	// **读取方先判版本再解析**（与 旧C70 的 `.aei` 包同一约定）：包体结构
	// 一旦变化，先解析再判版本会在解析阶段就崩掉，而报出来的错误
	// 与"版本不支持"毫无关系
	FormatVersion string `json:"format_version"`
	// Version AEI 版本。
	Version string `json:"version"`
	// Artifacts 制品清单。
	Artifacts []Artifact `json:"artifacts"`
	// Checksum 总校验值（清单 + 全部制品）。
	Checksum string `json:"checksum"`
	// Signature 发布方签名（可空）。
	Signature string `json:"signature,omitempty"`
	// SignatureKeyRef 验签用的公钥引用（签名非空时配套）。
	SignatureKeyRef string `json:"signature_key_ref,omitempty"`
	// Bytes 包总字节数。
	Bytes int64 `json:"bytes"`
}

// InstanceState 安装实例状态。
type InstanceState string

// 冻结枚举：五值。
const (
	// StateAbsent 这台机器上没有实例。
	StateAbsent InstanceState = "absent"
	// StateInstalling 安装进行中（**进程崩溃会停在这里**，下次启动须识别为半装）。
	StateInstalling InstanceState = "installing"
	// StateInstalled 安装完成。
	StateInstalled InstanceState = "installed"
	// StateFailed 安装失败（可依据 `RollbackRef` 回滚）。
	StateFailed InstanceState = "failed"
	// StateRolledBack 已回滚到安装前状态。
	StateRolledBack InstanceState = "rolled_back"
)

// Writable 该状态下是否允许再写入。
//
// `StateInstalling` 是**半装**：上一次安装没走完（进程被杀、机器断电）。
// 它不能当成"已装好"（那样升级会去改一个不完整的系统），
// 也不能当成"没装过"（那样再装一次会覆盖掉已有的半份数据而不留痕）——
// 它的正确处置是先回滚，再由人决定重装还是升级
func (s InstanceState) Writable() bool {
	return s == StateInstalled || s == StateRolledBack || s == StateAbsent
}

// Record 是安装台账的一条记录（`install_records`，见 7.3 数据模型）。
//
// **只增不改**：状态变化靠追加新记录，`Latest` 取最后一条。
// 台账是"这台机器上曾经发生过什么"的证据，允许改写它等于允许
// 把一次失败安装改成一次成功安装——而排障时最需要的恰恰是失败那一次
type Record struct {
	// RecordID 记录标识。
	RecordID string `json:"record_id"`
	// InstanceID 实例标识（同一台机器上可并存多个实例，但 `DataDir` 唯一）。
	InstanceID string `json:"instance_id"`
	// Mode 形态。
	Mode Mode `json:"mode"`
	// Version 版本。
	Version string `json:"version"`
	// DataDir 数据目录。
	DataDir string `json:"data_dir"`
	// State 状态。
	State InstanceState `json:"state"`
	// InstalledAt 首次安装时刻。
	InstalledAt time.Time `json:"installed_at"`
	// LastUpgradeAt 最近一次升级时刻（零值表示从未升级）。
	LastUpgradeAt time.Time `json:"last_upgrade_at,omitempty"`
	// RollbackRef 回滚锚点（空表示还没有发生过写入）。
	RollbackRef string `json:"rollback_ref,omitempty"`
	// Actor 操作人（进审计，不进展示）。
	Actor string `json:"actor,omitempty"`
}

// Progress 是一轮长任务的进度。
type Progress struct {
	// TaskID 任务标识。
	TaskID string `json:"task_id"`
	// Op 操作。
	Op Op `json:"op"`
	// State 任务状态（running / succeeded / failed / cancelled）。
	State string `json:"state"`
	// Step 当前步骤。
	Step StepName `json:"step,omitempty"`
	// Index 当前步骤序号（从 1 起）。
	Index int `json:"index"`
	// Total 总步骤数。
	Total int `json:"total"`
	// Message 人可读进度说明（**已脱敏**）。
	Message string `json:"message,omitempty"`
	// UpdatedAt 更新时刻。
	UpdatedAt time.Time `json:"updated_at"`
}

// 任务状态四值。
const (
	TaskRunning   = "running"
	TaskSucceeded = "succeeded"
	TaskFailed    = "failed"
	TaskCancelled = "cancelled"
)

// Store 安装台账（工程端口，生产替换点接 C23）。
//
// **只有三个方法，没有 `Update` / `Delete`**：台账只增（`install_records`
// 在 7.3 里标注"只增"）。少一个改写方法，「把失败记录改成成功」这件事
// 就不是"我们不做"，而是"没有接口可做"。
type Store interface {
	// Append 追加一条记录。
	Append(ctx context.Context, rec Record) error
	// Latest 取某数据目录下最新的那条记录。
	Latest(ctx context.Context, dataDir string) (Record, bool, error)
	// History 取某数据目录下的全部记录（按时间正序，供排障与审计）。
	History(ctx context.Context, dataDir string) ([]Record, error)
}

// Storage 数据目录与包体存储（工程端口，生产替换点接 C25 / 本地文件系统）。
//
// 只暴露安装器真正需要的六个动作。**没有 `List`**：
// 安装器不需要"看看这个目录里有什么"，需要的是"这个文件在不在、写进去、
// 读回来校验、删掉整棵目录"。
type Storage interface {
	// Stat 取路径信息；不存在时 `exists=false` 且 `err=nil`。
	Stat(ctx context.Context, path string) (FileInfo, bool, error)
	// EnsureDir 建目录（含父目录）。
	EnsureDir(ctx context.Context, path string, perm uint32) error
	// WriteFile 写文件（**覆盖**）。
	WriteFile(ctx context.Context, path string, data []byte, perm uint32) error
	// ReadFile 读文件。
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// Remove 删除文件或整棵目录。
	Remove(ctx context.Context, path string) error
	// Rename 同盘移动（回滚时把备份目录挪回原位）。
	Rename(ctx context.Context, from, to string) error
}

// FileInfo 是路径信息。
type FileInfo struct {
	// Path 路径。
	Path string `json:"path"`
	// Dir 是否目录。
	Dir bool `json:"dir"`
	// Size 字节数。
	Size int64 `json:"size"`
	// FreeBytes 所在文件系统的可用字节（目录时有效，供磁盘预检用）。
	FreeBytes int64 `json:"free_bytes,omitempty"`
}

// PutSecretRequest 写入一条凭据。
type PutSecretRequest struct {
	// Namespace 命名空间（如 `install`）。
	Namespace string `json:"namespace"`
	// Name 名称，须**按安装实例区分**。
	Name string `json:"name"`
	// Value 明文——**只在这里出现一次，之后只留引用**。
	Value []byte `json:"-"`
	// Caller 调用方组件编号。
	Caller string `json:"caller"`
}

// Secrets 凭据库（C20 的侧投影）。
//
// **只有 `Put`，没有 `Reveal`**。这是刻意的：
// 安装器不需要读回任何凭据——它的职责是把引用写进配置，然后忘掉明文。
// 给它 `Reveal` 之后，多出来的不是能力而是**一条新的泄露路径**，
// 而安装日志是全系统最容易被整段贴出去的东西。
//
// 这一点与 C16 不同：C16 要拿回调密钥去算签名，所以它必须 `Resolve`。
// C30 没有这个需要，因此端口就只开一半。
type Secrets interface {
	// Put 写入一条凭据，返回**必须是 `vault://` 开头的引用**。
	//
	// 返回的引用不以 `vault://` 开头时，本组件按 `ErrPlaintextCredential`
	// 拒绝写入，而不是"照抄进配置并告警"——告警之后继续写，泄露已经发生了
	Put(ctx context.Context, req PutSecretRequest) (string, error)
}

// AdminAccount 是首个管理员账号。
type AdminAccount struct {
	// AccountID 账号标识。
	AccountID string `json:"account_id"`
	// Subject 主体标识。
	Subject string `json:"subject"`
	// InitialSecret 初始口令明文（**只经 `Result.AdminSecret` 传出一次**）。
	InitialSecret string `json:"-"`
}

// CreateAdminRequest 创建首个管理员。
type CreateAdminRequest struct {
	// TenantID 首个租户（单机形态取默认租户）。
	TenantID string `json:"tenant_id,omitempty"`
	// Locale 语言偏好。
	Locale string `json:"locale,omitempty"`
	// Actor 操作人（进审计）。
	Actor string `json:"actor,omitempty"`
}

// Accounts 账号（C26 的侧投影）。
//
// 安装器只需要"建第一个管理员"这一件事。**没有权限判定、没有会话**——
// 安装时的调用方还没有身份，给它一套授权接口只会诱使安装路径长出
// 一条"安装期间免鉴权"的旁路。
type Accounts interface {
	// CreateFirstAdmin 创建首个管理员账号（已存在时返回 `exists=true`）。
	//
	// 幂等语义放在这里而不是调用方：重复安装的第二次会走到这一步，
	// 而"重装时把管理员口令重置掉"是最容易发生、也最容易被忽略的一类破坏
	CreateFirstAdmin(ctx context.Context, req CreateAdminRequest) (AdminAccount, bool, error)
}

// BackupRequest 一次备份请求。
type BackupRequest struct {
	// DataDir 要备份的数据目录。
	DataDir string `json:"data_dir"`
	// Target 备份落点（空表示由备份端口按默认布局决定）。
	Target string `json:"target,omitempty"`
	// Reason 备份缘由（`upgrade` / `manual`），进审计。
	Reason string `json:"reason,omitempty"`
}

// BackupRef 一次备份的引用。
type BackupRef struct {
	// Ref 备份标识（回滚时凭它还原）。
	Ref string `json:"ref"`
	// Checksum 备份清单的总校验值。
	Checksum string `json:"checksum,omitempty"`
	// Bytes 备份总字节数。
	Bytes int64 `json:"bytes,omitempty"`
}

// RestoreRequest 一次还原本。
type RestoreRequest struct {
	// Ref 备份标识。
	Ref string `json:"ref"`
	// DataDir 还原到哪个目录。
	DataDir string `json:"data_dir"`
}

// Backups 备份与还原。
//
// 为什么单独一个端口而不让 C30 自己拷目录：6.9.6 已经把备份规格写得很细
// （一致性点、WAL 归档、对象清单、清单与总 checksum、加密与隔离），
// 那套东西与"装一次"没有关系。放进 C30 之后，安装器会为了升级而携带
// 一整套备份逻辑——而它自己的主路径（首次安装）一次都用不到。
//
// **升级必须走它**：`UpgradeRequest.Backup` 默认为 true，而"备份失败但继续升"
// 是两个坏结果的组合——升级可能改坏数据，唯一的退路刚刚没了。
type Backups interface {
	// Backup 生成一份可还原的备份。
	Backup(ctx context.Context, req BackupRequest) (BackupRef, error)
	// Restore 按引用还原。
	Restore(ctx context.Context, req RestoreRequest) error
}

// MigrateRequest 一次库初始化 / 迁移请求。
type MigrateRequest struct {
	// DataDir 数据目录。
	DataDir string `json:"data_dir"`
	// Mode 形态（决定用哪个驱动：单机 SQLite / 标准 PostgreSQL）。
	Mode Mode `json:"mode"`
	// ToVersion 目标版本（空表示装到当前构建版本）。
	ToVersion string `json:"to_version,omitempty"`
	// DryRun 只校验不执行（`aei migrate --dry-run` 的同一语义）。
	DryRun bool `json:"dry_run,omitempty"`
}

// Schema 结构化存储（C23 的侧投影，只取"初始化与迁移"一个行为）。
//
// 为什么 C30 不自己写建表语句：**表结构只有一份权威**。
// 安装器自带一份 DDL 之后，升级时的迁移与安装时的建表会成为两套定义，
// 而它们分叉的第一天，新装的机器与升级上来的机器就是两个 schema
type Schema interface {
	// Migrate 初始化库并执行迁移到目标版本（幂等）。
	Migrate(ctx context.Context, req MigrateRequest) error
}

// VerifyRequest 一次签名校验请求。
type VerifyRequest struct {
	// Payload 被签名的内容（通常是包的清单字节）。
	Payload []byte `json:"-"`
	// Signature 签名值（hex 或 base64，由发布方约定）。
	Signature string `json:"signature"`
	// KeyRef 公钥引用（`vault://…` 或内置信任根标识）。
	KeyRef string `json:"key_ref"`
}

// Signatures 签名校验端口。
//
// 为什么单独一个端口：6.9.7 要求 Windows 包做 Authenticode、macOS 包做
// Developer ID 签名并公证、Linux 包提供仓库 GPG 签名。这些是**发布侧**的
// 密码学，C30 只负责"验一次"。把它内联进来，安装器就得携带一整套
// 密钥管理与证书链解析——而它自己一次都用不到第二次
//
// **本端口是可选的**：离线环境未必有发布方公钥，因此
// `BundleImportRequest.VerifySignature=false` 时完全不碰它。
// 但一旦要验，"看着有签名"不能算通过——那等于把签名降级成一个装饰
type Signatures interface {
	Verify(ctx context.Context, req VerifyRequest) error
}

// ServiceSpec 是服务注册的描述。
type ServiceSpec struct {
	// Name 服务名（固定 `aei`）。
	Name string `json:"name"`
	// Binary 可执行文件路径。
	Binary string `json:"binary"`
	// Args 启动参数。
	Args []string `json:"args,omitempty"`
	// DataDir 工作目录。
	DataDir string `json:"data_dir"`
	// Port 监听端口。
	Port int `json:"port"`
	// AutoStart 是否开机自启。
	AutoStart bool `json:"auto_start"`
}

// Registrar 服务注册（systemd / Windows Service / launchd）。
//
// 平台差异全部封在实现里：三平台各有注册方式，但**调用方看到的
// 只有"注册 / 注销"两个动作**。C30 的流程不按平台分叉。
type Registrar interface {
	// Register 注册并（`AutoStart` 时）设为开机自启。
	Register(ctx context.Context, spec ServiceSpec) error
	// Unregister 注销（**幂等**：不存在时返回 nil）。
	Unregister(ctx context.Context, name string) error
	// Supported 当前平台是否支持服务注册。
	//
	// 不支持时安装器**如实报告并降级为"手动启动"**，而不是伪造一次成功：
	// 注册失败之后系统里留下的是一个"文件都在、但开不了机"的目录
	Supported() bool
}

// FetchRequest 一次下载。
type FetchRequest struct {
	// URL 源地址。
	URL string `json:"url"`
	// Dest 落地路径。
	Dest string `json:"dest"`
	// SHA256 期望校验值（非空则校验）。
	SHA256 string `json:"sha256,omitempty"`
}

// Downloader 可选资产下载出口（工程端口）。
//
// **这是本组件唯一的出站端口**。唯一的含义是：只要能证明"离线时它一次都
// 没被调用"，就证明了安装过程里没有任何在线校验、激活或用量回传——
// 见 `Profile.Offline`。
type Downloader interface {
	// Fetch 下载一个文件。
	Fetch(ctx context.Context, req FetchRequest) (int64, error)
}

// Localizer 取词（C29）。
//
// 与 C16 / 旧C49 / 旧C65 同口径：**不分界面形态**，文案不硬编码。
// 安装向导的每一句提示都经它取词——"界面术语与文档一致"这条验收标准
// 唯一能成立的做法就是这个。
type Localizer interface {
	T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error)
}

// Auditor 审计（C21）。
//
// 安装 / 升级 / 卸载都要留痕（契约卡"依赖组件"里点名）。
// 尤其卸载：**"谁在某台机器上清掉了哪个目录"这件事，事后只能从审计里查**。
type Auditor interface {
	Emit(ctx context.Context, ev auditcontract.Event) error
}

// Installer 是 C30 的对外契约。
type Installer interface {
	// Precheck 跑一轮环境预检（契约入口一）。
	//
	// **两次调用之间的差别必须只来自环境**：同一个入参在同一台机器上
	// 连跑两次，`Checks` 的顺序与 `Name` 集合必须完全一致，
	// 只有 `Detail` / `CheckedAt` 可以不同。否则安装日志无法 diff，
	// 排障就退化成"猜哪一次的结论才是真的"。
	//
	// 返回 error 对应 6.9.3 的**退出码 3**（命令自身执行失败、没跑完检查）——
	// 它**不得**被调用方读成"检查通过"。
	Precheck(ctx context.Context, req PrecheckRequest) (Report, error)

	// Install 执行安装（契约入口二）。
	//
	// 判定顺序固定：**画像校验 → 路径与实例存在性（409）→ 预检（422，
	// 仅 `block` 拦截）→ 离线包（404）→ 生成 `rollback_ref` → 建目录
	// 与初始化 → 注册服务 → 首次自检 → 落台账**。
	//
	// 三条最容易写反的：
	//   - **路径与实例存在性排在预检之前**。预检要读数据目录的可用空间，
	//     而一个属于另一个实例的目录，它给出的磁盘结论没有意义
	//   - **`rollback_ref` 生成在第一次写入之前**。失败时才生成，那时
	//     "安装前的状态"已经不存在了
	//   - **预检报告以后跑的那份为准**。`req.PrecheckReport` 只用于对号，
	//     不用于放行
	Install(ctx context.Context, req InstallRequest) (Result, error)

	// Upgrade 升级（契约入口三）。
	//
	// **备份必须发生在替换进程之前，且备份失败即中止**。
	// "备份失败但继续升"是两个坏结果的组合：升级可能改坏数据，
	// 而唯一的退路刚刚没了。
	//
	// **升级不删数据**：`StepPurgeData` 不在 `OpUpgrade` 的允许集合里
	// （见 `StepAllowed`），因此这条不是靠"实现记得别删"，而是靠"计划里
	// 造不出那一步"。
	Upgrade(ctx context.Context, req UpgradeRequest) (Result, error)

	// Uninstall 卸载（契约入口四）。
	//
	// **默认保留数据**：`PurgeData=false` 时只注销服务、不动目录。
	// `PurgeData=true` 时必须先过 `PurgeToken` 校验，且校验在
	// **任何删除动作之前**（见 `UninstallRequest.Validate`）。
	Uninstall(ctx context.Context, req UninstallRequest) (Result, error)

	// BundleExport 导出离线交付包。
	//
	// 产物是**交付包**不是安装包：`ArtifactKind` 六值里没有平台包格式
	// （见该类型的注释）。
	BundleExport(ctx context.Context, req BundleRequest) (Bundle, error)

	// BundleImport 导入离线交付包（契约入口六）。
	//
	// **校验值永远要验，签名才是可选的**。导入**不自动启动服务**——
	// 需再执行 `aei up` 或 `helm install`；导入失败不留半解包状态。
	BundleImport(ctx context.Context, req BundleImportRequest) (Result, error)

	// Progress 查一轮长任务的进度（工程入口）。
	Progress(ctx context.Context, taskID string) (Progress, error)

	// Cancel 请求取消一轮长任务（工程入口）。
	//
	// **取消等同于失败后的处置**：已经发生的写入必须回滚，
	// 因为"用户改主意了"和"装到一半失败"在机器上留下的状态是一样的。
	Cancel(ctx context.Context, taskID string) error

	// Health 三态健康检查（工程入口）。
	//
	// **逐项点名**：缺了哪个端口就说哪个，不给一个笼统的 `down`。
	// 安装器在装机现场的排障成本极高（没有人能 SSH 上去看日志），
	// 一句"store 缺失"与一句"不健康"之差，就是十分钟与半天的差别。
	Health() health.Report
}
