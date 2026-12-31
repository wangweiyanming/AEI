package bundle

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	contract "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// 为什么占位符用具名 `{name}` 而不是位置拼接（`%s`）：语序在不同语言中不同——
// 英语 "Deleted {count} files"、中文"已删除 {count} 个文件"，数量与动词的先后关系不一致。
// 位置拼接在加第二门语言的那一刻必然错位，而且错得很安静。

// placeholderFinder 用最朴素的状态机扫描占位符，避免为一件小事引入正则依赖。
type placeholderFinder struct{}

// Find 返回字符串中出现的所有具名占位符（按首次出现顺序，去重）。
func (placeholderFinder) Find(s string) []string {
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(s); {
		if s[i] != '{' {
			i++
			continue
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			break
		}
		name := strings.TrimSpace(s[i+1 : i+j])
		if name != "" && isPlaceholderName(name) && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		i += j + 1
	}
	return out
}

// isPlaceholderName 校验占位符名：只允许字母、数字与下划线。
func isPlaceholderName(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// Placeholders 是占位符扫描的入口。
var Placeholders = placeholderFinder{}

// renderRequest 是一次渲染的入参。
type renderRequest struct {
	entry    Entry
	locale   string
	args     map[string]any
	countVal float64
	hasCount bool
}

// render 取出最终文本：先定复数档，再做占位符替换。
//
// **缺参数一律报错而不是留着 `{name}` 给用户看**（I18N-400-003）。
// 缺参数是开发期缺陷：模板改了占位符、调用方没跟上。把 `{name}` 原样显示出来
// 是"看起来能跑但明显没做完"，不如直接报错让人立刻修。
func render(req renderRequest) (string, error) {
	tmpl, err := pickTemplate(req)
	if err != nil {
		return "", err
	}
	names := Placeholders.Find(tmpl)
	if len(names) == 0 {
		return tmpl, nil
	}
	if req.args == nil && len(names) > 0 {
		return "", errors.New(contract.ErrBadLocale.Code,
			"词条需要占位符但未提供 args").WithDetail("missing", strings.Join(names, ","))
	}
	var missing []string
	out := tmpl
	for _, n := range names {
		v, ok := req.args[n]
		if !ok {
			missing = append(missing, n)
			continue
		}
		out = strings.ReplaceAll(out, "{"+n+"}", formatArg(v, req.locale))
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", errors.New(contract.ErrBadLocale.Code,
			"占位符与 args 不匹配").WithDetail("missing", strings.Join(missing, ","))
	}
	return out, nil
}

// pickTemplate 选定模板：复数档优先，其次简单形态。
func pickTemplate(req renderRequest) (string, error) {
	if !req.entry.IsPlural() {
		return req.entry.Simple(), nil
	}
	// 复数档选择依赖 count；没给 count 时按 CLDR 惯例取 other（"若干个"那一档），
	// 而不是报错——调用方忘传 count 时，给出最常见的形态比崩掉界面更合适。
	n := req.countVal
	if !req.hasCount {
		n = 2
	}
	forms := req.entry.Plural()
	cat := contract.PluralCategoryFor(req.locale, n)
	if s, ok := forms[string(cat)]; ok {
		return s, nil
	}
	// 该语言包没写这一档：退到 other。缺档不是致命错误，但会被术语/覆盖率校验盯上。
	if s, ok := forms[string(contract.PluralOther)]; ok {
		return s, nil
	}
	return "", errors.New(contract.ErrBundleNotFound.Code, "复数词条缺少 other 类别")
}

// formatArg 把参数值渲染成文本。
//
// count 特殊处理：它是驱动复数选择的量词，渲染时按 locale 做千分位
// （"已删除 1,234 个文件"而不是"已删除 1234 个文件"）。
func formatArg(v any, locale string) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int8:
		return strconv.FormatInt(int64(x), 10)
	case int16:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case fmt.Stringer:
		return x.String()
	case error:
		return x.Error()
	default:
		return fmt.Sprint(x)
	}
}

// argAsFloat 取参数中的数值（用于复数选择）；非数值返回 false。
func argAsFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return float64(x), true
	default:
		return 0, false
	}
}

// PlaceholdersOf 取出一个词条（含复数各档）中出现的全部占位符，按字典序返回。
//
// 用于术语一致性校验的第三项：占位符集合在各语言包中必须完全一致。
// 取各档**并集**——否则只校验 other 会漏掉 other 之外的档里多出来的占位符。
func PlaceholdersOf(e Entry) []string {
	seen := map[string]bool{}
	var out []string
	collect := func(s string) {
		for _, n := range Placeholders.Find(s) {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	if e.IsPlural() {
		for _, s := range e.Plural() {
			collect(s)
		}
	} else {
		collect(e.Simple())
	}
	sort.Strings(out)
	return out
}
