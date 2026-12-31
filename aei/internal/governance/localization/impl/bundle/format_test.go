package bundle

import (
	"context"
	"strings"
	"testing"
	"time"

	contract "github.com/aei/aei/internal/governance/localization/contract"
)

// mustTime 构造一个确定的时刻，避免测试依赖本地时区。
func mustTime(t *testing.T) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, "2026-10-27T15:04:05Z")
	if err != nil {
		t.Fatalf("构造时间失败：%v", err)
	}
	return tm
}

func TestFormatDateByLocale(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()
	tm := mustTime(t)

	zh, err := s.Format(ctx, contract.FormatRequest{Value: tm, Kind: contract.FormatDate, Locale: "zh-Hans"})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	// 存的是 UTC 15:04:05，上海是 UTC+8 → 23:04:05。
	if !strings.Contains(zh, "23:04:05") {
		t.Errorf("应按 locale 默认时区呈现（+8），实际 %q", zh)
	}

	utc, err := s.Format(ctx, contract.FormatRequest{Value: tm, Kind: contract.FormatDate, Locale: "en"})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if !strings.Contains(utc, "15:04:05") {
		t.Errorf("en 默认 UTC，应保持 15:04:05，实际 %q", utc)
	}
}

// TestFormatDateLayoutOverride 验证显式 layout 覆盖。
func TestFormatDateLayoutOverride(t *testing.T) {
	s := openMini(t)
	got, err := s.Format(context.Background(), contract.FormatRequest{
		Value: mustTime(t), Kind: contract.FormatDate, Locale: "en", Layout: "2006/01/02",
	})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if got != "2026/10/27" {
		t.Errorf("应使用覆盖 layout，实际 %q", got)
	}
}

func TestFormatUnknownTimeZone(t *testing.T) {
	s := openMini(t)
	_, err := s.Format(context.Background(), contract.FormatRequest{
		Value: mustTime(t), Kind: contract.FormatDate, Locale: "en", TimeZone: "Mars/Olympus",
	})
	if got := codeOf(t, err); got != string(contract.ErrBadLocale.Code) {
		t.Fatalf("未知时区应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
}

func TestFormatTimezone(t *testing.T) {
	s := openMini(t)
	got, err := s.Format(context.Background(), contract.FormatRequest{
		Value: mustTime(t), Kind: contract.FormatTimezone, Locale: "zh-Hans",
	})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if !strings.Contains(got, "+8") {
		t.Errorf("应呈现 UTC+8，实际 %q", got)
	}
	if !strings.Contains(got, "Asia/Shanghai") {
		t.Errorf("应带 IANA 时区名，实际 %q", got)
	}

	en, err := s.Format(context.Background(), contract.FormatRequest{
		Value: mustTime(t), Kind: contract.FormatTimezone, Locale: "en",
	})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if !strings.Contains(en, "UTC") {
		t.Errorf("en 应呈现 UTC，实际 %q", en)
	}
	// 缩写会撞车（CST 同时是中国标准时间/美国中部时间/古巴标准时间），
	// 因此必须给 IANA 名——排障时 "CST" 等于没说。
	if strings.Contains(en, "CST") {
		t.Errorf("不应只给缩写，必须给 IANA 名，实际 %q", en)
	}
}

func TestFormatNumber(t *testing.T) {
	s := openMini(t)
	cases := []struct {
		val  any
		want string
	}{
		{1234567, "1,234,567"},
		{int64(-1234), "-1,234"},
		{0, "0"},
		{999, "999"},
		{"12345.6789", "12,345.6789"}, // 字符串形式保留原始精度
	}
	for _, c := range cases {
		got, err := s.Format(context.Background(), contract.FormatRequest{
			Value: c.val, Kind: contract.FormatNumber, Locale: "en",
		})
		if err != nil {
			t.Errorf("格式化 %v 失败：%v", c.val, err)
			continue
		}
		if got != c.want {
			t.Errorf("number(%v)=%q，期望 %q", c.val, got, c.want)
		}
	}
}

// TestFormatCurrency 验证符号与位置按 locale。
func TestFormatCurrency(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	zh, err := s.Format(ctx, contract.FormatRequest{Value: 1234.5, Kind: contract.FormatCurrency, Locale: "zh-Hans"})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if zh != "¥1,234.50" {
		t.Errorf("人民币应为 ¥1,234.50，实际 %q", zh)
	}

	en, err := s.Format(ctx, contract.FormatRequest{Value: 1234.5, Kind: contract.FormatCurrency, Locale: "en"})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if en != "$1,234.50" {
		t.Errorf("美元应为 $1,234.50，实际 %q", en)
	}
}

// TestFormatCurrencyOverride 验证显式货币码覆盖 locale 默认。
//
// 同一门语言下也会显示外币：中文界面里的美元金额不应被显示成人民币符号。
func TestFormatCurrencyOverride(t *testing.T) {
	s := openMini(t)
	got, err := s.Format(context.Background(), contract.FormatRequest{
		Value: 99, Kind: contract.FormatCurrency, Locale: "zh-Hans", Currency: "USD",
	})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if got != "$99.00" {
		t.Errorf("显式 USD 应显示 $，实际 %q", got)
	}
	// 未登记的货币码：显示码本身，绝不臆造符号。
	got, err = s.Format(context.Background(), contract.FormatRequest{
		Value: 99, Kind: contract.FormatCurrency, Locale: "zh-Hans", Currency: "XYZ",
	})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if !strings.Contains(got, "XYZ") {
		t.Errorf("未登记货币应显示货币码，实际 %q", got)
	}
}

func TestFormatRejectsBadInput(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	if got := codeOf(t, mustErrFormat(s.Format(ctx, contract.FormatRequest{
		Value: 1, Kind: "percent", Locale: "en",
	}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("未知格式类别应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErrFormat(s.Format(ctx, contract.FormatRequest{
		Value: "abc", Kind: contract.FormatNumber, Locale: "en",
	}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("非数值文本应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErrFormat(s.Format(ctx, contract.FormatRequest{
		Value: mustTime(t), Kind: contract.FormatDate, Locale: "bad locale",
	}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("非法 locale 应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErrFormat(s.Format(ctx, contract.FormatRequest{
		Value: "2026-10-27", Kind: contract.FormatDate, Locale: "en",
	}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("date 类别要求 time.Time，字符串应被拒，实际 %s", got)
	}
}

func mustErrFormat(_ string, err error) error { return err }

// TestFormatDefaultLocaleWhenEmpty 验证 locale 为空时用系统默认。
func TestFormatDefaultLocaleWhenEmpty(t *testing.T) {
	s := openMini(t)
	got, err := s.Format(context.Background(), contract.FormatRequest{Value: 1000, Kind: contract.FormatNumber})
	if err != nil {
		t.Fatalf("格式化失败：%v", err)
	}
	if got != "1,000" {
		t.Errorf("应回落到默认语言格式，实际 %q", got)
	}
}

func TestGroupDigits(t *testing.T) {
	nf := NumberFormat{Group: ",", Decimal: ".", GroupSize: 3}
	cases := map[string]string{
		"0":         "0",
		"123":       "123",
		"1234":      "1,234",
		"1234567":   "1,234,567",
		"-1234567":  "-1,234,567",
		"12.50":     "12.50", // 小数部分原样保留
		"1234.5678": "1,234.5678",
	}
	for in, want := range cases {
		if got := groupDigits(in, nf); got != want {
			t.Errorf("groupDigits(%q)=%q，期望 %q", in, got, want)
		}
	}
	// 未配置分隔符时用逗号，而不是把数字挤成一团。
	if got := groupDigits("1234", NumberFormat{}); got != "1,234" {
		t.Errorf("缺省分隔符应回退逗号，实际 %q", got)
	}
	// 非 3 位分组：group_size 的语义是"每 N 位一分"，从右往左。
	//
	// 注意：印度的 lakh 风格（首组 3 位、其后每 2 位 → 12,34,567）**不是**
	// group_size 能表达的，它需要额外的"首组位数"参数。本实现不做这件事，
	// 也不假装支持——宁可输出规则一致的 "1,23,45,67"，也不输出一个偶尔对偶尔错的格式。
	twoGroup := NumberFormat{Group: ",", Decimal: ".", GroupSize: 2}
	if got := groupDigits("1234567", twoGroup); got != "1,23,45,67" {
		t.Errorf("2 位分组应得 1,23,45,67，实际 %q", got)
	}
}
