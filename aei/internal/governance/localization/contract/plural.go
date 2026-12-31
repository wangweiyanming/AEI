package contract

import (
	"math"
	"strings"
)

// PluralCategory 是 CLDR 复数类别。
//
// 为什么不做"加 s"：英语看着像只有单复两态，但波兰语有三态、俄语有四态、
// 阿拉伯语有六态。用 `n == 1 ? x : y` 硬编码，一旦加第二门语言就必然出错，
// 而且错得很隐蔽（界面上只是"看着怪"）。因此从第一天就走 CLDR 类别。
type PluralCategory string

const (
	PluralZero  PluralCategory = "zero"
	PluralOne   PluralCategory = "one"
	PluralTwo   PluralCategory = "two"
	PluralFew   PluralCategory = "few"
	PluralMany  PluralCategory = "many"
	PluralOther PluralCategory = "other"
)

// pluralRules 按主语言分派复数规则。
//
// **未登记的语言一律回退 other**——这是一条刻意的安全默认值：
// 给出错误的类别（比如把俄语的 2 判成 few 而它实际该是 many）会显示错文本；
// 而给出 other 至少是"最常见的那一档"，不会显得离谱。
// 新增语言时若需要精确复数，在此补一条规则即可（仍然不改接口）。
var pluralRules = map[string]func(n float64) PluralCategory{
	// 中文、日文、韩文等：无复数形态
	"zh": onlyOther, "ja": onlyOther, "ko": onlyOther, "th": onlyOther,
	"vi": onlyOther, "id": onlyOther, "ms": onlyOther, "km": onlyOther,
	"lo": onlyOther, "my": onlyOther, "bo": onlyOther,

	// 英语与多数西欧语言：1 为 one，其余 other
	"en": oneOther, "de": oneOther, "es": oneOther, "fr": frenchOne,
	"it": oneOther, "pt": oneOther, "nl": oneOther, "sv": oneOther,
	"da": oneOther, "nb": oneOther, "nn": oneOther, "fi": oneOther,
	"tr": oneOther, "el": oneOther, "he": oneOther, "hu": oneOther,

	// 俄语、乌克兰语、白俄罗斯语：one / few / many / other
	"ru": slavic, "uk": slavic, "be": slavic, "sr": slavic, "hr": slavic, "bs": slavic,

	// 波兰语、捷克语：one / few / many / other（边界不同）
	"pl": polish, "cs": czech, "sk": czech, "lt": lithuanian, "lv": latvian,

	// 阿拉伯语：六态
	"ar": arabic,
}

// PluralCategoryFor 返回给定语言与数值对应的 CLDR 复数类别。
//
// n 为浮点数：CLDR 的 many / few 等规则区分整数与小数，
// 例如英语的 `1.0` 严格说也走 one，而 `1.5` 走 other。
func PluralCategoryFor(locale string, n float64) PluralCategory {
	lang := PrimaryLanguage(locale)
	if fn, ok := pluralRules[lang]; ok {
		return fn(n)
	}
	return PluralOther
}

// isInteger 判断数值是否为整数（CLDR 多数规则要求"小数部分为 0"）。
func isInteger(n float64) bool {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return false
	}
	return n == math.Trunc(n)
}

// mod 取正整数模（Go 的 % 对负数给负余，CLDR 规则需要非负余）。
func mod(n float64, m float64) float64 {
	r := math.Mod(math.Abs(n), m)
	return r
}

func onlyOther(float64) PluralCategory { return PluralOther }

// oneOther：整数 1 为 one，其余 other。
func oneOther(n float64) PluralCategory {
	if isInteger(n) && math.Abs(n) == 1 {
		return PluralOne
	}
	return PluralOther
}

// frenchOne：法语 0 与 1 都走 one（"0 fichier" 而非 "0 fichiers"）。
func frenchOne(n float64) PluralCategory {
	if isInteger(n) && (math.Abs(n) == 0 || math.Abs(n) == 1) {
		return PluralOne
	}
	return PluralOther
}

// slavic：俄语类。n%10==1 且 n%100!=11 → one；n%10 in 2..4 且 n%100 not in 12..14 → few；
// 其余 → many（CLDR 中俄语的 0 与小数走 many）。
func slavic(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralMany
	}
	a := math.Abs(n)
	mod10 := mod(a, 10)
	mod100 := mod(a, 100)
	switch {
	case mod10 == 1 && mod100 != 11:
		return PluralOne
	case mod10 >= 2 && mod10 <= 4 && !(mod100 >= 12 && mod100 <= 14):
		return PluralFew
	default:
		return PluralMany
	}
}

// polish：n==1 → one；n%10 in 2..4 且 n%100 not in 12..14 → few；其余 → many。
func polish(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralOther
	}
	a := math.Abs(n)
	if a == 1 {
		return PluralOne
	}
	mod10 := mod(a, 10)
	mod100 := mod(a, 100)
	if mod10 >= 2 && mod10 <= 4 && !(mod100 >= 12 && mod100 <= 14) {
		return PluralFew
	}
	return PluralMany
}

// czech：1 → one；2..4 → few；其余 → other。
func czech(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralOther
	}
	a := math.Abs(n)
	switch {
	case a == 1:
		return PluralOne
	case a >= 2 && a <= 4:
		return PluralFew
	default:
		return PluralOther
	}
}

// lithuanian：one / few / many / other 四态。
func lithuanian(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralOther
	}
	a := math.Abs(n)
	mod10 := mod(a, 10)
	mod100 := mod(a, 100)
	switch {
	case mod10 == 1 && mod100 != 11:
		return PluralOne
	case mod10 >= 2 && mod10 <= 9 && !(mod100 >= 11 && mod100 <= 19):
		return PluralFew
	default:
		return PluralMany
	}
}

// latvian：0 → zero；末位为 1 且非 11 → one；其余 → other。
func latvian(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralOther
	}
	a := math.Abs(n)
	if a == 0 {
		return PluralZero
	}
	mod10 := mod(a, 10)
	mod100 := mod(a, 100)
	if mod10 == 1 && mod100 != 11 {
		return PluralOne
	}
	return PluralOther
}

// arabic：六态。0→zero 1→one 2→two 3..10,103..110→few 11..99,111..999→many 其余→other。
func arabic(n float64) PluralCategory {
	if !isInteger(n) {
		return PluralOther
	}
	a := math.Abs(n)
	mod100 := mod(a, 100)
	switch {
	case a == 0:
		return PluralZero
	case a == 1:
		return PluralOne
	case a == 2:
		return PluralTwo
	case mod100 >= 3 && mod100 <= 10:
		return PluralFew
	case mod100 >= 11 && mod100 <= 99:
		return PluralMany
	default:
		return PluralOther
	}
}

// PluralCategories 是资源包中允许出现的复数类别（用于结构校验）。
var PluralCategories = []PluralCategory{
	PluralZero, PluralOne, PluralTwo, PluralFew, PluralMany, PluralOther,
}

// IsPluralCategory 判断字符串是否是合法的 CLDR 复数类别。
func IsPluralCategory(s string) bool {
	for _, c := range PluralCategories {
		if strings.EqualFold(s, string(c)) {
			return true
		}
	}
	return false
}
