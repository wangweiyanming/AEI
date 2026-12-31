package sqlcore

import "testing"

// TestRenderRead 覆盖 Query 侧占位符的方言渲染（契约 5.18：
// 「占位符由实现按方言转换」在 Query 路径上的兑现）。
func TestRenderRead(t *testing.T) {
	sq := &Store{dialect: SQLite}
	if got := sq.renderRead("SELECT hash FROM iam_accounts WHERE username = ?"); got !=
		"SELECT hash FROM iam_accounts WHERE username = ?" {
		t.Fatalf("sqlite: 占位符不该被改写，得到 %q", got)
	}
	pg := &Store{dialect: Postgres}
	got := pg.renderRead("SELECT username FROM iam_accounts WHERE username = ? AND tenant_id = ?")
	want := "SELECT username FROM iam_accounts WHERE username = $1 AND tenant_id = $2"
	if got != want {
		t.Fatalf("postgres: 期望 %q，得到 %q", want, got)
	}
	// 没有占位符的语句必须原样通过。
	if got := pg.renderRead("SELECT version FROM schema_migrations"); got !=
		"SELECT version FROM schema_migrations" {
		t.Fatalf("postgres: 无参语句不该被改写，得到 %q", got)
	}
}
