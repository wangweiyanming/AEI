package boot

// C22 → C23：实例登记持久化适配器。
//
// 此前 C22 的 instances / purgePending 只是创建台账（0015）的进程内投影，
// 重启靠 rehydrateIsolation 从台账重放——台账是权威、C22 自己不落库，
// 这是 「再给 C22 一份库只会多一处会分叉的真相」的取舍。
// 本版把这份投影本身持久化：台账仍是实例事实的唯一权威，0025 表只是
// 隔离登记的持久化底座；LoadPersisted 读回来后重放变成幂等（见
// creator.go rehydrateIsolation），两份真相不会分叉。
//
// 一个实例一行，RegisterInstance / MarkDeleted / Purge 三条路径共用
// 一次覆盖写（PutInstance）。待清理清单随行落盘——Purge 中断后重启，
// 「没清干净」的凭据不能丢。

import (
	"context"
	"encoding/json"
	"fmt"

	isolationlocal "github.com/aei/aei/internal/governance/isolation/impl/local"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// isolationLedgerStore 是 C22 InstanceStore 端口在 C23 上的实现。
type isolationLedgerStore struct{ opsLedger }

var _ isolationlocal.InstanceStore = isolationLedgerStore{}

// LoadInstances 按首写序读出全部实例登记。
func (s isolationLedgerStore) LoadInstances() ([]isolationlocal.StoredInstance, error) {
	rows, err := s.rows(context.Background(),
		"SELECT seq, tenant_id, payload FROM "+tblIsolationInstances+" ORDER BY seq", nil, 0)
	if err != nil {
		return nil, err
	}
	out := make([]isolationlocal.StoredInstance, 0, len(rows))
	for _, r := range rows {
		var v isolationlocal.StoredInstance
		if err := json.Unmarshal(r.payload, &v); err != nil {
			return nil, fmt.Errorf("C22 实例登记反序列化失败：%w", err)
		}
		if v.InstanceID == "" {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// PutInstance 覆盖写一条实例登记（instance_id 唯一，沿用首写 seq）。
func (s isolationLedgerStore) PutInstance(v isolationlocal.StoredInstance) error {
	ctx := context.Background()
	tenant, err := s.tenantFor(ctx, tblIsolationInstances, "instance_id", v.InstanceID, v.TenantID)
	if err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpUpsert, Table: tblIsolationInstances,
		ConflictKeys: []string{"instance_id"},
		Values: map[string]any{
			"instance_id": v.InstanceID,
			"tenant_id":   tenant,
			"payload":     string(b),
		},
	})
}

// wireIsolationStore 判定并装配 C22 实例登记持久化。
func wireIsolationStore(facts StorageFacts, db rdbmscontract.Store) isolationLedgerStore {
	return isolationLedgerStore{wireFinalLedger(facts, db)}
}
