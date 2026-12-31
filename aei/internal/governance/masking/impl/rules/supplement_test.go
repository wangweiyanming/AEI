package rules

import (
	"encoding/json"
	"testing"

	masking "github.com/aei/aei/internal/governance/masking/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestMaskingOptions 覆盖装配选项：WithRegistry 与 WithTokenKey 必须真正生效。
//
// WithTokenKey 的意义在于：同一值在同一密钥下必须得到同一 token，
// 否则跨次调用无法比对（脱敏后仍需保留可关联性）。
func TestMaskingOptions(t *testing.T) {
	reg := metrics.NewMem()
	key := []byte("unit-test-token-key")
	svc := New(WithRegistry(reg), WithTokenKey(key))
	if svc.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	if string(svc.tokenKey) != string(key) {
		t.Fatal("WithTokenKey 未生效")
	}
	a := tokenize("13800138000", key)
	b := tokenize("13800138000", key)
	if a != b {
		t.Fatalf("同一值同一密钥应得到同一 token：%s vs %s", a, b)
	}
	if tokenize("13800138001", key) == a {
		t.Fatal("不同值不应得到同一 token")
	}
	// 用途不同则摘要不同：hashValue 把 purpose 混入 HMAC。
	if hashValue("v", key, masking.Policy{Purpose: "log"}) == hashValue("v", key, masking.Policy{Purpose: "export"}) {
		t.Fatal("用途不同应得到不同摘要")
	}
}

// TestMaskingToStringAndToInt 覆盖标量转换：字符串 / 字节切片 / 其他类型 / 不可序列化值。
func TestMaskingToStringAndToInt(t *testing.T) {
	if got := toString("abc"); got != "abc" {
		t.Fatalf("字符串转换异常：%s", got)
	}
	if got := toString([]byte("abc")); got != "abc" {
		t.Fatalf("字节切片转换异常：%s", got)
	}
	if got := toString(42); got != "42" {
		t.Fatalf("数值转换异常：%s", got)
	}
	// 不可序列化的值返回空串，绝不 panic。
	if got := toString(make(chan int)); got != "" {
		t.Fatalf("不可序列化值应返回空串：%q", got)
	}
	// toInt 的各类型分支。
	cases := []struct {
		in   any
		want int
	}{
		{7, 7},
		{float64(7), 7},
		{json.Number("7"), 7},
		{"7", 7},
		{"7a", 0},
		{true, 0},
	}
	for i, c := range cases {
		if got := toInt(c.in); got != c.want {
			t.Fatalf("第 %d 个 toInt 应得 %d，实际 %d", i, c.want, got)
		}
	}
}

// TestMaskingStringEdges 覆盖 maskString 的边界：空串 / 头尾之和覆盖全文 / 常规。
func TestMaskingStringEdges(t *testing.T) {
	if got := maskString("", 1, 1); got != "" {
		t.Fatalf("空串应返回空：%q", got)
	}
	// 头尾之和 >= 长度：整串打码，绝不残留明文片段。
	if got := maskString("13800138000", 6, 6); got != "***********" {
		t.Fatalf("覆盖全文应全打码：%q", got)
	}
	if got := maskString("13800138000", 3, 4); got != "138****8000" {
		t.Fatalf("常规打码异常：%q", got)
	}
	if got := redact(""); got != "" {
		t.Fatalf("redact 空串应返回空：%q", got)
	}
	if got := redact("secret"); got != "[redacted]" {
		t.Fatalf("redact 异常：%q", got)
	}
}

// TestMaskingLeafKey 覆盖 leafKey 的路径解析分支。
func TestMaskingLeafKey(t *testing.T) {
	if got := leafKey(""); got != "" {
		t.Fatalf("空路径应返回空：%q", got)
	}
	if got := leafKey("a.b.c"); got != "c" {
		t.Fatalf("多级路径应取最后一段：%q", got)
	}
	if got := leafKey("a.*.c"); got != "c" {
		t.Fatalf("通配路径应取最后一段：%q", got)
	}
	if got := leafKey("single"); got != "single" {
		t.Fatalf("单段路径异常：%q", got)
	}
}
