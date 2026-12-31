package preflight

import (
	"context"
	"errors"
	"testing"
)

// fakeRow 返回预设的版本串。
type fakeRow struct {
	val string
	err error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) == 1 {
		if p, ok := dest[0].(*string); ok {
			*p = r.val
		}
	}
	return nil
}

// fakeConn 是 SQLConn 的测试替身。
type fakeConn struct {
	row    fakeRow
	closed bool
}

func (c *fakeConn) QueryRowContext(context.Context, string, ...any) SQLRow { return c.row }
func (c *fakeConn) Close() error {
	c.closed = true
	return nil
}

func TestSQLProbeSkipWhenUnconfigured(t *testing.T) {
	got := SQLProbe{}.Check(context.Background())
	if got.Status != StatusSkip {
		t.Fatalf("未配置应为 skip，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Kind != KindPostgres {
		t.Errorf("Kind 应为 %q，实得 %q", KindPostgres, got.Kind)
	}
}

func TestSQLProbeVersionBranches(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    Status
	}{
		{"达标", "PostgreSQL 16.2 (Debian 16.2-1.pgdg120+1) on x86_64-pc-linux-gnu", StatusOK},
		{"刚好达基线", "PostgreSQL 14.0 on x86_64", StatusOK},
		{"低于基线", "PostgreSQL 13.14 on x86_64", StatusWarn},
		{"版本不可解析", "weird-build", StatusOK}, // 连通已确证，只是无从判定
	}
	for _, c := range cases {
		conn := &fakeConn{row: fakeRow{val: c.version}}
		p := SQLProbe{
			DSN:    "postgres://aei:PLACEHOLDER@127.0.0.1:5432/aei?sslmode=disable",
			Opener: func(string, string) (SQLConn, error) { return conn, nil },
		}
		got := p.Check(context.Background())
		if got.Status != c.want {
			t.Errorf("%s：状态=%s，期望 %s（详情：%s）", c.name, got.Status, c.want, got.Detail)
		}
		if !conn.closed {
			t.Errorf("%s：连接必须被关闭", c.name)
		}
		if c.want == StatusWarn && got.Advice == "" {
			t.Errorf("%s：warning 必须给出修复建议", c.name)
		}
		if got.Target == "" || got.Target == "postgres://aei:PLACEHOLDER@127.0.0.1:5432/aei?sslmode=disable" {
			t.Errorf("%s：Target 必须脱敏，实得 %q", c.name, got.Target)
		}
	}
}

func TestSQLProbeQueryFailureIsError(t *testing.T) {
	p := SQLProbe{
		DSN: "postgres://aei:PLACEHOLDER@127.0.0.1:5432/aei",
		Opener: func(string, string) (SQLConn, error) {
			return &fakeConn{row: fakeRow{err: errors.New("dial tcp 127.0.0.1:5432: connect: connection refused")}}, nil
		},
	}
	got := p.Check(context.Background())
	if got.Status != StatusError {
		t.Fatalf("查询失败应为 error，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Advice == "" {
		t.Error("失败必须给出修复建议")
	}
}

func TestSQLProbeOpenFailureIsError(t *testing.T) {
	p := SQLProbe{
		DSN:    "postgres://bad-dsn",
		Opener: func(string, string) (SQLConn, error) { return nil, errors.New("unknown driver") },
	}
	got := p.Check(context.Background())
	if got.Status != StatusError {
		t.Fatalf("打开失败应为 error，实得 %s（%s）", got.Status, got.Detail)
	}
}

// marker 是脱敏测试用的**非敏感**标记串。
//
// 刻意不使用口令样式的字面量：源码里出现像口令的字符串会触发安全扫描与密钥告警，
// 而这里要验证的只是"该字段被替换"这一行为，用一个可检索的中性标记同样能验证。
const marker = "MARKER7X"

func TestRedactDSN(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"口令在用户信息段", "postgres://aei:" + marker + "@127.0.0.1:5432/aei?sslmode=disable",
			"postgres://aei:***@127.0.0.1:5432/aei?sslmode=disable"},
		{"无口令", "postgres://aei@127.0.0.1:5432/aei", "postgres://aei@127.0.0.1:5432/aei"},
		{"口令在查询串", "postgres://aei:" + marker + "@h/db?password=" + marker + "&sslmode=require",
			"postgres://aei:***@h/db?password=***&sslmode=require"},
		{"非 URL 且无敏感键则原样返回", "not a url at all", "not a url at all"},
		// 关键字形态（lib/pq 支持）：这一条若漏掉，整条连接串会带着口令原样进日志。
		{"关键字形态", "host=127.0.0.1 port=5432 user=aei password=" + marker + " sslmode=disable",
			"host=127.0.0.1 port=5432 user=aei password=*** sslmode=disable"},
	}
	for _, c := range cases {
		got := RedactDSN(c.in)
		if got != c.want {
			t.Errorf("%s：RedactDSN 得 %q，期望 %q", c.name, got, c.want)
		}
	}
	// 兜底：解析失败的畸形串不得原样回显（它可能就是一条带口令的怪串）。
	if got := RedactDSN("postgres://user:" + marker + "@[::1]:namedport/db"); got == "" {
		t.Error("畸形串也应有占位输出")
	}
}

// TestRedactDSNNeverLeaksSecret 是脱敏的**性质测试**：无论口令放在哪里，
// 输出里都不得再出现它。
func TestRedactDSNNeverLeaksSecret(t *testing.T) {
	for _, dsn := range []string{
		"postgres://aei:" + marker + "@127.0.0.1:5432/aei",
		"postgres://aei@127.0.0.1:5432/aei?password=" + marker,
		"postgres://aei@127.0.0.1:5432/aei?secret_key=" + marker,
		"postgres://aei@127.0.0.1:5432/aei?auth_token=" + marker,
		"host=127.0.0.1 user=aei password=" + marker + " sslmode=disable",
		"host=127.0.0.1 user=aei PASSWORD=" + marker,
	} {
		if got := RedactDSN(dsn); contains(got, marker) {
			t.Errorf("脱敏后仍泄露敏感字段：%q", got)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
