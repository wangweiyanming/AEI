package contract

import (
	"sort"
	"strconv"
	"strings"
)

// NormalizeLocale 把任意写法的 BCP 47 标签规范化为**规范大小写**。
//
// 为什么必须规范化：`zh-hans`、`ZH-HANS`、`Zh-Hans` 指的都是同一门语言，
// 若不统一，同一门语言的词条会被当成三份独立资源，取词随机落空。
// BCP 47 的大小写约定是：语言小写、文字（script）首字母大写、地区大写、变体小写。
//
//	"zh-hans"     -> "zh-Hans"
//	"ZH-HANT-HK"  -> "zh-Hant-HK"
//	"en-US"       -> "en-US"
func NormalizeLocale(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return ""
	}
	parts := strings.Split(tag, "-")
	out := make([]string, 0, len(parts))
	for i, p := range parts {
		if p == "" {
			continue // 容忍连续分隔符与前后空格
		}
		out = append(out, normalizeSubtag(p, i))
	}
	return strings.Join(out, "-")
}

// normalizeSubtag 按位置与形态决定单个子标签的大小写。
func normalizeSubtag(s string, index int) string {
	lower := strings.ToLower(s)
	switch {
	case index == 0:
		return lower // language
	case len(s) == 4 && isAlpha(s):
		// script：首字母大写，其余小写
		return strings.ToUpper(s[:1]) + lower[1:]
	case len(s) == 2 && isAlpha(s):
		return strings.ToUpper(s) // region
	case len(s) == 1:
		return lower // extension singleton，如 u / t
	default:
		// variant 与其余：一律小写
		return lower
	}
}

// isAlpha 判断子标签是否全为 ASCII 字母。
func isAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return true
}

// ValidateLocale 校验标签是否是**可用的** BCP 47 语言标签。
//
// 这里刻意只做结构性校验（字符集 + 首段必须是语言），不做"是否存在这门语言"的判断：
// 后者需要一份语言登记表，而新增语言恰恰要求"不改代码"——
// 一旦把语言白名单写进代码，6.13.4 的承诺就作废了。
func ValidateLocale(tag string) bool {
	if tag == "" {
		return false
	}
	parts := strings.Split(tag, "-")
	for i, p := range parts {
		if p == "" {
			return false
		}
		for j := 0; j < len(p); j++ {
			c := p[j]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if !ok {
				return false
			}
		}
		if i == 0 {
			// language：2—3 字母（4 为保留、5—8 为登记，本框架不使用）
			if !isAlpha(p) || len(p) < 2 || len(p) > 3 {
				return false
			}
		} else if len(p) > 8 {
			return false
		}
	}
	return true
}

// PrimaryLanguage 取主语言子标签（小写），用于复数规则与默认映射的分派。
//
//	"zh-Hant-HK" -> "zh"
func PrimaryLanguage(tag string) string {
	if tag == "" {
		return ""
	}
	return strings.ToLower(strings.Split(tag, "-")[0])
}

// defaultLanguageLocale 是"只给了主语言、没给文字子标签"时的默认映射。
//
// 为什么需要它：客户端常常只发 `zh`、`Accept-Language: zh`。
// 此时必须落到一个确定的语言包上，否则取词会直接失败——
// 而用户看到的将是"什么都没说清楚的界面"。
// 中文默认取简体（`zh-Hans`），与系统默认语言一致。
var defaultLanguageLocale = map[string]string{
	"zh": "zh-Hans",
}

// DefaultLocaleForLanguage 返回主语言的默认语言包；未登记时返回空串。
func DefaultLocaleForLanguage(lang string) string {
	return defaultLanguageLocale[strings.ToLower(lang)]
}

// MatchLocale 在候选语言包中为请求标签挑最佳匹配。
//
// 匹配顺序（由精到粗）：
//  1. 精确匹配（规范化后相等）
//  2. 逐级截断：`zh-Hant-HK` → `zh-Hant`（去掉最右子标签重试）
//  3. 主语言默认映射：`zh-Hant-XX`（无 `zh-Hant` 时）→ `zh` → `zh-Hans`
//
// 返回空串表示无法匹配——调用方应回退到 DefaultLocale，
// 而不是把未知标签直接塞进取词路径（那会一路报错）。
func MatchLocale(want string, candidates []string) string {
	want = NormalizeLocale(want)
	if want == "" {
		return ""
	}
	// 已装载的语言包也一并规范化，避免登记表与请求写法不一致导致漏配。
	//
	// 重复登记（如同时有 "en" 与 "EN"）时**保留首个**：
	// 后者覆盖前者会让清单顺序变得有意义却没人知道，属于难以排查的隐性依赖。
	norm := make(map[string]string, len(candidates)) // 规范形式 -> 首个原始登记值
	for _, c := range candidates {
		n := NormalizeLocale(c)
		if n == "" {
			continue
		}
		if _, dup := norm[n]; !dup {
			norm[n] = c
		}
	}

	// 1 + 2：逐级截断
	for tag := want; tag != ""; {
		if got, ok := norm[tag]; ok {
			return got
		}
		i := strings.LastIndexByte(tag, '-')
		if i < 0 {
			break
		}
		tag = tag[:i]
	}

	// 3：主语言默认映射
	if got, ok := norm[DefaultLocaleForLanguage(PrimaryLanguage(want))]; ok {
		return got
	}
	return ""
}

// acceptEntry 是解析后的 Accept-Language 项。
type acceptEntry struct {
	tag   string
	q     float64
	order int // 原文顺序；同 q 值时先出现者优先
}

// ParseAcceptLanguage 解析 Accept-Language 头，按权重降序返回标签。
//
// 支持 q 值（`zh-Hans;q=0.9`）与通配符 `*`（**忽略**——
// 通配符表示"随便给我一个"，而本组件宁可回退到系统默认，
// 也不该因为客户端说"随便"就随便挑一门语言）。
func ParseAcceptLanguage(header string) []string {
	if strings.TrimSpace(header) == "" {
		return nil
	}
	var entries []acceptEntry
	for i, raw := range strings.Split(header, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		tag := raw
		q := 1.0
		if j := strings.IndexByte(raw, ';'); j >= 0 {
			tag = strings.TrimSpace(raw[:j])
			for _, p := range strings.Split(raw[j+1:], ";") {
				p = strings.TrimSpace(p)
				if strings.HasPrefix(strings.ToLower(p), "q=") {
					q = parseQ(p[2:])
				}
			}
		}
		tag = NormalizeLocale(tag)
		if tag == "" || tag == "*" {
			continue
		}
		if !ValidateLocale(tag) {
			continue
		}
		entries = append(entries, acceptEntry{tag: tag, q: q, order: i})
	}
	sort.SliceStable(entries, func(a, b int) bool {
		if entries[a].q != entries[b].q {
			return entries[a].q > entries[b].q
		}
		return entries[a].order < entries[b].order
	})
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.tag)
	}
	return out
}

// parseQ 解析 q 值；非法或越界按 1.0 处理（宽松解析，不因一个坏值丢掉整项）。
func parseQ(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 1.0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 1.0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
