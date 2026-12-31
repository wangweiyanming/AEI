package boot

// C18 → C23：记忆台账持久化适配器。
//
// 把 C18 的 Store 端口落到 rdbms 契约上。此前记忆条目只存进程内——
// serve 重启后对话历史、用户偏好、专家经验与案例全部消失，「各模块
// 共用的底层记忆能力」在跨进程口径下从未成立。
//
// 表结构见 migrations/{sqlite,postgres}/0011_memory_entries.up.sql。
// 0001 里没有 C18 的旧表，本表即首张。payload 是 Entry 整条 JSON
// （Scope 嵌在里面，Metadata 整份）；agent_id / user_id / kind /
// session_id / tenant_id 拆列只为运维可查，**隔离判定不靠列**——匹配
// 语义（Scope.Same）只活在实现内存一处，删除一律按 entry_id 主键
// 列表（与 C27 的 Where 匹配删除对照：那边 Scope 天然是台账键，这边
// 匹配语义复杂，复制到 SQL 只会漂移）。写入一律走 C23 的参数化 Op，
// 语句零拼接。
//
// 索引侧（旧C41 向量化 / 旧C42 检索）不在本适配器：单机形态索引为内存
// 实现，重启后 vector 检索对历史条目不成立（keyword 经台账重建成立），
// 挂账归旧C41/旧C42 的规模化形态。

import (
	"context"
	"encoding/json"
	"time"

	"github.com/aei/aei/internal/platform/metrics"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// memPersistStore 是 C18 Store 端口在 C23 上的实现。
type memPersistStore struct {
	db     rdbmscontract.Store
	badRow loadFailCounter // 坏行跳过进 aei_memory_load_fail_total
}

// memoryEntriesMigration 是记忆表进入迁移序列的版本号。
//
// 0011 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const memoryEntriesMigration = "0001"

// 编译期断言：适配器实现 C18 的持久化端口形状。
var _ mem.Store = memPersistStore{}

// UpsertEntry 覆盖写一条记忆（同 entry_id 冲突只更新业务列）。
func (s memPersistStore) UpsertEntry(ctx context.Context, e mem.Entry) error {
	if err := storeNeedsMigration(ctx, s.db, memoryEntriesMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tenant := e.Scope.TenantID
	if tenant == "" {
		// 列只作运维查询，隔离判定不靠它；空租户记 platform 便于
		// 「按租户盘点」有确定的分组（真正的隔离以 payload 内的
		// Scope + 实现内存判定为准）。
		tenant = PlatformTenant
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: "memory_entries",
		ConflictKeys: []string{"entry_id"},
		Values: map[string]any{
			"entry_id":   e.EntryID,
			"agent_id":   e.Scope.AgentID,
			"user_id":    e.Scope.UserID,
			"kind":       string(e.Scope.Kind),
			"session_id": e.Scope.SessionID,
			"tenant_id":  tenant,
			"payload":    string(payload),
			"created_at": e.CreatedAt.UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// DeleteEntries 按 entry_id 主键列表物理删除（一个事务批删，全成或全不
// 成——半删会让内存与台账的差集无从解释）。
func (s memPersistStore) DeleteEntries(ctx context.Context, entryIDs []string) (int, error) {
	if len(entryIDs) == 0 {
		return 0, nil
	}
	if err := storeNeedsMigration(ctx, s.db, memoryEntriesMigration); err != nil {
		return 0, err
	}
	ops := make([]rdbmscontract.Op, 0, len(entryIDs))
	for _, id := range entryIDs {
		ops = append(ops, rdbmscontract.Op{
			Kind: rdbmscontract.OpDelete, Table: "memory_entries",
			Where: map[string]any{"entry_id": id},
		})
	}
	res, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: ops})
	if err != nil {
		return 0, err
	}
	return int(res.Affected), nil
}

// LoadEntries 按写入序全量读出。坏行跳过——一条坏行的代价是少一条
// 记忆（检索如实查不到），不是整个 serve 拒起。行键与 payload 自述
// 不符的判坏：以行键为准，绝不把 agent_id 对不上的条目灌进内存。
// 跳过不静默：每跳一次进 aei_memory_load_fail_total（见 loadfail.go
// 的口径对齐说明）。
func (s memPersistStore) LoadEntries(ctx context.Context) ([]mem.Entry, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < memoryEntriesMigration {
		// 记忆表还不存在（init 前窗口）：空集是诚实状态。
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT entry_id, agent_id, user_id, payload FROM memory_entries ORDER BY seq",
	})
	if err != nil {
		return nil, err
	}
	out := make([]mem.Entry, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var e mem.Entry
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &e); err != nil {
			s.badRow.note()
			continue
		}
		if e.EntryID == "" || e.Scope.AgentID == "" || e.Scope.UserID == "" {
			s.badRow.note()
			continue
		}
		if e.EntryID != cellString(r["entry_id"]) ||
			e.Scope.AgentID != cellString(r["agent_id"]) ||
			e.Scope.UserID != cellString(r["user_id"]) {
			s.badRow.note()
			continue
		}
		if !mem.IsValidKind(e.Scope.Kind) {
			s.badRow.note()
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// wireMemoryStore 判定并装配 C18 的记忆台账持久化。
//
// 与 wireVaultStore 同一条纪律：库随进程消亡的演练态不注入——注入了
// 只会把「重启即丢」包装成每次写入失败。
func wireMemoryStore(facts StorageFacts, db rdbmscontract.Store, reg metrics.Registry) memPersistStore {
	if storeSurvivesProcess(facts) {
		return memPersistStore{db: db, badRow: newLoadFailCounter(reg, "memory")}
	}
	return memPersistStore{}
}
