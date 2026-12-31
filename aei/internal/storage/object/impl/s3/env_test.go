package s3

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFromEnv 覆盖 S3 形态的环境变量装配。
//
// 判据是「运维写进去的与实现读到的必须逐字相同」：端点两端多一个空格，
// 拼出来的就是 `https://minio:9000 /aei` 这种带空格的 URL，
// 报出来的错会是 `invalid URL escape`——离真正的原因很远。
func TestFromEnv(t *testing.T) {
	for _, k := range []string{EndpointEnv, RegionEnv, PathStyleEnv, AccessKeyEnv, SecretKeyEnv} {
		t.Setenv(k, "")
	}
	if Enabled() {
		t.Fatal("未设置端点时不应判定为启用 S3 形态")
	}
	if cfg := FromEnv(); cfg.Endpoint != "" || cfg.PathStyle {
		t.Fatalf("全未配置时应给出零值 Config，实得 %+v", cfg)
	}

	t.Setenv(EndpointEnv, "  https://minio.internal:9000  ")
	t.Setenv(RegionEnv, " cn-north-1 ")
	t.Setenv(PathStyleEnv, "TRUE")
	t.Setenv(AccessKeyEnv, "AK")
	t.Setenv(SecretKeyEnv, "SK")
	if !Enabled() {
		t.Fatal("设了端点之后应判定为启用 S3 形态")
	}
	cfg := FromEnv()
	if cfg.Endpoint != "https://minio.internal:9000" {
		t.Fatalf("端点两端的空白没有被去掉：%q", cfg.Endpoint)
	}
	if cfg.Region != "cn-north-1" || cfg.AccessKey != "AK" || cfg.SecretKey != "SK" || !cfg.PathStyle {
		t.Fatalf("Config 装配不完整：%+v", cfg)
	}

	// 只设端点是合法的最小配置：区域由 New 兜底，凭据可空（匿名可写的内网桶）。
	t.Setenv(RegionEnv, "")
	if cfg := FromEnv(); cfg.Region != "" {
		t.Fatalf("未设区域时应留空交给 New 兜底，实得 %q", cfg.Region)
	}
}

// TestEnsureBucket 覆盖建桶的四条结局：建成、本来就有、没有权限、连不上。
//
// **只测「建成」是不够的**：把 4xx 当成功吞掉的实现，会在权限不足的集群上
// 报「桶已就绪」，然后第一次写对象时才炸——那正是这个版本要消灭的形状。
func TestEnsureBucket(t *testing.T) {
	f := newFakeS3()
	srv := httptest.NewServer(f)
	defer srv.Close()
	st, err := New(Config{Endpoint: srv.URL, PathStyle: true, AccessKey: "AK", SecretKey: "SK"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := st.EnsureBucket(ctx, "aei"); err != nil {
		t.Fatalf("建桶应成功：%v", err)
	}
	// 幂等：同一个桶再建一次仍然是成功。
	if err := st.EnsureBucket(ctx, "aei"); err != nil {
		t.Fatalf("重复建桶应幂等成功：%v", err)
	}
	// 409 = 桶已存在（BucketAlreadyOwnedByYou / BucketAlreadyExists）。
	f.status = http.StatusConflict
	if err := st.EnsureBucket(ctx, "aei"); err != nil {
		t.Fatalf("409 应视为成功（桶已存在）：%v", err)
	}
	// 403 必须冒出来：说明凭据没有建桶权限，这是部署问题不是「已就绪」。
	f.status = http.StatusForbidden
	if err := st.EnsureBucket(ctx, "aei"); err == nil {
		t.Fatal("403 被吞了——会让权限不足的集群报「桶已就绪」")
	} else if !strings.Contains(err.Error(), "403") {
		t.Fatalf("错误里应带状态码，实得：%v", err)
	}

	if err := st.EnsureBucket(ctx, ""); err == nil {
		t.Fatal("空桶名应被拒")
	}
	if err := st.EnsureBucket(ctx, "a/b"); err == nil {
		t.Fatal("带斜杠的桶名应被拒")
	}

	// 端点不可达：错误里要能看出是哪个桶，否则多桶初始化时会不知道停在哪一个。
	dead, err := New(Config{Endpoint: "http://127.0.0.1:1", PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel := context.WithTimeout(ctx, 2e9)
	defer cancel()
	if err := dead.EnsureBucket(ctx2, "aei-renders"); err == nil {
		t.Fatal("端点不可达时应报错")
	} else if !strings.Contains(err.Error(), "aei-renders") {
		t.Fatalf("错误里应点名是哪个桶，实得：%v", err)
	}
}

// TestEnsureBucketWithoutScheme 覆盖「端点没写 scheme」的写法（`minio:9000`）。
//
// 这是常见的手写形态：`url.Parse("minio:9000")` 会把它当 scheme，
// 拼出来的请求根本发不出去。实现里补了 https:// 前缀，这里钉住。
func TestEnsureBucketWithoutScheme(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	st, err := New(Config{Endpoint: host, PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.client = srv.Client()
	if err := st.EnsureBucket(context.Background(), "aei-reports"); err != nil {
		t.Fatalf("无 scheme 的端点应被补成 https：%v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/aei-reports" {
		t.Fatalf("建桶请求应是 PUT /aei-reports，实得 %s %s", gotMethod, gotPath)
	}
}
