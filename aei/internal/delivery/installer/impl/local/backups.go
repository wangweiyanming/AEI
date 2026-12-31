package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// backupDirName 备份根目录（位于数据目录之内，见 `Backups` 的注释）。
const backupDirName = ".aei-backup"

// Backups 是备份与还原的**单机实现**（整目录复制）。
//
// 为什么备份放在数据目录**之内**的隐藏子目录：安装器不该往数据目录之外
// 写东西——那会把"卸载时该删哪些目录"变成一个需要记账的问题，
// 而 6.9.7 的验收标准是"卸载明确区分保留数据与清除数据"。
// 复制时跳过 `.aei-backup` 自身，避免递归。
//
// 生产替换点：接 6.9.6 的完整备份（一致性点、WAL 归档、对象清单、加密）。
// 本实现只保证**升级前有一份可还原的副本**——而这一条就是
// 「升级失败能退回去」的全部前提
type Backups struct {
	// Storage 落地用的存储（缺省用本地文件系统）。
	Storage contract.Storage
}

// NewBackups 构造本地备份实现。
func NewBackups() Backups { return Backups{} }

// Backup 把数据目录整份复制到 `<data>/.aei-backup/<ref>`。
func (b Backups) Backup(ctx context.Context, req contract.BackupRequest) (contract.BackupRef, error) {
	if strings.TrimSpace(req.DataDir) == "" {
		return contract.BackupRef{}, fmt.Errorf("local: 备份缺少 data_dir")
	}
	ref := strings.TrimSpace(req.Target)
	if ref == "" {
		ref = fmt.Sprintf("bk-%d", time.Now().UnixNano())
	}
	dest := filepath.Join(req.DataDir, backupDirName, ref)

	bytes, err := copyTree(req.DataDir, dest, backupDirName)
	if err != nil {
		return contract.BackupRef{}, err
	}
	sum, err := treeSum(dest)
	if err != nil {
		return contract.BackupRef{}, err
	}
	return contract.BackupRef{Ref: dest, Checksum: sum, Bytes: bytes}, nil
}

// Restore 按引用还原（覆盖回数据目录）。
//
// **不删除数据目录本身**：只把备份里的内容覆盖回去。
// 删目录再解包的话，一次失败的还原会让"备份还在、数据没了"这个组合
// 变得更糟——而现在至少还有一份能再试一次的东西
func (b Backups) Restore(ctx context.Context, req contract.RestoreRequest) error {
	if strings.TrimSpace(req.Ref) == "" || strings.TrimSpace(req.DataDir) == "" {
		return fmt.Errorf("local: 还原缺少 ref 或 data_dir")
	}
	if _, err := os.Stat(req.Ref); err != nil {
		return fmt.Errorf("local: 备份不存在：%w", err)
	}
	_, err := copyTree(req.Ref, req.DataDir, backupDirName)
	return err
}

// copyTree 递归复制目录，跳过名为 skip 的子树。
func copyTree(src, dst, skip string) (int64, error) {
	var total int64
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o750)
		}
		// 跳过备份根目录自身：不跳就是无限递归，而它最终会因为路径过长失败，
		// 报出来的错误与"备份失败"毫无关系
		if d.IsDir() && d.Name() == skip {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(target, body, 0o640); err != nil {
			return err
		}
		total += int64(len(body))
		return nil
	})
	return total, err
}

// treeSum 计算一棵目录树的校验值（路径 + 内容）。
//
// 排序后计算：目录遍历顺序不保证稳定，不排序会让同一份数据两次备份
// 得到不同的校验值——而校验值存在的意义正是"同一份数据"能被认出来
func treeSum(root string) (string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	h := sha256.New()
	for _, f := range files {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			return "", err
		}
		body, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{0})
		h.Write(body)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// 编译期断言。
var _ contract.Backups = Backups{}
