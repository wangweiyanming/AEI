package boot

// C32 → C23：管理控制台幂等与确认令牌台账持久化适配器。
//
//
// 语义逐条对齐 adminconsole/impl/memstore：
//   - ClaimIdempotency 原子占用：不存在写 pending；同键同内容返回既有；
//     同键异内容 ErrIdempotencyConflict；
//   - CompleteIdempotency 完成是终态：已完成且 refID 不同 ⇒ 冲突，
//     相同 ⇒ 幂等成功；不存在 ⇒ ErrTargetNotFound；
//   - ReleaseIdempotency 只释放未完成行（条件删除 done=0）；
//   - PutConfirmToken 同散列重复写入按冲突拒绝；
//   - ConsumeConfirmToken 单步条件更新（used=0 → 1），Affected=0 即
//     并发重放，返回 false——绝不拆成「先查再标」两步。
//
// 复合唯一键是 (tenant_id, subject, op, idem_key)：memstore 把四段用
// "\x00" 拼成一个键串，PostgreSQL 的 TEXT 不容 NUL，故拆成四列；
// tenant_id 同为冲突键，DO UPDATE SET 不会把它冲回平台租户。

import (
	"context"
	"strings"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

type adminConsoleLedgerStore struct{ drtLedger }

var _ adc.Store = adminConsoleLedgerStore{}

const adminIdemWhere = "tenant_id = ? AND subject = ? AND op = ? AND idem_key = ?"

func adminIdemParams(tenantID, subject, op, key string) []any {
	return []any{tenantOrPlatform(tenantID), subject, op, key}
}

func (s adminConsoleLedgerStore) idemRow(ctx context.Context,
	tenantID, subject, op, key string) (map[string]any, bool, error) {
	return s.rowBy(ctx,
		"SELECT * FROM "+tblAdminIdem+" WHERE "+adminIdemWhere,
		adminIdemParams(tenantID, subject, op, key))
}

func (s adminConsoleLedgerStore) idemValues(rec adc.IdempotencyRecord, payload string) map[string]any {
	done := 0
	if rec.Done {
		done = 1
	}
	return map[string]any{
		"tenant_id": tenantOrPlatform(rec.TenantID),
		"subject":   rec.Subject,
		"op":        rec.Op,
		"idem_key":  rec.Key,
		"done":      done,
		"payload":   payload,
	}
}

// ClaimIdempotency 原子占用一个幂等键。
func (s adminConsoleLedgerStore) ClaimIdempotency(ctx context.Context,
	rec adc.IdempotencyRecord) (adc.IdempotencyRecord, bool, error) {
	if strings.TrimSpace(rec.TenantID) == "" || strings.TrimSpace(rec.Subject) == "" ||
		strings.TrimSpace(rec.Op) == "" || strings.TrimSpace(rec.Key) == "" ||
		strings.TrimSpace(rec.Fingerprint) == "" {
		return adc.IdempotencyRecord{}, false, adc.ErrBadRequest.Clone().
			WithDetail("why", "幂等记录字段不齐")
	}
	// 先读再首写；首写撞唯一约束时重读分诊（见 readOrClaim）。
	return s.readOrClaim(ctx, rec)
}

// readOrClaim 先读；没有则首写；首写失败后重读并按内容分诊。
func (s adminConsoleLedgerStore) readOrClaim(ctx context.Context,
	rec adc.IdempotencyRecord) (adc.IdempotencyRecord, bool, error) {
	row, ok, err := s.idemRow(ctx, rec.TenantID, rec.Subject, rec.Op, rec.Key)
	if err != nil {
		return adc.IdempotencyRecord{}, false, err
	}
	if ok {
		return s.classifyExisting(row, rec)
	}
	payload, err := marshal(rec)
	if err != nil {
		return adc.IdempotencyRecord{}, false, err
	}
	if err := s.insertOnly(ctx, tblAdminIdem, s.idemValues(rec, payload)); err != nil {
		row2, ok2, rerr := s.idemRow(ctx, rec.TenantID, rec.Subject, rec.Op, rec.Key)
		if rerr != nil {
			return adc.IdempotencyRecord{}, false, rerr
		}
		if ok2 {
			return s.classifyExisting(row2, rec)
		}
		return adc.IdempotencyRecord{}, false, err
	}
	return rec, true, nil
}

func (s adminConsoleLedgerStore) classifyExisting(row map[string]any,
	rec adc.IdempotencyRecord) (adc.IdempotencyRecord, bool, error) {
	var old adc.IdempotencyRecord
	if err := payloadOf(row, &old); err != nil {
		return adc.IdempotencyRecord{}, false, err
	}
	if old.Fingerprint != rec.Fingerprint {
		return adc.IdempotencyRecord{}, false, adc.ErrIdempotencyConflict.Clone().
			WithDetail("op", rec.Op)
	}
	return old, false, nil
}

// CompleteIdempotency 把 pending 记录标记为完成并挂上对象引用。
func (s adminConsoleLedgerStore) CompleteIdempotency(ctx context.Context,
	tenantID, subject, op, key, refID string) error {
	if strings.TrimSpace(refID) == "" {
		return adc.ErrBadRequest.Clone().WithDetail("why", "完成记录必须带对象引用")
	}
	row, ok, err := s.idemRow(ctx, tenantID, subject, op, key)
	if err != nil {
		return err
	}
	if !ok {
		return adc.ErrTargetNotFound.Clone().WithDetail("op", op)
	}
	var rec adc.IdempotencyRecord
	if err := payloadOf(row, &rec); err != nil {
		return err
	}
	if rec.Done {
		if rec.RefID != refID {
			return adc.ErrIdempotencyConflict.Clone().WithDetail("op", op)
		}
		return nil
	}
	rec.Done, rec.RefID = true, refID
	payload, err := marshal(rec)
	if err != nil {
		return err
	}
	return s.upsert(ctx, tblAdminIdem,
		[]string{"tenant_id", "subject", "op", "idem_key"}, s.idemValues(rec, payload))
}

// ReleaseIdempotency 释放 pending 记录（已完成是终态，绝不释放）。
func (s adminConsoleLedgerStore) ReleaseIdempotency(ctx context.Context,
	tenantID, subject, op, key string) error {
	return s.deleteWhere(ctx, tblAdminIdem, map[string]any{
		"tenant_id": tenantOrPlatform(tenantID), "subject": subject,
		"op": op, "idem_key": key, "done": 0,
	})
}

// PutConfirmToken 落一枚确认令牌散列（同散列重复写入按冲突拒绝）。
func (s adminConsoleLedgerStore) PutConfirmToken(ctx context.Context, tok adc.ConfirmToken) error {
	bound := tok.Action.Valid() || strings.TrimSpace(tok.Op) != ""
	if strings.TrimSpace(tok.Hash) == "" || !bound ||
		strings.TrimSpace(tok.Subject) == "" || strings.TrimSpace(tok.TenantID) == "" ||
		tok.ExpiresAt.IsZero() {
		return adc.ErrBadRequest.Clone().WithDetail("why", "确认令牌字段不齐")
	}
	_, ok, err := s.rowBy(ctx,
		"SELECT * FROM "+tblAdminConfirms+" WHERE hash = ?", []any{tok.Hash})
	if err != nil {
		return err
	}
	if ok {
		return adc.ErrIdempotencyConflict.Clone().WithDetail("why", "确认令牌散列已存在")
	}
	payload, err := marshal(tok)
	if err != nil {
		return err
	}
	values := map[string]any{
		"hash": tok.Hash, "tenant_id": tenantOrPlatform(tok.TenantID),
		"used": 0, "payload": payload,
	}
	if err := s.insertOnly(ctx, tblAdminConfirms, values); err != nil {
		_, ok2, rerr := s.rowBy(ctx,
			"SELECT * FROM "+tblAdminConfirms+" WHERE hash = ?", []any{tok.Hash})
		if rerr != nil {
			return rerr
		}
		if ok2 {
			return adc.ErrIdempotencyConflict.Clone().WithDetail("why", "确认令牌散列已存在")
		}
		return err
	}
	return nil
}

// ConsumeConfirmToken 单步条件更新：未用则标记已用并返回记录。
func (s adminConsoleLedgerStore) ConsumeConfirmToken(ctx context.Context,
	hash string) (adc.ConfirmToken, bool, error) {
	if strings.TrimSpace(hash) == "" {
		return adc.ConfirmToken{}, false, adc.ErrBadRequest.Clone().
			WithDetail("why", "确认令牌散列为空")
	}
	row, ok, err := s.rowBy(ctx,
		"SELECT * FROM "+tblAdminConfirms+" WHERE hash = ?", []any{hash})
	if err != nil || !ok {
		return adc.ConfirmToken{}, false, err
	}
	if boolCol(row, "used") {
		return adc.ConfirmToken{}, false, nil
	}
	var tok adc.ConfirmToken
	if err := payloadOf(row, &tok); err != nil {
		return adc.ConfirmToken{}, false, err
	}
	if tok.Used {
		return adc.ConfirmToken{}, false, nil
	}
	// 确定性交错挂起点：两个调用方都读到 used=0 之后才放行条件更新。
	if drtConsumeHook != nil {
		drtConsumeHook()
	}
	tok.Used = true
	payload, err := marshal(tok)
	if err != nil {
		return adc.ConfirmToken{}, false, err
	}
	affected, err := s.updateAffected(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpUpdate, Table: tblAdminConfirms,
		Values: map[string]any{"used": 1, "payload": payload},
		Where:  map[string]any{"hash": hash, "used": 0},
	})
	if err != nil {
		return adc.ConfirmToken{}, false, err
	}
	if affected == 0 {
		return adc.ConfirmToken{}, false, nil
	}
	return tok, true, nil
}

// wireAdminConsoleStore 判定并装配 C32 台账持久化。
func wireAdminConsoleStore(facts StorageFacts, db rdbmscontract.Store) adminConsoleLedgerStore {
	return adminConsoleLedgerStore{wireDrt(facts, db)}
}
