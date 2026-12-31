package contract

import (
	"strings"
)

// Rule 编译后的判定规则。
//
// 只存在于内存里，不序列化、不对外暴露：
// 它是 `Context` 到 `TriggerHit` 之间的中间形态，
// 拿出来只会让"包里写的是什么"和"实际按什么判"变成两份东西。
type Rule struct {
	// PkgRef 所属包引用。
	PkgRef string
	// ID 条件标识。
	ID string
	// Kind 触发类型。
	Kind string
	// Score 命中分值（见 `ScoreOf`）。
	Score float64
	// Keyword 关键词原文（展示用）。
	Keyword string
	// KeywordLower 关键词小写形式（比对用）。
	KeywordLower string
	// Event 事件名。
	Event string
}

// CompiledSet 一个包编译后的产物。
type CompiledSet struct {
	// PackageRef 包引用。
	PackageRef string
	// Version 版本号。
	Version string
	// Rules 可用的判定规则。
	Rules []Rule
	// Dropped 被剔除的条件及其原因（**剔除是保守方向**：只会漏触发）。
	Dropped []Miss
	// NConflict / NInvalid 剔除计数：区分"条件冲突"（409）与"定义非法"（400）。
	//
	// 分开计是因为这两件事要找的人不同：冲突是包作者没拿定主意，
	// 非法是包内容写坏了。合成一个计数，告警只能写"条件有问题"，谁也不知道该找谁。
	NConflict int
	NInvalid  int
}

// Compile 把一个包的条件集编译成判定规则。
//
// **剔除而不是整体拒绝**：一个包的条件写坏了，不该让同批次其它包的更新
// 一起卡住——坏条件只会造成漏触发（保守方向），
// 而"条件变更即时生效"被一条坏数据卡住，会让整条专业技能链停在旧版本上。
// 剔除的部分通过 `Dropped` 回报调用方，一个都不少。
//
// 判据与 `Condition.Validate` 一致，此处单趟完成，避免同一条表达式解析两遍。
func Compile(set TriggerSet) (CompiledSet, error) {
	if err := set.Validate(); err != nil {
		return CompiledSet{}, err
	}
	out := CompiledSet{
		PackageRef: strings.TrimSpace(set.PackageRef),
		Version:    strings.TrimSpace(set.Version),
	}
	for i, c := range set.Conditions {
		id := strings.TrimSpace(c.ID)
		if id == "" {
			id = "t" + itoa(i)
		}
		n := kindCount(c)
		if n == 0 {
			out.drop(id, "", "两种触发方式均未给出", &out.NInvalid)
			continue
		}
		if n > 1 {
			out.drop(id, "", "一条条件同时给出 "+itoa(n)+" 种触发方式，语义不明："+c.describe(),
				&out.NConflict)
			continue
		}
		r := Rule{ID: id, Kind: c.Kind(), Score: ScoreOf(c.Kind()), PkgRef: out.PackageRef}
		switch r.Kind {
		case KindKeyword:
			r.Keyword = strings.TrimSpace(c.Keyword)
			r.KeywordLower = strings.ToLower(r.Keyword)
		case KindEvent:
			r.Event = strings.TrimSpace(c.APIEvent)
		default:
			out.drop(id, "", "未知触发类型："+c.describe(), &out.NInvalid)
			continue
		}
		out.Rules = append(out.Rules, r)
	}
	return out, nil
}

// drop 记一条剔除原因并给对应计数加一。
func (s *CompiledSet) drop(id, kind, reason string, counter *int) {
	s.Dropped = append(s.Dropped, Miss{
		PackageRef: s.PackageRef, TriggerID: id, Kind: kind, Reason: reason,
	})
	*counter++
}

// kindCount 统计一条条件给出了几种触发方式。
func kindCount(c Condition) int {
	n := 0
	if c.Keyword != "" {
		n++
	}
	if c.APIEvent != "" {
		n++
	}
	return n
}

// Match 判定单条规则；第三个返回值为是否命中。
//
// 命中时第二个返回值是零值 `Miss`，未命中时第一个返回值是零值 `TriggerHit`——
// **两个返回值互斥**，调用方不必判两个零值。
func (r Rule) Match(c Context) (TriggerHit, Miss, bool) {
	base := Miss{PackageRef: r.PkgRef, TriggerID: r.ID, Kind: r.Kind}
	switch r.Kind {
	case KindKeyword:
		if strings.TrimSpace(c.Text) == "" {
			return TriggerHit{}, miss(base, "文本为空，关键词无法匹配"), false
		}
		if strings.Contains(strings.ToLower(c.Text), r.KeywordLower) {
			return TriggerHit{
				PackageRef: r.PkgRef, TriggerID: r.ID, Kind: r.Kind, Score: r.Score,
				MatchedOn: KindKeyword + ":" + r.Keyword,
			}, Miss{}, true
		}
		return TriggerHit{}, miss(base, "关键词未出现在文本中："+r.Keyword), false

	case KindEvent:
		if len(c.Events) == 0 {
			return TriggerHit{}, miss(base, "本次上下文未携带事件名"), false
		}
		for _, e := range c.Events {
			if e == r.Event {
				return TriggerHit{
					PackageRef: r.PkgRef, TriggerID: r.ID, Kind: r.Kind, Score: r.Score,
					MatchedOn: KindEvent + ":" + r.Event,
				}, Miss{}, true
			}
		}
		return TriggerHit{}, miss(base,
			"事件名不匹配（期望 "+r.Event+"，本次携带 "+strings.Join(c.Events, ", ")+"）"), false
	}
	return TriggerHit{}, miss(base, "未知触发类型："+r.Kind), false
}

// miss 复制一份 Miss 并填原因（避免调用方拿到共享的 base 后被覆盖）。
func miss(base Miss, reason string) Miss {
	base.Reason = reason
	return base
}
