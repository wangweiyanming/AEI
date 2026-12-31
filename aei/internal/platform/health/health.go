// Package health 定义健康检查的三态模型。
//
// 依据 5.14 全局约定：统一暴露 healthy / degraded / down 三态，并给出最近一次失败原因。
// 三态为全局默认，契约卡不逐张重复声明——卡内「健康与指标」字段只写本组件特有的检查项。
package health

import (
	"sort"
	"time"
)

// Status 健康状态，三态。
type Status string

const (
	Healthy  Status = "healthy"  // 正常
	Degraded Status = "degraded" // 降级运行（如已转本地预写、已回源）
	Down     Status = "down"     // 不可用
)

// rank 用于取"更差"的状态。
func (s Status) rank() int {
	switch s {
	case Healthy:
		return 0
	case Degraded:
		return 1
	case Down:
		return 2
	}
	return 2 // 未知状态按最差处理
}

// Worse 返回两个状态中更差的一个。
func (s Status) Worse(other Status) Status {
	if other.rank() > s.rank() {
		return other
	}
	return s
}

// Kind 说明一条非健康检查的**性质**：是「本该能用却不能用」（故障），
// 还是「本形态按设计就不具备」（能力边界）。
//
// 为什么要分开：态势页此前把所有非 healthy 的组件
// 压成一张只有编号的清单，全新安装会列出十几个——其中大半是「可选端口未装配」
// 这类按设计如此的东西。用户看到一张既没有原因、也不区分性质的清单，只能
// 得出「这系统坏了很多处」。**降级不是一个状态，是两种**：一种要处置，
// 一种要换形态才能有。
//
// 零值是 KindFault：**未知一律按故障**——把故障误报成能力边界会让人不去处置，
// 反向的误报只是多看一眼。
type Kind string

const (
	// KindFault 故障：本该可用却不可用（零值）。
	KindFault Kind = ""
	// KindCapability 能力边界：本形态按设计不具备（如可选端口未装配、
	// 开发态替身在位）。它不是故障，但**必须说出是哪一项、换什么才有**。
	KindCapability Kind = "capability"
)

// Check 是单项检查的结果。
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Kind 只在 Status 非 healthy 时有意义；零值即故障。
	Kind Kind `json:"kind,omitempty"`
}

// Report 是一次健康检查的报告。
type Report struct {
	Component string    `json:"component"`        // 组件编号或组件英文名，如 C21 / audit
	Status    Status    `json:"status"`           // 聚合后的三态
	Reason    string    `json:"reason,omitempty"` // 最近一次失败原因
	Kind      Kind      `json:"kind,omitempty"`   // 非健康时的性质（见 Kind）
	CheckedAt time.Time `json:"checked_at"`
	Checks    []Check   `json:"checks,omitempty"`
}

// CapabilityOnly 报告「非健康，但完全是因为本形态不具备」。
//
// 判据是**没有一条检查是故障**：只要有一条是故障，整份报告就是故障。
func (r Report) CapabilityOnly() bool {
	return r.Status != Healthy && r.Kind == KindCapability
}

// Unassembled 构造一条「未装配」检查：**本形态按设计不具备**，不是故障。
//
// 用法约定：条件是「某个端口/服务是 nil」时用它；条件是「接了却
// 坏了」（最近一次失败、待补写积压、半成品数 > 0）时照旧用 Check，零值即故障。
// 这条界线就是「降级」这个词此前含混的全部来源——同一个词被用来指两件事。
func Unassembled(name, detail string) Check {
	return Check{Name: name, Status: Degraded, Detail: detail, Kind: KindCapability}
}

// Capability 构造一份「只因本形态不具备而非健康」的组件报告。
//
// 给那些手工拼 Report（而不是走 Aggregate）的组件用：它们此前只能表达
// 「我降级了」，说不出是哪一种。
func Capability(component, reason string) Report {
	return Report{
		Component: component, Status: Degraded, Reason: reason,
		Kind: KindCapability, CheckedAt: time.Now().UTC(),
	}
}

// KindOf 按「有一条故障就算故障」从检查清单推出报告性质。
//
// 手工拼报告时在返回前调一次，保证与 Aggregate 同一套规则——
// 两处各判一次，早晚会评出两个结论。
func KindOf(checks []Check) Kind {
	capability := false
	for _, c := range checks {
		if c.Status == Healthy {
			continue
		}
		if c.Kind != KindCapability {
			return KindFault
		}
		capability = true
	}
	if capability {
		return KindCapability
	}
	return KindFault
}

// Normalized 用检查清单补齐 Kind（手工拼报告时在返回前调一次）。
//
// 手工拼的 Report 不经过 Aggregate，Kind 会一直是零值（故障）——于是
// 「能力边界」在这些组件上永远出不去。规则与 Aggregate 同一套。
func (r Report) Normalized() Report {
	if r.Status != Healthy {
		r.Kind = KindOf(r.Checks)
	}
	return r
}

// Checker 是所有组件都要实现的健康检查接口。
type Checker interface {
	Health() Report
}

// Aggregate 把多项检查聚合为一个报告：取最差状态，并把首个非健康的 Detail 作为 Reason。
//
// Kind 按「有一条故障就算故障」聚合：能力边界与故障混在一起时，报告必须
// 按故障呈现——否则一条真故障会被旁边十条「按设计不具备」稀释掉。
func Aggregate(component string, checks ...Check) Report {
	rep := Report{Component: component, Status: Healthy, CheckedAt: time.Now().UTC(), Checks: checks}
	ordered := make([]Check, len(checks))
	copy(ordered, checks)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	rep.Checks = ordered
	fault, capability := false, false
	for _, c := range ordered {
		if c.Status == Healthy {
			continue
		}
		rep.Status = rep.Status.Worse(c.Status)
		if c.Kind == KindCapability {
			capability = true
		} else {
			fault = true
		}
		if rep.Reason == "" && c.Detail != "" {
			rep.Reason = c.Name + ": " + c.Detail
		}
	}
	switch {
	case fault:
		rep.Kind = KindFault
	case capability:
		rep.Kind = KindCapability
	}
	return rep
}

// Merge 合并多个组件报告为一份总报告（供 /healthz 与 aei doctor 使用）。
func Merge(components ...Report) Report {
	rep := Report{Component: "aei", Status: Healthy, CheckedAt: time.Now().UTC()}
	fault, capability := false, false
	for _, r := range components {
		rep.Status = rep.Status.Worse(r.Status)
		if r.Status != Healthy {
			if r.Kind == KindCapability {
				capability = true
			} else {
				fault = true
			}
		}
		if rep.Reason == "" && r.Status != Healthy {
			rep.Reason = r.Component + ": " + r.Reason
		}
		rep.Checks = append(rep.Checks, Check{Name: r.Component, Status: r.Status, Detail: r.Reason, Kind: r.Kind})
	}
	switch {
	case fault:
		rep.Kind = KindFault
	case capability:
		rep.Kind = KindCapability
	}
	return rep
}
