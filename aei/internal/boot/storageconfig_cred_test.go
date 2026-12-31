package boot

// 缓存槽凭据合并的单元判据。
//
// 规则与 S3 密钥同一条：环境变量优先、文件兜底；凭据**不参与**
// 两源冲突判定——addr 才是槽的身份，口令只是附属于目标的凭据。
// 「环境变量配了新口令、文件里躺着旧口令」是正常迁移态，不是事故。

import (
	"testing"

	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
)

// TestResolveStorageRedisCredentialsEnvFirstFileFallback
// 环境变量优先、文件兜底；两侧都没有时凭据为空（默认形态不假装带凭据）。
func TestResolveStorageRedisCredentialsEnvFirstFileFallback(t *testing.T) {
	t.Setenv(EnvRedisAddr, "")
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvS3Endpoint, "")
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "")

	sc := &StorageConfig{Redis: &StorageRedis{
		Addr: "127.0.0.1:6379", Username: "file-user", Password: "file-pw",
	}}

	// 文件兜底：环境变量没说话，用文件的。
	res, err := resolveStorage(sc, false)
	if err != nil {
		t.Fatalf("文件带凭据不该解析失败：%v", err)
	}
	if res.redisUser != "file-user" || res.redisPass != "file-pw" {
		t.Fatalf("环境变量缺席应兜底文件凭据，实得 user=%q pass=%q", res.redisUser, res.redisPass)
	}

	// 环境变量优先：env 一开口文件就退位。
	t.Setenv(cacheredis.UsernameEnv, "env-user")
	t.Setenv(cacheredis.PasswordEnv, "env-pw")
	res2, err := resolveStorage(sc, false)
	if err != nil {
		t.Fatalf("环境变量带凭据不该解析失败：%v", err)
	}
	if res2.redisUser != "env-user" || res2.redisPass != "env-pw" {
		t.Fatalf("环境变量凭据应优先，实得 user=%q pass=%q", res2.redisUser, res2.redisPass)
	}

	// 一侧只给一半也成立：env 只出口令，用户名仍兜文件。
	t.Setenv(cacheredis.UsernameEnv, "")
	res3, err := resolveStorage(sc, false)
	if err != nil {
		t.Fatalf("半边凭据组合不该解析失败：%v", err)
	}
	if res3.redisUser != "file-user" || res3.redisPass != "env-pw" {
		t.Fatalf("用户名应兜文件、口令应取环境变量，实得 user=%q pass=%q", res3.redisUser, res3.redisPass)
	}
}

// TestResolveStorageRedisCredentialsNotPartOfConflict
// 两源 addr 同值、口令各给一份 ⇒ 不判冲突，env 口令赢。
// 把口令卷进冲突判定会让「env 换了新口令、文件还是旧口令」无法启动。
func TestResolveStorageRedisCredentialsNotPartOfConflict(t *testing.T) {
	t.Setenv(EnvRedisAddr, "127.0.0.1:6379")
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvS3Endpoint, "")
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "new-pw")

	sc := &StorageConfig{Redis: &StorageRedis{
		Addr: "127.0.0.1:6379", Password: "old-pw",
	}}
	res, err := resolveStorage(sc, false)
	if err != nil {
		t.Fatalf("凭据两源不同值不是槽冲突：%v", err)
	}
	if res.redisPass != "new-pw" {
		t.Fatalf("口令应取环境变量（新口令），实得 %q", res.redisPass)
	}
	if res.redisFrom != EnvRedisAddr {
		t.Fatalf("addr 两源同值时依据应记环境变量名，实得 %q", res.redisFrom)
	}
}

// TestResolveStorageRedisCredentialsEmptyWithoutAddr
// 槽本身没选中 redis（addr 空）时凭据必须是零值——
// 口令不允许脱离目标而存在，更不允许被读到别的槽里。
func TestResolveStorageRedisCredentialsEmptyWithoutAddr(t *testing.T) {
	t.Setenv(EnvRedisAddr, "")
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvS3Endpoint, "")
	t.Setenv(cacheredis.UsernameEnv, "")
	t.Setenv(cacheredis.PasswordEnv, "")

	// 文件里躺着 redis 凭据但 addr 为空：校验会在更早处拦（addr 为空是
	// 内容问题），这里直接给 nil Redis 槽验证默认形态。
	res, err := resolveStorage(&StorageConfig{}, false)
	if err != nil {
		t.Fatalf("默认形态解析失败：%v", err)
	}
	if res.redisAddr != "" || res.redisUser != "" || res.redisPass != "" {
		t.Fatalf("未选 redis 槽时三值都应为空，实得 addr=%q user=%q pass=%q",
			res.redisAddr, res.redisUser, res.redisPass)
	}
}
