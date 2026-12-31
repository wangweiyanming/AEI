package bundle

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	contract "github.com/aei/aei/internal/governance/localization/contract"
)

// 资源目录的固定布局。
//
// 这套名字是**对外契约的一部分**：新增一门语言的流程是"复制目录、逐条翻译、登记 manifest"
// 因此文件名不能随实现改。
const (
	manifestFile = "manifest.json"
	glossaryFile = "glossary.json"

	domainUI      = "ui"
	domainErrors  = "errors"
	domainWizard  = "wizard"
	domainNotify  = "notify"
	domainFormats = "formats"
)

// domains 是需要按词条加载的域；formats 单独解析（它不是词条，是格式配置）。
var domains = []string{domainUI, domainErrors, domainWizard, domainNotify}

// Manifest 是 i18n/manifest.json 的结构。
type Manifest struct {
	Version       string           `json:"version"`
	DefaultLocale string           `json:"default_locale"`
	Locales       []ManifestLocale `json:"locales"`
}

// ManifestLocale 是 manifest 中的单条登记。
type ManifestLocale struct {
	Code string `json:"code"`
	Name string `json:"name"`
	// Status 为 active / beta。覆盖度不足的标 beta，**如实标注**。
	Status   string  `json:"status"`
	Coverage float64 `json:"coverage"`
}

// Glossary 是 i18n/glossary.json 的结构：概念 → 各语言的规范译法。
//
// 它是 6.13.3 术语一致性校验的基准——没有它，"同一个概念在不同语言包里译法不一致"
// 就没有判据，译法漂移会积累成后期无法收敛的债。
type Glossary struct {
	Version string                  `json:"version"`
	Terms   map[string]GlossaryTerm `json:"terms"`
}

// GlossaryTerm 是术语表中的一条：概念在各语言下的规范译法。
type GlossaryTerm struct {
	// 概念说明（便于人工审阅，不参与校验）
	Note  string            `json:"note,omitempty"`
	Forms map[string]string `json:"forms"`
}

// DomainFile 是一个域资源文件的结构。
type DomainFile struct {
	Domain  string           `json:"domain"`
	Entries map[string]Entry `json:"entries"`
}

// Entry 是词条值：要么是纯字符串，要么是 CLDR 复数对象。
//
// 为什么用自定义类型而不是 `map[string]any`：让**结构校验发生在反序列化时**，
// 非法形态（数字、数组、缺 other 的复数对象）在加载阶段就被拒绝，
// 而不是等到取词时才爆出一个难以定位的错误。
type Entry struct {
	simple string
	plural map[string]string
}

// UnmarshalJSON 只接受两种形态：字符串，或合法 CLDR 复数类别构成的对象。
func (e *Entry) UnmarshalJSON(b []byte) error {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" || trimmed == "null" {
		return fmt.Errorf("词条值不得为空")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			return fmt.Errorf("词条值不得为空字符串（缺词应整条不写，由回退兜底，而不是留空串）")
		}
		e.simple = s
		e.plural = nil
		return nil
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("词条值必须是字符串或复数对象，实得 %s", trimmed)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	out := make(map[string]string, len(m))
	for k, raw := range m {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("复数类别 %q 的值必须是字符串：%w", k, err)
		}
		if s == "" {
			return fmt.Errorf("复数类别 %q 的值不得为空", k)
		}
		out[k] = s
	}
	// 校验类别合法 + 必须有 other（它是所有语言的兜底档，缺了就等于该词条在部分数值下无文本）。
	for k := range out {
		if !contract.IsPluralCategory(k) {
			return fmt.Errorf("非法复数类别 %q（CLDR 只认 zero/one/two/few/many/other）", k)
		}
	}
	if _, ok := out["other"]; !ok {
		return fmt.Errorf("复数对象必须包含 other 类别")
	}
	e.simple = ""
	e.plural = out
	return nil
}

// MarshalJSON 还原为原始形态（便于工具回写与测试比对）。
func (e Entry) MarshalJSON() ([]byte, error) {
	if e.plural != nil {
		return json.Marshal(e.plural)
	}
	return json.Marshal(e.simple)
}

// Simple 返回简单形态的值；复数形态返回空串。
func (e Entry) Simple() string { return e.simple }

// Plural 返回复数对象；简单形态返回 nil。
func (e Entry) Plural() map[string]string { return e.plural }

// IsPlural 判断是否为复数形态。
func (e Entry) IsPlural() bool { return e.plural != nil }

// Formats 是 formats.json 的结构：区域格式配置（与文案分开的独立通路）。
type Formats struct {
	// TimeZone 该 locale 的默认时区（IANA 名）。
	TimeZone string `json:"timezone"`
	// Date 日期与时间的呈现布局（Go 布局串，见 time.Layout）。
	Date DateFormats `json:"date"`
	// Number 数字的千分位与小数点。
	Number NumberFormat `json:"number"`
	// Currency 货币符号、位置与小数位。
	Currency CurrencyFormat `json:"currency"`
	// Calendar 日历系统；首期只有格里历。
	Calendar string `json:"calendar"`
}

// DateFormats 日期时间的呈现布局。
type DateFormats struct {
	Short    string `json:"short"`    // 2006-01-02
	Long     string `json:"long"`     // 2006年1月2日
	Time     string `json:"time"`     // 15:04:05
	DateTime string `json:"datetime"` // 2006-01-02 15:04:05
}

// NumberFormat 数字格式。
type NumberFormat struct {
	Group     string `json:"group"`      // 千分位分隔符
	Decimal   string `json:"decimal"`    // 小数点
	GroupSize int    `json:"group_size"` // 每组位数，通常 3
}

// CurrencyFormat 货币格式。
type CurrencyFormat struct {
	// Code 默认货币（ISO 4217）。
	Code string `json:"code"`
	// Symbol 货币符号。
	Symbol string `json:"symbol"`
	// Position 符号位置：before / after。
	Position string `json:"position"`
	// Space 符号与数值之间是否留空格。
	Space bool `json:"space"`
	// Digits 小数位。**未配置时为 2**；显式 0 表示该货币不带小数（如 JPY）。
	Digits int `json:"digits"`
}

// UnmarshalJSON 在解析**前**先落默认值，从而区分"没写 digits"与"写了 digits: 0"。
//
// 为什么必须区分：JSON 的零值让两者都变成 0，于是"未配置"会被当成
// "该货币没有小数"——¥1234.50 会被四舍五入成 ¥1,235 显示出来。
// 金额栏里的四舍五入是事故，不是样式问题。
//
// 注意不能只在 CurrencyFormat 上做：`currency` 整个对象缺失时，
// encoding/json 根本不会调用它，默认值就落不下来。
func (f *Formats) UnmarshalJSON(b []byte) error {
	type plain Formats
	aux := plain{
		Number:   NumberFormat{GroupSize: 3},
		Currency: CurrencyFormat{Digits: 2},
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*f = Formats(aux)
	return nil
}

// readManifest 读取并校验 manifest。
func readManifest(fsys fs.FS) (Manifest, error) {
	var m Manifest
	if err := readJSON(fsys, manifestFile, &m); err != nil {
		return m, err
	}
	if m.Version == "" {
		return m, fmt.Errorf("%s 缺少 version", manifestFile)
	}
	if m.DefaultLocale == "" {
		return m, fmt.Errorf("%s 缺少 default_locale", manifestFile)
	}
	if !contract.ValidateLocale(m.DefaultLocale) {
		return m, fmt.Errorf("%s 的 default_locale %q 不是合法 BCP 47 标签", manifestFile, m.DefaultLocale)
	}
	if len(m.Locales) == 0 {
		return m, fmt.Errorf("%s 未登记任何语言", manifestFile)
	}
	seen := map[string]bool{}
	for _, l := range m.Locales {
		code := contract.NormalizeLocale(l.Code)
		if !contract.ValidateLocale(code) {
			return m, fmt.Errorf("%s 登记的 locale %q 不是合法 BCP 47 标签", manifestFile, l.Code)
		}
		if seen[code] {
			return m, fmt.Errorf("%s 重复登记 locale %q", manifestFile, code)
		}
		seen[code] = true
	}
	if !seen[contract.NormalizeLocale(m.DefaultLocale)] {
		return m, fmt.Errorf("%s 的 default_locale %q 未出现在 locales 中", manifestFile, m.DefaultLocale)
	}
	return m, nil
}

// readJSON 读取并解析一个 JSON 文件。
func readJSON(fsys fs.FS, name string, dst any) error {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return fmt.Errorf("读取 %s 失败：%w", name, err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("解析 %s 失败：%w", name, err)
	}
	return nil
}

// readDomain 读取一个域资源文件并校验词条键。
func readDomain(fsys fs.FS, locale, domain string) (map[string]Entry, error) {
	name := path.Join(locale, domain+".json")
	var df DomainFile
	if err := readJSON(fsys, name, &df); err != nil {
		return nil, err
	}
	if df.Entries == nil {
		return nil, fmt.Errorf("%s 缺少 entries", name)
	}
	for k := range df.Entries {
		if strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%s 存在空键", name)
		}
		if len(k) > contract.MaxKeyLength {
			return nil, fmt.Errorf("%s 的键 %q 超长（上限 %d）", name, k, contract.MaxKeyLength)
		}
		// 键必须是英文标识符式分级键——键本身与呈现语言无关。
		if !isKeyShape(k) {
			return nil, fmt.Errorf("%s 的键 %q 不符合分级键形态（只允许 [a-z0-9_.]）", name, k)
		}
	}
	return df.Entries, nil
}

// isKeyShape 校验词条键形态：小写字母、数字、点、下划线组成的分级键。
func isKeyShape(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_'
		if !ok {
			return false
		}
	}
	// 不以点开头或结尾，不含连续点（避免 "a..b" 这类看起来像打错的键）
	if k[0] == '.' || k[len(k)-1] == '.' || strings.Contains(k, "..") {
		return false
	}
	return true
}

// readFormats 读取区域格式配置；缺失时给出保守默认（不因此拒绝整个语言包）。
func readFormats(fsys fs.FS, locale string) (Formats, error) {
	name := path.Join(locale, domainFormats+".json")
	var f Formats
	if err := readJSON(fsys, name, &f); err != nil {
		return f, err
	}
	if f.Number.GroupSize <= 0 {
		f.Number.GroupSize = 3
	}
	if f.Currency.Digits < 0 {
		f.Currency.Digits = 2
	}
	return f, nil
}

// localeDirsSorted 返回资源根下所有已登记 locale 的目录名（按字典序，保证可复现）。
func localeDirsSorted(m Manifest) []string {
	out := make([]string, 0, len(m.Locales))
	for _, l := range m.Locales {
		out = append(out, contract.NormalizeLocale(l.Code))
	}
	sort.Strings(out)
	return out
}
