package s3

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	aerr "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	object "github.com/aei/aei/internal/storage/object/contract"
)

// fakeS3 是一个内存版 S3 兼容假服务：PathStyle 路由，按方法分发。
// 它的价值不在「像 S3」，而在让 impl 的每一条 HTTP 路径都可断言——
// 契约套件与单测共用这一种形态（真服务端点由 AEI_TEST_S3_ENDPOINT 另行提供）。
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]map[string]string
	lastReq *http.Request
	body    []byte
	status  int // 强制状态码（>0 时一切请求都回它）
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}, meta: map[string]map[string]string{}}
}

func (f *fakeS3) key(r *http.Request) string { return strings.TrimPrefix(r.URL.Path, "/") }

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.lastReq = r.Clone(r.Context())
	f.mu.Unlock()
	if f.status > 0 {
		w.WriteHeader(f.status)
		return
	}
	k := f.key(r)
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.objects[k] = body
		f.body = body
		m := map[string]string{}
		for name := range r.Header {
			if strings.HasPrefix(name, "X-Amz-Meta-") {
				m[strings.TrimPrefix(name, "X-Amz-Meta-")] = r.Header.Get(name)
			}
		}
		f.meta[k] = m
		f.mu.Unlock()
		w.Header().Set("ETag", `"abc123etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		f.mu.Lock()
		body, ok := f.objects[k]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case http.MethodDelete:
		f.mu.Lock()
		_, ok := f.objects[k]
		delete(f.objects, k)
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodHead:
		if k == "" { // 根路径：健康探测（旧形态，默认不再走到）
			w.WriteHeader(http.StatusOK)
			return
		}
		if !strings.Contains(k, "/") {
			// 桶级 HEAD（HeadBucket：/bucket 无尾斜杠）：桶在即 200。
			// 与对象 HEAD 分开判——空桶必须 200，按对象查会把健康
			// 的空桶报成 404。
			w.WriteHeader(http.StatusOK)
			return
		}
		f.mu.Lock()
		_, ok := f.objects[k]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newStore(t *testing.T, f *fakeS3) *Store {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	st, err := New(Config{
		Endpoint: srv.URL, Region: "cn-test-1",
		AccessKey: "AKID", SecretKey: "SK", PathStyle: true,
	}, nil)
	if err != nil {
		t.Fatalf("New 失败：%v", err)
	}
	return st
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	e, ok := aerr.As(err)
	if !ok || string(e.Code) != code {
		t.Fatalf("错误码应为 %s，实得 %v", code, err)
	}
}

// ---------- New ----------

func TestNewRequiresEndpoint(t *testing.T) {
	if _, err := New(Config{}, nil); err == nil {
		t.Fatalf("空 endpoint 应报错")
	}
	st, err := New(Config{Endpoint: "minio:9000"}, nil)
	if err != nil {
		t.Fatalf("合法配置不应报错：%v", err)
	}
	if st.cfg.Region != "us-east-1" {
		t.Fatalf("Region 应回填缺省：%s", st.cfg.Region)
	}
}

// ---------- Put ----------

func TestPutHappyPath(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	body := []byte("hello s3")
	ref, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "2026/a.txt", Body: bytes.NewReader(body),
		ContentType: "text/plain", Metadata: map[string]string{"owner": "u-1"},
	})
	if err != nil {
		t.Fatalf("Put 失败：%v", err)
	}
	if ref.Bucket != "docs" || ref.Key != "2026/a.txt" || ref.Size != int64(len(body)) {
		t.Fatalf("引用字段不符：%+v", ref)
	}
	if ref.ETag != "abc123etag" {
		t.Fatalf("ETag 应取自响应头：%q", ref.ETag)
	}
	if ref.Checksum == "" || ref.StoredAt.IsZero() {
		t.Fatalf("Checksum / StoredAt 缺失：%+v", ref)
	}
	// 请求侧：方法、路径、签名头、内容哈希、元数据
	r := f.lastReq
	if r.Method != http.MethodPut || r.URL.Path != "/docs/2026/a.txt" {
		t.Fatalf("请求不符：%s %s", r.Method, r.URL.Path)
	}
	if r.Header.Get("Authorization") == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		t.Fatalf("缺 SigV4 签名头")
	}
	if r.Header.Get("X-Amz-Content-Sha256") == "" || r.Header.Get("X-Amz-Date") == "" {
		t.Fatalf("缺内容哈希或日期头")
	}
	if !bytes.Equal(f.body, body) {
		t.Fatalf("服务端收到的内容不符")
	}
	if f.meta["docs/2026/a.txt"]["Owner"] != "u-1" {
		t.Fatalf("元数据未透传：%v", f.meta)
	}
}

// TestPutSignsAllAmzHeaders 真机教训：
// 带 X-Amz-Meta-* 的对象 PUT 若只签 host/content-sha256/date 三个头，
// 服务端判 SignatureDoesNotMatch 回 403——症状像凭据错，实际是
// SignedHeaders 集合不全。SigV4 规范要求 host 与全部 x-amz-* 头必签。
func TestPutSignsAllAmzHeaders(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	_, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "tpl/standard-report@1.0",
		Body:        bytes.NewReader([]byte("x")),
		Metadata:    map[string]string{"Tenant-Id": "platform", "Filename": "a@1.json"},
		ContentType: "application/json",
	})
	if err != nil {
		t.Fatalf("Put：%v", err)
	}
	auth := f.lastReq.Header.Get("Authorization")
	for _, want := range []string{
		"x-amz-content-sha256", "x-amz-date",
		"x-amz-meta-filename", "x-amz-meta-tenant-id",
	} {
		idx := strings.Index(auth, "SignedHeaders=")
		if idx < 0 || !strings.Contains(auth[idx:], want) {
			t.Fatalf("SignedHeaders 应含全部 x-amz-* 头（缺 %s）：%s", want, auth)
		}
	}
}

func TestPutLocalOnlyBlocked(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	_, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "a", Body: bytes.NewReader([]byte("x")), LocalOnly: true,
	})
	wantCode(t, err, string(object.ErrForbidden.Code))
	if f.lastReq != nil {
		t.Fatalf("LocalOnly 不得发起任何网络调用")
	}
}

func TestPutKeyRejected(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	for _, key := range []string{"../../escape.txt", "/abs.txt", `C:\win.txt`} {
		_, err := st.Put(context.Background(), object.PutRequest{
			Bucket: "docs", Key: key, Body: bytes.NewReader([]byte("x")),
		})
		wantCode(t, err, string(object.ErrForbidden.Code))
	}
	if _, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "", Key: "a", Body: bytes.NewReader([]byte("x")),
	}); err == nil {
		t.Fatalf("空 bucket 应被拒")
	}
	if f.lastReq != nil {
		t.Fatalf("越界 key 不得发起网络调用")
	}
}

func TestPutChecksumMismatch(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	_, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "a", Body: bytes.NewReader([]byte("x")),
		Checksum: strings.Repeat("0", 64),
	})
	wantCode(t, err, string(object.ErrChecksum.Code))
	if f.lastReq != nil {
		t.Fatalf("checksum 不符不得发起网络调用")
	}
}

func TestPutMissingBody(t *testing.T) {
	st := newStore(t, newFakeS3())
	_, err := st.Put(context.Background(), object.PutRequest{Bucket: "docs", Key: "a"})
	wantCode(t, err, string(object.ErrChecksum.Code))
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPutBodyReadFailure(t *testing.T) {
	st := newStore(t, newFakeS3())
	_, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "a", Body: errReader{},
	})
	wantCode(t, err, string(object.ErrUnavailable.Code))
}

func TestPutServerError(t *testing.T) {
	f := newFakeS3()
	f.status = http.StatusInternalServerError
	st := newStore(t, f)
	_, err := st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "a", Body: bytes.NewReader([]byte("x")),
	})
	wantCode(t, err, string(object.ErrUnavailable.Code))
}

func TestPutUnreachable(t *testing.T) {
	st, err := New(Config{Endpoint: "http://127.0.0.1:1", PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Put(context.Background(), object.PutRequest{
		Bucket: "docs", Key: "a", Body: bytes.NewReader([]byte("x")),
	})
	wantCode(t, err, string(object.ErrUnavailable.Code))
}

// ---------- Get ----------

func TestGetHappyAndNotFound(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	f.objects["docs/a.txt"] = []byte("content")
	rc, err := st.Get(context.Background(), object.ObjectRef{Bucket: "docs", Key: "a.txt"})
	if err != nil {
		t.Fatalf("Get 失败：%v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, []byte("content")) {
		t.Fatalf("内容不符：%q", got)
	}
	_, err = st.Get(context.Background(), object.ObjectRef{Bucket: "docs", Key: "none.txt"})
	wantCode(t, err, string(object.ErrNotFound.Code))
	// 越界 key 在门口拒
	_, err = st.Get(context.Background(), object.ObjectRef{Bucket: "docs", Key: "../x"})
	wantCode(t, err, string(object.ErrForbidden.Code))
}

func TestGetServerError(t *testing.T) {
	f := newFakeS3()
	f.status = http.StatusBadGateway
	st := newStore(t, f)
	_, err := st.Get(context.Background(), object.ObjectRef{Bucket: "docs", Key: "a"})
	wantCode(t, err, string(object.ErrUnavailable.Code))
}

// ---------- Delete ----------

func TestDeleteHappyNotFoundAndError(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	f.objects["docs/a"] = []byte("x")
	if err := st.Delete(context.Background(), object.DeleteRequest{
		Ref: object.ObjectRef{Bucket: "docs", Key: "a"},
	}); err != nil {
		t.Fatalf("Delete 失败：%v", err)
	}
	// 不存在报 OBJ-404-001（先 HEAD 探存在，契约判据在真 S3 上也成立）
	err := st.Delete(context.Background(), object.DeleteRequest{
		Ref: object.ObjectRef{Bucket: "docs", Key: "none"},
	})
	wantCode(t, err, string(object.ErrNotFound.Code))
	// 越界 key 在门口拒
	err = st.Delete(context.Background(), object.DeleteRequest{
		Ref: object.ObjectRef{Bucket: "docs", Key: "..\\x"},
	})
	wantCode(t, err, string(object.ErrForbidden.Code))
	// 服务端 5xx 报错
	f.status = http.StatusInternalServerError
	err = st.Delete(context.Background(), object.DeleteRequest{
		Ref: object.ObjectRef{Bucket: "docs", Key: "a"},
	})
	wantCode(t, err, string(object.ErrUnavailable.Code))
}

// ---------- Presign ----------

func TestPresignReadWriteAndBadMode(t *testing.T) {
	st := newStore(t, newFakeS3())
	ref := object.ObjectRef{Bucket: "docs", Key: "2026/a.txt"}
	pr, err := st.Presign(context.Background(), object.PresignRequest{Ref: ref, Mode: "read", TTL: time.Minute})
	if err != nil {
		t.Fatalf("Presign 失败：%v", err)
	}
	for _, frag := range []string{"X-Amz-Algorithm=AWS4-HMAC-SHA256", "X-Amz-Credential=", "X-Amz-Expires=60", "X-Amz-Signature="} {
		if !strings.Contains(pr.URL, frag) {
			t.Fatalf("预签名 URL 缺 %s：%s", frag, pr.URL)
		}
	}
	if pr.ExpiresAt.Before(time.Now().Add(50 * time.Second)) {
		t.Fatalf("到期时间不符：%v", pr.ExpiresAt)
	}
	// 缺省 TTL=900s
	pr2, _ := st.Presign(context.Background(), object.PresignRequest{Ref: ref, Mode: "write"})
	if !strings.Contains(pr2.URL, "X-Amz-Expires=900") {
		t.Fatalf("缺省 TTL 应 900s：%s", pr2.URL)
	}
	// 上限 7 天
	pr3, _ := st.Presign(context.Background(), object.PresignRequest{Ref: ref, Mode: "read", TTL: 30 * 24 * time.Hour})
	if !strings.Contains(pr3.URL, "X-Amz-Expires=604800") {
		t.Fatalf("TTL 应封顶 7 天：%s", pr3.URL)
	}
	// 非法 mode
	_, err = st.Presign(context.Background(), object.PresignRequest{Ref: ref, Mode: "delete"})
	wantCode(t, err, string(object.ErrForbidden.Code))
	// 越界 key
	_, err = st.Presign(context.Background(), object.PresignRequest{
		Ref: object.ObjectRef{Bucket: "docs", Key: "../x"}, Mode: "read"})
	wantCode(t, err, string(object.ErrForbidden.Code))
}

// ---------- Health ----------

func TestHealthStates(t *testing.T) {
	f := newFakeS3()
	st := newStore(t, f)
	if got := st.Health(); got.Status != health.Healthy {
		t.Fatalf("200 应为 Healthy：%v", got.Status)
	}
	f.status = http.StatusForbidden
	if got := st.Health(); got.Status != health.Degraded {
		t.Fatalf("4xx 应为 Degraded：%v", got.Status)
	}
	f.status = http.StatusInternalServerError
	if got := st.Health(); got.Status != health.Down {
		t.Fatalf("5xx 应为 Down：%v", got.Status)
	}
	down, _ := New(Config{Endpoint: "http://127.0.0.1:1", PathStyle: true}, nil)
	if got := down.Health(); got.Status != health.Down {
		t.Fatalf("不可达应为 Down：%v", got.Status)
	}
}

// TestHealthBucketProbe 健康探测落**业务桶**而不是 endpoint 根。
//
// 真 S3（AWS 同样）对根路径的 HEAD 一律 405——旧探针把它归进
// 「4xx = 凭据被拒」，健康端点被误报；只有探桶，404（桶未建、
// 签名已过）与 403（签名/凭据错）才分得开。这条行为在应答器上
// 抓不到：应答器不会自己发明「HEAD / 必须 405」的服务端行为。
func TestHealthBucketProbe(t *testing.T) {
	f := newFakeS3()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	st, err := New(Config{
		Endpoint: srv.URL, Region: "cn-test-1", PathStyle: true,
		AccessKey: "AKID", SecretKey: "SK", HealthBucket: "aei",
	}, nil)
	if err != nil {
		t.Fatalf("New 失败：%v", err)
	}
	// 桶在 → 200 Healthy，且探测路径真的是桶（/aei/）。
	f.status = 0
	if got := st.Health(); got.Status != health.Healthy {
		t.Fatalf("桶在应 Healthy：%v", got.Status)
	}
	if p := f.lastReq.URL.Path; p != "/aei" {
		t.Fatalf("探测应落业务桶（HeadBucket 形态），实得路径 %s", p)
	}
	// 桶未建 → 404 Degraded（判读权在 boot 的切换探针）。
	f.status = http.StatusNotFound
	if got := st.Health(); got.Status != health.Degraded {
		t.Fatalf("404 应为 Degraded：%v", got.Status)
	}
	if d := st.Health().Checks[0].Detail; !strings.HasPrefix(d, "404") {
		t.Fatalf("Detail 应带原始状态码供探针判读，实得 %q", d)
	}
	// 根路径 405（真 S3 的普遍行为）在桶探形态下不再出现——
	// 探测落点已在桶上，405 只会来自桶策略，如实报 Degraded。
	f.status = http.StatusMethodNotAllowed
	if got := st.Health(); got.Status != health.Degraded {
		t.Fatalf("405 应为 Degraded：%v", got.Status)
	}
}

// ---------- URL 与转义 ----------

func TestURLStyles(t *testing.T) {
	st := &Store{cfg: Config{Endpoint: "https://minio.internal:9000", PathStyle: true}}
	if got := st.url("docs", "a/b.txt"); got != "https://minio.internal:9000/docs/a/b.txt" {
		t.Fatalf("PathStyle 不符：%s", got)
	}
	st2 := &Store{cfg: Config{Endpoint: "minio.internal:9000", PathStyle: false}}
	if got := st2.url("docs", "a.txt"); got != "https://docs.minio.internal:9000/a.txt" {
		t.Fatalf("虚拟主机形态不符：%s", got)
	}
	st3 := &Store{cfg: Config{Endpoint: "minio:9000", PathStyle: true, DisableTLS: true}}
	if got := st3.url("b", "k"); got != "http://minio:9000/b/k" {
		t.Fatalf("DisableTLS 不符：%s", got)
	}
}

func TestEscapeKey(t *testing.T) {
	cases := map[string]string{
		"a/b/c.txt":    "a/b/c.txt",
		"a b.txt":      "a%20b.txt",
		"中文.txt":       "%E4%B8%AD%E6%96%87.txt",
		"a+b&c=d?.txt": "a%2Bb%26c%3Dd%3F.txt",
		"~-_.txt":      "~-_.txt",
	}
	for in, want := range cases {
		if got := escapeKey(in); got != want {
			t.Fatalf("escapeKey(%q)=%q，应 %q", in, got, want)
		}
	}
}

func TestHelpers(t *testing.T) {
	if got := seconds(0); got != "900" {
		t.Fatalf("seconds(0) 应回落 900：%s", got)
	}
	if got := seconds(90 * time.Second); got != "90" {
		t.Fatalf("seconds(90s)：%s", got)
	}
	for in, want := range map[int]string{0: "0", 5: "5", 604800: "604800"} {
		if got := itoa(in); got != want {
			t.Fatalf("itoa(%d)=%q", in, got)
		}
	}
	// encodeQuery 键序稳定
	q := encodeQuery(map[string]string{"b": "2", "a": "1"})
	if q != "a=1&b=2" {
		t.Fatalf("encodeQuery 应按键排序：%s", q)
	}
	// hmacKey 链确定
	k1 := hmacKey("sk", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), "cn-1", "s3")
	k2 := hmacKey("sk", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), "cn-1", "s3")
	if !bytes.Equal(k1, k2) || len(k1) != 32 {
		t.Fatalf("hmacKey 应确定且 32 字节")
	}
}
