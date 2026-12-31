// Package memstore 是 **C14 Agent 创建代理**的进程内存储实现（开发态与单机形态）。
//
// 存四样东西：创建会话、Agent 实例、装配版本快照、业务规约。
// 各分开存而不是塞进一张表——它们的生命周期不同：会话会过期，
// 实例会跨很多次转换，快照只增不改，规约一次写成再不修改（只被回看）
package memstore

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/aei/aei/internal/interaction/creator/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// Store 进程内存储。
type Store struct {
	mu sync.RWMutex

	sessions map[string]contract.Session
	agents   map[string]contract.AgentInstance
	snaps    map[string]contract.Snapshot
	specs    map[string]contract.BusinessSpec

	closed bool

	// 故障注入。
	failReads  int
	failWrites int
	failErr    error
}

// New 建立一份空存储。
func New() *Store {
	return &Store{
		sessions: map[string]contract.Session{},
		agents:   map[string]contract.AgentInstance{},
		snaps:    map[string]contract.Snapshot{},
		specs:    map[string]contract.BusinessSpec{},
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
// 与 `FailTimes` 分工：整个存储不可用时，连「这个会话存在不存在」都答不上来，
// 走不到「会话读得出来但写不进去」那条路径——而后者恰恰是
// 「装配记录写不进去」这一类故障的真实形状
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

// Close 关闭存储（关闭后的写一律报 `CRE-503-014`）。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// Open 重新打开（仅测试用）。
func (s *Store) Open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = false
}

func (s *Store) readErr() error {
	if s.failReads == 0 {
		return nil
	}
	if s.failReads > 0 {
		s.failReads--
	}
	return s.failErr
}

func (s *Store) writeErr() error {
	if s.closed {
		return errors.Wrap(contract.ErrStoreUnavailable.Code, "存储已关闭", nil)
	}
	if s.failWrites == 0 {
		return nil
	}
	if s.failWrites > 0 {
		s.failWrites--
	}
	return s.failErr
}

// PutSession 写入创建会话。
func (s *Store) PutSession(ctx context.Context, sess contract.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if sess.SessionID == "" {
		return errors.Wrap(contract.ErrBadRequest.Code, "session_id 为空", nil)
	}
	s.sessions[sess.SessionID] = sess
	return nil
}

// GetSession 按标识取回创建会话。
func (s *Store) GetSession(ctx context.Context, sessionID string) (contract.Session, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.Session{}, false, err
	}
	v, ok := s.sessions[sessionID]
	return v, ok, nil
}

// ListSessions 列出某主体的创建会话（最近更新在前）。
func (s *Store) ListSessions(ctx context.Context, userID string, limit int) ([]contract.Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	out := make([]contract.Session, 0, len(s.sessions))
	for _, v := range s.sessions {
		if userID != "" && v.UserID != userID {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DropSession 删除创建会话。
func (s *Store) DropSession(ctx context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	delete(s.sessions, sessionID)
	return nil
}

// PutAgent 写入 Agent 实例。
func (s *Store) PutAgent(ctx context.Context, a contract.AgentInstance) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if a.AgentID == "" {
		return errors.Wrap(contract.ErrBadRequest.Code, "agent_id 为空", nil)
	}
	s.agents[a.AgentID] = a
	return nil
}

// GetAgent 按标识取回 Agent 实例。
func (s *Store) GetAgent(ctx context.Context, agentID string) (contract.AgentInstance, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.AgentInstance{}, false, err
	}
	v, ok := s.agents[agentID]
	return v, ok, nil
}

// ListAgents 列出某主体的 Agent 实例（最近更新在前）。
func (s *Store) ListAgents(ctx context.Context, userID string, limit int) ([]contract.AgentInstance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	out := make([]contract.AgentInstance, 0, len(s.agents))
	for _, v := range s.agents {
		if userID != "" && v.OwnerID != userID {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListAgentsByTenant 列出某租户的 Agent 实例。
//
// 空租户**不落到"全列"**：与 `ListAgents` 的空 `userID` 不同，这里空值
// 表示"不知道该列哪个租户"——退回全列等于把一次参数缺失变成跨租户读取。
func (s *Store) ListAgentsByTenant(ctx context.Context, tenantID string, limit int) ([]contract.AgentInstance, error) {
	want := strings.TrimSpace(tenantID)
	if want == "" {
		return nil, errors.Wrap(contract.ErrBadRequest.Code, "按租户列实例必须指明租户", nil)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	out := make([]contract.AgentInstance, 0, len(s.agents))
	for _, v := range s.agents {
		// 实例没有租户时算平台租户：与写侧 `tenantOrPlatform` 同一条规则，
		// 否则"写进去算平台的、列出来谁都不算"。
		got := strings.TrimSpace(v.TenantID)
		if got == "" {
			got = contract.PlatformTenant
		}
		if got != want {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// PutSnapshot 写入装配版本快照。
func (s *Store) PutSnapshot(ctx context.Context, snap contract.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if snap.Ref == "" {
		return errors.Wrap(contract.ErrBadRequest.Code, "快照引用为空", nil)
	}
	s.snaps[snap.Ref] = snap
	return nil
}

// GetSnapshot 按引用取回装配版本快照。
func (s *Store) GetSnapshot(ctx context.Context, ref string) (contract.Snapshot, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.Snapshot{}, false, err
	}
	v, ok := s.snaps[ref]
	return v, ok, nil
}

// PutSpec 写入一份业务规约。
//
// **同引用重复写入按覆盖处理**：规约的内容完全由当时那份会话决定，
// 同一引用写两次只可能是重放（网络重试、幂等重放）——此时两份内容必然相同，
// 覆盖它比报"已存在"更接近事实
//
// tenantID 只为持久化台账列服务；内存版无处落
func (s *Store) PutSpec(ctx context.Context, ref string, spec contract.BusinessSpec, tenantID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if ref == "" {
		return errors.Wrap(contract.ErrBadRequest.Code, "业务规约引用为空", nil)
	}
	_ = tenantID
	s.specs[ref] = spec
	return nil
}

// GetSpec 按引用取回业务规约。
func (s *Store) GetSpec(ctx context.Context, ref string) (contract.BusinessSpec, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.BusinessSpec{}, false, err
	}
	v, ok := s.specs[ref]
	return v, ok, nil
}

// ---------- 工程辅助（测试与运维） ----------

// SessionCount 会话条数。
func (s *Store) SessionCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// AgentCount 实例条数。
func (s *Store) AgentCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.agents)
}

// SnapshotCount 快照条数。
func (s *Store) SnapshotCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.snaps)
}

// SpecCount 业务规约条数（测试用）。
func (s *Store) SpecCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.specs)
}

// Reset 清空全部数据（**仅测试**）。
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]contract.Session{}
	s.agents = map[string]contract.AgentInstance{}
	s.snaps = map[string]contract.Snapshot{}
	s.specs = map[string]contract.BusinessSpec{}
}

// compile-time 断言：本实现满足契约端口。
var _ contract.Store = (*Store)(nil)
