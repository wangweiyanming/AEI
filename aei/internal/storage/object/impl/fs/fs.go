// Package fs 是 C25 的本地文件系统实现。
//
// 依据契约卡：**S3 兼容 API 是唯一契约，本地文件系统只是它的一个 impl**。
// 因此本实现对外暴露的语义（bucket / key / etag / presign / cascade）与 S3 impl 完全一致，
// 两者共用同一套契约测试（test/contract）。
//
// 硬约束落地：本地模式下不触发任何外部网络上传——本包全程只做本地文件读写，
// 不含任何网络调用；LocalOnly 请求在本实现下天然满足。
package fs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	object "github.com/aei/aei/internal/storage/object/contract"
)

// Store 本地文件系统实现。
type Store struct {
	mu     sync.Mutex
	root   string
	closed bool

	reg    metrics.Registry
	puts   metrics.Counter
	gets   metrics.Counter
	bytes  metrics.Counter
	orphan metrics.Counter
}

// New 创建对象存储，root 为根目录（bucket 即其下一级子目录）。
func New(root string, reg metrics.Registry) (*Store, error) {
	if root == "" {
		root = filepath.Join("var", "lib", "aei", "objects")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, errors.Wrap(object.ErrUnavailable.Code, "对象根目录不可创建", err)
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Store{
		root:   root,
		reg:    reg,
		puts:   reg.Counter(object.MetricPutTotal),
		gets:   reg.Counter(object.MetricGetTotal),
		bytes:  reg.Counter(object.MetricBytesTotal),
		orphan: reg.Counter(object.MetricOrphanTotal),
	}, nil
}

// Root 返回根目录，供运维与备份使用。
func (s *Store) Root() string { return s.root }

// Put 写入对象。先写临时文件再原子改名——保证后端异常时不产生半成品对象。
func (s *Store) Put(ctx context.Context, req object.PutRequest) (object.ObjectRef, error) {
	// 先做路径校验：路径越界属安全拒绝，优先级高于内容校验。
	if err := validatePath(req.Bucket, req.Key); err != nil {
		return object.ObjectRef{}, err
	}
	if req.Body == nil {
		return object.ObjectRef{}, errors.New(object.ErrChecksum.Code, "缺少对象内容")
	}
	if s.closed {
		return object.ObjectRef{}, errors.New(object.ErrUnavailable.Code, object.ErrUnavailable.Message)
	}
	dir := filepath.Join(s.root, req.Bucket, filepath.Dir(req.Key))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "bucket 目录不可创建", err)
	}
	tmp, err := os.CreateTemp(dir, ".aei-*")
	if err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "临时文件不可创建", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), req.Body)
	if err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "写入失败", err)
	}
	if n > object.MaxObjectSize {
		return object.ObjectRef{}, errors.New(object.ErrChecksum.Code, "对象超过单对象上限")
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if req.Checksum != "" && req.Checksum != sum {
		// 不落库、不产生半成品；临时文件由 defer 清理。
		return object.ObjectRef{}, errors.New(object.ErrChecksum.Code, object.ErrChecksum.Message).
			WithDetail("expected", req.Checksum).WithDetail("actual", sum)
	}
	if err := tmp.Sync(); err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "刷盘失败", err)
	}
	if err := tmp.Close(); err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "关闭临时文件失败", err)
	}
	final := filepath.Join(s.root, req.Bucket, req.Key)
	if err := os.Rename(tmpName, final); err != nil {
		return object.ObjectRef{}, errors.Wrap(object.ErrUnavailable.Code, "落盘失败", err)
	}
	etag := etagOf(sum, n)
	if err := writeMeta(final, req, etag, sum, n); err != nil {
		return object.ObjectRef{}, err
	}
	s.mu.Lock()
	s.puts.Inc()
	s.bytes.Add(float64(n))
	s.mu.Unlock()
	return object.ObjectRef{
		Bucket:    req.Bucket,
		Key:       req.Key,
		Size:      n,
		Checksum:  sum,
		ETag:      etag,
		StoredAt:  time.Now().UTC(),
		LocalOnly: true,
	}, nil
}

// Get 读取对象。
func (s *Store) Get(ctx context.Context, ref object.ObjectRef) (io.ReadCloser, error) {
	if err := validatePath(ref.Bucket, ref.Key); err != nil {
		return nil, err
	}
	p := filepath.Join(s.root, ref.Bucket, ref.Key)
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.Wrap(object.ErrNotFound.Code, object.ErrNotFound.Message, err)
		}
		return nil, errors.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	s.mu.Lock()
	s.gets.Inc()
	s.mu.Unlock()
	return f, nil
}

// Delete 删除对象；Cascade 时连同元数据与空目录一并清理，避免孤儿对象。
func (s *Store) Delete(ctx context.Context, req object.DeleteRequest) error {
	if err := validatePath(req.Ref.Bucket, req.Ref.Key); err != nil {
		return err
	}
	p := filepath.Join(s.root, req.Ref.Bucket, req.Ref.Key)
	if err := os.Remove(p); err != nil {
		if os.IsNotExist(err) {
			return errors.Wrap(object.ErrNotFound.Code, object.ErrNotFound.Message, err)
		}
		return errors.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	_ = os.Remove(p + ".meta.json")
	if req.Cascade {
		s.sweepEmpty(filepath.Dir(p))
	}
	return nil
}

// Presign 生成本地预签名：以 file:// 形式给出，并记录到期时间。
// 与 S3 impl 的语义一致——只承诺"该 URL 在到期前可用"，不做权限放大。
func (s *Store) Presign(ctx context.Context, req object.PresignRequest) (object.PresignResult, error) {
	if err := validatePath(req.Ref.Bucket, req.Ref.Key); err != nil {
		return object.PresignResult{}, err
	}
	if req.Mode != "read" && req.Mode != "write" {
		return object.PresignResult{}, errors.New(object.ErrForbidden.Code, "mode 只支持 read 或 write")
	}
	if req.TTL <= 0 {
		req.TTL = 15 * time.Minute
	}
	abs, err := filepath.Abs(filepath.Join(s.root, req.Ref.Bucket, req.Ref.Key))
	if err != nil {
		return object.PresignResult{}, errors.Wrap(object.ErrUnavailable.Code, "路径解析失败", err)
	}
	return object.PresignResult{
		URL:       "file:///" + filepath.ToSlash(abs) + "?mode=" + req.Mode,
		ExpiresAt: time.Now().Add(req.TTL).UTC(),
	}, nil
}

// Orphans 扫描存在对象文件但无元数据（或反之）的条目，供 旧C43 的 orphan 告警联动。
func (s *Store) Orphans() ([]string, error) {
	var out []string
	err := filepath.Walk(s.root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		base := filepath.Base(p)
		if strings.HasPrefix(base, ".aei-") {
			out = append(out, p) // 写入中断残留的临时文件
			return nil
		}
		if strings.HasSuffix(base, ".meta.json") {
			return nil
		}
		if _, err := os.Stat(p + ".meta.json"); os.IsNotExist(err) {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(object.ErrUnavailable.Code, "扫描失败", err)
	}
	sort.Strings(out)
	if len(out) > 0 {
		s.mu.Lock()
		s.orphan.Add(float64(len(out)))
		s.mu.Unlock()
	}
	return out, nil
}

// Close 关闭存储。
func (s *Store) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// Health 三态：根目录可写为 healthy；不可写为 down；存在孤儿对象为 degraded。
func (s *Store) Health() health.Report {
	if s.closed {
		return health.Aggregate("C25",
			health.Check{Name: "root_writable", Status: health.Down, Detail: "对象存储已关闭"})
	}
	probe := filepath.Join(s.root, ".aei-health")
	checks := []health.Check{{Name: "root_writable", Status: health.Healthy}}
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		checks[0] = health.Check{Name: "root_writable", Status: health.Down, Detail: err.Error()}
	} else {
		_ = os.Remove(probe)
	}
	if orphans, err := s.Orphans(); err == nil && len(orphans) > 0 {
		checks = append(checks, health.Check{
			Name:   "orphan_objects",
			Status: health.Degraded,
			Detail: "存在 " + itoa(len(orphans)) + " 个孤儿对象或临时残留",
		})
	}
	return health.Aggregate("C25", checks...)
}

func (s *Store) sweepEmpty(dir string) {
	if dir == s.root || !strings.HasPrefix(dir, s.root) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 0 {
		return
	}
	_ = os.Remove(dir)
	s.sweepEmpty(filepath.Dir(dir))
}

func validatePath(bucket, key string) error {
	if bucket == "" || key == "" {
		return errors.New(object.ErrForbidden.Code, "bucket 与 key 不能为空")
	}
	if strings.Contains(bucket, "..") || strings.Contains(key, "..") ||
		strings.HasPrefix(key, "/") || filepath.IsAbs(key) {
		return errors.New(object.ErrForbidden.Code, "路径越界（禁止 .. 与绝对路径）")
	}
	return nil
}

func writeMeta(final string, req object.PutRequest, etag, sum string, size int64) error {
	var b strings.Builder
	b.WriteString("{")
	b.WriteString(`"bucket":` + q(req.Bucket))
	b.WriteString(`,"key":` + q(req.Key))
	b.WriteString(`,"size":` + itoa64(size))
	b.WriteString(`,"checksum":` + q(sum))
	b.WriteString(`,"etag":` + q(etag))
	b.WriteString(`,"content_type":` + q(req.ContentType))
	b.WriteString(`,"stored_at":` + q(time.Now().UTC().Format(time.RFC3339)))
	b.WriteString(`,"metadata":{`)
	keys := make([]string, 0, len(req.Metadata))
	for k := range req.Metadata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(q(k) + ":" + q(req.Metadata[k]))
	}
	b.WriteString("}}")
	return os.WriteFile(final+".meta.json", []byte(b.String()), 0o644)
}

func q(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func etagOf(sum string, size int64) string { return sum[:16] + "-" + itoa64(size) }

func itoa(v int) string { return itoa64(int64(v)) }

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
