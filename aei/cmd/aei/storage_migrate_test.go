package main

// storage_migrate_test.go：`aei storage migrate` 的两条 CLI 口径。
//
// 这一层只判**命令本身有没有诚实做事**，搬迁语义由 boot 包的
// `storagemigrate_test.go` 守（桶/键/字节/元数据/源不删/幂等）。
// 两条判据都是这个仓库反复踩过的形状：
//   - 当前就是本地 fs 时返回 0 ——「没做事却是成功」，包装脚本会当成搬完了；
//   - `--dry-run` 真写目标 ——写操作不该藏在演练开关后面。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aei/aei/internal/platform/envnames"
)

func TestV273StorageMigrateRefusesFS(t *testing.T) {
	// 清掉 S3 槽：断言的是「目标就是本地 fs」这一支。
	t.Setenv(envnames.S3Endpoint, "")
	t.Setenv(envnames.S3PathStyle, "")
	dir := t.TempDir()
	code, err := storageMigrateCmd([]string{"--data-dir", dir})
	if err != nil {
		t.Fatalf("不该返回错误（应由退出码表达）：%v", err)
	}
	if code != exitError {
		t.Fatalf("本地 fs 形态下应阻断（退出码 %d），实得 %d——"+
			"报 0 等于告诉包装脚本「搬完了」", exitError, code)
	}
}

func TestV273StorageMigrateDryRunWritesNothing(t *testing.T) {
	var puts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(strings.TrimPrefix(r.URL.Path, "/"), "/") {
			puts.Add(1)
		}
		if r.Method == http.MethodHead || r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer srv.Close()
	t.Setenv(envnames.S3Endpoint, srv.URL)
	t.Setenv(envnames.S3PathStyle, "true")
	t.Setenv(envnames.S3AccessKey, "AK")
	t.Setenv(envnames.S3SecretKey, "SK")

	dir := t.TempDir()
	objPath := filepath.Join(dir, "objects", "aei", "platform", "standard-report@1.1")
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objPath, []byte("# tpl"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, err := storageMigrateCmd([]string{"--data-dir", dir, "--dry-run"})
	if err != nil {
		t.Fatalf("不该返回错误：%v", err)
	}
	if code != exitOK {
		t.Fatalf("演练应通过（退出码 0），实得 %d", code)
	}
	if n := puts.Load(); n != 0 {
		t.Fatalf("--dry-run 写了 %d 个对象：演练开关后面不该藏着写操作", n)
	}
	// 真跑一次：这次必须真写（同样的输入、只差一个开关）。
	code, err = storageMigrateCmd([]string{"--data-dir", dir})
	if err != nil {
		t.Fatalf("真搬不该返回错误：%v", err)
	}
	if code != exitOK {
		t.Fatalf("真搬应通过（退出码 0），实得 %d", code)
	}
	if n := puts.Load(); n == 0 {
		t.Fatalf("真搬一个对象都没写——演练与真跑走成了同一条路")
	}
}
