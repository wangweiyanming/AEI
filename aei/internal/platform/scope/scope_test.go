package scope

import (
	"context"
	"testing"
)

func TestWithFromRoundTrip(t *testing.T) {
	s := Scope{TenantID: "t-1", AgentID: "a-1", UserID: "u-1", Subject: "C16", TraceID: "tr-1"}
	ctx := With(context.Background(), s)
	got, ok := From(ctx)
	if !ok {
		t.Fatalf("放入后应能取出")
	}
	if got != s {
		t.Fatalf("取出的 Scope 与放入不一致：%+v", got)
	}
}

func TestFromMissing(t *testing.T) {
	if _, ok := From(context.Background()); ok {
		t.Fatalf("空 context 不应取出 Scope")
	}
	if _, ok := From(nil); ok { //nolint:staticcheck // 刻意测 nil context
		t.Fatalf("nil context 不应取出 Scope")
	}
}

func TestMustReturnsZeroOnMissing(t *testing.T) {
	got := Must(context.Background())
	if got != (Scope{}) {
		t.Fatalf("缺失时 Must 应返回零值，实得 %+v", got)
	}
}

func TestHasTenant(t *testing.T) {
	if (Scope{}).HasTenant() {
		t.Fatalf("空 Scope 不应有租户维度")
	}
	if !(Scope{TenantID: "t-1"}).HasTenant() {
		t.Fatalf("带 TenantID 应有租户维度")
	}
}

func TestSub(t *testing.T) {
	base := Scope{TenantID: "t-1", AgentID: "a-0", UserID: "u-1"}
	sub := base.Sub("a-9")
	if sub.AgentID != "a-9" || sub.TenantID != "t-1" || sub.UserID != "u-1" {
		t.Fatalf("Sub 应只替换 AgentID：%+v", sub)
	}
	if base.AgentID != "a-0" {
		t.Fatalf("Sub 不得改动原 Scope：%+v", base)
	}
	// 空标识不覆盖
	keep := base.Sub("")
	if keep.AgentID != "a-0" {
		t.Fatalf("空 agentID 不应覆盖：%+v", keep)
	}
}
