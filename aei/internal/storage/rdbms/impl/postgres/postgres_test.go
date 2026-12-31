package postgres

import (
	"strings"
	"testing"
)

// TestDSNEnv 覆盖 DSN 的两条分支：环境变量优先，未设置时用内置默认值。
func TestDSNEnv(t *testing.T) {
	t.Setenv("AEI_PG_DSN", "postgres://u:p@db:5432/x?sslmode=require")
	if got := DSN(); got != "postgres://u:p@db:5432/x?sslmode=require" {
		t.Fatalf("环境变量未生效：%s", got)
	}
	t.Setenv("AEI_PG_DSN", "")
	if got := DSN(); !strings.Contains(got, "127.0.0.1:5432") || !strings.Contains(got, "sslmode=disable") {
		t.Fatalf("默认 DSN 异常：%s", got)
	}
}

// TestOpenLazy 覆盖 Open：database/sql 的 Open 是惰性的，不依赖真实服务端，
// 因此本用例可在无 PostgreSQL 的 CI 环境中验证装配路径（真实行为由契约测试用 AEI_TEST_PG_DSN 跑）。
func TestOpenLazy(t *testing.T) {
	st, err := Open("postgres://aei:aei@127.0.0.1:5432/aei?sslmode=disable")
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer func() { _ = st.Close() }()
	if st.Dialect() != DriverName {
		t.Fatalf("方言错误：%s", st.Dialect())
	}
	// 未连上服务端时健康态应为 down——fail-closed，绝不谎报 healthy。
	if rep := st.Health(); rep.Status != "down" {
		t.Fatalf("无服务端时健康态应为 down，实际 %s", rep.Status)
	}
	// 空 DSN 回落到环境变量/默认值。
	st2, err := Open("")
	if err != nil {
		t.Fatalf("回落默认 DSN 失败：%v", err)
	}
	_ = st2.Close()
}
