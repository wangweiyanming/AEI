package preflight

import (
	"context"
	"os"
	"testing"

	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
	rdbmspg "github.com/aei/aei/internal/storage/rdbms/impl/postgres"
)

// TestEnvNamesMatchComponents 把环境变量名与各组件实现钉在一起。
//
// 为什么必须有这条断言：doctor 读一套名字、运行时读另一套，是最坏的一种失败——
// 自检全绿、服务却连不上。名字分散在两个包里，靠人记住必然漂移，
// 因此让 CI 替我们记住。
func TestEnvNamesMatchComponents(t *testing.T) {
	if EnvRedisAddr != cacheredis.AddrEnv {
		t.Errorf("Redis 地址环境变量漂移：preflight=%q，C24 impl=%q", EnvRedisAddr, cacheredis.AddrEnv)
	}
	// C23 的 postgres impl 把环境变量写在 DSN() 里，没有导出常量；
	// 这里用行为断言：设了 AEI_PG_DSN 后 DSN() 必须原样返回它。
	want := "postgres://u@127.0.0.1:5432/db?sslmode=disable"
	t.Setenv(EnvPostgresDSN, want)
	if got := rdbmspg.DSN(); got != want {
		t.Errorf("PostgreSQL 环境变量未生效：preflight 用 %q，C23 impl 读回 %q", EnvPostgresDSN, got)
	}

	// C25 的三个 S3 名字：用**行为**断言而不是比常量——
	// 比常量只能证明两边引用了同一个符号，证明不了那个符号真的被读。
	t.Setenv(EnvS3Endpoint, "https://minio.internal:9000")
	t.Setenv(EnvS3Region, "cn-north-1")
	t.Setenv(EnvS3Bucket, "aei")
	if !objects3.Enabled() {
		t.Error("设了 preflight 的 S3 端点后，C25 impl 仍判定为未启用")
	}
	if got := objects3.FromEnv(); got.Endpoint != os.Getenv(EnvS3Endpoint) || got.Region != os.Getenv(EnvS3Region) {
		t.Errorf("C25 impl 读到的端点/区域与 preflight 不一致：%+v", got)
	}
}

// TestExternalProbesFromEnv 验证"未配置 → skip 而不是消失"。
func TestExternalProbesFromEnv(t *testing.T) {
	for _, k := range []string{EnvRedisAddr, EnvPostgresDSN, EnvS3Endpoint, EnvS3Bucket, EnvS3Region, EnvS3PathStyle} {
		t.Setenv(k, "")
	}
	probes := ExternalProbesFromEnv()
	if len(probes) != 3 {
		t.Fatalf("应有 3 个外部服务探针，实得 %d", len(probes))
	}
	rep := Run(context.Background(), probes)
	if rep.ExitCode() != 0 {
		t.Errorf("全未配置（单机形态）应退出 0，实得 %d", rep.ExitCode())
	}
	for _, c := range rep.Checks {
		if c.Status != StatusSkip {
			t.Errorf("%s：未配置应为 skip，实得 %s（%s）", c.Kind, c.Status, c.Detail)
		}
		if c.Target == "" {
			t.Errorf("%s：skip 也应给出 Target 占位（便于确认这一项确实被考虑过）", c.Kind)
		}
	}
}

// TestEnvBool 覆盖布尔型环境变量的解析。
func TestEnvBool(t *testing.T) {
	cases := map[string]bool{
		"1": true, "true": true, "TRUE": true, "yes": true, "on": true,
		"0": false, "false": false, "no": false, "": false, "maybe": false,
	}
	for in, want := range cases {
		t.Setenv(EnvS3PathStyle, in)
		if got := envBool(EnvS3PathStyle); got != want {
			t.Errorf("envBool(%q)=%v，期望 %v", in, got, want)
		}
	}
	// 未设置时取 false。
	_ = os.Unsetenv(EnvS3PathStyle)
	if envBool(EnvS3PathStyle) {
		t.Error("未设置应取 false")
	}
}
