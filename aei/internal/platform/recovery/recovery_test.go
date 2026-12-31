package recovery

// 判据：分类只看**码**，且必须走整条链。
//
// 这两个约束各挡住一种错法：
//   - 看消息：消息会改、会翻译，分类会跟着飘；
//   - 只看最外层：外层永远是一个「发起执行失败」的包装，真因在 Cause 里，
//     只看外层就永远判成 default——那正是这一缺陷的形状。

import (
	"fmt"
	"testing"

	"github.com/aei/aei/internal/platform/errors"
)

// 码字面量直接写出来：它们是冻结的契约（C02/C19 的厂商域、C20 的凭据库域）。
const (
	codeVendorAuth     = errors.Code("MGW-401-001") // 厂商鉴权失败
	codeVaultRefAbsent = errors.Code("VLT-404-003") // 凭据引用不存在
	codeVendorDown     = errors.Code("MGW-503-004") // 全部可用厂商均不可用
	codeWorkbench503   = errors.Code("WBP-503-004") // 工作台对外码
	codeWorkbench403   = errors.Code("WBP-403-002") // 无权访问
)

func TestCauseOfReadsTheCodeNotTheMessage(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want Cause
	}{
		{"nil", nil, CauseUnknown},
		{"厂商鉴权失败", errors.New(codeVendorAuth, "厂商鉴权失败"), CauseCredential},
		{
			// 消息故意不带「凭据」两个字：分类不许依赖文案。
			"换个说法也认",
			errors.New(codeVendorAuth, "upstream said 401"),
			CauseCredential,
		},
		{"凭据引用不存在", errors.New(codeVaultRefAbsent, "ref 不存在"), CauseCredential},
		{"厂商不可用", errors.New(codeVendorDown, "全部可用厂商均不可用"), CauseDependency},
		{"工作台无权访问", errors.New(codeWorkbench403, "无权"), CauseUnknown},
		{"不是平台错误", fmt.Errorf("connection reset"), CauseUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := CauseOf(c.err); got != c.want {
				t.Fatalf("CauseOf = %q，期望 %q", got, c.want)
			}
		})
	}
}

// TestCauseOfWalksTheWholeChain
// 真链路上的形状是三层：对外码 → 中间层 → 真因。只看最外层会把凭据问题
// 判成「依赖不可用」，也就是让人去重试一个永远不会好的东西。
func TestCauseOfWalksTheWholeChain(t *testing.T) {
	inner := errors.New(codeVendorAuth, "厂商鉴权失败")
	mid := errors.New(errors.Code("ENG-503-002"), "引擎调用失败")
	mid.Cause = inner
	outer := errors.New(codeWorkbench503, "发起执行失败")
	outer.Cause = mid

	if got := CauseOf(outer); got != CauseCredential {
		t.Fatalf("三层链里的厂商鉴权失败应判成 %q，实得 %q（只看最外层就会落到 default）",
			CauseCredential, got)
	}
}

// TestCredentialBeatsDependency
// 同一层里两种原因都出现时，凭据优先：**不可重试的原因必须压住可重试的那个**，
// 否则用户会拿到「稍后重试」而永远等不到。
func TestCredentialBeatsDependency(t *testing.T) {
	outer := errors.New(codeWorkbench503, "发起执行失败")
	outer.Cause = errors.New(codeVendorAuth, "厂商鉴权失败")

	if got := CauseOf(outer); got != CauseCredential {
		t.Fatalf("凭据类应压住依赖类，实得 %q", got)
	}
}
