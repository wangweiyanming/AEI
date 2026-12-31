// Package recovery 把「这次为什么不可用」收成几个**可判类别**。
//
// 为什么需要它：恢复指引（`recovery` 详情）此前由**错误码**静态决定，而同一个
// 对外码底下压着处置完全相反的原因。典型的是 `WBP-503-004`：
//
//   - 厂商鉴权失败 / 凭据引用不存在 ⇒ 该去补凭据，重试一万次也不会好；
//   - 上游后端真的没响应 ⇒ 该等一会儿重试，这才对。
//
// 对外码不能改（它是对外的稳定口径），所以「该怎么办」必须另有一个维度。
// 这个包就是那个维度：**不新增任何错误码**，只回答「原因属于哪一类」。
//
// 分类刻意做得粗（三类），因为恢复指引是给用户看的一句话，不是诊断报告：
// 类再多，界面上也只能说一句「你现在该做什么」。精确原因在 `Details.why` 里，
// 那条给排障的人看。
package recovery

import (
	stderrors "errors"

	"github.com/aei/aei/internal/platform/errors"
)

// Cause 是「为什么不可用」的可判类别。
//
// 取值进词条键（`…​.<cause>`），所以它是**冻结的对外形状**：改一个字就是改词表。
type Cause string

const (
	// CauseUnknown 说不清原因（错误链里没有能识别的码）。
	// 这是**缺省**值，也是老行为的落点：不认识的原因不乱猜。
	CauseUnknown Cause = "default"
	// CauseCredential 凭据类：厂商鉴权失败、凭据引用不存在。
	// 处置是「去补/换凭据」，**重试没有意义**。
	CauseCredential Cause = "credential"
	// CauseDependency 依赖类：限流、后端暂不可用。
	// 处置是「稍后重试」，这一类重试才有意义。
	CauseDependency Cause = "downstream"
)

// 凭据类的识别依据是**码的域 + 类别**，不是消息文本。
//
// 为什么不看消息：消息是给人读的，会改、会翻译；码是契约，稳定。
//
//	MGW-401-001  厂商鉴权失败（C02/C19：凭据没配、配错、被吊销）
//	VLT-404-003  凭据引用不存在（C20：`vault://…` 指向的东西不在库里）
//
// 这两条就把「厂商无凭据」的两种形态都盖住了：一种是引用在、但厂商不认；
// 一种是引用本身就不存在。
const (
	domainVendorGateway = "MGW"
	domainVault         = "VLT"
)

// CauseOf 判定错误链里的原因类别。**走整条链**：外层往往只是一个
// 「发起执行失败」的包装，真因在 `Cause` 里。
//
// 优先级：凭据类 > 依赖类 > 未知。凭据优先是因为它**不可重试**——
// 把不可重试的原因报成可重试，是本包存在的理由。
func CauseOf(err error) Cause {
	cause := CauseUnknown
	for err != nil {
		var ae *errors.Error
		if !stderrors.As(err, &ae) {
			break
		}
		domain, cat, _, ok := ae.Code.Split()
		if ok {
			if isCredential(domain, cat) {
				return CauseCredential
			}
			if isDependency(cat) {
				cause = CauseDependency
			}
		}
		err = stderrors.Unwrap(ae)
	}
	return cause
}

func isCredential(domain string, cat errors.Category) bool {
	switch {
	case domain == domainVendorGateway && cat == errors.Unauthenticated:
		return true
	case domain == domainVault && cat == errors.NotFound:
		return true
	}
	return false
}

func isDependency(cat errors.Category) bool {
	return cat == errors.Unavailable || cat == errors.TooManyRequests
}
