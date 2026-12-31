// Package memstore 是 **C32 管理控制台**自有 Store 的内存实现（single 形态与测试用）。
//
// 只存两样事实：幂等记录与高危动作的确认令牌（散列）。
// 生产形态的持久化实现替换同一接口，不改服务代码。
package memstore

import (
	"context"
	"strings"
	"sync"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
)

// Store 线程安全的内存实现。
type Store struct {
	mu       sync.Mutex
	idem     map[string]contract.IdempotencyRecord
	confirms map[string]contract.ConfirmToken
}

// New 创建空 Store。
func New() *Store {
	return &Store{
		idem:     map[string]contract.IdempotencyRecord{},
		confirms: map[string]contract.ConfirmToken{},
	}
}

var _ contract.Store = (*Store)(nil)

func idemKey(tenantID, subject, op, key string) string {
	return tenantID + "\x00" + subject + "\x00" + op + "\x00" + key
}

// ClaimIdempotency 原子占用：不存在写入 pending；同键同内容返回既有记录；
// 同键异内容返回 ErrIdempotencyConflict。
func (s *Store) ClaimIdempotency(ctx context.Context, rec contract.IdempotencyRecord) (contract.IdempotencyRecord, bool, error) {
	if strings.TrimSpace(rec.TenantID) == "" || strings.TrimSpace(rec.Subject) == "" ||
		strings.TrimSpace(rec.Op) == "" || strings.TrimSpace(rec.Key) == "" ||
		strings.TrimSpace(rec.Fingerprint) == "" {
		return contract.IdempotencyRecord{}, false, contract.ErrBadRequest.Clone().
			WithDetail("why", "幂等记录字段不齐")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey(rec.TenantID, rec.Subject, rec.Op, rec.Key)
	if old, ok := s.idem[k]; ok {
		if old.Fingerprint != rec.Fingerprint {
			return contract.IdempotencyRecord{}, false, contract.ErrIdempotencyConflict.Clone().
				WithDetail("op", rec.Op)
		}
		return old, false, nil
	}
	s.idem[k] = rec
	return rec, true, nil
}

// CompleteIdempotency 把 pending 记录标记为完成并挂上对象引用。
// 已完成的记录绝不再改：完成是终态，第二次完成同一个键说明上游在重试，
// 幂等返回成功而不是报错——但引用必须一致，不一致说明对账出了问题。
func (s *Store) CompleteIdempotency(ctx context.Context, tenantID, subject, op, key, refID string) error {
	if strings.TrimSpace(refID) == "" {
		return contract.ErrBadRequest.Clone().WithDetail("why", "完成记录必须带对象引用")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey(tenantID, subject, op, key)
	rec, ok := s.idem[k]
	if !ok {
		return contract.ErrTargetNotFound.Clone().WithDetail("op", op)
	}
	if rec.Done {
		if rec.RefID != refID {
			return contract.ErrIdempotencyConflict.Clone().WithDetail("op", op)
		}
		return nil
	}
	rec.Done = true
	rec.RefID = refID
	s.idem[k] = rec
	return nil
}

// ReleaseIdempotency 释放 pending 记录（下游失败后允许重试）。
// 已完成记录绝不释放：失败重试与事后对账分得开。
func (s *Store) ReleaseIdempotency(ctx context.Context, tenantID, subject, op, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idemKey(tenantID, subject, op, key)
	if rec, ok := s.idem[k]; ok && !rec.Done {
		delete(s.idem, k)
	}
	return nil
}

// PutConfirmToken 落一枚确认令牌散列。同散列重复写入按冲突拒绝——
// 令牌本体是随机数，撞散列只可能是重放或实现缺陷。
//
// 绑定校验收 Action 或 Op 之一：经典动作令牌绑 AdminAction、Op 为空；
// 模型接入令牌反过来。两个命名空间各认各的字段，
// 不得要求「两个都齐」——那会拒绝一半的合法令牌。
func (s *Store) PutConfirmToken(ctx context.Context, tok contract.ConfirmToken) error {
	bound := tok.Action.Valid() || strings.TrimSpace(tok.Op) != ""
	if strings.TrimSpace(tok.Hash) == "" || !bound ||
		strings.TrimSpace(tok.Subject) == "" || strings.TrimSpace(tok.TenantID) == "" ||
		tok.ExpiresAt.IsZero() {
		return contract.ErrBadRequest.Clone().WithDetail("why", "确认令牌字段不齐")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.confirms[tok.Hash]; ok {
		return contract.ErrIdempotencyConflict.Clone().WithDetail("why", "确认令牌散列已存在")
	}
	s.confirms[tok.Hash] = tok
	return nil
}

// ConsumeConfirmToken 原子地「未使用则标记已用并返回记录」。
// 拆成「先查再标」两步会让并发重放同一枚令牌两次通过确认。
func (s *Store) ConsumeConfirmToken(ctx context.Context, hash string) (contract.ConfirmToken, bool, error) {
	if strings.TrimSpace(hash) == "" {
		return contract.ConfirmToken{}, false, contract.ErrBadRequest.Clone().WithDetail("why", "确认令牌散列为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.confirms[hash]
	if !ok || tok.Used {
		return contract.ConfirmToken{}, false, nil
	}
	tok.Used = true
	s.confirms[hash] = tok
	return tok, true, nil
}
