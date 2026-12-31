// Package contract 定义 **C05 输出解析器**（Output Parser）的接口契约。
//
// 契约来源：设计文档 5.16（第二批契约卡）。实现必须严格对齐下列字段。
//
//   - 职责：把大模型输出解析为结构化结果，识别格式错误并可触发一次修正重试
//   - 接口：Parse(raw, schema) -> Parsed；Repair(raw, schema, error) -> Parsed。同步调用
//   - 输入：`raw*(string)`、`schema*(JSON Schema 或函数调用定义)`、`max_repair?(int, 默认 1)`
//   - 输出：成功 `Parsed{ ok*(bool), data?, error?, repairs_used }`
//   - 错误码：OUT-422-001 解析失败且修复无效；OUT-400-002 schema 非法；
//     OUT-422-003 受内容中仿结构文本干扰，需人工介入
//   - 超时：解析为本地计算，阈值 50ms；**修正重试最多 1 次**
//     （重试需再次调用模型，避免成本放大）
//   - 降级：修复失败→返回结构化错误，由上层转人工或重问，
//     **不得返回半成品数据**；不受正文中仿 JSON 文本误导
//   - 依赖：C01 模型网关、C06 内容安全过滤器、旧C26 校验规则引擎
//   - 健康与指标：aei_parser_parse_total／aei_parser_repair_total／
//     aei_parser_fail_total
//   - 版本：契约 v1。`Parsed` 结构冻结；新增 schema 类型（如 YAML）需同步更新本卡
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C05"

// Domain 错误码域。
const Domain = "OUT"

// 契约卡定义的错误码。
var (
	// ErrParseFailed 解析失败且修复无效——**不得返回半成品数据**。
	ErrParseFailed = errors.New(errors.NewCode(Domain, errors.Unprocessable, 1), "解析失败且修复无效")
	// ErrBadSchema schema 非法。
	ErrBadSchema = errors.New(errors.NewCode(Domain, errors.BadRequest, 2), "schema 非法")
	// ErrAmbiguous 受内容中仿结构文本干扰，需人工介入。
	ErrAmbiguous = errors.New(errors.NewCode(Domain, errors.Unprocessable, 3), "受仿结构文本干扰，需人工介入")
)

// 契约卡声明的阈值与默认值。
const (
	// ParseTimeout 解析为本地计算的阈值。
	ParseTimeout = 50 * time.Millisecond
	// DefaultMaxRepair 默认修正重试次数。
	DefaultMaxRepair = 1
	// MaxRepairHard 修正重试的硬上限——**不得超过**，避免成本放大。
	MaxRepairHard = 1
)

// 指标名。
const (
	MetricParseTotal  = "aei_parser_parse_total"
	MetricRepairTotal = "aei_parser_repair_total"
	MetricFailTotal   = "aei_parser_fail_total"
)

// SchemaType schema 类型。
type SchemaType string

const (
	// SchemaJSONSchema JSON Schema（子集）。
	SchemaJSONSchema SchemaType = "json_schema"
	// SchemaFunctionCall 函数调用定义。
	SchemaFunctionCall SchemaType = "function_call"
)

// IsValidSchemaType schema 类型校验。
func IsValidSchemaType(t SchemaType) bool {
	return t == SchemaJSONSchema || t == SchemaFunctionCall
}

// FunctionDef 函数调用定义（OpenAI 兼容子集）。
type FunctionDef struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters,omitempty"`
}

// Schema 目标结构定义。
type Schema struct {
	// Type schema 类型，必填。
	Type SchemaType `json:"type"`
	// JSONSchema JSON Schema 子集（type=json_schema 时必填）。
	JSONSchema map[string]any `json:"json_schema,omitempty"`
	// Function 函数调用定义（type=function_call 时必填）。
	Function FunctionDef `json:"function,omitempty"`
	// Required 必需字段清单（骨架阶段按此做校验）。
	Required []string `json:"required,omitempty"`
}

// Validate schema 校验——非法即 OUT-400-002。
func (s Schema) Validate() error {
	if !IsValidSchemaType(s.Type) {
		return errors.Wrap(ErrBadSchema.Code, "schema.type 非法："+string(s.Type), nil)
	}
	switch s.Type {
	case SchemaJSONSchema:
		if len(s.JSONSchema) == 0 {
			return errors.Wrap(ErrBadSchema.Code, "type=json_schema 时必须给 json_schema", nil)
		}
	case SchemaFunctionCall:
		if s.Function.Name == "" {
			return errors.Wrap(ErrBadSchema.Code, "type=function_call 时必须给 function.name", nil)
		}
	}
	return nil
}

// Parsed 解析结果——**结构冻结**。
type Parsed struct {
	// OK 是否解析成功。
	OK bool `json:"ok"`
	// Data 解析出的数据；失败时**必为 nil，绝不给半成品**。
	Data map[string]any `json:"data,omitempty"`
	// Error 失败原因。
	Error string `json:"error,omitempty"`
	// RepairsUsed 已用掉的修正次数。
	RepairsUsed int `json:"repairs_used"`
	// Ambiguous 为 true 表示受仿结构文本干扰，需人工介入。
	Ambiguous bool `json:"ambiguous,omitempty"`
}

// Repairer 修正端口（C01 模型网关侧）。
//
// 契约要求：**修正重试最多 1 次**——重试要再调一次模型，成本会放大。
type Repairer interface {
	// Repair 把原始输出与错误反馈交给模型，让它重出一次。
	Repair(ctx context.Context, req RepairRequest) (string, error)
}

// RepairRequest 修正请求。
type RepairRequest struct {
	// Raw 原始输出。
	Raw string `json:"raw"`
	// Schema 目标结构。
	Schema Schema `json:"schema"`
	// Error 上一次解析失败的原因（回给模型，让它知道错在哪）。
	Error string `json:"error"`
	// TraceID 追踪标识。
	TraceID string `json:"trace_id,omitempty"`
	// AgentID 归属智能体。
	AgentID string `json:"agent_id,omitempty"`
}

// Parser 是 C05 的对外契约。
type Parser interface {
	// Parse 解析原始输出；可选地在解析失败时自动修正一次。
	Parse(ctx context.Context, raw string, schema Schema, maxRepair int) (Parsed, error)
	// Repair 显式触发一次修正（内部会再解析一次）。
	Repair(ctx context.Context, raw string, schema Schema, parseErr error) (Parsed, error)
	// Health 三态健康检查。
	Health() health.Report
}
