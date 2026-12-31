package boot

// C27 → C23：租户台账持久化适配器。
//
// 把 C27 的 Store 端口落到 rdbms 契约上。此前租户、成员与分发记录
// 只存进程内存：serve 重启后租户全部消失——C26 的授权判定（角色查无
// 此人）、旧C31 的候选名单（成员消失）、模板分发台账（撤回状态丢失）
// 全部回到「从未成立」。
//
// 表结构见 migrations/{sqlite,postgres}/0006_tenant_registry.up.sql。
// payload 是整条视图的规范 JSON（StoredTenant / MembershipView /
// DistributionView）：成员的 skills / zones / 排班与分发的撤销位都是
// 「这一条记录的一部分」，拆行只会让「这个人长什么样」查不回一个完整
// 的形——与 rulesets / tool_registry 的整份 payload 先例同族。
// 写入一律走 C23 的参数化 Op（值 map → 占位符按方言渲染），
// **语句零拼接**。
//
// 与 configstore / auditstore 同一套装配纪律：加载侧按迁移版本分诊
// （0006 之前空集是诚实状态）、写侧前置判定点名「先 upgrade」。
// tenant_distributions 的 tenant_id 列填操作侧平台租户常量
// PlatformTenant：分发是平台级治理动作，Scope 是租户集合，不能把
// 集合拆进单列（与 rulesets / tool_registry 的投放先例同值）。

import (
	"context"
	"encoding/json"
	"time"

	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	"github.com/aei/aei/internal/platform/metrics"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// tenantStore 是 C27 Store 端口在 C23 上的实现。
type tenantStore struct {
	db     rdbmscontract.Store
	badRow loadFailCounter // 坏行跳过进 aei_tenant_load_fail_total
}

const (
	tblTenantRegistry      = "tenant_registry"
	tblTenantMemberships   = "tenant_memberships"
	tblTenantDistributions = "tenant_distributions"
)

// tenantRegistryMigration 是租户台账三张表进入迁移序列的版本号。
//
// 0006 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const tenantRegistryMigration = "0001"

// 编译期断言：适配器实现 C27 的持久化端口形状。
var _ tenantcontract.Store = tenantStore{}

// LoadTenants 读出全部租户条目（含创建幂等键）。
//
// 单条坏行跳过——一条坏 payload 的代价是少一个租户，
// 不是整个 serve 拒起（与 Manager.Load 的恢复语义同口径：
// 半截台账拦在装配层，这里只对「读得出但解不开」的行容错）。
// 跳过不静默：每跳一次进 aei_tenant_load_fail_total（见
// loadfail.go 的口径对齐说明）。
func (s tenantStore) LoadTenants(ctx context.Context) ([]tenantcontract.StoredTenant, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < tenantRegistryMigration {
		// 台账表还不存在（init 前窗口）：空集是诚实状态。
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT tenant_id, idempotency_key, payload FROM " + tblTenantRegistry,
	})
	if err != nil {
		return nil, err
	}
	out := make([]tenantcontract.StoredTenant, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var st tenantcontract.StoredTenant
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &st); err != nil {
			s.badRow.note()
			continue
		}
		// 幂等键以列为准（payload 里 omitempty，空键不进 JSON）。
		if k := cellString(r["idempotency_key"]); k != "" {
			st.IdempotencyKey = k
		}
		if st.ID == "" {
			s.badRow.note()
			continue
		}
		out = append(out, st)
	}
	return out, nil
}

// LoadMemberships 读出全部成员关系（含技能 / 区域 / 排班）。
// 坏行跳过与计数同 LoadTenants 口径（aei_tenant_load_fail_total）。
func (s tenantStore) LoadMemberships(ctx context.Context) ([]tenantcontract.MembershipView, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < tenantRegistryMigration {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT payload FROM " + tblTenantMemberships,
	})
	if err != nil {
		return nil, err
	}
	out := make([]tenantcontract.MembershipView, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var mv tenantcontract.MembershipView
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &mv); err != nil {
			s.badRow.note()
			continue
		}
		if mv.TenantID == "" || mv.UserID == "" {
			s.badRow.note()
			continue
		}
		out = append(out, mv)
	}
	return out, nil
}

// LoadDistributions 读出全部分发记录（含撤销位）。
// 坏行跳过与计数同 LoadTenants 口径（aei_tenant_load_fail_total）。
func (s tenantStore) LoadDistributions(ctx context.Context) ([]tenantcontract.DistributionView, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < tenantRegistryMigration {
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT payload FROM " + tblTenantDistributions,
	})
	if err != nil {
		return nil, err
	}
	out := make([]tenantcontract.DistributionView, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var dv tenantcontract.DistributionView
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &dv); err != nil {
			s.badRow.note()
			continue
		}
		if dv.ID == "" {
			s.badRow.note()
			continue
		}
		out = append(out, dv)
	}
	return out, nil
}

// UpsertTenant 覆盖写一条租户条目（创建用；同键幂等）。
func (s tenantStore) UpsertTenant(ctx context.Context, t tenantcontract.StoredTenant) error {
	if err := storeNeedsMigration(ctx, s.db, tenantRegistryMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(t)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblTenantRegistry,
		ConflictKeys: []string{"tenant_id"},
		Values: map[string]any{
			"tenant_id":       t.ID,
			"idempotency_key": t.IdempotencyKey,
			"payload":         string(payload),
			"created_at":      t.CreatedAt.UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// RemoveTenant 删除租户连同其成员清单（hard 删除的落点；幂等——
// 清理钩子已清完外部资源而库删除失败时，重发删除必须可重入）。
//
// 两张表同事务：registry 行与 memberships 行要么全删、要么全在——
// 留一半的后果是「租户没了、成员还在」，重启重建出无主名单。
func (s tenantStore) RemoveTenant(ctx context.Context, tenantID string) error {
	if err := storeNeedsMigration(ctx, s.db, tenantRegistryMigration); err != nil {
		return err
	}
	_, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{
		{
			Kind: rdbmscontract.OpDelete, Table: tblTenantMemberships,
			Where: map[string]any{"tenant_id": tenantID},
		},
		{
			Kind: rdbmscontract.OpDelete, Table: tblTenantRegistry,
			Where: map[string]any{"tenant_id": tenantID},
		},
	}})
	return err
}

// UpsertMembership 覆盖写一条成员关系（加入 / 授角色 / 改技能 / 排班共用）。
func (s tenantStore) UpsertMembership(ctx context.Context, m tenantcontract.MembershipView) error {
	if err := storeNeedsMigration(ctx, s.db, tenantRegistryMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblTenantMemberships,
		ConflictKeys: []string{"tenant_id", "user_id"},
		Values: map[string]any{
			"tenant_id":  m.TenantID,
			"user_id":    m.UserID,
			"payload":    string(payload),
			"created_at": m.CreatedAt.UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// UpsertDistribution 覆盖写一条分发记录（分发与撤销共用）。
//
// tenant_id 填操作侧平台租户常量 PlatformTenant（见文件头注释）。
func (s tenantStore) UpsertDistribution(ctx context.Context, d tenantcontract.DistributionView) error {
	if err := storeNeedsMigration(ctx, s.db, tenantRegistryMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblTenantDistributions,
		ConflictKeys: []string{"distribution_id"},
		Values: map[string]any{
			"distribution_id": d.ID,
			"tenant_id":       PlatformTenant,
			"payload":         string(payload),
			"created_at":      d.CreatedAt.UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// wireTenantStore 判定并装配 C27 的租户台账持久化。
//
// 与 wireConfigVersionStore 同一条纪律：库随进程消亡的演练态不注入——
// 注入了只会把「重启即丢」包装成每次写入失败。
func wireTenantStore(facts StorageFacts, db rdbmscontract.Store, reg metrics.Registry) tenantStore {
	if storeSurvivesProcess(facts) {
		return tenantStore{db: db, badRow: newLoadFailCounter(reg, "tenant")}
	}
	return tenantStore{}
}
