// Package contract 定义 **C28 脱敏服务**（Data Masking Service）的接口契约。
//
// 契约来源：设计文档 5.15（第一批契约卡）。**安全强制项"脱敏"的承担者**。
//
//   - 职责：字段级脱敏规则集（身份证、手机号、金额、商业秘密）、日志与导出脱敏、
//     按角色决定是否还原
//   - 接口：Mask(payload, policy) / RegisterRule(rule) / IsSensitive(field)；
//     同步调用，无副作用（RegisterRule 除外）
//   - 错误码：MSK-400-001 策略或规则非法／MSK-403-002 无权还原原文／
//     MSK-404-003 规则不存在／MSK-422-004 规则冲突（同一字段多策略）／
//     MSK-503-005 规则台账不可用
//   - 超时：同步判定，阈值 20ms，**不重试**；规则集加载失败按最严策略处理
//   - 降级：规则加载失败→**按 `full` 最严策略处理并告警**，绝不失效为"不脱敏"；
//     还原操作一律需要 C26 授权并计入 C21 审计
//   - 指标：aei_mask_applied_total / aei_mask_rule_miss_total /
//     aei_mask_latency_ms / aei_mask_degrade_total
//   - 版本：契约 v1；脱敏策略与 3.5.3「脱敏规则」配置项同源；
//     策略语义变更属安全强制项变更，须走 3.5.6 审批
package contract

import (
	"context"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// Component 组件编号。
const Component = "C28"

// Domain 错误码域。
const Domain = "MSK"

// 契约卡定义的错误码。
var (
	// ErrBadPolicy 策略或规则非法。
	ErrBadPolicy = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "策略或规则非法")
	// ErrRestoreDenied 无权还原原文。
	ErrRestoreDenied = errors.New(errors.NewCode(Domain, errors.Forbidden, 2), "无权还原原文")
	// ErrRuleNotFound 规则不存在。
	ErrRuleNotFound = errors.New(errors.NewCode(Domain, errors.NotFound, 3), "规则不存在")
	// ErrRuleConflict 规则冲突（同一字段多策略）。
	ErrRuleConflict = errors.New(errors.NewCode(Domain, errors.Unprocessable, 4), "规则冲突（同一字段多策略）")
	// ErrStoreUnavailable 规则台账不可用。
	//
	// 契约卡只有四枚码，而落库收口后写路径会碰上第五种失败：库写不
	// 进去。把它折进 MSK-400-001（策略或规则非法）会让调用方去改一个
	// 没毛病的规则；折进 MSK-422-004（规则冲突）会让调用方去查一个不
	// 存在的对手规则。落库失败是后端不可用，只能如实报——调用方修好
	// 库后原样重发即可（同 ruleID 覆盖）。
	ErrStoreUnavailable = errors.New(errors.NewCode(Domain, errors.Unavailable, 5), "规则台账不可用")
)

// Level 脱敏强度。full 为最严——规则加载失败时按 full 处理。
type Level string

const (
	LevelNone    Level = "none"
	LevelPartial Level = "partial"
	LevelFull    Level = "full"
)

// Purpose 用途，决定可接受的输出形态。
type Purpose string

const (
	PurposeLog      Purpose = "log"
	PurposeExport   Purpose = "export"
	PurposeDisplay  Purpose = "display"
	PurposeTraining Purpose = "training"
)

// Strategy 脱敏策略。
type Strategy string

const (
	StrategyMask     Strategy = "mask"     // 部分保留，其余替换为 *
	StrategyHash     Strategy = "hash"     // 不可逆摘要（保留可比对性）
	StrategyRedact   Strategy = "redact"   // 整体替换为固定占位
	StrategyTokenize Strategy = "tokenize" // 替换为可映射的令牌（还原需授权）
)

// Policy 脱敏策略。
type Policy struct {
	Level   Level   `json:"level"`
	Role    string  `json:"role"`
	Purpose Purpose `json:"purpose"`
}

// Rule 字段级规则。
type Rule struct {
	ID        string         `json:"rule_id,omitempty"`
	FieldPath string         `json:"field_path"`        // 支持 a.b.c 与 a.*.c
	Pattern   string         `json:"pattern,omitempty"` // 可选正则，命中才脱敏
	Strategy  Strategy       `json:"strategy"`
	Params    map[string]any `json:"params,omitempty"`
}

// Applied 单条规则的命中记录，用于可追溯。
type Applied struct {
	RuleID    string   `json:"rule_id"`
	FieldPath string   `json:"field_path"`
	Strategy  Strategy `json:"strategy"`
}

// MaskedPayload 脱敏结果：结构不变，字段值按策略处理。
type MaskedPayload struct {
	Payload      any       `json:"payload"`
	AppliedRules []Applied `json:"applied_rules"`
	// Degraded 为 true 表示规则集加载失败，已按 full 最严策略处理。
	Degraded bool `json:"degraded,omitempty"`
}

// Service 是 C28 的对外契约。
type Service interface {
	Mask(ctx context.Context, payload any, p Policy) (MaskedPayload, error)
	RegisterRule(ctx context.Context, r Rule) (string, error)
	IsSensitive(ctx context.Context, fieldPath string) (bool, error)
	Health() health.Report
}

// Store 脱敏规则台账持久化端口。
//
// 业务侧经 RegisterRule 注册的字段级规则此前只存进程内——serve 重启后
// 配好的脱敏规则全部消失，「配置与代码中只引用 vault://…」的安全面在
// 跨进程口径下从未成立。内置规则（msk-builtin-*）每次启动自灌、静态
// 幂等，**不经本端口**——落库只会制造两份真相；本端口只承载业务侧
// 注册的规则。注入后写路径**先库后内存**（库写不进去即失败——规则
// 注册是管理动作，不套 WAL 降级）；启动时 Load 重建。
//
// tokenize 的可映射性与 hash 的可比对性 = 规则 + 令牌密钥两半：
// hash / tokenize 用 HMAC 密钥（tokenKey）计算，密钥跨进程不稳定则
// 重启后同一值得到不同摘要，「可比对」不成立。令牌密钥不在本端口——
// 持久化由装配层负责（单机密钥文件），与旧C36/C20 同一条「两半」铁律。
type Store interface {
	// SaveRule 覆盖写一条规则（同 rule_id 冲突只更新业务列）。
	SaveRule(ctx context.Context, r Rule) error
	// LoadRules 按写入序全量读出（调用方过滤内置前缀，台账不代答）。
	LoadRules(ctx context.Context) ([]Rule, error)
}

// 契约卡声明的阈值：同步判定 20ms，不重试。
const TimeoutMask = 20 * time.Millisecond

// 指标名。
const (
	MetricAppliedTotal = "aei_mask_applied_total"
	MetricRuleMiss     = "aei_mask_rule_miss_total"
	MetricLatencyMS    = "aei_mask_latency_ms"
	MetricDegradeTotal = "aei_mask_degrade_total"
)
