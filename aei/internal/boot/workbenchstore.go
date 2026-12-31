package boot

// C15 → C23：工作台台账持久化适配器。
//
// 此前任务台账只存进程内（wbpmem）——serve 重启后任务整路消失，
// 「回看问了什么、查一次任务的状态」在重启后答不出来。C15 的
// portal.Service 对 Store 端口逐次读写（无内部缓存），本适配器即存储
// 本体（0001 基线表），不需要启动 Load。
//
// Lite 口径：只保留任务台账（workbench_tasks）；材料登记（workbench_materials）
// 与幂等键索引（workbench_idem）已随材料上传与幂等裁剪一并移除。

import (
	"context"
	"encoding/json"

	wbp "github.com/aei/aei/internal/interaction/workbench/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// workbenchLedgerStore 是 C15 Store 端口在 C23 上的实现。
type workbenchLedgerStore struct {
	db rdbmscontract.Store
}

// workbenchLedgerMigration 是 C15 台账表进入迁移序列的版本号（0001 基线）。
const workbenchLedgerMigration = "0001"

const (
	tblWorkbenchTasks = "workbench_tasks"
)

// 编译期断言：适配器实现 C15 的持久化端口形状。
var _ wbp.Store = workbenchLedgerStore{}

// PutTask 写入（或覆盖）一条任务记录（同 task_id 覆盖，首写序不挪）。
func (s workbenchLedgerStore) PutTask(ctx context.Context, rec wbp.TaskRecord) error {
	if err := storeNeedsMigration(ctx, s.db, workbenchLedgerMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblWorkbenchTasks,
		ConflictKeys: []string{"task_id"},
		Values: map[string]any{
			"task_id":    rec.Task.TaskID,
			"agent_id":   rec.Task.AgentID,
			"tenant_id":  tenantOrPlatform(rec.TenantID),
			"subject":    rec.Subject,
			"state":      string(rec.Task.State),
			"created_at": rec.CreatedAt.UTC().Format(tsAuditFormat),
			"payload":    string(payload),
		},
	}}})
	return err
}

// GetTask 按任务标识读一条记录。
func (s workbenchLedgerStore) GetTask(ctx context.Context, taskID string) (wbp.TaskRecord, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblWorkbenchTasks+" WHERE task_id = ?",
		[]any{taskID}, 1)
	if err != nil || len(rows) == 0 {
		return wbp.TaskRecord{}, false, err
	}
	var rec wbp.TaskRecord
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &rec); err != nil {
		return wbp.TaskRecord{}, false, nil
	}
	return rec, true, nil
}

// queryRows 读路径按迁移版本分诊（未迁移时空集是诚实状态）。
func (s workbenchLedgerStore) queryRows(ctx context.Context, stmt string, params []any, limit int) ([]map[string]any, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < workbenchLedgerMigration {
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

// wireWorkbenchStore 判定并装配 C15 的工作台台账持久化。
func wireWorkbenchStore(facts StorageFacts, db rdbmscontract.Store) workbenchLedgerStore {
	if storeSurvivesProcess(facts) {
		return workbenchLedgerStore{db: db}
	}
	return workbenchLedgerStore{}
}
