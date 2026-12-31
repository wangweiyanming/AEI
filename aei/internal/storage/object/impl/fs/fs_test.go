package fs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aerrors "github.com/aei/aei/internal/platform/errors"
	object "github.com/aei/aei/internal/storage/object/contract"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(filepath.Join(t.TempDir(), "objects"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestFSLocalOnlyAndErrors(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "k"}); err == nil {
		t.Fatal("缺少内容应报错")
	}
	if _, err := s.Put(ctx, object.PutRequest{Key: "k"}); err == nil {
		t.Fatal("缺 bucket 应报错")
	}
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b"}); err == nil {
		t.Fatal("缺 key 应报错")
	}
	// 路径越界。
	for _, key := range []string{"../x", "/abs", "a/../../b"} {
		if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: key}); err == nil {
			t.Fatalf("越界路径应被拒：%s", key)
		} else if e, ok := aerrors.As(err); !ok || e.Code != object.ErrForbidden.Code {
			t.Fatalf("应报 OBJ-403-003，实际 %v", err)
		}
	}
	// 读取不存在对象。
	if _, err := s.Get(ctx, object.ObjectRef{Bucket: "b", Key: "nope"}); err == nil {
		t.Fatal("读取不存在对象应报 OBJ-404-001")
	}
	if _, err := s.Get(ctx, object.ObjectRef{Key: "x"}); err == nil {
		t.Fatal("缺 bucket 应报错")
	}
	// 删除不存在对象。
	if err := s.Delete(ctx, object.DeleteRequest{Ref: object.ObjectRef{Bucket: "b", Key: "nope"}}); err == nil {
		t.Fatal("删除不存在对象应报 OBJ-404-001")
	}
	if err := s.Delete(ctx, object.DeleteRequest{Ref: object.ObjectRef{Key: "x"}}); err == nil {
		t.Fatal("缺 bucket 应报错")
	}
	// 预签名校验。
	if _, err := s.Presign(ctx, object.PresignRequest{Ref: object.ObjectRef{Bucket: "b", Key: "k"},
		Mode: "delete"}); err == nil {
		t.Fatal("非法 mode 应报错")
	}
	if _, err := s.Presign(ctx, object.PresignRequest{Mode: "read"}); err == nil {
		t.Fatal("缺 bucket 应报错")
	}
	pr, err := s.Presign(ctx, object.PresignRequest{Ref: object.ObjectRef{Bucket: "b", Key: "k"}, Mode: "write"})
	if err != nil || !strings.HasPrefix(pr.URL, "file:///") || !strings.Contains(pr.URL, "mode=write") {
		t.Fatalf("预签名异常：%#v err=%v", pr, err)
	}
	if !pr.ExpiresAt.After(time.Now()) {
		t.Fatal("预签名应给出未来到期时间")
	}
	// 根目录不可写时构造失败。
	if _, err := New(filepath.Join(string(filepath.Separator)+"proc", "nope", "x"), nil); err == nil {
		t.Skip("当前环境允许创建该目录")
	}
}

func TestFSOrphansAndHealth(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ref, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "a/b.txt",
		Body: strings.NewReader("hello")})
	if err != nil {
		t.Fatal(err)
	}
	// 正常对象不应算孤儿。
	if orphans, err := s.Orphans(); err != nil || len(orphans) != 0 {
		t.Fatalf("正常对象被误判为孤儿：%#v err=%v", orphans, err)
	}
	// 删掉元数据 → 成为孤儿（与 旧C43 的 orphan 告警联动）。
	if err := os.Remove(filepath.Join(s.Root(), "b", "a", "b.txt.meta.json")); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.Orphans()
	if err != nil || len(orphans) != 1 {
		t.Fatalf("孤儿未被检出：%#v err=%v", orphans, err)
	}
	if rep := s.Health(); rep.Status != "degraded" {
		t.Fatalf("存在孤儿应为 degraded，实际 %s", rep.Status)
	}
	// 写入残留的临时文件也算孤儿。
	if err := os.WriteFile(filepath.Join(s.Root(), "b", ".aei-tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if orphans, _ := s.Orphans(); len(orphans) != 2 {
		t.Fatalf("临时残留未被检出：%#v", orphans)
	}
	// 级联删除清理空目录。
	_ = ref
	if err := s.Delete(ctx, object.DeleteRequest{Ref: ref, Cascade: true}); err != nil {
		t.Fatalf("级联删除失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "b", "a")); !os.IsNotExist(err) {
		t.Fatal("级联删除应清理空目录")
	}
	// 健康检查：根目录可写为 healthy。
	s2 := newStore(t)
	if rep := s2.Health(); rep.Component != "C25" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	s2.Close()
	if rep := s2.Health(); rep.Status == "healthy" {
		t.Fatal("关闭后不应为 healthy")
	}
	// 关闭后写入应失败。
	if _, err := s2.Put(ctx, object.PutRequest{Bucket: "b", Key: "k",
		Body: strings.NewReader("x")}); err == nil {
		t.Fatal("关闭后写入应失败")
	}
}

func TestFSHelpers(t *testing.T) {
	if !validIdentOK("bucket") || validIdentOK("../x") {
		t.Fatal("路径校验异常")
	}
	if q(`a"b`) != `"a\"b"` {
		t.Fatalf("转义异常：%s", q(`a"b`))
	}
	if etagOf("abcdef0123456789", 10) != "abcdef0123456789-10" {
		t.Fatal("etag 异常")
	}
	if itoa(0) != "0" || itoa64(-5) != "-5" || itoa64(0) != "0" {
		t.Fatal("数值转换异常")
	}
	// 空 bucket/key。
	if err := validatePath("", "k"); err == nil {
		t.Fatal("空 bucket 应报错")
	}
	if err := validatePath("b", ""); err == nil {
		t.Fatal("空 key 应报错")
	}
	// 含目录分隔符的 key 允许（对象键本身可以是层级路径）。
	if err := validatePath("b", "a/c.txt"); err != nil {
		t.Fatalf("层级 key 不应被拒：%v", err)
	}
}

func validIdentOK(s string) bool { return validatePath(s, "k") == nil }
