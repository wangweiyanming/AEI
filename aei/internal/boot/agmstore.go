package boot

// C31 → C23：Agent 管理台账持久化适配器。
//
// 此前 Profile（Agent 名称/描述名片）与 Progress（克隆/退役任务进度）
// 只存进程内（agmmem）——serve 重启后名称判重基线消失、任务进度清零，
// 是「重启后 Agent 不存在」的另一半。C31 的实现对 Store 端口逐次读写，
// 本适配器即存储本体（0016），不需要启动 Load 重建。
//
// FindByName 走 user_id + name_key 列（契约明说「必须用 NameKey 判重」）；
// 写入一律参数化 Op，语句零拼接；库随进程消亡的演练态不注入。

import (
	"context"
	"encoding/json"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// agmLedgerStore 是 C31 Store 端口在 C23 上的实现。
type agmLedgerStore struct {
	db rdbmscontract.Store
}

// agmLedgerMigration 是 C31 台账表进入迁移序列的版本号（0016 建的表）。
const agmLedgerMigration = "0001"

const (
	tblAgmProfiles = "agentmgr_profiles"
	tblAgmJobs     = "agentmgr_jobs"
)

// 编译期断言：适配器实现 C31 的持久化端口形状。
var _ agm.Store = agmLedgerStore{}

// GetProfile 按实例取回名片。
func (s agmLedgerStore) GetProfile(ctx context.Context, agentID string) (agm.Profile, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblAgmProfiles+" WHERE agent_id = ?",
		[]any{agentID}, 1)
	if err != nil || len(rows) == 0 {
		return agm.Profile{}, false, err
	}
	var p agm.Profile
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &p); err != nil {
		return agm.Profile{}, false, nil
	}
	return p, true, nil
}

// PutProfile 写入名片（同 agent_id 覆盖）。
func (s agmLedgerStore) PutProfile(ctx context.Context, p agm.Profile) error {
	if err := storeNeedsMigration(ctx, s.db, agmLedgerMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	now := timeNow().UTC().Format(tsAuditFormat)
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblAgmProfiles,
		ConflictKeys: []string{"agent_id"},
		Values: map[string]any{
			"agent_id":   p.AgentID,
			"user_id":    p.UserID,
			"name_key":   p.NameKey,
			"tenant_id":  p.TenantID,
			"updated_at": p.UpdatedAt.UTC().Format(tsAuditFormat),
			"payload":    string(payload),
			"created_at": now,
		},
	}}})
	return err
}

// DeleteProfile 删除名片（退役清理路径）。
func (s agmLedgerStore) DeleteProfile(ctx context.Context, agentID string) error {
	if err := storeNeedsMigration(ctx, s.db, agmLedgerMigration); err != nil {
		return err
	}
	_, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpDelete, Table: tblAgmProfiles,
		Where: map[string]any{"agent_id": agentID},
	}}})
	return err
}

// FindByName 判重查询（user_id + name_key）。
func (s agmLedgerStore) FindByName(ctx context.Context, userID, nameKey string) (agm.Profile, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblAgmProfiles+" WHERE user_id = ? AND name_key = ?",
		[]any{userID, nameKey}, 1)
	if err != nil || len(rows) == 0 {
		return agm.Profile{}, false, err
	}
	var p agm.Profile
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &p); err != nil {
		return agm.Profile{}, false, nil
	}
	return p, true, nil
}

// PutJob 写入任务进度（同 job_id 覆盖）。
func (s agmLedgerStore) PutJob(ctx context.Context, p agm.Progress) error {
	if err := storeNeedsMigration(ctx, s.db, agmLedgerMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	now := timeNow().UTC().Format(tsAuditFormat)
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblAgmJobs,
		ConflictKeys: []string{"job_id"},
		Values: map[string]any{
			"job_id":     p.JobID,
			"agent_id":   p.AgentID,
			"tenant_id":  tenantOrPlatform(p.TenantID),
			"updated_at": p.UpdatedAt.UTC().Format(tsAuditFormat),
			"payload":    string(payload),
			"created_at": now,
		},
	}}})
	return err
}

// GetJob 按任务标识取回进度。
func (s agmLedgerStore) GetJob(ctx context.Context, jobID string) (agm.Progress, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblAgmJobs+" WHERE job_id = ?",
		[]any{jobID}, 1)
	if err != nil || len(rows) == 0 {
		return agm.Progress{}, false, err
	}
	var p agm.Progress
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &p); err != nil {
		return agm.Progress{}, false, nil
	}
	return p, true, nil
}

// queryRows 读路径按迁移版本分诊（0016 之前空集是诚实状态）。
func (s agmLedgerStore) queryRows(ctx context.Context, stmt string, params []any, limit int) ([]map[string]any, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < agmLedgerMigration {
		return nil, nil
	}
	req := rdbmscontract.QueryRequest{Statement: stmt, Params: params}
	if limit > 0 {
		req.Limit = limit
	}
	rows, err := s.db.Query(ctx, req)
	if err != nil {
		return nil, err
	}
	return rows.Rows, nil
}

// wireAgmStore 判定并装配 C31 的管理台账持久化。
func wireAgmStore(facts StorageFacts, db rdbmscontract.Store) agmLedgerStore {
	if storeSurvivesProcess(facts) {
		return agmLedgerStore{db: db}
	}
	return agmLedgerStore{}
}
