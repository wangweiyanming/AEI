// Package memstore 是安装台账（`install_records`）的内存实现。
//
// 用于单机形态与测试；生产替换点接 **C23 结构化存储适配器**（7.3 的
// `install_records` 表）。
//
// 它只有三个方法，**没有 `Update` / `Delete`**：台账只增。少一个改写方法，
// 「把一次失败安装改成一次成功安装」这件事就不是"我们不做"，
// 而是"没有接口可做"——而排障时最需要的恰恰是失败那一次
package memstore

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// Store 是台账的内存实现。
type Store struct {
	mu   sync.RWMutex
	recs []contract.Record
	seq  int
}

// New 构造内存台账。
func New() *Store { return &Store{} }

// Reset 清空（测试用）。
func (s *Store) Reset() {
	s.mu.Lock()
	s.recs = nil
	s.seq = 0
	s.mu.Unlock()
}

// Append 追加一条记录。
func (s *Store) Append(_ context.Context, rec contract.Record) error {
	if strings.TrimSpace(rec.DataDir) == "" {
		return fmt.Errorf("memstore: 记录缺少 data_dir")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	if rec.RecordID == "" {
		rec.RecordID = fmt.Sprintf("rec-%d", s.seq)
	}
	s.recs = append(s.recs, rec)
	return nil
}

// Latest 取某数据目录下最新的一条记录。
//
// 反向扫描而不是维护索引：台账只增，最新一条永远在末尾；
// 反向扫的第一个命中就是它，而且不需要在写入路径上多维护一张表
func (s *Store) Latest(_ context.Context, dataDir string) (contract.Record, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := len(s.recs) - 1; i >= 0; i-- {
		if s.recs[i].DataDir == dataDir {
			return s.recs[i], true, nil
		}
	}
	return contract.Record{}, false, nil
}

// History 取某数据目录下的全部记录（按时间正序）。
func (s *Store) History(_ context.Context, dataDir string) ([]contract.Record, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.Record, 0, 4)
	for _, r := range s.recs {
		if r.DataDir == dataDir {
			out = append(out, r)
		}
	}
	return out, nil
}

// Len 返回记录总数（测试用）。
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.recs)
}
