// Package contract 定义 **C04 提示词装配器**（Prompt Assembler）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：把专业技能包中的提示词模板与运行时上下文、业务规则约束装配为最终提示词
//   - 接口：Assemble(templateRef, context, constraints) -> Prompt；
//     DryRun(...) -> Prompt（**只返回不发送**）。同步调用
//   - 输入：`template_ref*`（如 `legal/complaint_civil@4.2`）、`context*(Context)`、
//     `constraints?[]`、`variables*{}`
//   - 输出：成功 `Prompt{ messages[], template_version*, missing_variables?[], warnings?[] }`。
//     失败：统一错误结构
//   - 错误码：PRM-400-001 模板不存在或版本非法；PRM-422-002 必填变量缺失
//     （**返回缺失变量名清单**）；PRM-409-003 模板与约束冲突
//   - 超时：本地渲染，阈值 100ms，不重试；**模板读取失败重试 1 次**
//   - 降级：**变量缺失一律报错，绝不静默保留占位符**；模板不可用时阻断本次生成
//     并明确提示，**不做降级拼装**
//   - 依赖：C11 专业技能包仓库、C07 Expertise 管理器、C03 上下文管理器
//   - 健康与指标：aei_prompt_assemble_total／aei_prompt_missing_var_total／
//     aei_prompt_template_version_total
//   - 版本：契约 v1。`template_ref` 的版本化写法（`name@version`）冻结，
//     与 3.5.6 的配置版本规则一致
package contract

import (
	"context"
	"strings"
	"time"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C04"

// Domain 错误码域。
const Domain = "PRM"

// 契约卡定义的错误码。
var (
	// ErrBadTemplate 模板不存在或版本非法。
	//
	// 契约卡未给"模板仓库不可用"单独的错误码，一并归入本码——
	// 语义是**阻断本次生成**，绝不降级拼装。
	ErrBadTemplate = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "模板不存在或版本非法")
	// ErrMissingVars 必填变量缺失——**必须回带缺失变量名清单**。
	ErrMissingVars = errors.New(errors.NewCode(Domain, errors.Unprocessable, 2), "必填变量缺失")
	// ErrConflict 模板与约束冲突。
	ErrConflict = errors.New(errors.NewCode(Domain, errors.Conflict, 3), "模板与约束冲突")
	// ErrBadInput 请求入参非法（工程补充：约束写法非法、context 未提供）。
	//
	// 错误类别仍在契约允许的十种之内，不新增类别。
	ErrBadInput = errors.New(errors.NewCode(Domain, errors.BadRequest, 4), "请求入参非法")
)

// 契约卡声明的阈值与默认值。
const (
	// RenderTimeout 本地渲染阈值。
	RenderTimeout = 100 * time.Millisecond
	// MaxTemplateLoadRetries 模板读取失败重试次数（**只重试读取，渲染不重试**）。
	MaxTemplateLoadRetries = 1
)

// 指标名。
const (
	MetricAssembleTotal      = "aei_prompt_assemble_total"
	MetricMissingVarTotal    = "aei_prompt_missing_var_total"
	MetricTemplateVersionTot = "aei_prompt_template_version_total"
)

// VersionLatest 表示"取当前生效版本"，等价于省略版本。
const VersionLatest = "latest"

// Role 消息角色（与 C01、C03 保持同一套枚举，避免多套口径）。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// IsValidRole 角色枚举校验。
func IsValidRole(r Role) bool {
	switch r {
	case RoleSystem, RoleUser, RoleAssistant, RoleTool:
		return true
	}
	return false
}

// TemplateRef 版本化模板引用——**写法 `name@version` 冻结**。
type TemplateRef struct {
	// Name 模板名，可含 `/`（如 legal/complaint_civil）。
	Name string `json:"name"`
	// Version 版本号；为空或 latest 表示取当前生效版本。
	Version string `json:"version,omitempty"`
}

// String 还原 `name@version` 写法。
func (r TemplateRef) String() string {
	if r.Version == "" {
		return r.Name
	}
	return r.Name + "@" + r.Version
}

// Specified 是否显式指定了版本。
func (r TemplateRef) Specified() bool {
	return r.Version != "" && r.Version != VersionLatest
}

// IsValidVersion 版本号校验：点分数字或 latest。
func IsValidVersion(v string) bool {
	if v == "" || v == VersionLatest {
		return true
	}
	parts := strings.Split(v, ".")
	for _, p := range parts {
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

// ParseTemplateRef 解析 `name@version`。
//
// 非法情形（一律 PRM-400-001 的同族入参错误，由调用方判定码）：
//   - 空串、name 为空
//   - `@` 多于一个（name 本身不得含 `@`）
//   - `@` 后版本为空
//   - 版本既非点分数字也非 latest
func ParseTemplateRef(s string) (TemplateRef, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return TemplateRef{}, errors.Wrap(ErrBadTemplate.Code, "template_ref 为空", nil)
	}
	at := strings.IndexByte(raw, '@')
	if at < 0 {
		return TemplateRef{Name: raw}, nil
	}
	name := strings.TrimSpace(raw[:at])
	version := strings.TrimSpace(raw[at+1:])
	if name == "" {
		return TemplateRef{}, errors.Wrap(ErrBadTemplate.Code, "template_ref 的模板名为空："+raw, nil)
	}
	if strings.Contains(name, "@") {
		return TemplateRef{}, errors.Wrap(ErrBadTemplate.Code, "template_ref 含多个 @："+raw, nil)
	}
	if version == "" {
		return TemplateRef{}, errors.Wrap(ErrBadTemplate.Code, "template_ref 指定了 @ 但版本为空："+raw, nil)
	}
	if !IsValidVersion(version) {
		return TemplateRef{}, errors.Wrap(ErrBadTemplate.Code, "template_ref 版本非法："+version, nil)
	}
	return TemplateRef{Name: name, Version: version}, nil
}

// 内置变量——由 C04 从 C03 的 Context 自动填充，**不需要调用方在 variables 里给**。
const (
	// VarContextMessages 上下文对话历史。
	VarContextMessages = "context.messages"
	// VarContextInjected 上下文注入内容（每条都带来源标识，可溯源）。
	VarContextInjected = "context.injected"
)

// IsBuiltinVariable 是否内置变量。
func IsBuiltinVariable(name string) bool {
	return name == VarContextMessages || name == VarContextInjected
}

// VariableSpec 模板变量声明。
type VariableSpec struct {
	// Name 变量名。
	Name string `json:"name"`
	// Required 是否必填。
	Required bool `json:"required"`
	// Default 非必填变量的缺省值；**必填变量不得有缺省**（有也不得拿来顶替缺失）。
	Default string `json:"default,omitempty"`
	// Desc 变量说明。
	Desc string `json:"desc,omitempty"`
}

// Message 一条提示词消息（模板态含 `{{var}}` 占位，成品态已替换干净）。
type Message struct {
	Role    Role   `json:"role"`
	Content string `json:"content"`
	// Tokens 由实现估算并回填。
	Tokens int `json:"tokens,omitempty"`
}

// Template 提示词模板（由 C11 专业技能包仓库提供）。
type Template struct {
	// Ref 模板引用；Version 必须是**确定的版本**（不得是 latest）。
	Ref TemplateRef `json:"ref"`
	// Version 实际版本号，必填——**实际加载的模板版本可查**。
	Version string `json:"version"`
	// Messages 模板消息，正文可含 `{{var}}` 占位。
	Messages []Message `json:"messages"`
	// Variables 变量声明。
	Variables []VariableSpec `json:"variables,omitempty"`
}

// Validate 模板校验。
func (t Template) Validate() error {
	if t.Version == "" {
		return errors.Wrap(ErrBadTemplate.Code, "模板缺少 version", nil)
	}
	if !IsValidVersion(t.Version) || t.Version == VersionLatest {
		return errors.Wrap(ErrBadTemplate.Code, "模板 version 非法："+t.Version, nil)
	}
	if len(t.Messages) == 0 {
		return errors.Wrap(ErrBadTemplate.Code, "模板没有任何消息", nil)
	}
	for i, m := range t.Messages {
		if !IsValidRole(m.Role) {
			return errors.Wrap(ErrBadTemplate.Code, "模板第 "+itoa(i+1)+" 条消息角色非法："+string(m.Role), nil)
		}
	}
	return nil
}

// ConstraintKind 约束类型——三种，覆盖"角色、变量、规模"三类冲突判据。
type ConstraintKind string

const (
	// ConstraintForbidRole 禁用某类角色（如禁止 tool 角色）。
	ConstraintForbidRole ConstraintKind = "forbid_role"
	// ConstraintForbidVariable 禁用某变量（如禁止把客户身份证号写进提示词）。
	ConstraintForbidVariable ConstraintKind = "forbid_variable"
	// ConstraintMaxMessages 消息条数上限。
	ConstraintMaxMessages ConstraintKind = "max_messages"
)

// IsValidConstraintKind 约束类型校验。
func IsValidConstraintKind(k ConstraintKind) bool {
	switch k {
	case ConstraintForbidRole, ConstraintForbidVariable, ConstraintMaxMessages:
		return true
	}
	return false
}

// Constraint 一条业务规则约束。
type Constraint struct {
	// Kind 约束类型，必填。
	Kind ConstraintKind `json:"kind"`
	// Value 约束取值：forbid_role/forbid_variable 给名字，max_messages 给正整数。
	Value string `json:"value"`
}

// Validate 约束校验——非法即 PRM-400-004。
func (c Constraint) Validate() error {
	if !IsValidConstraintKind(c.Kind) {
		return errors.Wrap(ErrBadInput.Code, "constraints.kind 非法："+string(c.Kind), nil)
	}
	if strings.TrimSpace(c.Value) == "" {
		return errors.Wrap(ErrBadInput.Code, "constraints.value 为空："+string(c.Kind), nil)
	}
	if c.Kind == ConstraintForbidRole && !IsValidRole(Role(c.Value)) {
		return errors.Wrap(ErrBadInput.Code, "forbid_role 的角色非法："+c.Value, nil)
	}
	if c.Kind == ConstraintMaxMessages {
		n, ok := atoi(c.Value)
		if !ok || n <= 0 {
			return errors.Wrap(ErrBadInput.Code, "max_messages 必须为正整数："+c.Value, nil)
		}
	}
	return nil
}

// AssembleRequest 装配请求。
type AssembleRequest struct {
	// TemplateRef 模板引用，必填，写法 `name@version`。
	TemplateRef string `json:"template_ref"`
	// Context C03 产出的上下文，必填。
	Context ctxm.Context `json:"context"`
	// Constraints 业务规则约束。
	Constraints []Constraint `json:"constraints,omitempty"`
	// Variables 业务变量取值；必填但可以为空（模板若无变量）。
	Variables map[string]string `json:"variables"`
	// AgentID 归属智能体（审计与指标维度）。
	AgentID string `json:"agent_id,omitempty"`
	// UserID 归属用户。
	UserID string `json:"user_id,omitempty"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
}

// Prompt 装配结果。
type Prompt struct {
	// Ref 实际使用的模板引用（含确定版本）。
	Ref TemplateRef `json:"ref"`
	// TemplateVersion 实际加载的模板版本，必填——**可查**。
	TemplateVersion string `json:"template_version"`
	// Messages 装配后的消息。
	Messages []Message `json:"messages"`
	// MissingVariables 缺失的必填变量名清单——**全量回带，不早退**。
	MissingVariables []string `json:"missing_variables,omitempty"`
	// Warnings 非阻断提示（如上下文不完整、存在多余变量）。
	Warnings []string `json:"warnings,omitempty"`
	// TokenEstimate 估算 token 数（口径与 C03 一致）。
	TokenEstimate int `json:"token_estimate,omitempty"`
	// DryRun 为 true 表示本次只渲染未发送。
	DryRun bool `json:"dry_run,omitempty"`
}

// TemplateRepo 模板仓库端口（C11 专业技能包仓库侧）。
//
// 契约要求：**模板读取失败重试 1 次**；读取不到即阻断，不做降级拼装。
type TemplateRepo interface {
	// Load 按引用加载模板；返回的模板必须带确定版本。
	Load(ctx context.Context, ref TemplateRef) (Template, error)
}

// Assembler 是 C04 的对外契约。
type Assembler interface {
	// Assemble 装配最终提示词。
	Assemble(ctx context.Context, req AssembleRequest) (Prompt, error)
	// DryRun 与 Assemble 走**同一条渲染路径**，只是不把结果发往 C01。
	DryRun(ctx context.Context, req AssembleRequest) (Prompt, error)
	// Health 三态健康检查。
	Health() health.Report
}

// ---------- 内部小工具 ----------

// itoa 与 atoi：避免 strconv 在多处重复处理，且保持与既有组件一致的写法。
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

func atoi(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
		if n > 1<<30 {
			return 0, false
		}
	}
	return n, true
}

// Atoi 对外暴露的数字解析，供 impl 复用（max_messages 判定时用）。
func Atoi(s string) (int, bool) { return atoi(s) }

// Itoa 对外暴露的数字格式化。
func Itoa(v int) string { return itoa(v) }
