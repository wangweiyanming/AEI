package bundle

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	contract "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// Format 区域格式（与文案分开的独立通路）。
//
// **一条硬规则：存储与呈现分离。** 所有落库内容（时间、金额、排序键）
// 一律按 UTC ISO-8601 与原始精度保存，locale 只影响"显示成什么样"。
// 因此本方法**只读格式化，绝不产生任何要被存回去的值**。
func (s *Service) Format(ctx context.Context, req contract.FormatRequest) (string, error) {
	locale := strings.TrimSpace(req.Locale)
	if locale == "" {
		locale = s.DefaultLocale()
	}
	locale = contract.NormalizeLocale(locale)
	if !contract.ValidateLocale(locale) {
		return "", errors.New(contract.ErrBadLocale.Code, "locale 非法："+req.Locale)
	}

	switch req.Kind {
	case contract.FormatDate, contract.FormatTimezone:
		return s.formatTime(req, locale)
	case contract.FormatNumber, contract.FormatCurrency:
		return s.formatNumber(req, locale)
	default:
		return "", errors.New(contract.ErrBadLocale.Code, "未知的格式类别："+string(req.Kind))
	}
}

// formatTime 处理日期与时区。
func (s *Service) formatTime(req contract.FormatRequest, locale string) (string, error) {
	t, ok := asTime(req.Value)
	if !ok {
		return "", errors.New(contract.ErrBadLocale.Code,
			string(req.Kind)+" 类别要求 value 为 time.Time")
	}
	f, _ := s.FormatsOf(locale)

	tzName := strings.TrimSpace(req.TimeZone)
	if tzName == "" {
		tzName = f.TimeZone
	}
	// 存的是 UTC，呈现才转时区；时区无效时不静默用 UTC——
	// 那会让用户看到一个"没报错但不对"的时间。
	if tzName != "" {
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			return "", errors.New(contract.ErrBadLocale.Code, "未知时区："+tzName)
		}
		t = t.In(loc)
	}

	if req.Kind == contract.FormatTimezone {
		_, offset := t.Zone()
		// 用 **IANA 名**而不是 t.Zone() 给出的缩写：缩写会撞车且不稳定
		// （中国标准时间、美国中部时间、古巴标准时间都叫 CST），
		// 排障时看到 "CST" 等于没说，看到 "Asia/Shanghai" 才有信息量。
		iana := tzName
		if iana == "" {
			iana = t.Location().String()
		}
		return formatZone(iana, offset, locale), nil
	}

	layout := strings.TrimSpace(req.Layout)
	if layout == "" {
		layout = f.Date.DateTime
	}
	if layout == "" {
		layout = time.RFC3339
	}
	return t.Format(layout), nil
}

// formatZone 呈现时区：本地化的"UTC+8"样式 + 括号里的 IANA 名。
func formatZone(iana string, offsetSec int, locale string) string {
	sign := "+"
	off := offsetSec
	if off < 0 {
		sign = "-"
		off = -off
	}
	hours := off / 3600
	minutes := (off % 3600) / 60
	label := "UTC"
	if locale == "zh-Hans" || locale == "zh-Hant" {
		label = "协调世界时"
	}
	out := fmt.Sprintf("%s%s%d", label, sign, hours)
	if minutes != 0 {
		out += fmt.Sprintf(":%02d", minutes)
	}
	if iana != "" {
		out += " (" + iana + ")"
	}
	return out
}

// formatNumber 处理数字与货币。
func (s *Service) formatNumber(req contract.FormatRequest, locale string) (string, error) {
	f, _ := s.FormatsOf(locale)

	var text string
	if s, ok := req.Value.(string); ok {
		// 十进制字符串：金额推荐用这种形式传入（避免浮点表示误差）。
		trimmed := strings.TrimSpace(s)
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return "", errors.New(contract.ErrBadLocale.Code, "value 不是合法数值："+trimmed)
		}
		text = groupDigits(trimmed, f.Number)
	} else {
		v, ok := asFloat(req.Value)
		if !ok {
			return "", errors.New(contract.ErrBadLocale.Code,
				string(req.Kind)+" 类别要求 value 为数值或十进制字符串")
		}
		digits := 0
		if req.Kind == contract.FormatCurrency {
			digits = f.Currency.Digits
		}
		text = groupDigits(strconv.FormatFloat(v, 'f', digits, 64), f.Number)
	}

	if req.Kind == contract.FormatNumber {
		return text, nil
	}

	// 货币：符号与位置按 locale。
	symbol := f.Currency.Symbol
	if code := strings.TrimSpace(req.Currency); code != "" {
		// 显式指定货币码时优先用它——同一门语言下也会显示外币（如 zh-Hans 下的 USD）。
		symbol = currencySymbol(code, symbol)
	}
	body := text
	if f.Currency.Space {
		sep := " "
		if strings.HasPrefix(locale, "zh") || strings.HasPrefix(locale, "ja") {
			sep = " "
		}
		if strings.EqualFold(f.Currency.Position, "after") {
			return body + sep + symbol, nil
		}
		return symbol + sep + body, nil
	}
	if strings.EqualFold(f.Currency.Position, "after") {
		return body + symbol, nil
	}
	return symbol + body, nil
}

// currencySymbol 给出货币码的符号；未登记时**退回货币码本身**。
//
// 为什么不报错：货币码每天都在变（新增、重定值），
// 把符号表写死在代码里意味着每次变动都要改代码发版；
// 显示 "USD 12.00" 虽然不如 "$12.00" 漂亮，但**绝不会显示错的符号**——
// 在金额这件事上，"不漂亮"远好过"看起来对其实是错的"。
func currencySymbol(code string, fallback string) string {
	if s, ok := currencySymbols[strings.ToUpper(code)]; ok {
		return s
	}
	return code
}

// currencySymbols 常见货币符号表（ISO 4217）。
//
// 这张表是**呈现优化**，不是权威源：未命中就显示货币码。
// 它也不该被当成汇率或货币定义来用。
var currencySymbols = map[string]string{
	"CNY": "¥", "RMB": "¥",
	"USD": "$",
	"EUR": "€",
	"GBP": "£",
	"JPY": "¥",
	"HKD": "HK$",
	"TWD": "NT$",
	"KRW": "₩",
	"INR": "₹",
	"RUB": "₽",
	"SGD": "S$",
	"AUD": "A$",
	"CAD": "C$",
	"CHF": "CHF",
	"THB": "฿",
	"VND": "₫",
}

// groupDigits 按 locale 的千分位与小数点重新排版一个十进制字符串。
//
// 入参必须是已定好小数位的十进制串（如 "-12345.67"）。
// 这样做而不是先转 float 再加分隔符，是为了**不引入新的舍入误差**：
// 金额的精度由存储侧决定，呈现层无权改变它。
func groupDigits(s string, nf NumberFormat) string {
	group := nf.Group
	decimal := nf.Decimal
	if decimal == "" {
		decimal = "."
	}
	size := nf.GroupSize
	if size <= 0 {
		size = 3
	}

	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	intPart := s
	fracPart := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart = s[:i]
		fracPart = s[i+1:]
	}

	// 默认千分位：只在没有显式配置时才用逗号（避免 group="" 导致数字被挤成一团）。
	if group == "" {
		group = ","
	}

	var b strings.Builder
	n := len(intPart)
	for i := 0; i < n; i++ {
		if i > 0 && (n-i)%size == 0 {
			b.WriteString(group)
		}
		b.WriteByte(intPart[i])
	}
	out := b.String()
	if fracPart != "" {
		// 小数部分原样保留（含末尾的 0——那是精度的一部分，不能自作主张去掉）。
		out += decimal + fracPart
	}
	if neg {
		out = "-" + out
	}
	return out
}

// asTime 尝试把 value 解释为 time.Time。
func asTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, true
	case *time.Time:
		if x == nil {
			return time.Time{}, false
		}
		return *x, true
	default:
		return time.Time{}, false
	}
}

// asFloat 尝试把 value 解释为 float64。
func asFloat(v any) (float64, bool) {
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
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	default:
		return 0, false
	}
}
