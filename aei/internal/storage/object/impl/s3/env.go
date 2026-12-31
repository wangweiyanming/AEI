package s3

// 环境变量与桶初始化。
//
// 这一份常量是**唯一的一份**：`preflight` 的探针、装配层的实现选择、
// 运维文档里的名字都指向这里。名字一旦有两份，就一定会出现
// 「自检说配好了、运行时用的是另一个」——那比不检查更糟。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/aei/aei/internal/platform/envnames"
)

// 环境变量名。
const (
	// EndpointEnv 非空即启用 S3 兼容形态；为空则用本地 fs。
	EndpointEnv = envnames.S3Endpoint
	// BucketEnv 是**探针**用来判「这个桶在不在」的桶名。
	//
	// 业务写入用的桶由框架自己决定（`aei` / `aei-renders` / `aei-reports` /
	// `skills` / `assets`，见 `boot` 的 Buckets()），不从这里读——让一个环境
	// 变量决定业务写哪儿，会让「同一个集群的两个实例数据不在一处」
	// 变成一次纯配置事故。
	BucketEnv = envnames.S3Bucket
	RegionEnv = envnames.S3Region
	// PathStyleEnv 为真时用 `/bucket/key`（自建服务如 MinIO 的常规要求）。
	PathStyleEnv = envnames.S3PathStyle
	AccessKeyEnv = envnames.S3AccessKey
	SecretKeyEnv = envnames.S3SecretKey
)

// Enabled 判断是否配置了 S3 形态（与装配层的判据同一口径）。
func Enabled() bool { return strings.TrimSpace(os.Getenv(EndpointEnv)) != "" }

// FromEnv 按环境变量装配 Config。
//
// 区域留空时由 New 兜底成 us-east-1；凭据留空不报错——
// 匿名可写的桶（内网自建、测试环境）是真实存在的形态，
// 拒掉它只会让人去改代码。真正写失败时错误来自服务端，那才是权威判据。
func FromEnv() Config {
	return Config{
		Endpoint:  strings.TrimSpace(os.Getenv(EndpointEnv)),
		Region:    strings.TrimSpace(os.Getenv(RegionEnv)),
		AccessKey: strings.TrimSpace(os.Getenv(AccessKeyEnv)),
		SecretKey: strings.TrimSpace(os.Getenv(SecretKeyEnv)),
		PathStyle: envBool(os.Getenv(PathStyleEnv)),
	}
}

// envBool 解析布尔型环境变量；未设置或不可识别时取 false。
func envBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// EnsureBucket 建桶；桶已存在视为成功（幂等）。
//
// **为什么框架要建桶**：S3 形态下第一次写对象发生在用户第一次上传经验材料时，
// 那时报「NoSuchBucket」的人不会想到是自己少敲了一条 `mc mb`。
// 把这一步提前到安装期，失败就落在安装日志里。
//
// 200/204 是建成，409（BucketAlreadyOwnedByYou / BucketAlreadyExists）是本来就有。
// 其余状态一律如实报错——**不吞 4xx**：403 说明凭据没有建桶权限，
// 那是一个必须让人看见的部署问题。
func (s *Store) EnsureBucket(ctx context.Context, bucket string) error {
	if bucket == "" {
		return errors.New("s3: 桶名不能为空")
	}
	if strings.Contains(bucket, "..") || strings.ContainsAny(bucket, "/\\ ") {
		return fmt.Errorf("s3: 桶名非法：%q", bucket)
	}
	base := strings.TrimSuffix(s.cfg.Endpoint, "/")
	if !strings.HasPrefix(base, "http") {
		base = "https://" + base
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/"+bucket, nil)
	if err != nil {
		return err
	}
	req.ContentLength = 0
	s.sign(req, emptyPayloadHash)
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("s3: 建桶 %s 请求失败：%w", bucket, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusConflict:
		return nil
	}
	return fmt.Errorf("s3: 建桶 %s 失败：%s", bucket, resp.Status)
}
