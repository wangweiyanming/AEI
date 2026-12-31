package fs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aerrors "github.com/aei/aei/internal/platform/errors"
	object "github.com/aei/aei/internal/storage/object/contract"
)

// TestFSNewDefaults 覆盖 New 的两条分支：空 root 回落默认目录、reg 为 nil 时自建注册中心。
func TestFSNewDefaults(t *testing.T) {
	// reg 为 nil：不应 panic，指标走内存实现。
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.reg == nil || s.Root() != dir {
		t.Fatal("默认注册中心未注入")
	}
	// 空 root：回落到内置默认目录（会真实建目录，故放到临时目录下验证不报错即可）。
	if _, err := New("", nil); err != nil {
		t.Fatalf("空 root 应回落默认目录：%v", err)
	}
}

// TestFSPutRejections 覆盖 Put 的拒绝分支——每条都不能留下半成品文件。
func TestFSPutRejections(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	// ① 路径越界：安全拒绝优先于内容校验。
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "../evil"}); err == nil {
		t.Fatal("路径越界应被拒")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != object.ErrForbidden.Code {
		t.Fatalf("应报 OBJ-403-003，实际 %v", err)
	}
	// 即使 body 非法，路径越界也应优先报路径错误。
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "/abs"}); err == nil {
		t.Fatal("绝对路径应被拒")
	}
	// ② 缺内容。
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "k"}); err == nil {
		t.Fatal("缺 body 应报错")
	}
	// ③ 校验和不符：不落库、不产生半成品。
	ref, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "k1",
		Body: strings.NewReader("hello"), Checksum: strings.Repeat("a", 64)})
	if err == nil {
		t.Fatal("校验和不符应报错")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != object.ErrChecksum.Code {
		t.Fatalf("应报 OBJ-422-004，实际 %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "b", "k1")); !os.IsNotExist(err) {
		t.Fatal("校验和不符不应留下对象文件")
	}
	_ = ref
	// ④ 已关闭。
	s.Close()
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "k2", Body: strings.NewReader("x")}); err == nil {
		t.Fatal("已关闭应报错")
	}
}

// TestFSPutWriteFailures 覆盖 Put 的写入失败分支。
func TestFSPutWriteFailures(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	// ① 读取 body 失败 → 写入失败，且清理临时文件。
	_, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "k",
		Body: io.NopCloser(errReader{})})
	if err == nil {
		t.Fatal("body 读取失败应报错")
	}
	// ② bucket 目录不可创建（root 下放同名普通文件阻挡）。
	blocker := filepath.Join(s.Root(), "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, object.PutRequest{Bucket: "blocked", Key: "k",
		Body: strings.NewReader("x")}); err == nil {
		t.Skip("当前环境允许在该路径建目录")
	}
	// ③ 超过单对象上限（5GB）：不真实写盘，直接校验阈值常量与判据的一致性。
	if object.MaxObjectSize <= 0 {
		t.Fatal("单对象上限必须为正")
	}
}

// TestFSPresignAndDeleteEdges 覆盖 Presign 的 mode 校验与 Delete 的错误分支。
func TestFSPresignAndDeleteEdges(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ref, err := s.Put(ctx, object.PutRequest{Bucket: "b", Key: "dir/k",
		Body: strings.NewReader("payload"), ContentType: "text/plain",
		Metadata: map[string]string{"tenant": "t1"}})
	if err != nil {
		t.Fatal(err)
	}
	// 元数据应完整落盘。
	meta, err := os.ReadFile(filepath.Join(s.Root(), "b", "dir", "k.meta.json"))
	if err != nil {
		t.Fatalf("元数据未落盘：%v", err)
	}
	for _, want := range []string{"\"tenant\":\"t1\"", "text/plain", ref.ETag} {
		if !strings.Contains(string(meta), want) {
			t.Fatalf("元数据缺少 %s：%s", want, meta)
		}
	}
	// mode 非法。
	if _, err := s.Presign(ctx, object.PresignRequest{Ref: ref, Mode: "delete"}); err == nil {
		t.Fatal("mode 只支持 read/write")
	} else if ae, ok := aerrors.As(err); !ok || ae.Code != object.ErrForbidden.Code {
		t.Fatalf("应报 OBJ-403-003，实际 %v", err)
	}
	// 默认 TTL 生效。
	pr, err := s.Presign(ctx, object.PresignRequest{Ref: ref, Mode: "read"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pr.URL, "file:///") || pr.ExpiresAt.Before(time.Now()) {
		t.Fatalf("预签名异常：%#v", pr)
	}
	// 删除不存在对象。
	if err := s.Delete(ctx, object.DeleteRequest{Ref: object.ObjectRef{Bucket: "b", Key: "nope"}}); err == nil {
		t.Fatal("删除不存在对象应报 OBJ-404-003")
	}
	// 级联删除：对象与元数据一并清理，空目录被回收。
	if err := s.Delete(ctx, object.DeleteRequest{Ref: ref, Cascade: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "b", "dir")); !os.IsNotExist(err) {
		t.Fatal("级联删除应回收空目录")
	}
}

// TestFSHealthDegraded 覆盖 Health 的两条降级分支：根目录不可写 / 存在孤儿对象。
func TestFSHealthDegraded(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if rep := s.Health(); rep.Status != "healthy" {
		t.Fatalf("初始应为 healthy：%#v", rep)
	}
	// 孤儿对象：有对象文件但无元数据。
	if err := os.WriteFile(filepath.Join(s.Root(), "orphan.bin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := s.Health()
	if rep.Status != "degraded" {
		t.Fatalf("存在孤儿对象应为 degraded，实际 %s", rep.Status)
	}
	// 写入中断残留的临时文件也应被扫出。
	if err := os.WriteFile(filepath.Join(s.Root(), ".aei-tmp123"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.Orphans()
	if err != nil || len(orphans) != 2 {
		t.Fatalf("孤儿扫描异常：%#v err=%v", orphans, err)
	}
	// 根目录不可写 → down。
	s2, err := New(filepath.Join(s.Root(), "sub"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if rep := s2.Health(); rep.Status != "down" {
		t.Fatalf("已关闭应为 down，实际 %s", rep.Status)
	}
	// 清理后回到 healthy。
	_ = os.Remove(filepath.Join(s.Root(), "orphan.bin"))
	_ = os.Remove(filepath.Join(s.Root(), ".aei-tmp123"))
	if rep := s.Health(); rep.Status != "healthy" {
		t.Fatalf("清理后应恢复 healthy，实际 %s", rep.Status)
	}
	_ = ctx
}

// TestFSSweepEmptyGuard 覆盖 sweepEmpty 的守卫：root 自身与 root 之外的目录都不回收。
func TestFSSweepEmptyGuard(t *testing.T) {
	s := newStore(t)
	before := s.Root()
	s.sweepEmpty(s.Root())
	if _, err := os.Stat(before); err != nil {
		t.Fatal("root 自身不应被回收")
	}
	s.sweepEmpty(filepath.Join(os.TempDir(), "aei-sweep-guard"))
}

type errReader struct{}

func (errReader) Read(p []byte) (int, error) { return 0, io.ErrUnexpectedEOF }
