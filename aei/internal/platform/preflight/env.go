package preflight

import (
	"os"
	"strings"

	"github.com/aei/aei/internal/platform/envnames"
)

// 外部服务的环境变量名。
//
// **命名必须与各组件实现保持一致**，否则 doctor 会检查一套、运行时用另一套——
// 那比不检查更糟（自检通过但服务连不上）。`env_test.go` 用断言把这份一致性钉住。
//
// 这些名字统一来自 `platform/envnames`（唯一一份）：
// 组件实现、探针、装配层三方引用同一组常量，由编译器保证不漂移。
// **不能让本包直接引用组件 impl**——架构门禁禁止平台层依赖实现层。
const (
	EnvRedisAddr   = envnames.RedisAddr
	EnvPostgresDSN = envnames.PostgresDSN
	EnvS3Endpoint  = envnames.S3Endpoint
	EnvS3Bucket    = envnames.S3Bucket
	EnvS3Region    = envnames.S3Region
	EnvS3PathStyle = envnames.S3PathStyle
)

// ExternalProbesFromEnv 按环境变量装配三类外部服务探针。
//
// **顺序固定**：redis → postgres → object，与 6.9.3 的检查清单一致，
// 让 doctor 输出在不同机器、不同形态下稳定可比（也便于对日志做 diff）。
//
// 未配置的服务返回 skip 探针而不是被省略——这样报告里始终能看到"这一项考虑过了，
// 只是不适用"，避免把"没检查"误读成"检查通过"。
func ExternalProbesFromEnv() []Probe {
	return []Probe{
		RedisProbe{Addr: os.Getenv(EnvRedisAddr)},
		SQLProbe{Driver: "postgres", DSN: os.Getenv(EnvPostgresDSN)},
		S3Probe{
			Endpoint:  os.Getenv(EnvS3Endpoint),
			Bucket:    os.Getenv(EnvS3Bucket),
			Region:    os.Getenv(EnvS3Region),
			PathStyle: envBool(EnvS3PathStyle),
		},
	}
}

// envBool 解析布尔型环境变量；未设置或不可识别时取 false。
func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}
