// Package contract 定义 **C29 多语言与本地化服务**（Localization Service）的接口契约。
//
// 契约来源：设计文档 5.19（第五批契约卡）与 6.13（国际化）。
//
//   - 职责：系统内**所有面向人呈现的文本**统一取词——界面文案、配置向导话术、
//     错误提示、通知模板、导出文件元数据与命名
//   - 接口：T / Resolve / ListLocales / Reload / Format（均为同步调用）
//   - 错误码：I18N-404-001 语言包不存在／I18N-422-002 语言包校验失败／
//     I18N-400-003 locale 非法或占位符与 args 不匹配／I18N-409-004 默认语言包不可删除或降级
//   - 超时：取词 20ms（内存操作）不重试；语言包加载 5s、重试 2 次
//   - 降级：缺词→回退默认语言**并留痕告警**（fallback_used=true），**绝不返回空串或键名**；
//     语言包损坏→沿用上一版并告警，界面不得因此不可用
//   - 指标：aei_i18n_lookup_total / aei_i18n_fallback_total /
//     aei_i18n_bundle_version / aei_i18n_missing_entries
//   - 版本：契约 v1。区域标识符**一律用 BCP 47**；首期 zh-Hans（默认）/ zh-Hant / en；
//     新增一门语言只需新增资源包，**不改任何 Go / TS 代码**——该约定冻结
//
// **边界（务必看清）**：C29 只管"呈现"，不管"理解"。模型用什么语言推理、
// 输出什么语言，由 C01 模型网关与 C02 智能路由器按提示词与模型能力决定，
// 不在本组件职责内。本组件负责的是"系统自己说出来的话"。
//
// **存储与呈现分离**：语言偏好只是用户的一个属性，切换语言不改变任何已存储数据。
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C29"

// Domain 错误码域。
const Domain = "I18N"

// 契约卡定义的错误码。
var (
	// ErrBundleNotFound 语言包不存在（含：locale 未登记、词条在回退链中也不存在）。
	ErrBundleNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 1), "语言包不存在")
	// ErrBundleInvalid 语言包校验失败：结构非法或 checksum 不符。
	ErrBundleInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "语言包校验失败（结构非法或校验值不符）")
	// ErrBadLocale locale 非法，或占位符与 args 不匹配。
	ErrBadLocale = errors.New(errors.NewCode(Domain, errors.BadRequest, 3), "locale 非法或占位符与 args 不匹配")
	// ErrDefaultLocked 试图删除或降级默认语言包（拒绝）。
	ErrDefaultLocked = errors.New(errors.NewCode(Domain, errors.Conflict, 4), "默认语言包不可删除或降级")
)

// 契约卡声明的阈值。
const (
	// DefaultLocale 系统默认语言。缺词一律回退到这里。
	DefaultLocale = "zh-Hans"

	// TimeoutLookup 取词超时。取词是纯内存操作，20ms 已经很宽松——
	// 超了说明实现有问题（比如在取词路径上做了 I/O）。
	TimeoutLookup = 20 * time.Millisecond
	// TimeoutLoad 语言包加载超时。
	TimeoutLoad = 5 * time.Second
	// LoadRetries 语言包加载的重试次数。
	LoadRetries = 2

	// MaxKeyLength 词条键的最大长度。
	MaxKeyLength = 256
	// MaxArgs 单次取词允许的最大参数个数（防滥用，也防占位符替换被做成放大器）。
	MaxArgs = 64
)

// 指标名。
const (
	MetricLookupTotal    = "aei_i18n_lookup_total"
	MetricFallbackTotal  = "aei_i18n_fallback_total"
	MetricBundleVersion  = "aei_i18n_bundle_version"
	MetricMissingEntries = "aei_i18n_missing_entries"
)

// FormatKind 是区域格式的类别。
type FormatKind string

const (
	// FormatDate 日期与时间。**存储一律 UTC ISO-8601，只在呈现时转本地时区。**
	FormatDate FormatKind = "date"
	// FormatNumber 数字：千分位与小数点按 locale。
	FormatNumber FormatKind = "number"
	// FormatCurrency 货币：符号与位置按 locale。
	FormatCurrency FormatKind = "currency"
	// FormatTimezone 时区呈现。
	FormatTimezone FormatKind = "timezone"
)

// Status 是语言包的发布状态。
type Status string

const (
	// StatusActive 完整语言包。
	StatusActive Status = "active"
	// StatusBeta 覆盖度不足（如 < 80%）。**如实标注，不以"部分翻译"冒充完整语言版本。**
	StatusBeta Status = "beta"
)

// TRequest 取词请求。
//
// 复数：若词条是复数对象，则按 args 中的保留键 `count` 选择 CLDR 复数类别。
// 契约卡的 T 输入 Schema 只有 `key/locale/args/fallback`，没有单独的计数字段——
// 用 `args["count"]` 承载既不改动 Schema，又符合"占位符一律具名"的约定。
type TRequest struct {
	Key string `json:"key"`
	// Locale 为空时用 DefaultLocale。
	Locale string `json:"locale,omitempty"`
	// Args 具名占位符的值。count 为复数选择保留键。
	Args map[string]any `json:"args,omitempty"`
	// Fallback 覆盖默认回退语言（默认回退到 DefaultLocale）。
	Fallback string `json:"fallback,omitempty"`
}

// TResult 取词结果。
//
// **Hit 与 FallbackUsed 是两回事**：Hit=false 表示请求的语言里没有这个词条；
// FallbackUsed=true 表示最终返回的是回退语言的文本。两者都记指标，
// 因为"缺词"是要被看见并补上的债，不能静悄悄吞掉。
type TResult struct {
	Text         string `json:"text"`
	Locale       string `json:"locale"`
	Hit          bool   `json:"hit"`
	FallbackUsed bool   `json:"fallback_used"`
}

// ResolveRequest 语言协商请求。
type ResolveRequest struct {
	// UserPref 用户在用户站点（C33）显式设置的语言偏好（存为用户属性）。
	UserPref string `json:"user_pref,omitempty"`
	// TenantDefault 租户默认语言（C27，企业部署可统一指定）。
	TenantDefault string `json:"tenant_default,omitempty"`
	// AcceptLanguage 浏览器 / 客户端的 Accept-Language 原始头。
	AcceptLanguage string `json:"accept_language,omitempty"`
}

// LocaleMeta 语言包元信息。
type LocaleMeta struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Status   Status  `json:"status"`
	Coverage float64 `json:"coverage"`
}

// ReloadRequest 语言包热重载请求。
type ReloadRequest struct {
	// BundleRef 语言包引用（目录路径或对象存储的 key，由 impl 解释）。
	BundleRef string `json:"bundle_ref"`
	// Checksum 期望的 checksum（hex(SHA-256)）。不符即 I18N-422-002 且沿用上一版。
	Checksum string `json:"checksum"`
}

// BundleInfo 语言包信息。
type BundleInfo struct {
	Locale  string   `json:"locale"`
	Version string   `json:"version"`
	Entries int      `json:"entries"`
	Missing []string `json:"missing,omitempty"`
}

// FormatRequest 区域格式请求。
//
// Value 接受的类型：time.Time（date / timezone）、整数或 float64（number / currency）、
// 十进制字符串（currency，**推荐**——避免浮点表示误差）。
type FormatRequest struct {
	Value  any        `json:"value"`
	Kind   FormatKind `json:"kind"`
	Locale string     `json:"locale"`
	// Layout 覆盖资源包中的默认格式（可选）。date 用 Go 时间布局串。
	Layout string `json:"layout,omitempty"`
	// TimeZone 目标时区名（IANA）。仅 date / timezone 有效；为空取 locale 默认时区。
	TimeZone string `json:"time_zone,omitempty"`
	// Currency ISO 4217 货币码。仅 currency 有效；为空取 locale 默认货币。
	Currency string `json:"currency,omitempty"`
}

// Localization 是 C29 的对外契约。
//
// 全部为同步调用：取词在界面渲染的热路径上，做成异步只会把简单问题复杂化。
type Localization interface {
	// T 取词。缺词回退默认语言并留痕，绝不返回空串或键名。
	T(ctx context.Context, req TRequest) (TResult, error)
	// Resolve 语言协商：用户偏好 > 租户默认 > Accept-Language > DefaultLocale。
	Resolve(ctx context.Context, req ResolveRequest) (string, error)
	// ListLocales 列出已登记的语言包。
	ListLocales(ctx context.Context) ([]LocaleMeta, error)
	// Reload 热重载语言包，不重启即可生效。
	Reload(ctx context.Context, req ReloadRequest) (BundleInfo, error)
	// Format 区域格式（与文案分开的独立通路）。
	Format(ctx context.Context, req FormatRequest) (string, error)
	// Health 三态健康检查。
	Health() health.Report
}
