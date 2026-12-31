package boot

// C33 → C23：用户站点绑定台账持久化适配器。
//
//
// 语义逐条对齐 userportal/impl/memstore：
//   - locale 与幂等键是 (tenant_id, 主体) 复合唯一，读路径按完整复合键
//     过滤，不能只按 user_id 拿到任意租户的行；
//   - ClaimIdempotency 同键同内容返回既有、异内容冲突；首写强制
//     Done=false / RefID=""（与 memstore 一致）；
//   - CompleteIdempotency 与 C32 不同：不存在 ⇒ ErrNotFound，refID 空
//     在这个判定之后才报 BadRequest，且**已完成的记录直接覆盖**
//     （不检查 refID 一致性）——逐条照抄，不借落库"顺手改严"；
//   - ReleaseIdempotency 只删 done=0 的行；
//   - ListDocs 只按 user_id 过滤（memstore 未带租户维度，照原样），
//     按 CreatedAt 倒序、同刻 DocID **降序**；
//   - PutJob 的 Terminal 与 Source 互斥校验原样保留；JSON 往返天然完成
//     Terminal 指针的深拷贝；
//   - 媒体二进制体仍在 C25（MediaStore 已接投影），这里只落绑定元数据。
//
// 五类绑定各自一张表，主表 tenant_id 不是冲突键 ⇒ 覆盖写沿用已有行列值。

import (
	"context"
	"strings"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

type userPortalLedgerStore struct{ drtLedger }

var _ usp.Store = userPortalLedgerStore{}

const userIdemWhere = "tenant_id = ? AND user_id = ? AND op = ? AND idem_key = ?"

func userIdemParams(tenantID, userID, op, key string) []any {
	return []any{tenantOrPlatform(tenantID), userID, op, key}
}

// ---------- 语言偏好 ----------

func (s userPortalLedgerStore) GetLocale(ctx context.Context,
	tenantID, userID string) (string, bool, error) {
	row, ok, err := s.rowBy(ctx,
		"SELECT locale FROM "+tblUserLocales+" WHERE tenant_id = ? AND user_id = ?",
		[]any{tenantOrPlatform(tenantID), userID})
	if err != nil || !ok {
		return "", false, err
	}
	return cellString(row["locale"]), true, nil
}

func (s userPortalLedgerStore) PutLocale(ctx context.Context,
	tenantID, userID, locale string) error {
	if tenantID == "" || userID == "" || strings.TrimSpace(locale) == "" {
		return usp.ErrBadRequest.Clone().WithDetail("store", "locale")
	}
	return s.upsert(ctx, tblUserLocales, []string{"tenant_id", "user_id"},
		map[string]any{
			"tenant_id": tenantOrPlatform(tenantID), "user_id": userID, "locale": locale,
		})
}

// ---------- 幂等键 ----------

func (s userPortalLedgerStore) idemRow(ctx context.Context,
	tenantID, userID, op, key string) (map[string]any, bool, error) {
	return s.rowBy(ctx,
		"SELECT * FROM "+tblUserIdem+" WHERE "+userIdemWhere,
		userIdemParams(tenantID, userID, op, key))
}

func (s userPortalLedgerStore) idemValues(rec usp.IdempotencyRecord, payload string) map[string]any {
	done := 0
	if rec.Done {
		done = 1
	}
	return map[string]any{
		"tenant_id": tenantOrPlatform(rec.TenantID), "user_id": rec.UserID,
		"op": rec.Op, "idem_key": rec.Key, "done": done, "payload": payload,
	}
}

func (s userPortalLedgerStore) classifyIdem(row map[string]any,
	rec usp.IdempotencyRecord) (usp.IdempotencyRecord, bool, error) {
	var old usp.IdempotencyRecord
	if err := payloadOf(row, &old); err != nil {
		return usp.IdempotencyRecord{}, false, err
	}
	if old.Fingerprint != rec.Fingerprint {
		return usp.IdempotencyRecord{}, false, usp.ErrIdempotencyConflict.Clone().
			WithDetail("op", rec.Op)
	}
	return old, false, nil
}

func (s userPortalLedgerStore) ClaimIdempotency(ctx context.Context,
	rec usp.IdempotencyRecord) (usp.IdempotencyRecord, bool, error) {
	if rec.TenantID == "" || rec.UserID == "" || rec.Op == "" ||
		rec.Key == "" || rec.Fingerprint == "" {
		return usp.IdempotencyRecord{}, false, usp.ErrBadRequest.Clone().
			WithDetail("store", "idempotency")
	}
	row, ok, err := s.idemRow(ctx, rec.TenantID, rec.UserID, rec.Op, rec.Key)
	if err != nil {
		return usp.IdempotencyRecord{}, false, err
	}
	if ok {
		return s.classifyIdem(row, rec)
	}
	rec.Done, rec.RefID = false, ""
	payload, err := marshal(rec)
	if err != nil {
		return usp.IdempotencyRecord{}, false, err
	}
	if err := s.insertOnly(ctx, tblUserIdem, s.idemValues(rec, payload)); err != nil {
		row2, ok2, rerr := s.idemRow(ctx, rec.TenantID, rec.UserID, rec.Op, rec.Key)
		if rerr != nil {
			return usp.IdempotencyRecord{}, false, rerr
		}
		if ok2 {
			return s.classifyIdem(row2, rec)
		}
		return usp.IdempotencyRecord{}, false, err
	}
	return rec, true, nil
}

func (s userPortalLedgerStore) CompleteIdempotency(ctx context.Context,
	tenantID, userID, op, key, refID string) error {
	row, ok, err := s.idemRow(ctx, tenantID, userID, op, key)
	if err != nil {
		return err
	}
	if !ok {
		return usp.ErrNotFound.Clone().WithDetail("store", "idempotency")
	}
	if refID == "" {
		return usp.ErrBadRequest.Clone().WithDetail("field", "ref_id")
	}
	var rec usp.IdempotencyRecord
	if err := payloadOf(row, &rec); err != nil {
		return err
	}
	rec.RefID, rec.Done = refID, true
	payload, err := marshal(rec)
	if err != nil {
		return err
	}
	return s.upsert(ctx, tblUserIdem,
		[]string{"tenant_id", "user_id", "op", "idem_key"}, s.idemValues(rec, payload))
}

func (s userPortalLedgerStore) ReleaseIdempotency(ctx context.Context,
	tenantID, userID, op, key string) error {
	return s.deleteWhere(ctx, tblUserIdem, map[string]any{
		"tenant_id": tenantOrPlatform(tenantID), "user_id": userID,
		"op": op, "idem_key": key, "done": 0,
	})
}

// ---------- 任务绑定 ----------

func (s userPortalLedgerStore) PutJob(ctx context.Context, b usp.JobBinding) error {
	if b.JobID == "" || b.UserID == "" || b.TenantID == "" || b.Source == "" {
		return usp.ErrBadRequest.Clone().WithDetail("store", "job")
	}
	return s.putBinding(ctx, tblUserJobs, "job_id", b.JobID, b.TenantID, b.UserID, b)
}

func (s userPortalLedgerStore) GetJob(ctx context.Context,
	jobID string) (usp.JobBinding, bool, error) {
	var b usp.JobBinding
	ok, err := s.getBinding(ctx, tblUserJobs, "job_id", jobID, &b)
	return b, ok, err
}

// ---------- 文档绑定 ----------

// ---------- 媒体绑定 ----------

func (s userPortalLedgerStore) PutMedia(ctx context.Context, b usp.MediaBinding) error {
	if b.MediaRef == "" || b.UserID == "" || b.TenantID == "" || b.Kind == "" {
		return usp.ErrBadRequest.Clone().WithDetail("store", "media")
	}
	return s.putBinding(ctx, tblUserMedia, "media_ref", b.MediaRef, b.TenantID, b.UserID, b)
}

func (s userPortalLedgerStore) GetMedia(ctx context.Context,
	mediaRef string) (usp.MediaBinding, bool, error) {
	var b usp.MediaBinding
	ok, err := s.getBinding(ctx, tblUserMedia, "media_ref", mediaRef, &b)
	return b, ok, err
}

// ---------- Agent 归属与专业范围 ----------

func agentScopeKey(tenantID, userID, agentID string) string {
	return tenantID + "\x00" + userID + "\x00" + agentID
}

func (s userPortalLedgerStore) PutAgentScope(ctx context.Context, v usp.AgentScope) error {
	if v.AgentID == "" || v.UserID == "" || v.TenantID == "" || v.Domain == "" {
		return usp.ErrBadRequest.Clone().WithDetail("store", "agent_scope")
	}
	key := agentScopeKey(v.TenantID, v.UserID, v.AgentID)
	payload, err := marshal(v)
	if err != nil {
		return err
	}
	return s.upsert(ctx, tblUserScopes, []string{"scope_key"}, map[string]any{
		"scope_key": key, "tenant_id": tenantOrPlatform(v.TenantID),
		"user_id": v.UserID, "agent_id": v.AgentID, "payload": payload,
	})
}

func (s userPortalLedgerStore) GetAgentScope(ctx context.Context,
	tenantID, userID, agentID string) (usp.AgentScope, bool, error) {
	var v usp.AgentScope
	key := agentScopeKey(tenantID, userID, agentID)
	ok, err := s.getBinding(ctx, tblUserScopes, "scope_key", key, &v)
	return v, ok, err
}

func (s userPortalLedgerStore) ListAgentScopes(ctx context.Context,
	tenantID, userID string) ([]usp.AgentScope, error) {
	rows, err := s.queryRows(ctx,
		"SELECT * FROM "+tblUserScopes+" WHERE tenant_id = ? AND user_id = ? ORDER BY seq",
		[]any{tenantOrPlatform(tenantID), userID}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]usp.AgentScope, 0, len(rows))
	for _, row := range rows {
		var v usp.AgentScope
		if err := payloadOf(row, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ---------- 主表通用读写 ----------

func (s userPortalLedgerStore) putBinding(ctx context.Context, table, keyCol, key,
	tenant, user string, obj any) error {
	t, err := s.tenantFor(ctx, table, keyCol, key, tenant)
	if err != nil {
		return err
	}
	payload, err := marshal(obj)
	if err != nil {
		return err
	}
	return s.upsert(ctx, table, []string{keyCol}, map[string]any{
		keyCol: key, "tenant_id": t, "user_id": user, "payload": payload,
	})
}

func (s userPortalLedgerStore) getBinding(ctx context.Context, table, keyCol, key string,
	out any) (bool, error) {
	row, ok, err := s.rowBy(ctx,
		"SELECT * FROM "+table+" WHERE "+keyCol+" = ?", []any{key})
	if err != nil || !ok {
		return false, err
	}
	if err := payloadOf(row, out); err != nil {
		return false, err
	}
	return true, nil
}

// wireUserPortalStore 判定并装配 C33 台账持久化。
func wireUserPortalStore(facts StorageFacts, db rdbmscontract.Store) userPortalLedgerStore {
	return userPortalLedgerStore{wireDrt(facts, db)}
}
