package contract

import (
	"strings"
	"unicode"
)

// ValidSpecialtyTag 判定一个字符串能否作为「专业范围」标签。
//
// 专业范围表达的是「这个助手能处理哪一类事」，不是「某条经验具体说了什么」。
// 阈值、数值、操作步骤、条件句和照抄原句的片段都不是合格标签；把它们挂到
// Agent 名下，比不显示标签更误导人。
func ValidSpecialtyTag(tag string) bool {
	tag = strings.TrimSpace(tag)
	runes := []rune(tag)
	if len(runes) < 2 || len(runes) > 16 {
		return false
	}
	hasHan := false
	for _, r := range runes {
		if unicode.IsDigit(r) {
			return false
		}
		if unicode.Is(unicode.Han, r) {
			hasHan = true
			continue
		}
		if unicode.IsLetter(r) || r == ' ' || r == '-' {
			continue
		}
		return false
	}
	if hasHan {
		if len(runes) > 10 {
			return false
		}
		head, tail := runes[0], runes[len(runes)-1]
		// 虚词与条件结构基本只出现在照抄原句的片段里；而「售后客服」
		// 「应用开发」「时间管理」里的「后 / 应 / 时」是正常专业词，不误伤。
		if strings.ContainsRune("的了并且与或在把被从到为须先就也都若如", head) ||
			strings.ContainsRune("时应后再的了并且与或在把被从到为须先就也都若如", tail) {
			return false
		}
		for _, pattern := range []string{
			"时应", "后再", "后应", "应停", "应先", "应当", "应立", "应按", "时先",
			"必须", "应该", "如果", "但是", "所以", "然后", "以及", "或者", "导致",
			"超过", "以下", "以上", "和", "与",
		} {
			if strings.Contains(tag, pattern) {
				return false
			}
		}
	}
	return true
}

// AgentLabelSpecialty 从助手显示名派生一个保守的专业范围标签。
//
// 「设备点检助手」→「设备点检」；「未命名 · 12/21 14:11」→ 空。
// 只用名字里本来就有的词，绝不凭空造标签。
func AgentLabelSpecialty(label string) string {
	core := strings.TrimSpace(label)
	for _, suffix := range []string{"智能助手", "小助手", "助手", "机器人", "助理", "Agent", "agent", "AGENT", "AI", "ai"} {
		core = strings.TrimSpace(strings.TrimSuffix(core, suffix))
	}
	core = strings.TrimSpace(strings.Trim(core, "·-—_|/ "))
	if !ValidSpecialtyTag(core) {
		return ""
	}
	return core
}
