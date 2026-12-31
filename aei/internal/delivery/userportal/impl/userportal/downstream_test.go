package userportal

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// TestDownstreamCarriesCause 503 必须带得上下游的原因。
//
// 现场：C31 返回 Unavailable 时，portal 的
// downstream 只留 port=agents，cause/why 全丢——「C31 缺哪个必填端口」
// 这件一句话能说清的事，要在两个进程的日志之间猜。定位就是被这层挡住的。
func TestDownstreamCarriesCause(t *testing.T) {
	up := perrors.New(perrors.NewCode("AGT", perrors.Unavailable, 2), "装配缺必填端口").
		WithDetail("port", "creators")

	got := downstream("agents", up)
	e, ok := perrors.As(got)
	if !ok {
		t.Fatalf("返回的必须是结构化错误，实得 %T", got)
	}
	// 对外码仍是 portal 的 503（安全类别由本层定，不跟下游走）
	if e.Code != contract.ErrDependencyUnavailable.Code {
		t.Fatalf("对外码 = %s，期望 %s", e.Code, contract.ErrDependencyUnavailable.Code)
	}
	want := map[string]string{
		"port":            "agents",
		"downstream_code": string(up.Code),
		"downstream_port": "creators",
		"why":             "装配缺必填端口",
	}
	for k, v := range want {
		if got, _ := e.Details[k].(string); got != v {
			t.Errorf("details[%s] = %q，期望 %q", k, got, v)
		}
	}
}

// TestDownstreamKeepsSecurityClass 安全类别不许被诊断信息带跑偏：
// 下游的 Forbidden / NotFound 各自映射到 portal 自己的 403 / 404，
// 而且绝不能因为「多了原因」就把 404 变成 403（资产存在性探针）。
func TestDownstreamKeepsSecurityClass(t *testing.T) {
	cases := []struct {
		name string
		cat  perrors.Category
		want perrors.Code
	}{
		{"forbidden", perrors.Forbidden, contract.ErrDenied.Code},
		{"unauthenticated", perrors.Unauthenticated, contract.ErrBadCredential.Code},
		{"notfound", perrors.NotFound, contract.ErrNotFound.Code},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := perrors.New(perrors.NewCode("AGT", c.cat, 1), "下游说明")
			e, ok := perrors.As(downstream("agents", up))
			if !ok {
				t.Fatalf("返回的必须是结构化错误")
			}
			if e.Code != c.want {
				t.Fatalf("对外码 = %s，期望 %s", e.Code, c.want)
			}
			if _, has := e.Details["downstream_code"]; !has {
				t.Fatalf("安全类别改了，原因仍要带出来：%+v", e.Details)
			}
		})
	}
}

// TestDownstreamLeavesBusinessErrorsAlone 非类别性业务错（如 409 / 422）
// 原样返回，不被这层改写——否则「同键重复」会被翻译成「依赖不可用」。
func TestDownstreamLeavesBusinessErrorsAlone(t *testing.T) {
	up := perrors.New(perrors.NewCode("AGT", perrors.Conflict, 1), "同键已在处理中")
	got := downstream("agents", up)
	if e, ok := perrors.As(got); !ok || e.Code != up.Code {
		t.Fatalf("业务错应原样返回，实得 %v", got)
	}
	if strings.Contains(got.Error(), "USP-503") {
		t.Fatalf("业务错不得被翻成 503：%v", got)
	}
}
