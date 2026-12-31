package rules

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	masking "github.com/aei/aei/internal/governance/masking/contract"
)

func TestMaskingStrategies(t *testing.T) {
	ctx := context.Background()
	s := New()

	// mask：保头保尾。
	res, _ := s.Mask(ctx, map[string]any{"phone": "13800138000"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeDisplay})
	got := fieldOf(t, res, "phone")
	if !strings.HasPrefix(got, "138") || !strings.HasSuffix(got, "8000") || !strings.Contains(got, "*") {
		t.Fatalf("mask 策略异常：%s", got)
	}
	// full 强度：mask 升级为 redact。
	res, _ = s.Mask(ctx, map[string]any{"phone": "13800138000"},
		masking.Policy{Level: masking.LevelFull, Purpose: masking.PurposeLog})
	if fieldOf(t, res, "phone") != "[redacted]" {
		t.Fatalf("full 强度应升级为 redact：%s", fieldOf(t, res, "phone"))
	}
	// none：不处理。
	res, _ = s.Mask(ctx, map[string]any{"phone": "13800138000"},
		masking.Policy{Level: masking.LevelNone, Purpose: masking.PurposeTraining})
	if fieldOf(t, res, "phone") != "13800138000" {
		t.Fatal("none 强度不应脱敏")
	}
	// 非法强度。
	if _, err := s.Mask(ctx, map[string]any{}, masking.Policy{Level: "super"}); err == nil {
		t.Fatal("未知强度应报错")
	}
	// hash 保留可比对性：同值同用途得同摘要。
	a, _ := s.Mask(ctx, map[string]any{"amount": "100.00"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeExport})
	b, _ := s.Mask(ctx, map[string]any{"amount": "100.00"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeExport})
	if fieldOf(t, a, "amount") != fieldOf(t, b, "amount") {
		t.Fatal("hash 策略应稳定")
	}
	if !strings.HasPrefix(fieldOf(t, a, "amount"), "msk_") {
		t.Fatalf("hash 前缀异常：%s", fieldOf(t, a, "amount"))
	}
}

func TestMaskingCustomRules(t *testing.T) {
	ctx := context.Background()
	s := New()
	// 自定义规则：正则命中才脱敏。
	id, err := s.RegisterRule(ctx, masking.Rule{
		FieldPath: "order_no", Pattern: `^ORD-\d+$`, Strategy: masking.StrategyTokenize})
	if err != nil || id == "" {
		t.Fatalf("注册规则失败：%v", err)
	}
	res, _ := s.Mask(ctx, map[string]any{"order_no": "ORD-12345", "note": "plain"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeDisplay})
	if !strings.HasPrefix(fieldOf(t, res, "order_no"), "tok_") {
		t.Fatalf("tokenize 未生效：%s", fieldOf(t, res, "order_no"))
	}
	if fieldOf(t, res, "note") != "plain" {
		t.Fatal("未命中规则的字段不应被改")
	}
	// 正则不命中则不处理。
	res, _ = s.Mask(ctx, map[string]any{"order_no": "XX-1"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeDisplay})
	if fieldOf(t, res, "order_no") != "XX-1" {
		t.Fatal("正则不命中不应脱敏")
	}
	// 规则注册校验。
	if _, err := s.RegisterRule(ctx, masking.Rule{Strategy: masking.StrategyMask}); err == nil {
		t.Fatal("缺 field_path 应报错")
	}
	if _, err := s.RegisterRule(ctx, masking.Rule{FieldPath: "x", Strategy: "bogus"}); err == nil {
		t.Fatal("未知策略应报错")
	}
	if _, err := s.RegisterRule(ctx, masking.Rule{FieldPath: "x",
		Strategy: masking.StrategyMask, Pattern: "([a"}); err == nil {
		t.Fatal("非法正则应报错")
	}
	// 冲突：同字段不同策略。
	if _, err := s.RegisterRule(ctx, masking.Rule{FieldPath: "phone",
		Strategy: masking.StrategyRedact}); err == nil {
		t.Fatal("同字段不同策略应报 MSK-422-004")
	}
	// 同字段同策略可重复注册。
	if _, err := s.RegisterRule(ctx, masking.Rule{FieldPath: "phone",
		Strategy: masking.StrategyMask}); err != nil {
		t.Fatalf("同策略重复注册应允许：%v", err)
	}
}

func TestMaskingStructureAndDegrade(t *testing.T) {
	ctx := context.Background()
	s := New()
	// 数组、嵌套、字节与非字符串值都要保持结构。
	payload := map[string]any{
		"list":  []any{"a", map[string]any{"password": "x"}},
		"empty": "",
		"num":   42,
		"bytes": []byte("blob"),
	}
	res, err := s.Mask(ctx, payload, masking.Policy{Level: masking.LevelFull, Purpose: masking.PurposeLog})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := res.Payload.(map[string]any)
	if !ok || len(m) != len(payload) {
		t.Fatalf("结构被改变：%#v", res.Payload)
	}
	list, ok := m["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("数组结构被改变：%#v", m["list"])
	}
	if m["empty"] != "" {
		t.Fatalf("空串不应被打码：%v", m["empty"])
	}
	// 降级：规则不可用 → full 最严。
	s.RulesUnavailable = true
	res, _ = s.Mask(ctx, map[string]any{"anything": "secret-value"},
		masking.Policy{Level: masking.LevelNone, Purpose: masking.PurposeLog})
	if !res.Degraded {
		t.Fatal("应标记 degraded")
	}
	if fieldOf(t, res, "anything") == "secret-value" {
		t.Fatal("降级未按最严脱敏")
	}
	s.RulesUnavailable = false
	// 健康检查。
	if rep := s.Health(); rep.Component != "C28" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	if _, err := s.IsSensitive(ctx, ""); err == nil {
		t.Fatal("空字段路径应报错")
	}
	// 数值参数解析。
	if toInt(json.Number("12")) != 12 || toInt("7") != 7 || toInt(3.0) != 3 || toInt(nil) != 0 {
		t.Fatal("toInt 异常")
	}
	if maskString("abcdef", 0, 0) != "******" || maskString("abcdef", 10, 10) != "******" {
		t.Fatal("maskString 全遮异常")
	}
	if leafKey("a.b.c") != "c" || leafKey("") != "" {
		t.Fatal("leafKey 异常")
	}
	if itoa(0) != "0" || itoa(3) != "3" {
		t.Fatal("itoa 异常")
	}
	// map[any]any 分支（从非 JSON 源进入）。
	res, _ = s.Mask(ctx, map[any]any{"phone": "13800138000"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeLog})
	if _, ok := res.Payload.(map[string]any); !ok {
		t.Fatalf("map[any]any 应统一为 map[string]any：%T", res.Payload)
	}
}

func fieldOf(t *testing.T, res masking.MaskedPayload, key string) string {
	t.Helper()
	m, ok := res.Payload.(map[string]any)
	if !ok {
		t.Fatalf("载荷类型异常：%T", res.Payload)
	}
	v, ok := m[key]
	if !ok {
		t.Fatalf("缺少字段 %s：%#v", key, m)
	}
	switch tv := v.(type) {
	case string:
		return tv
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}
