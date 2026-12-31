// Package memstore 是 C31 自有存储的进程内实现（开发态与测试用）。
//
// 它存两类东西，都**不含任何装配内容**（见契约层关于「C31 不持有 Agent 实例本体」
// 的边界）：`Profile`（名字、描述、归属绑定）与 `Progress`（异步任务进度）。
// 装配、状态、版本一律从 C14 读，本存储一个字段都不复制。
//
// 生产替换点由装配层给出（单机形态用本实现，其余形态换持久化实现）。
package memstore

import (
	"context"
	"sync"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// Store 是进程内存储。
type Store struct {
	mu       sync.Mutex
	profiles map[string]contract.Profile
	jobs     map[string]contract.Progress
}

// New 构造。
func New() *Store {
	return &Store{
		profiles: map[string]contract.Profile{},
		jobs:     map[string]contract.Progress{},
	}
}

// GetProfile 按实例标识取 Profile。
func (s *Store) GetProfile(_ context.Context, agentID string) (contract.Profile, bool, error) {
	if agentID == "" {
		return contract.Profile{}, false, errors.New(errors.NewCode(contract.Domain, errors.BadRequest, 5), "实例标识不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.profiles[agentID]
	return p, ok, nil
}

// PutProfile 写入 Profile（同实例覆盖）。
//
// **`NameKey` 由调用方按契约层的 `NameKey` 算好再传进来**，本实现不自己算：
// 判重键的算法只有一处（契约层），存储实现各算一遍的话，
// 「查重用的是 A 算法、写入用的是 B 算法」这种错会表现成"偶尔能重名"
func (s *Store) PutProfile(_ context.Context, p contract.Profile) error {
	if p.AgentID == "" {
		return errors.New(errors.NewCode(contract.Domain, errors.BadRequest, 5), "实例标识不能为空")
	}
	// 名字为空时判重键可以为空：一份“只设了描述、还没起名”的 Profile
	// 是合法的。强要判重键的话，“先写描述、后起名字”这个最常见的顺序就走不通
	if p.NameKey == "" && p.Name != "" {
		return errors.New(errors.NewCode(contract.Domain, errors.BadRequest, 5), "判重键不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles[p.AgentID] = p
	return nil
}

// DeleteProfile 删除 Profile（退役清理用）。
//
// **删除幂等**：不存在也返回成功。退役重投时第二次删会找不到，
// 而"找不到"在退役这条链上的含义是"已经清过了"，不是"出错了"。
func (s *Store) DeleteProfile(_ context.Context, agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.profiles, agentID)
	return nil
}

// FindByName 按判重键找 Profile。
//
// **同一主体下**找：不同主体的同名互不影响，所以先用 `userID` 收窄。
// 实现不判"这个名字是不是被自己占着"——那是调用方的事（改名时它要拿
// 找到的 `AgentID` 与目标比一次）。
func (s *Store) FindByName(_ context.Context, userID, nameKey string) (contract.Profile, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.profiles {
		if p.UserID == userID && p.NameKey == nameKey {
			return p, true, nil
		}
	}
	return contract.Profile{}, false, nil
}

// PutJob 写入任务进度（同标识覆盖）。
func (s *Store) PutJob(_ context.Context, p contract.Progress) error {
	if p.JobID == "" {
		return errors.New(errors.NewCode(contract.Domain, errors.BadRequest, 5), "任务标识不能为空")
	}
	if !p.State.Valid() {
		return errors.New(errors.NewCode(contract.Domain, errors.BadRequest, 5), "任务状态非法")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[p.JobID] = p
	return nil
}

// GetJob 按标识取任务进度。
func (s *Store) GetJob(_ context.Context, jobID string) (contract.Progress, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.jobs[jobID]
	return p, ok, nil
}

// Len 返回 Profile 与任务的条数（测试用）。
func (s *Store) Len() (profiles, jobs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.profiles), len(s.jobs)
}

// Reset 清空（测试用）。
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles = map[string]contract.Profile{}
	s.jobs = map[string]contract.Progress{}
}
