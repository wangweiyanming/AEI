package contract

import "testing"

// TestNormalizeTrims 去空白与补默认形态。
func TestNormalizeTrims(t *testing.T) {
	r := AskRequest{
		Subject: " u-1 ", AgentID: " a-1 ", TenantID: " t-1 ", Question: " q ",
	}
	r.Normalize()
	if r.Subject != "u-1" || r.Question != "q" {
		t.Fatalf("去空白失败：%+v", r)
	}
	if r.Surface != SurfaceWeb {
		t.Fatalf("缺省形态 = %q", r.Surface)
	}
}

func TestTraceKeyOf(t *testing.T) {
	if got := TraceKeyOf("t-9"); got != "portal:t-9" {
		t.Fatalf("实得 %s", got)
	}
}
