// Package contract 定义 **C11 专业技能包仓库**（Expertise Package Repository）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：承担专业技能包（`expertise.json`）的存储、版本与加载，
//     支持系统存储 / 本地存储 / 混合三种模式
//   - 接口：Fetch(ref, mode) -> Package；Publish(package) -> Version；List；
//     Rollback(ref, version)。同步调用
//   - 输入：`ref*（domain/name@version）`、`mode*（enum: system|local|hybrid）`、
//     `package`（发布时，含 Schema 校验）；`idempotency_key*`（发布时必填）
//   - 输出：成功：包内容或 `Version`；失败：统一错误结构
//   - 错误码：PKG-404-001 包不存在；PKG-403-002 本地模式禁止写入；
//     PKG-409-003 版本冲突；PKG-422-004 Schema 校验失败
//   - 超时：读取超时 2s、重试 2 次；**发布不重试**（需幂等键）
//   - 降级：本地模式不可写→**明确报错而非退回系统存储**；
//     **本地/私有模式绝不产生任何上传行为**；混合模式冲突时**优先本地**
//   - 依赖：C25 对象存储、C23 结构化存储、C26 身份与访问服务
//   - 健康与指标：aei_pkg_fetch_total／aei_pkg_publish_total／
//     aei_pkg_upload_blocked_total（**本地模式下应恒为 0**）
//   - 版本：契约 v1。**三种存储模式的行为差异是本组件的核心契约，
//     变更属破坏性变更**
//
// 与 C04 的衔接：C04 的 `TemplateRepo` 端口指向本组件，但**本包不得依赖 C04**
// 包内提示词通过 `Package.Prompts`
// 暴露，由装配层适配为 C04 的 Template。
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C11"

// Domain 错误码域。
const Domain = "PKG"

// 契约卡定义的错误码。
var (
	// ErrNotFound 包不存在。
	ErrNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 1), "包不存在")
	// ErrLocalReadOnly 本地模式禁止写入。
	ErrLocalReadOnly = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "本地模式禁止写入")
	// ErrVersionConflict 版本冲突。
	ErrVersionConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "版本冲突")
	// ErrSchemaInvalid Schema 校验失败。
	ErrSchemaInvalid = errors.New(errors.NewCode(Domain, errors.Unprocessable, 4), "Schema 校验失败")
	// ErrBadInput 请求入参非法（工程补充：mode 非法、ref 写法非法、缺少幂等键）。
	//
	// 错误类别仍在契约允许的十种之内，不新增类别。
	ErrBadInput = errors.New(errors.NewCode(Domain, errors.BadRequest, 5), "请求入参非法")
)

// 契约卡声明的阈值。
const (
	// FetchTimeout 读取超时。
	FetchTimeout = 2 * time.Second
	// MaxFetchRetries 读取重试次数（**发布不重试**）。
	MaxFetchRetries = 2
)

// 指标名。
const (
	MetricFetchTotal         = "aei_pkg_fetch_total"
	MetricPublishTotal       = "aei_pkg_publish_total"
	MetricUploadBlockedTotal = "aei_pkg_upload_blocked_total"
)

// StorageMode 存储模式——三种，与 3.3.3 一致。
type StorageMode string

const (
	// ModeSystem 系统存储：服务端 expertise/ 目录，共享与统一版本管理。
	ModeSystem StorageMode = "system"
	// ModeLocal 本地存储：用户指定的本地文件夹，**只读不写**。
	ModeLocal StorageMode = "local"
	// ModeHybrid 混合：两边都加载，**冲突时优先本地**。
	ModeHybrid StorageMode = "hybrid"
)

// IsValidMode 存储模式校验。
func IsValidMode(m StorageMode) bool {
	switch m {
	case ModeSystem, ModeLocal, ModeHybrid:
		return true
	}
	return false
}

// Writable 该模式是否允许写入（发布、回滚都算写）。
func (m StorageMode) Writable() bool {
	return m == ModeSystem
}

// PackageRef 包引用——写法 `domain/name@version` 冻结。
type PackageRef struct {
	// Domain 领域，如 industrial_manufacturing。
	Domain string `json:"domain"`
	// Name 包名，如 predictive_maintenance。
	Name string `json:"name"`
	// Version 版本；为空或 latest 表示取当前生效版本。
	Version string `json:"version,omitempty"`
}

// VersionLatest 表示"取当前生效版本"，等价于省略版本。
const VersionLatest = "latest"

// String 还原 `domain/name@version` 写法。
func (r PackageRef) String() string {
	base := r.Domain + "/" + r.Name
	if r.Version == "" {
		return base
	}
	return base + "@" + r.Version
}

// Specified 是否显式指定了版本。
func (r PackageRef) Specified() bool {
	return r.Version != "" && r.Version != VersionLatest
}

// IsValidVersion 版本号校验：`x[.y[.z]]` 点分数字，或 latest。
func IsValidVersion(v string) bool {
	if v == "" || v == VersionLatest {
		return true
	}
	for _, p := range strings.Split(v, ".") {
		if p == "" {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

// ParseRef 解析 `domain/name@version`。
func ParseRef(s string) (PackageRef, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "expertise/"))
	if raw == "" {
		return PackageRef{}, errors.Wrap(ErrBadInput.Code, "ref 为空", nil)
	}
	at := strings.IndexByte(raw, '@')
	path := raw
	version := ""
	if at >= 0 {
		path = raw[:at]
		version = strings.TrimSpace(raw[at+1:])
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return PackageRef{}, errors.Wrap(ErrBadInput.Code,
			"ref 必须是 domain/name@version 写法："+s, nil)
	}
	if !IsValidVersion(version) {
		return PackageRef{}, errors.Wrap(ErrBadInput.Code, "ref 版本非法："+version, nil)
	}
	return PackageRef{Domain: parts[0], Name: parts[1], Version: version}, nil
}

// CompareVersion 语义化版本比较：a>b 返回 1，a==b 返回 0，a<b 返回 -1。
// 逐段按数字比较，段数不足补 0。
func CompareVersion(a, b string) int {
	as := versionSegments(a)
	bs := versionSegments(b)
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		x, y := 0, 0
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		if x > y {
			return 1
		}
		if x < y {
			return -1
		}
	}
	return 0
}

func versionSegments(v string) []int {
	var out []int
	for _, p := range strings.Split(v, ".") {
		n := 0
		for i := 0; i < len(p); i++ {
			if p[i] >= '0' && p[i] <= '9' {
				n = n*10 + int(p[i]-'0')
			}
		}
		out = append(out, n)
	}
	return out
}

// Trigger 触发条件。
type Trigger struct {
	Keyword  string `json:"keyword,omitempty"`
	APIEvent string `json:"api_event,omitempty"`
}

// Rule 经验规则——**经验型、概率型、可推翻**，与 3.5.1 的校验规则不合并。
type Rule struct {
	Condition  string  `json:"condition"`
	Conclusion string  `json:"conclusion"`
	Confidence float64 `json:"confidence"`
}

// Tool 领域专用工具定义。
type Tool struct {
	Name    string            `json:"name"`
	Handler string            `json:"handler,omitempty"`
	Input   map[string]string `json:"input,omitempty"`
	Output  map[string]string `json:"output,omitempty"`
}

// TestCase 评估用例。
type TestCase struct {
	Input    map[string]any `json:"input,omitempty"`
	Expected string         `json:"expected,omitempty"`
}

// Evaluation 评估标准。
type Evaluation struct {
	SuccessCriteria string     `json:"success_criteria,omitempty"`
	TestCases       []TestCase `json:"test_cases,omitempty"`
}

// Package 专业技能包内容——对应 `expertise.json`。
type Package struct {
	// Ref 包引用（含确定版本）。
	Ref PackageRef `json:"ref"`
	// Name 包名，必填。
	Name string `json:"name"`
	// Version 版本号，必填且必须是确定版本（不得为 latest）。
	Version string `json:"version"`
	// Domain 领域，必填。
	Domain string `json:"domain"`
	// Contributor 贡献者。
	Contributor string `json:"contributor,omitempty"`
	// Description 说明。
	Description string `json:"description,omitempty"`
	// Triggers 触发条件。
	Triggers []Trigger `json:"triggers,omitempty"`
	// Prompts 提示词模板（名 → 正文）；**这就是 C04 装配器的模板来源**。
	Prompts map[string]string `json:"prompts,omitempty"`
	// Rules 经验规则。
	Rules []Rule `json:"rules,omitempty"`
	// Tools 领域专用工具。
	Tools []Tool `json:"tools,omitempty"`
	// Workflow 工作流定义（名 → 正文）。
	Workflow map[string]string `json:"workflow,omitempty"`
	// Evaluation 评估标准。
	Evaluation Evaluation `json:"evaluation,omitempty"`
	// Source 本包实际来自哪个存储（system / local），**可查**。
	Source StorageMode `json:"source,omitempty"`
}

// Validate Schema 校验——失败即 PKG-422-004。
func (p Package) Validate() error {
	if p.Name == "" {
		return errors.Wrap(ErrSchemaInvalid.Code, "缺少 name", nil)
	}
	if p.Domain == "" {
		return errors.Wrap(ErrSchemaInvalid.Code, "缺少 domain", nil)
	}
	if p.Version == "" || p.Version == VersionLatest {
		return errors.Wrap(ErrSchemaInvalid.Code, "version 必须是确定版本，不得为 latest："+p.Version, nil)
	}
	if !IsValidVersion(p.Version) {
		return errors.Wrap(ErrSchemaInvalid.Code, "version 非法："+p.Version, nil)
	}
	for i, t := range p.Triggers {
		if t.Keyword == "" && t.APIEvent == "" {
			return errors.Wrap(ErrSchemaInvalid.Code,
				"triggers["+itoa(i)+"] 两种触发方式均未给出", nil)
		}
	}
	for i, r := range p.Rules {
		if r.Condition == "" || r.Conclusion == "" {
			return errors.Wrap(ErrSchemaInvalid.Code,
				"rules["+itoa(i)+"] 缺少 condition 或 conclusion", nil)
		}
		if r.Confidence < 0 || r.Confidence > 1 {
			return errors.Wrap(ErrSchemaInvalid.Code,
				"rules["+itoa(i)+"].confidence 必须落在 [0,1]："+ftoa(r.Confidence), nil)
		}
	}
	for i, t := range p.Tools {
		if t.Name == "" {
			return errors.Wrap(ErrSchemaInvalid.Code, "tools["+itoa(i)+"] 缺少 name", nil)
		}
	}
	for name := range p.Prompts {
		if strings.TrimSpace(name) == "" {
			return errors.Wrap(ErrSchemaInvalid.Code, "prompts 存在空名称", nil)
		}
	}
	return nil
}

// PackageMeta 包条目（List 用，不含正文）。
type PackageMeta struct {
	Ref         PackageRef  `json:"ref"`
	Name        string      `json:"name"`
	Domain      string      `json:"domain"`
	Version     string      `json:"version"`
	Description string      `json:"description,omitempty"`
	Source      StorageMode `json:"source,omitempty"`
}

// Version 发布或回滚的结果——**两个版本都可查**，便于复盘。
type Version struct {
	// Ref 包引用（版本为本次生效版本）。
	Ref PackageRef `json:"ref"`
	// Version 本次生效的版本号。
	Version string `json:"version"`
	// Previous 上一个生效版本；首次发布为空。
	Previous string `json:"previous,omitempty"`
	// CreatedAt 生效时间。
	CreatedAt time.Time `json:"created_at"`
}

// PublishRequest 发布请求。
type PublishRequest struct {
	// Package 待发布的包，必填（含 Schema 校验）。
	Package Package `json:"package"`
	// Mode 存储模式，必填；**local 一律拒绝**。
	Mode StorageMode `json:"mode"`
	// IdempotencyKey 幂等键，必填（发布不重试，靠幂等键去重）。
	IdempotencyKey string `json:"idempotency_key"`
	// Actor 操作者。
	Actor string `json:"actor,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// SystemStore 系统库端口（C23/C25 侧）——可读可写。
type SystemStore interface {
	// Load 按引用加载包；版本为空时取当前生效版本。
	Load(ctx context.Context, ref PackageRef) (Package, error)
	// Save 写入包内容（append-only：不覆盖既有版本）。
	Save(ctx context.Context, p Package) error
	// List 列出系统库中的包条目（domain 为空表示全部）。
	List(ctx context.Context, domain string) ([]PackageMeta, error)
	// Versions 列出该包的全部历史版本（升序）。
	Versions(ctx context.Context, ref PackageRef) ([]string, error)
	// SetCurrent 把"当前生效版本"指针移到指定版本（回滚也走这里）。
	SetCurrent(ctx context.Context, ref PackageRef, version string) error
}

// LocalStore 本地库端口——**只读**。
type LocalStore interface {
	// Load 按引用加载本地包。
	Load(ctx context.Context, ref PackageRef) (Package, error)
	// List 列出本地包条目。
	List(ctx context.Context, domain string) ([]PackageMeta, error)
}

// ObjectStore 对象存储端口（C25 侧）——**本地/私有模式下绝不得被调用**。
type ObjectStore interface {
	// Upload 上传包归档；返回对象定位。
	Upload(ctx context.Context, key string, data []byte) (string, error)
}

// Alerter 告警端口。
type Alerter interface {
	Alert(ctx context.Context, level, message string)
}

// Repository 是 C11 的对外契约。
type Repository interface {
	// Fetch 按引用与模式取包。
	Fetch(ctx context.Context, ref string, mode StorageMode) (Package, error)
	// Publish 发布新版本（**不重试**，需幂等键）。
	Publish(ctx context.Context, req PublishRequest) (Version, error)
	// List 列出可用包。
	List(ctx context.Context, mode StorageMode, domain string) ([]PackageMeta, error)
	// Rollback 把当前生效版本指回历史版本（append-only，不删除新版本）。
	Rollback(ctx context.Context, ref string, version string, mode StorageMode) (Version, error)
	// Health 三态健康检查。
	Health() health.Report
}

// ---------- 内部小工具 ----------

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}

func ftoa(v float64) string {
	// 只用于错误文案，避免引入 strconv 的格式化分支差异。
	return itoa(int(v)) + "." + itoa(int((v-float64(int(v)))*1000+0.5))
}
