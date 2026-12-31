// Package memstore 是 **C15 工作台与门户**的进程内存储实现（开发态与单机形态）。
//
// 只存任务台账（Lite 已无材料登记项与幂等索引）。
//
// 生产替换点：接 C23（`internal/storage/rdbms`）。
package memstore

import (
	"context"
	"sync"

	"github.com/aei/aei/internal/interaction/workbench/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// Store 进程内存储。
type Store struct {
	mu sync.RWMutex

	tasks map[string]contract.TaskRecord

	closed bool

	// 故障注入。
	failReads  int
	failWrites int
	failErr    error
}

// New 建立一份空存储。
func New() *Store {
	return &Store{
		tasks: map[string]contract.TaskRecord{},
	}
}

// FailTimes 注入「读写皆失败」的故障（**整个存储不可用**）。
//
// n < 0 表示持续失败。
func (s *Store) FailTimes(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failReads = n
	s.failWrites = n
	s.failErr = err
}

// FailWrites 只注入「写失败」的故障。
//
// 与 `FailTimes` 分工：整个存储不可用时，连「这个任务在不在」都答不上来，
// 走不到「台账读得出来但写不进去」那条路径——而后者恰恰是
// 「发起成功了但没记下来」这一类故障的真实形状
func (s *Store) FailWrites(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failWrites = n
	s.failErr = err
}

// ClearFault 清除故障注入。
func (s *Store) ClearFault() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failReads = 0
	s.failWrites = 0
	s.failErr = nil
}

// Close 关闭存储（关闭后的写一律报 `WBP-503-006`）。
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// Open 重新打开（供测试复用同一份存储）。
func (s *Store) Open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = false
}

// ---------- 读 ----------

func (s *Store) readErr() error {
	if s.failReads == 0 {
		return nil
	}
	if s.failReads > 0 {
		s.failReads--
	}
	return s.failErr
}

// ---------- 写 ----------

func (s *Store) writeErr() error {
	if s.closed {
		return errors.Wrap(contract.ErrStoreUnavailable.Code, "工作台存储已关闭", nil)
	}
	if s.failWrites == 0 {
		return nil
	}
	if s.failWrites > 0 {
		s.failWrites--
	}
	return s.failErr
}

// PutTask 写入（或覆盖）一条任务记录。
func (s *Store) PutTask(_ context.Context, rec contract.TaskRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	s.tasks[rec.Task.TaskID] = rec
	return nil
}

// GetTask 按任务标识读一条记录。
func (s *Store) GetTask(_ context.Context, taskID string) (contract.TaskRecord, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.TaskRecord{}, false, err
	}
	rec, ok := s.tasks[taskID]
	return rec, ok, nil
}

// ---------- 测试辅助 ----------

// TaskCount 当前任务条数。
func (s *Store) TaskCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tasks)
}

// Reset 清空全部数据（保留故障注入设置）。
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = map[string]contract.TaskRecord{}
}

// 编译期断言：本实现满足契约端口。
var _ contract.Store = (*Store)(nil)
