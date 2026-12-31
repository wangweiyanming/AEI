// Package memstore 是 C33 自有存储的进程内实现（开发态与契约测试用）。
//
// 它只存语言偏好、幂等记录与任务归属绑定，不存 Agent、经验、通知偏好或
// 下游任务进度。生产替换点由装配层给出，语义必须与 ClaimIdempotency 的原子性一致。
package memstore

import (
	"context"
	"strings"
	"sync"

	"github.com/aei/aei/internal/delivery/userportal/contract"
)

// Store 是进程内存储。
type Store struct {
	mu     sync.Mutex
	loc    map[string]string
	idem   map[string]contract.IdempotencyRecord
	jobs   map[string]contract.JobBinding
	media  map[string]contract.MediaBinding
	scopes map[string]contract.AgentScope
}

// New 构造。
func New() *Store {
	return &Store{
		loc:    map[string]string{},
		idem:   map[string]contract.IdempotencyRecord{},
		jobs:   map[string]contract.JobBinding{},
		media:  map[string]contract.MediaBinding{},
		scopes: map[string]contract.AgentScope{},
	}
}

func scopeKey(tenantID, userID, agentID string) string {
	return tenantID + "\x00" + userID + "\x00" + agentID
}

func subjectKey(tenantID, userID string) string { return tenantID + "\x00" + userID }

func idemKey(tenantID, userID, op, key string) string {
	return tenantID + "\x00" + userID + "\x00" + op + "\x00" + key
}

// GetLocale 读取语言偏好。
func (s *Store) GetLocale(_ context.Context, tenantID, userID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.loc[subjectKey(tenantID, userID)]
	return v, ok, nil
}

// PutLocale 写入语言偏好。
func (s *Store) PutLocale(_ context.Context, tenantID, userID, locale string) error {
	if tenantID == "" || userID == "" || strings.TrimSpace(locale) == "" {
		return contract.ErrBadRequest.Clone().WithDetail("store", "locale")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loc[subjectKey(tenantID, userID)] = locale
	return nil
}

// ClaimIdempotency 原子占用一个幂等键。
// 同键同内容返回既有记录；同键异内容冲突；不同 op 的键互不影响。
func (s *Store) ClaimIdempotency(_ context.Context, rec contract.IdempotencyRecord) (contract.IdempotencyRecord, bool, error) {
	if rec.TenantID == "" || rec.UserID == "" || rec.Op == "" || rec.Key == "" || rec.Fingerprint == "" {
		return contract.IdempotencyRecord{}, false, contract.ErrBadRequest.Clone().WithDetail("store", "idempotency")
	}
	k := idemKey(rec.TenantID, rec.UserID, rec.Op, rec.Key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.idem[k]; ok {
		if old.Fingerprint != rec.Fingerprint {
			return contract.IdempotencyRecord{}, false, contract.ErrIdempotencyConflict.Clone().
				WithDetail("op", rec.Op)
		}
		return old, false, nil
	}
	rec.Done = false
	rec.RefID = ""
	s.idem[k] = rec
	return rec, true, nil
}

// CompleteIdempotency 把 pending 记录标为完成并写上结果引用。
func (s *Store) CompleteIdempotency(_ context.Context, tenantID, userID, op, key, refID string) error {
	k := idemKey(tenantID, userID, op, key)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.idem[k]
	if !ok {
		return contract.ErrNotFound.Clone().WithDetail("store", "idempotency")
	}
	if refID == "" {
		return contract.ErrBadRequest.Clone().WithDetail("field", "ref_id")
	}
	rec.RefID, rec.Done = refID, true
	s.idem[k] = rec
	return nil
}

// ReleaseIdempotency 释放失败提交的 pending 记录；已完成记录绝不释放。
func (s *Store) ReleaseIdempotency(_ context.Context, tenantID, userID, op, key string) error {
	k := idemKey(tenantID, userID, op, key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.idem[k]; ok && !rec.Done {
		delete(s.idem, k)
	}
	return nil
}

// PutJob 写入任务归属绑定。
func (s *Store) PutJob(_ context.Context, b contract.JobBinding) error {
	if b.JobID == "" || b.UserID == "" || b.TenantID == "" || b.Source == "" {
		return contract.ErrBadRequest.Clone().WithDetail("store", "job")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[b.JobID] = b
	return nil
}

// GetJob 按标识取任务绑定。
func (s *Store) GetJob(_ context.Context, jobID string) (contract.JobBinding, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.jobs[jobID]
	return b, ok, nil
}

// PutMedia 登记媒体归属绑定。
// 按 media_ref 存：上传入口的幂等重放拿引用就能取回第一次的绑定。
func (s *Store) PutMedia(_ context.Context, b contract.MediaBinding) error {
	if b.MediaRef == "" || b.UserID == "" || b.TenantID == "" || b.Kind == "" {
		return contract.ErrBadRequest.Clone().WithDetail("store", "media")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := b // MediaBinding 无引用字段，浅拷贝即可
	s.media[b.MediaRef] = m
	return nil
}

// GetMedia 按 media_ref 取绑定。
func (s *Store) GetMedia(_ context.Context, mediaRef string) (contract.MediaBinding, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.media[mediaRef]
	return b, ok, nil
}

// PutAgentScope 写入一个 Agent 的归属与专业范围投影。
func (s *Store) PutAgentScope(_ context.Context, v contract.AgentScope) error {
	if v.AgentID == "" || v.UserID == "" || v.TenantID == "" || v.Domain == "" {
		return contract.ErrBadRequest.Clone().WithDetail("store", "agent_scope")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v.Specialties = append([]string(nil), v.Specialties...)
	s.scopes[scopeKey(v.TenantID, v.UserID, v.AgentID)] = v
	return nil
}

// GetAgentScope 按主体与 Agent 取投影。
func (s *Store) GetAgentScope(_ context.Context, tenantID, userID, agentID string) (contract.AgentScope, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.scopes[scopeKey(tenantID, userID, agentID)]
	v.Specialties = append([]string(nil), v.Specialties...)
	return v, ok, nil
}

// ListAgentScopes 列出当前主体的全部 Agent 投影。
func (s *Store) ListAgentScopes(_ context.Context, tenantID, userID string) ([]contract.AgentScope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := tenantID + "\x00" + userID + "\x00"
	out := make([]contract.AgentScope, 0)
	for k, v := range s.scopes {
		if strings.HasPrefix(k, prefix) {
			v.Specialties = append([]string(nil), v.Specialties...)
			out = append(out, v)
		}
	}
	return out, nil
}

// Len 返回三类记录条数（测试用）。
func (s *Store) Len() (locales, idempotency, jobs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.loc), len(s.idem), len(s.jobs)
}

// Reset 清空（测试用）。
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loc = map[string]string{}
	s.idem = map[string]contract.IdempotencyRecord{}
	s.jobs = map[string]contract.JobBinding{}
	s.media = map[string]contract.MediaBinding{}
	s.scopes = map[string]contract.AgentScope{}
}
