package boot

// storagemigrate_test.go：对象存储切换后的存量搬迁判据。
//
// 三条判据各守一件事：
//   - **复制真的发生且形状对**：桶/键/字节/元数据都要到目标端，源一个不删；
//   - **重复跑不多出第二份**：同名键覆盖写（幂等），否则「重跑一次更安全」
//     这句提示就成了假话；
//   - **切到 S3 后启动要吭一声**：本地还有存量对象时，日志必须点名
//     `aei storage migrate`——用户点下载时才发现，手里没有任何线索。

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aei/aei/internal/platform/logx"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
)

// fakeObjS3 是最小 S3 兼容假服务：只要 PUT 与 HEAD，够搬迁用。
//
// 不追求「像 S3」——搬迁关心的是**键与字节到没到**，
// 签名的正确性由 s3 包自己的用例守（那边有一整套）。
type fakeObjS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	ctypes  map[string]string
	metas   map[string]map[string]string
}

func newFakeObjS3() *fakeObjS3 {
	return &fakeObjS3{
		objects: map[string][]byte{},
		ctypes:  map[string]string{},
		metas:   map[string]map[string]string{},
	}
}

func (f *fakeObjS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := strings.TrimPrefix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		m := map[string]string{}
		for name := range r.Header {
			if strings.HasPrefix(name, "X-Amz-Meta-") {
				// HTTP 头名大小写不敏感（Go 侧会规范化成 X-Amz-Meta-Ref），
				// 真实 S3 回读也是小写——这里按小写存，判据才对得上。
				m[strings.ToLower(strings.TrimPrefix(name, "X-Amz-Meta-"))] = r.Header.Get(name)
			}
		}
		f.mu.Lock()
		f.objects[k] = body
		f.ctypes[k] = r.Header.Get("Content-Type")
		f.metas[k] = m
		f.mu.Unlock()
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		if !strings.Contains(k, "/") { // 桶级 HEAD（HeadBucket）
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

// fakeTarget 起一台假 S3 并返回可用的 *objects3.Store。
func fakeTarget(t *testing.T) (*fakeObjS3, *objects3.Store) {
	t.Helper()
	f := newFakeObjS3()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	st, err := objects3.New(objects3.Config{
		Endpoint: srv.URL, Region: "cn-test-1", PathStyle: true,
		AccessKey: "AK", SecretKey: "SK",
	}, nil)
	if err != nil {
		t.Fatalf("构造目标 S3 失败：%v", err)
	}
	return f, st
}

// writeLocalObj 在本地 fs 落点造一个对象（含元数据旁车）。
func writeLocalObj(t *testing.T, root, bucket, key, content, contentType string, meta map[string]string) string {
	t.Helper()
	path := filepath.Join(root, bucket, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写对象失败：%v", err)
	}
	var b strings.Builder
	b.WriteString(`{"bucket":"` + bucket + `","key":"` + key + `","size":` +
		strconv.FormatInt(int64(len(content)), 10) + `,"content_type":"` + contentType + `","metadata":{`)
	first := true
	for k, v := range meta {
		if !first {
			b.WriteString(",")
		}
		first = false
		b.WriteString(`"` + k + `":"` + v + `"`)
	}
	b.WriteString("}}")
	if err := os.WriteFile(path+metaSuffix, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("写元数据旁车失败：%v", err)
	}
	return path
}

// TestMigrateLocalObjectsCopiesWithoutDeletingSource 复制发生、形状对、源不删。
func TestMigrateLocalObjectsCopiesWithoutDeletingSource(t *testing.T) {
	src := t.TempDir()
	// 切换前写进本地 fs 的两类东西：模板（平台租户，带元数据）与渲染产物。
	tplPath := writeLocalObj(t, src, "aei", "platform/standard-report@1.1",
		"# 标准报告模板\n正文占位 {{title}}", "text/markdown; charset=utf-8",
		map[string]string{"ref": "standard-report@1.1"})
	renderPath := writeLocalObj(t, src, "aei-renders", "t-1/doc-9.md",
		"# 火灾预警\n", "text/markdown", nil)
	// 非对象：写到一半的临时文件、根下的散落文件、健康探针。
	if err := os.WriteFile(filepath.Join(src, "aei", "platform", ".aei-tmp123"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake, dst := fakeTarget(t)
	ctx := context.Background()
	if _, err := EnsureObjectBuckets(ctx, dst); err != nil {
		t.Fatalf("建桶失败：%v", err)
	}
	rep, err := MigrateLocalObjects(ctx, src, dst, false)
	if err != nil {
		t.Fatalf("搬迁失败：%v", err)
	}
	// 只有两个对象：临时文件与根下散落文件都不算。
	if rep.Objects != 2 || rep.Copied != 2 {
		t.Fatalf("应搬 2 个对象，实得 objects=%d copied=%d", rep.Objects, rep.Copied)
	}
	if got := strings.Join(rep.Buckets, ","); got != "aei,aei-renders" {
		t.Fatalf("涉及桶应为 aei,aei-renders，实得 %s", got)
	}
	for _, key := range []string{"aei/platform/standard-report@1.1", "aei-renders/t-1/doc-9.md"} {
		if _, ok := fake.objects[key]; !ok {
			t.Fatalf("目标端缺少 %s（现有：%v）", key, fakeKeys(fake.objects))
		}
	}
	// 字节要一模一样：搬迁不是「重建一份看起来差不多的」。
	if got := string(fake.objects["aei/platform/standard-report@1.1"]); !strings.Contains(got, "正文占位 {{title}}") {
		t.Fatalf("模板字节没原样搬过去：%q", got)
	}
	// 元数据跟着走：模板后续按 ref 取用，丢了 ref 等于搬了个孤儿。
	if fake.ctypes["aei/platform/standard-report@1.1"] != "text/markdown; charset=utf-8" {
		t.Fatalf("content_type 没带走：%q", fake.ctypes["aei/platform/standard-report@1.1"])
	}
	if fake.metas["aei/platform/standard-report@1.1"]["ref"] != "standard-report@1.1" {
		t.Fatalf("metadata 没带走：%v", fake.metas["aei/platform/standard-report@1.1"])
	}
	// 临时文件绝不能被当成对象搬上去（半成品变「看起来写成了」）。
	if _, ok := fake.objects["aei/platform/.aei-tmp123"]; ok {
		t.Fatalf("临时文件被当成对象搬走了")
	}
	// 复制不是搬走：源一个不删。
	for _, p := range []string{tplPath, renderPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("源对象被删了（%s）：%v", p, err)
		}
	}

	// 幂等：再跑一遍，键数不变（同名键覆盖写，不产生第二份）。
	if _, err := MigrateLocalObjects(ctx, src, dst, false); err != nil {
		t.Fatalf("重跑失败：%v", err)
	}
	// 只数**对象**：建桶在假服务里也是一次 PUT（键就是桶名），
	// 把它算进来会让「2 个对象」这条判据永远红。
	if got := len(objectKeys(fake)); got != 2 {
		t.Fatalf("重跑后目标端应是 2 个对象，实得 %d：%v", got, fakeKeys(fake.objects))
	}
}

// objectKeys 只取对象键（含桶内路径），排除建桶那次 PUT 留下的桶名键。
func objectKeys(f *fakeObjS3) []string {
	out := make([]string, 0, len(f.objects))
	for k := range f.objects {
		if strings.Contains(k, "/") {
			out = append(out, k)
		}
	}
	return out
}

func fakeKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestMigrateLocalObjectsEmptySourceIsNotAnError 源目录不存在 = 没有存量，不是失败。
//
// 这条容易写错成「报错更安全」——但切换后运维跑这条命令时，
// 「本地压根没东西」是**正常的成功结局**，报错会让人以为搬迁坏了。
func TestMigrateLocalObjectsEmptySourceIsNotAnError(t *testing.T) {
	_, dst := fakeTarget(t)
	rep, err := MigrateLocalObjects(context.Background(), filepath.Join(t.TempDir(), "nope"), dst, false)
	if err != nil {
		t.Fatalf("源目录不存在不应报错：%v", err)
	}
	if rep.Objects != 0 || rep.Copied != 0 {
		t.Fatalf("应报 0 个对象，实得 %+v", rep)
	}
}

// TestBootWarnsAboutOrphanLocalObjects S3 形态下本地有存量时必须吭声。
//
// 只判两件事：日志里出现那条命令名（可操作），以及 fs 形态下**不**吭声
// （本地形态下那些对象正是当前在用的那份，提醒毫无意义、还会训练人忽略告警）。
func TestBootWarnsAboutOrphanLocalObjects(t *testing.T) {
	dir := t.TempDir()
	writeLocalObj(t, filepath.Join(dir, localObjectsDirName), "aei", "platform/standard-report@1.1",
		"# tpl", "text/markdown", nil)

	var buf bytes.Buffer
	sys := &System{dataDir: dir, storage: StorageFacts{Object: implS3}}
	sys.Logger = logx.New("boot", &buf)
	sys.warnOrphanLocalObjects()
	if !strings.Contains(buf.String(), "aei storage migrate") {
		t.Fatalf("S3 形态下本地有存量对象应告警并点名 aei storage migrate，实际日志：%s", buf.String())
	}
	if !strings.Contains(buf.String(), "1 个") {
		t.Fatalf("告警应给出对象条数，实际日志：%s", buf.String())
	}

	// 本地 fs 形态：不吭声。
	buf.Reset()
	fsSys := &System{dataDir: dir, storage: StorageFacts{Object: implFS}}
	fsSys.Logger = logx.New("boot", &buf)
	fsSys.warnOrphanLocalObjects()
	if buf.Len() != 0 {
		t.Fatalf("本地 fs 形态不该告警，实际日志：%s", buf.String())
	}
}
