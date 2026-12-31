// Package local 是 C30 在**单机形态**下用的一组本地实现：目录存储、
// 库初始化、服务注册与备份。
//
// 为什么放在同一个包：单机形态的硬约束是**零外部依赖**，
// 于是这四件事都没有远端可接——它们读写的都是本机磁盘。
// 分成四个包只会让 `boot` 多四行 import，而四者共享同一套路径约定
// （`<data_dir>/data`、`<data_dir>/config`）。
//
// **生产替换点**：`Schema` 应换成 C23 的迁移器，`Storage` 在标准 /
// 规模化形态下换成 C25 的对象存储。本包的实现在 `boot` 里按形态选择，
// 且只在 `single` 与测试中使用
package local

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// Storage 是基于本地文件系统的目录存储。
type Storage struct{}

// NewStorage 构造本地目录存储。
func NewStorage() Storage { return Storage{} }

// Stat 取路径信息；不存在时 `exists=false` 且 `err=nil`。
//
// **"不存在"不是错误**：安装流程里"目录在不在"是一个正常的判断分支
// （决定回滚要不要删它），把它写成 error 会让调用方用 `err != nil`
// 去判一个根本不是故障的情况
func (Storage) Stat(_ context.Context, path string) (contract.FileInfo, bool, error) {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return contract.FileInfo{Path: path}, false, nil
		}
		return contract.FileInfo{Path: path}, false, err
	}
	return contract.FileInfo{Path: path, Dir: st.IsDir(), Size: st.Size()}, true, nil
}

// EnsureDir 建目录（含父目录）。
func (Storage) EnsureDir(_ context.Context, path string, perm uint32) error {
	return os.MkdirAll(path, fs.FileMode(perm))
}

// WriteFile 写文件（覆盖），父目录不存在时先建。
func (Storage) WriteFile(_ context.Context, path string, data []byte, perm uint32) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, fs.FileMode(perm))
}

// ReadFile 读文件。
func (Storage) ReadFile(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(path)
}

// Remove 删除文件或整棵目录（不存在时不算失败）。
func (Storage) Remove(_ context.Context, path string) error {
	if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Rename 同盘移动。
func (Storage) Rename(_ context.Context, from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		return err
	}
	return os.Rename(from, to)
}

// schemaMarker 是库初始化写下的标记文件名。
const schemaMarker = "schema.json"

// Schema 是库初始化与迁移的**单机实现**。
//
// 它不做真正的 DDL——单机形态的库是 C23 的 SQLite 适配器，建表由它负责。
// 这里做的是安装流程需要的那一件事：**把"库已初始化到哪个版本"落成一个
// 可读的事实**，让升级与自检有东西可判。
//
// 生产替换点：接 C23 的迁移器（`Migrate(ctx, ToVersion)`）。
// 保留这一层是刻意的——安装器若自己写建表语句，安装时的建表与升级时的
// 迁移就成了两套定义，而它们分叉的第一天，新装的机器与升级上来的机器
// 就是两个 schema
type Schema struct {
	// Storage 落地标记用的存储（缺省用本地文件系统）。
	Storage contract.Storage
}

// Migrate 初始化库并记录目标版本（幂等）。
func (s Schema) Migrate(ctx context.Context, req contract.MigrateRequest) error {
	if req.DataDir == "" {
		return fmt.Errorf("local: 迁移缺少 data_dir")
	}
	st := s.Storage
	if st == nil {
		st = Storage{}
	}
	dir := filepath.Join(req.DataDir, "data")
	if !req.DryRun {
		if err := st.EnsureDir(ctx, dir, 0o750); err != nil {
			return err
		}
	}
	body := fmt.Sprintf(`{"mode":%q,"version":%q}`+"\n", string(req.Mode), req.ToVersion)
	if req.DryRun {
		return nil
	}
	return st.WriteFile(ctx, filepath.Join(dir, schemaMarker), []byte(body), 0o644)
}
