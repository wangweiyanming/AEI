package preflight

import (
	"context"
	"testing"
	"time"
)

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"16.2", "14.0.0", 1},
		{"13.1", "14.0.0", -1},
		{"14", "14.0.0", 0},   // 缺失段按 0
		{"7.2.4", "6.0.0", 1}, //
		{"6.0.0", "6.0.0", 0},
		{"", "14.0.0", 0},    // 不可比较
		{"16.2", "", 0},      // 不可比较
		{"16.10", "16.9", 1}, // 按数值比，不按字典序
	}
	for _, c := range cases {
		if got := CompareVersion(c.a, c.b); got != c.want {
			t.Errorf("CompareVersion(%q,%q)=%d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

func TestParseVersion(t *testing.T) {
	cases := map[string]string{
		"PostgreSQL 16.2 (Debian 16.2-1.pgdg120+1) on x86_64-pc-linux-gnu, compiled by gcc": "16.2",
		"PostgreSQL 13.14 on aarch64": "13.14",
		"7.2.4":                       "7.2.4",
		"unknown":                     "",
	}
	for in, want := range cases {
		if got := ParseVersion(in); got != want {
			t.Errorf("ParseVersion(%q)=%q，期望 %q", in, got, want)
		}
	}
}

func TestCheckVersion(t *testing.T) {
	if st, _ := CheckVersion("postgres", "16.2"); st != StatusOK {
		t.Errorf("16.2 应满足基线，实得 %s", st)
	}
	if st, _ := CheckVersion("postgres", "13.1"); st != StatusWarn {
		t.Errorf("13.1 低于基线应为 warning，实得 %s", st)
	}
	// 未暴露版本：兼容实现常见，必须中性处理而不是报错。
	if st, _ := CheckVersion("redis", ""); st != StatusSkip {
		t.Errorf("版本不可得应为 skip（兼容实现不得被误判为故障），实得 %s", st)
	}
	if st, _ := CheckVersion("nonexistent-kind", "1.0"); st != StatusSkip {
		t.Errorf("未设基线的类型应为 skip，实得 %s", st)
	}
}

// fakeProbe 让聚合与退出码逻辑可以脱离真实服务被验证。
type fakeProbe struct{ res Result }

func (f fakeProbe) Kind() string                 { return f.res.Kind }
func (f fakeProbe) Name() string                 { return f.res.Name }
func (f fakeProbe) Target() string               { return f.res.Target }
func (f fakeProbe) Check(context.Context) Result { return f.res }

func TestReportExitCode(t *testing.T) {
	cases := []struct {
		name  string
		stats []Status
		want  int
	}{
		{"全通过", []Status{StatusOK, StatusOK}, 0},
		{"只有 skip 视为通过", []Status{StatusSkip, StatusSkip}, 0},
		{"skip 不掩盖 warning", []Status{StatusSkip, StatusWarn}, 1},
		{"skip 不掩盖 error", []Status{StatusSkip, StatusError}, 2},
		{"error 压过 warning", []Status{StatusWarn, StatusError, StatusWarn}, 2},
		{"warning 压过 ok", []Status{StatusOK, StatusWarn}, 1},
		{"空报告", nil, 0},
	}
	for _, c := range cases {
		probes := make([]Probe, 0, len(c.stats))
		for _, s := range c.stats {
			probes = append(probes, fakeProbe{res: Result{Kind: "fake", Name: "fake", Status: s}})
		}
		rep := Run(context.Background(), probes)
		if got := rep.ExitCode(); got != c.want {
			t.Errorf("%s：ExitCode()=%d，期望 %d", c.name, got, c.want)
		}
	}
}

// TestRunContinuesAfterError 保证单项失败不中断其余检查——doctor 要的是全量体检报告。
func TestRunContinuesAfterError(t *testing.T) {
	probes := []Probe{
		fakeProbe{res: Result{Status: StatusError}},
		fakeProbe{res: Result{Status: StatusSkip}},
		fakeProbe{res: Result{Status: StatusOK}},
	}
	rep := Run(context.Background(), probes)
	if len(rep.Checks) != 3 {
		t.Fatalf("应产出 3 条检查，实得 %d", len(rep.Checks))
	}
	cnt := rep.CountByStatus()
	if cnt[StatusError] != 1 || cnt[StatusSkip] != 1 || cnt[StatusOK] != 1 {
		t.Errorf("统计错误：%v", cnt)
	}
	// nil 探针应被忽略，而不是 panic。
	if r := Run(context.Background(), []Probe{nil}); len(r.Checks) != 0 {
		t.Errorf("nil 探针应被跳过，实得 %d 条", len(r.Checks))
	}
}

func TestUnknownStatusIsWorstCase(t *testing.T) {
	// 未知状态必须按最坏处理（fail-safe）：宁可误报，不可漏报。
	if Status("bogus").severity() != StatusError.severity() {
		t.Error("未知状态应按 error 处理")
	}
	rep := Report{Checks: []Result{{Status: Status("bogus")}}}
	if rep.ExitCode() != 2 {
		t.Errorf("未知状态应导致退出码 2，实得 %d", rep.ExitCode())
	}
}

var _ = time.Second
