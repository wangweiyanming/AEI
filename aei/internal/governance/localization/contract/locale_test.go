package contract

import (
	"reflect"
	"testing"
)

func TestNormalizeLocale(t *testing.T) {
	cases := map[string]string{
		"zh-hans":    "zh-Hans",
		"ZH-HANT":    "zh-Hant",
		"zh-hant-hk": "zh-Hant-HK",
		"en":         "en",
		"EN-us":      "en-US",
		"  zh-Hans ": "zh-Hans",
		"zh--Hans":   "zh-Hans", // 容忍连续分隔符
		"":           "",
	}
	for in, want := range cases {
		if got := NormalizeLocale(in); got != want {
			t.Errorf("NormalizeLocale(%q)=%q，期望 %q", in, got, want)
		}
	}
}

// TestNormalizeLocaleIsIdempotent 是规范化的性质测试：规范化两次与一次相同。
//
// 这条性质很关键——语言标签会被反复传入传出（请求头、用户属性、租户配置），
// 若不幂等，同一门语言会在不同路径上得到不同写法，最终表现为"取词随机落空"。
func TestNormalizeLocaleIsIdempotent(t *testing.T) {
	for _, in := range []string{"ZH-hans", "zh-Hant-HK", "en-US", "de", "sr-Latn-RS"} {
		once := NormalizeLocale(in)
		if twice := NormalizeLocale(once); twice != once {
			t.Errorf("%q 规范化不幂等：%q -> %q", in, once, twice)
		}
	}
}

func TestValidateLocale(t *testing.T) {
	valid := []string{"zh-Hans", "zh-Hant", "en", "en-US", "sr-Latn-RS", "de"}
	for _, s := range valid {
		if !ValidateLocale(s) {
			t.Errorf("%q 应判为合法", s)
		}
	}
	invalid := []string{"", "zh_Hans", "z", "zh-", "1", "zh-Hans!", "not a locale", "zh--Hans"}
	for _, s := range invalid {
		if ValidateLocale(s) {
			t.Errorf("%q 应判为非法", s)
		}
	}
}

func TestPrimaryLanguage(t *testing.T) {
	cases := map[string]string{
		"zh-Hant-HK": "zh",
		"EN-us":      "en",
		"":           "",
		"de":         "de",
	}
	for in, want := range cases {
		if got := PrimaryLanguage(in); got != want {
			t.Errorf("PrimaryLanguage(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func TestMatchLocale(t *testing.T) {
	loaded := []string{"zh-Hans", "zh-Hant", "en"}
	cases := []struct {
		want string
		have string
	}{
		{"en", "en"},              // 精确
		{"en-US", "en"},           // 截断
		{"zh-Hant-HK", "zh-Hant"}, // 逐级截断
		{"zh", "zh-Hans"},         // 主语言映射
		{"zh-CN", "zh-Hans"},      // 主语言映射（zh-CN 无 zh-CN 包）
		{"de", ""},                // 无法匹配
		{"", ""},                  // 空输入
	}
	for _, c := range cases {
		if got := MatchLocale(c.want, loaded); got != c.have {
			t.Errorf("MatchLocale(%q)=%q，期望 %q", c.want, got, c.have)
		}
	}
}

// TestMatchLocaleReturnsRegisteredSpelling 验证返回的是**登记时的原始写法**。
//
// 调用方可能用返回值去查表（map 以登记值为键），
// 若这里返回规范化后的新写法，就会查不到——一个非常隐蔽的空指针式缺陷。
func TestMatchLocaleReturnsRegisteredSpelling(t *testing.T) {
	loaded := []string{"zh-hans", "en"} // 故意用非规范写法登记
	if got := MatchLocale("zh-Hans", loaded); got != "zh-hans" {
		t.Errorf("应返回登记时的原始写法 zz，实际 %q", got)
	}
}

func TestMatchLocaleSkipsEmptyAndDups(t *testing.T) {
	loaded := []string{"", "en", "EN"}
	if got := MatchLocale("en", loaded); got != "en" {
		t.Errorf("重复登记时取首个，实际 %q", got)
	}
}

func TestParseAcceptLanguage(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"空", "", nil},
		{"单个", "en", []string{"en"}},
		{"q 值排序", "en;q=0.3,zh-Hans;q=0.9", []string{"zh-Hans", "en"}},
		{"同 q 保持原文顺序", "en,zh-Hans", []string{"en", "zh-Hans"}},
		{"通配符被忽略", "*,en", []string{"en"}},
		{"非法项被丢弃", "not a locale,en", []string{"en"}},
		{"规范大小写", "ZH-HANS", []string{"zh-Hans"}},
		{"q 值越界被夹紧", "en;q=9,zh;q=-1", []string{"en", "zh"}},
		{"q 值非法按 1.0", "en;q=abc,zh;q=0.5", []string{"en", "zh"}},
	}
	for _, c := range cases {
		got := ParseAcceptLanguage(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s：ParseAcceptLanguage(%q)=%v，期望 %v", c.name, c.in, got, c.want)
		}
	}
}

func TestDefaultLocaleForLanguage(t *testing.T) {
	if got := DefaultLocaleForLanguage("zh"); got != "zh-Hans" {
		t.Errorf("zh 应映射到 zh-Hans，实际 %q", got)
	}
	if got := DefaultLocaleForLanguage("ZH"); got != "zh-Hans" {
		t.Errorf("大小写不敏感，实际 %q", got)
	}
	if got := DefaultLocaleForLanguage("de"); got != "" {
		t.Errorf("未登记语言应返回空串，实际 %q", got)
	}
}
