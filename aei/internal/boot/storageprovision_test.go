package boot

// StorageProvisioner 端口的判定测试。
//
// 这一批压的是**预检纪律**：预检失败不落盘（半份配置落盘，下一次重启
// 就会把全站锁在门外）、环境变量锁定的槽在写路径就被拒（而不是写了
// 再等启动撞冲突）、探针失败是结果不是错误。
// pg_set 的预检三步（连库→迁移→建首管理员）在本机没有真 PostgreSQL，
// 连不上路径在这里覆盖；连得上的全链留给真机验收（rv_v232）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	"github.com/alicebob/miniredis/v2"
)

// newStorageSys 装配一台单机系统并返回它的存储端口投影。
func newStorageSys(t *testing.T) adc.StorageProvisioner {
	t.Helper()
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvRedisAddr, "")
	t.Setenv(EnvS3Endpoint, "")
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)
	return adcStorageProvisioner{sys: sys}
}

func storageAdcCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}

// TestStorageEnvLockRejectsWrites 环境变量锁定的槽：set 与 rm 一律 409，
// 且**不落盘**——写了也只是与启动来源打架，先掐死在写路径。
func TestStorageEnvLockRejectsWrites(t *testing.T) {
	p := newStorageSys(t)
	t.Setenv(EnvRedisAddr, "127.0.0.1:6379")
	_, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: "127.0.0.1:6399"})
	if storageAdcCode(err) != "ADC-409-012" {
		t.Fatalf("锁定槽 set 必须 409-012，实得 %v", err)
	}
	if err := p.RemoveRedis(context.Background()); storageAdcCode(err) != "ADC-409-012" {
		t.Fatalf("锁定槽 rm 必须 409-012，实得 %v", err)
	}
	// 拒写必须发生在落盘之前：文件不得被创建。
	if f, _, ierr := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir); ierr != nil || f != nil {
		t.Fatalf("拒写不得落盘：%v %v", f, ierr)
	}
}

// TestStorageRemoveAbsentSlot 槽本来就空 ⇒ 404-004，不制造「删成功」的假象。
func TestStorageRemoveAbsentSlot(t *testing.T) {
	p := newStorageSys(t)
	for _, rm := range []struct {
		name string
		call func() error
	}{
		{"pg", func() error { return p.RemovePG(context.Background()) }},
		{"redis", func() error { return p.RemoveRedis(context.Background()) }},
		{"s3", func() error { return p.RemoveObject(context.Background()) }},
	} {
		if err := rm.call(); storageAdcCode(err) != "ADC-404-004" {
			t.Fatalf("%s 空槽 rm 必须 404-004，实得 %v", rm.name, err)
		}
	}
}

// TestApplyRedisHappyPath PING 通过才落盘；回执带人读结论。
func TestApplyRedisHappyPath(t *testing.T) {
	mr := miniredis.RunT(t)
	p := newStorageSys(t)
	out, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: mr.Addr()})
	if err != nil {
		t.Fatalf("ApplyRedis：%v", err)
	}
	if out.Message == "" {
		t.Fatal("回执必须带预检结论")
	}
	f, problems, err := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir)
	if err != nil || f == nil || f.Redis == nil || len(problems) != 0 {
		t.Fatalf("落盘不符：%v %v %v", f, problems, err)
	}
	if f.Redis.Addr != mr.Addr() {
		t.Fatalf("落盘地址不符：%s", f.Redis.Addr)
	}
	// rm 真删；再 rm 一遍 404。
	if err := p.RemoveRedis(context.Background()); err != nil {
		t.Fatalf("RemoveRedis：%v", err)
	}
	if err := p.RemoveRedis(context.Background()); storageAdcCode(err) != "ADC-404-004" {
		t.Fatalf("二次 rm 必须 404，实得 %v", err)
	}
}

// TestApplyRedisPasswordProbeAndPersist 带口令的 Redis：
// 预检凭据必须与运行时同判——匿名 PING 过不了鉴权的现场，缺口令的切换
// 要红在**写盘之前**（503-011、不落盘），而不是切完重启把全站锁在门外；
// 带口令的切换则预检通过且口令随槽落盘。
func TestApplyRedisPasswordProbeAndPersist(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("pw-prov")
	p := newStorageSys(t)
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "")

	// 缺口令：预检必须红且不落盘。
	_, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: mr.Addr()})
	if storageAdcCode(err) != "ADC-503-011" {
		t.Fatalf("带鉴权服务匿名预检必须 503-011，实得 %v", err)
	}
	if f, _, ierr := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir); ierr != nil || f != nil {
		t.Fatalf("预检失败不得落盘：%v %v", f, ierr)
	}

	// 带口令：预检过、口令落盘。
	out, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: mr.Addr(), Password: "pw-prov"})
	if err != nil {
		t.Fatalf("带口令 ApplyRedis：%v", err)
	}
	if out.Message == "" {
		t.Fatal("回执必须带预检结论")
	}
	f, problems, err := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir)
	if err != nil || f == nil || f.Redis == nil || len(problems) != 0 {
		t.Fatalf("落盘不符：%v %v %v", f, problems, err)
	}
	if f.Redis.Password != "pw-prov" {
		t.Fatalf("口令必须随槽落盘（重启后装配才读得到），实得 %q", f.Redis.Password)
	}
	if f.Redis.Addr != mr.Addr() {
		t.Fatalf("落盘地址不符：%s", f.Redis.Addr)
	}
}

// TestApplyRedisUnreachableNoWrite 探针失败 ⇒ 503-011 且不落盘。
func TestApplyRedisUnreachableNoWrite(t *testing.T) {
	p := newStorageSys(t)
	_, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: "127.0.0.1:1"})
	if storageAdcCode(err) != "ADC-503-011" {
		t.Fatalf("连不上必须 503-011，实得 %v", err)
	}
	if f, _, ierr := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir); ierr != nil || f != nil {
		t.Fatalf("预检失败不得落盘：%v %v", f, ierr)
	}
}

// TestApplyPGUnreachableNoWrite 目标库连不上 ⇒ 503-011、不落盘
// （sql.Open 惰性 ⇒ 迁移那句才是真连接，红在这里正好）。
func TestApplyPGUnreachableNoWrite(t *testing.T) {
	p := newStorageSys(t)
	_, err := p.ApplyPG(context.Background(), adc.StoragePGInput{
		DSN: "postgres://aei:pw@127.0.0.1:1/aei?sslmode=disable&connect_timeout=2",
	})
	if storageAdcCode(err) != "ADC-503-011" {
		t.Fatalf("连不上必须 503-011，实得 %v", err)
	}
	if f, _, ierr := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir); ierr != nil || f != nil {
		t.Fatalf("预检失败不得落盘：%v %v", f, ierr)
	}
}

// TestApplyObjectUnreachableNoWrite 端点不可达 ⇒ 503-011、不落盘。
func TestApplyObjectUnreachableNoWrite(t *testing.T) {
	p := newStorageSys(t)
	_, err := p.ApplyObject(context.Background(), adc.StorageS3Input{Endpoint: "http://127.0.0.1:1", PathStyle: true})
	if storageAdcCode(err) != "ADC-503-011" {
		t.Fatalf("端点不可达必须 503-011，实得 %v", err)
	}
	if f, _, ierr := InspectStorageConfig(p.(adcStorageProvisioner).sys.dataDir); ierr != nil || f != nil {
		t.Fatalf("预检失败不得落盘：%v %v", f, ierr)
	}
}

// TestStorageBadFileRejectsWrites 坏文件上拒绝一切写（422 + 问题清单原样交回）。
func TestStorageBadFileRejectsWrites(t *testing.T) {
	p := newStorageSys(t)
	sys := p.(adcStorageProvisioner).sys
	if err := (&StorageConfig{S3: &StorageS3{}}).Save(sys.dataDir); err == nil {
		t.Fatal("这份坏配置不应通过 Save 的校验")
	}
	// 直接手写一份校验不过的文件（Save 会拦，但运维手改绕得过 Save）。
	if err := writeRawStorage(sys.dataDir, `{"s3":{"access_key":"k"}}`); err != nil {
		t.Fatal(err)
	}
	_, err := p.ApplyRedis(context.Background(), adc.StorageRedisInput{Addr: "127.0.0.1:1"})
	if storageAdcCode(err) != "ADC-422-002" {
		t.Fatalf("坏文件上写必须 422-002，实得 %v", err)
	}
}

// TestStorageInspectMasksSecrets 视图掩码：DSN 只回定位串、密钥只报有没有。
func TestStorageInspectMasksSecrets(t *testing.T) {
	p := newStorageSys(t)
	sys := p.(adcStorageProvisioner).sys
	f := &StorageConfig{
		Postgres: &StoragePostgres{DSN: "postgres://aei:s3cret-pw@10.0.0.9:5432/aei"},
		S3:       &StorageS3{Endpoint: "https://minio.internal:9000", AccessKey: "ak-plain", SecretKey: "sk-plain", PathStyle: true},
	}
	if err := f.Save(sys.dataDir); err != nil {
		t.Fatal(err)
	}
	view, err := p.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect：%v", err)
	}
	if !view.File.Exists || view.File.Postgres == nil || view.File.S3 == nil {
		t.Fatalf("投影缺槽：%+v", view.File)
	}
	if view.File.Postgres.DSNHint == "" || containsPlain(view.File.Postgres.DSNHint, "s3cret-pw") {
		t.Fatalf("DSN 掩码不符：%s", view.File.Postgres.DSNHint)
	}
	if !view.File.Postgres.HasInlineCred {
		t.Fatal("内联口令事实必须回带")
	}
	if view.File.S3.AccessKeySet != true || view.File.S3.SecretKeySet != true {
		t.Fatalf("密钥只报事实：%+v", view.File.S3)
	}
	if containsPlain(view.File.Path+view.File.S3.Endpoint, "ak-plain") {
		t.Fatal("密钥明文不得出现在视图")
	}
	// 运行时三槽齐全且 Pending 标记正确（运行中是 sqlite/memory/fs，文件写了 pg/s3）。
	if len(view.Slots) != 3 {
		t.Fatalf("运行时三槽：%+v", view.Slots)
	}
	for _, s := range view.Slots {
		switch s.Slot {
		case "rdbms":
			if !s.Pending || s.EnvLocked {
				t.Fatalf("rdbms 槽应标待重启且未锁定：%+v", s)
			}
		case "cache":
			if s.Pending {
				t.Fatalf("cache 槽没配文件不应标待重启：%+v", s)
			}
		case "object":
			if !s.Pending {
				t.Fatalf("object 槽应标待重启：%+v", s)
			}
		}
	}
}

// TestStorageTestProbeResultIsNotError 探针失败是结果（Ok=false）不是错误。
func TestStorageTestProbeResultIsNotError(t *testing.T) {
	p := newStorageSys(t)
	out, err := p.Test(context.Background(), adc.StorageTestRequest{
		Postgres: &adc.StoragePGInput{DSN: "postgres://aei:pw@127.0.0.1:1/aei?sslmode=disable"},
	})
	if err != nil {
		t.Fatalf("探针失败不该是错误：%v", err)
	}
	if out.Ok || out.Detail == "" || out.Slot != "postgres" {
		t.Fatalf("探针结论必须原样交回：%+v", out)
	}
	if containsPlain(out.Detail, ":pw@") {
		t.Fatalf("探针结论不得含口令：%s", out.Detail)
	}
	mr := miniredis.RunT(t)
	out2, err := p.Test(context.Background(), adc.StorageTestRequest{
		Redis: &adc.StorageRedisInput{Addr: mr.Addr()},
	})
	if err != nil || !out2.Ok || out2.Slot != "redis" {
		t.Fatalf("miniredis 探针应通过：%+v err=%v", out2, err)
	}
}

// TestStorageS3ProbeBucketSemantics S3 探针落**业务桶**后，
// 404（桶未建、签名已过）必须按「通过 + 如实说明」交回，403 仍是被拒。
//
// 旧探针对 endpoint 根做 HEAD——任何真 S3（AWS 同样）对根一律 405，
// 健康端点 + 正确凭据被误报成「凭据被拒」；这条在应答器上抓不到，
// 是真机（SeaweedFS）切换时实证的缺陷。404 与 403 的分野
// 恰是切换前最需要知道的结论：凭据对不对。
func TestStorageS3ProbeBucketSemantics(t *testing.T) {
	p := newStorageSys(t)
	const code404, code403 = http.StatusNotFound, http.StatusForbidden
	for _, tc := range []struct {
		status int
		ok     bool
		want   string
	}{
		{code404, true, "签名校验通过"},
		{code403, false, "凭据或权限"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))
		t.Cleanup(srv.Close)
		out, err := p.Test(context.Background(), adc.StorageTestRequest{
			S3: &adc.StorageS3Input{
				Endpoint: srv.URL, Region: "cn-test-1", PathStyle: true,
				AccessKey: "AKID", SecretKey: "SK",
			},
		})
		if err != nil {
			t.Fatalf("探针结论不该是错误：%v", err)
		}
		if out.Ok != tc.ok || !strings.Contains(out.Detail, tc.want) {
			t.Fatalf("状态 %d：ok=%v（应 %v），detail=%q（应含 %q）",
				tc.status, out.Ok, tc.ok, out.Detail, tc.want)
		}
	}
}

// TestResolveStorageMatrix 双源合并的完整判定表。
func TestResolveStorageMatrix(t *testing.T) {
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvRedisAddr, "")
	t.Setenv(EnvS3Endpoint, "")

	// 皆空 → 默认。
	res, err := resolveStorage(nil, false)
	if err != nil || res.pgFrom != fromDefault || res.redisFrom != fromDefault || res.s3From != fromDefault {
		t.Fatalf("空源应全默认：%+v err=%v", res, err)
	}
	// 文件单独 → From 记文件字段。
	sc := &StorageConfig{Postgres: &StoragePostgres{DSN: "pg-dsn-file"}}
	res, err = resolveStorage(sc, false)
	if err != nil || res.pgDSN != "pg-dsn-file" || res.pgFrom != FromFilePrefix+"postgres.dsn" {
		t.Fatalf("文件单独应选中：%+v err=%v", res, err)
	}
	// env 与文件相同 → env 赢、不冲突。
	t.Setenv(EnvPostgresDSN, "pg-dsn-file")
	res, err = resolveStorage(sc, false)
	if err != nil || res.pgFrom != EnvPostgresDSN {
		t.Fatalf("同值不冲突且 env 是依据：%+v err=%v", res, err)
	}
	// env 与文件不同 → 严格态错、维护态 env 赢。
	t.Setenv(EnvPostgresDSN, "pg-dsn-env")
	if _, err := resolveStorage(sc, false); err == nil {
		t.Fatal("异值必须冲突")
	}
	res, err = resolveStorage(sc, true)
	if err != nil || res.pgDSN != "pg-dsn-env" {
		t.Fatalf("维护态冲突按 env 走：%+v err=%v", res, err)
	}
	t.Setenv(EnvPostgresDSN, "")
}

// TestFileS3ConfigEnvCredFallback 站点配端点、密钥留环境变量。
func TestFileS3ConfigEnvCredFallback(t *testing.T) {
	t.Setenv("AEI_S3_ACCESS_KEY", "env-ak")
	t.Setenv("AEI_S3_SECRET_KEY", "env-sk")
	cfg := fileS3Config(&StorageS3{Endpoint: "https://e", PathStyle: true})
	if cfg.AccessKey != "env-ak" || cfg.SecretKey != "env-sk" {
		t.Fatalf("密钥应回退读环境变量：%+v", cfg)
	}
	cfg2 := fileS3Config(&StorageS3{Endpoint: "https://e", AccessKey: "file-ak"})
	if cfg2.AccessKey != "file-ak" {
		t.Fatalf("文件里的密钥优先：%+v", cfg2)
	}
}

// TestDSNHasPassword 两种 DSN 形态都判得出口令。
func TestDSNHasPassword(t *testing.T) {
	if !dsnHasPassword("postgres://u:pw@h/db") {
		t.Fatal("URL 形态应检出")
	}
	if !dsnHasPassword("host=h password=pw dbname=d") {
		t.Fatal("kv 形态应检出")
	}
	if dsnHasPassword("postgres://u@h/db") {
		t.Fatal("无口令不得误报")
	}
}

// writeRawStorage 绕过 Save 直写（模拟运维手改出一份校验不过的文件）。
func writeRawStorage(dataDir, body string) error {
	if err := os.MkdirAll(filepath.Join(dataDir, "config"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(StorageConfigPath(dataDir), []byte(body), 0o600)
}

func containsPlain(s, sub string) bool { return strings.Contains(s, sub) }
