// Package preflight 是部署前置自检（`aei doctor`）的检查内核。
//
// 依据 6.9.3：doctor 检查端口、依赖连通性、证书、磁盘、版本一致性与配置合法性，
// 输出**可执行的修复建议**，退出码固定为 0/1/2/3——**调用方只判退出码，不要解析文本输出**。
// 依据 6.9.7：一键安装器在首次启动时自动调用它。
//
// B0-⑤：本包明确覆盖 **Redis / PostgreSQL / 对象存储** 三类独立外部服务的
// 连通性与版本检查。三类服务的共同点是——在 `standard` / `scale` 形态下它们以
// **独立外部服务**接入（框架只通过网络协议访问，不链接、不分发其代码），
// 因此"服务没起来"是最典型、也最需要被提前发现的一类部署故障。
//
// **单机形态的特判**：`single` 形态不配置任何外部服务。
// 因此"未配置"必须报 `skip` 而不是 `error`——否则 doctor 会反过来逼用户在单机形态去装 Redis，
// 与"分钟级可用"的目标直接冲突。
package preflight

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Status 是单项检查的结论。取值与 6.9.3 的措辞保持一致，便于日志检索。
type Status string

const (
	// StatusSkip 表示该项**不适用**（如单机形态下的外部服务）。不计入退出码。
	StatusSkip Status = "skip"
	// StatusOK 表示通过。
	StatusOK Status = "ok"
	// StatusWarn 对应退出码 1：不影响启动，但须记录并在下次维护窗口处理。
	StatusWarn Status = "warning"
	// StatusError 对应退出码 2：不得启动或不得对外服务。
	StatusError Status = "error"
)

// severity 给出结论的严重程度序，用于取"最坏结论"。
func (s Status) severity() int {
	switch s {
	case StatusSkip:
		return 0
	case StatusOK:
		return 1
	case StatusWarn:
		return 2
	case StatusError:
		return 3
	default:
		return 3 // 未知状态按最坏处理（fail-safe）
	}
}

// Result 是一次检查的结果。
type Result struct {
	Kind    string  `json:"kind"`              // redis / postgres / object
	Name    string  `json:"name"`              // 展示名，如 "Redis 缓存与队列"
	Target  string  `json:"target"`            // 目标地址，**必须已脱敏**（不含口令）
	Status  Status  `json:"status"`            // 结论
	Version string  `json:"version,omitempty"` // 检出的服务版本（若可取得）
	Latency float64 `json:"latency_ms,omitempty"`
	Detail  string  `json:"detail"`           // 人可读结论
	Advice  string  `json:"advice,omitempty"` // 可执行的修复建议
}

// Probe 是可扩展的检查项。本包内置三类外部服务探针，后续（磁盘、证书、端口）
// 按同样接口补入即可，doctor 的聚合与退出码逻辑无需改动。
type Probe interface {
	Kind() string
	Name() string
	Target() string
	Check(ctx context.Context) Result
}

// Report 是一轮自检的汇总。
type Report struct {
	Checks []Result `json:"checks"`
}

// CountByStatus 统计各结论的数量，供摘要行输出。
func (r Report) CountByStatus() map[Status]int {
	m := make(map[Status]int, 4)
	for _, c := range r.Checks {
		m[c.Status]++
	}
	return m
}

// Worst 返回最坏结论；空报告视为 OK。
func (r Report) Worst() Status {
	worst := StatusOK
	for _, c := range r.Checks {
		if c.Status.severity() > worst.severity() {
			worst = c.Status
		}
	}
	return worst
}

// ExitCode 把报告映射为 6.9.3 的退出码。
//
// 注意：**退出码 3（命令自身执行失败）不在本函数职责内**——它意味着 doctor 没能
// 把检查跑完，由调用方在拿到错误时自行返回 3。把"跑不动"和"检查不通过"混为一谈
// 会让 CI 把 doctor 崩溃误判成环境健康，这是必须避开的陷阱。
//
// 判定用 severity 而不是字面量比较：未知状态（如探针 Bug 写出了未定义值）的
// severity 与 error 同级，因此会走到退出码 2——**宁可误报，不可漏报**。
func (r Report) ExitCode() int {
	switch s := r.Worst().severity(); {
	case s >= StatusError.severity():
		return 2
	case s == StatusWarn.severity():
		return 1
	default:
		return 0
	}
}

// Run 依次执行探针并返回汇总。单个探针内部的错误已由它自己收敛为 Result，
// 因此 Run 不会因某项检查失败而中断其余检查——doctor 要的是**全量体检报告**，
// 不是"第一个错就停"。
func Run(ctx context.Context, probes []Probe) Report {
	rep := Report{Checks: make([]Result, 0, len(probes))}
	for _, p := range probes {
		if p == nil {
			continue
		}
		rep.Checks = append(rep.Checks, p.Check(ctx))
	}
	return rep
}

// MinVersions 是各类外部服务的最低支持版本。
//
// 低于基线的服务**仍可能连通**，因此判为 warning 而非 error：
// 阻断启动是重决策，只留给"连不上"这类确凿故障；版本偏低交给运维在维护窗口处理。
var MinVersions = map[string]string{
	"redis":    "6.0.0",  // 6.0 起支持 ACL（用户名+口令），Options.Username 依赖它
	"postgres": "14.0.0", // 6.6.2：版本基线 PostgreSQL 14 及以上（推荐 16+）
}

// versionRe 从任意版本串中抽出前导的点分数字段，
// 用于消化 "PostgreSQL 16.2 (Debian 16.2-1.pgdg120+1) on x86_64..." 这类长串。
var versionRe = regexp.MustCompile(`\d+(?:\.\d+)*`)

// ParseVersion 抽出一个可比较的点分版本号；抽不到返回空串。
func ParseVersion(s string) string {
	return versionRe.FindString(s)
}

// CompareVersion 比较两个点分版本号，返回 -1 / 0 / 1。
// 缺失的段按 0 处理（"16" == "16.0"）；任一侧为空串时视为不可比较，返回 0。
func CompareVersion(a, b string) int {
	if a == "" || b == "" {
		return 0
	}
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(as) {
			av, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			bv, _ = strconv.Atoi(bs[i])
		}
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	return 0
}

// CheckVersion 判定检出的版本是否满足基线，产出结论与说明。
//
// 返回 skip 表示"版本不可得"——这是一个**中性**结论：服务可能是不暴露版本的
// 兼容实现（Valkey、Tair、ElastiCache 等），也可能是托管服务屏蔽了 INFO。
// 把它判成错误会误伤所有兼容服务，与 6.6.5"兼容服务只改连接配置"的承诺矛盾。
func CheckVersion(kind, got string) (Status, string) {
	min, ok := MinVersions[kind]
	if !ok {
		return StatusSkip, "该类型未设版本基线"
	}
	if got == "" {
		return StatusSkip, "服务未暴露版本，跳过版本基线检查（兼容实现常见）"
	}
	if CompareVersion(got, min) < 0 {
		return StatusWarn, "版本 " + got + " 低于基线 " + min + "，建议升级"
	}
	return StatusOK, "版本 " + got + "（基线 " + min + "）"
}

// ms 把耗时转成毫秒浮点，供 JSON 与摘要行使用。
func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

// skipped 构造一条 skip 结果——用于"未配置"这一单机形态的正常情形。
func skipped(kind, name, target, why string) Result {
	return Result{
		Kind:   kind,
		Name:   name,
		Target: target,
		Status: StatusSkip,
		Detail: why,
	}
}

// worstStatus 取两个结论中更坏的一个。
//
// 用途：把"连通性结论"与"版本结论"合并成该项的最终结论。
// 典型组合是 (ok, skip)——服务连通但没暴露版本（Valkey、托管服务等）。
// 此时最终结论必须是 ok：**连通性已确证，版本只是无从判定**，
// 若沿用 skip 会让运维误以为"这一项没查"，把已确证的连通性抹掉。
func worstStatus(a, b Status) Status {
	if a.severity() >= b.severity() {
		return a
	}
	return b
}
