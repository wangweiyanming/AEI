package boot

// C27 租户硬删的台账真删入口（Lite）。
//
// Lite 只保留仍存在的台账表：记忆、C14/C31 实例台账、C15 工作台台账、
// C08 原始经验库、OIDC 授权请求、C32/C33 站点台账。已删模块的表一律不再出现。

import (
	"context"

	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// purgeTenantLedgerRows 按租户删一组台账行，返回受影响行数。
func purgeTenantLedgerRows(ctx context.Context, db rdbmscontract.Store, version, table, tenantID string) (int64, error) {
	ver, migrated, err := readSchemaVersion(ctx, db)
	if err != nil {
		return 0, err
	}
	if !migrated || ver < version {
		return 0, nil
	}
	res, err := db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpDelete, Table: table,
		Where: map[string]any{"tenant_id": tenantID},
	}}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}

// purgeTenantMemoryEntries 删该租户全部记忆台账行（agents 类）。
func (s *System) purgeTenantMemoryEntries(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	return purgeTenantLedgerRows(ctx, s.RDBMS, memoryEntriesMigration, "memory_entries", tenantID)
}

// purgeTenantAgentLedgers 删该租户的 C14/C31 实例台账行。
func (s *System) purgeTenantAgentLedgers(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	var total int64
	for _, table := range []string{
		tblCreatorSessions, tblCreatorAgents,
		tblCreatorSnaps, tblCreatorSpecs,
	} {
		n, err := purgeTenantLedgerRows(ctx, s.RDBMS, creatorLedgerMigration, table, tenantID)
		if err != nil {
			return total, err
		}
		total += n
	}
	for _, table := range []string{tblAgmProfiles, tblAgmJobs} {
		n, err := purgeTenantLedgerRows(ctx, s.RDBMS, agmLedgerMigration, table, tenantID)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// purgeTenantWorkbenchLedgers 删该租户的 C15 工作台台账行（Lite 只剩任务表）。
func (s *System) purgeTenantWorkbenchLedgers(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	ver, migrated, err := readSchemaVersion(ctx, s.RDBMS)
	if err != nil {
		return 0, err
	}
	if !migrated || ver < workbenchLedgerMigration {
		return 0, nil
	}
	res, err := s.RDBMS.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{
		{Kind: rdbmscontract.OpDelete, Table: tblWorkbenchTasks, Where: map[string]any{"tenant_id": tenantID}},
	}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}

// purgeTenantRawexpLedgers 真删 C08 原始经验库与预写队列两表。
func (s *System) purgeTenantRawexpLedgers(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	ver, migrated, err := readSchemaVersion(ctx, s.RDBMS)
	if err != nil {
		return 0, err
	}
	if !migrated || ver < rawexpMigration {
		return 0, nil
	}
	res, err := s.RDBMS.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{
		{Kind: rdbmscontract.OpDelete, Table: tblRawexpWAL, Where: map[string]any{"tenant_id": tenantID}},
		{Kind: rdbmscontract.OpDelete, Table: tblRawexpRecords, Where: map[string]any{"tenant_id": tenantID}},
	}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}

// purgeTenantAuthCodeRequests 真删 OIDC 授权请求表。
func (s *System) purgeTenantAuthCodeRequests(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	ver, migrated, err := readSchemaVersion(ctx, s.RDBMS)
	if err != nil {
		return 0, err
	}
	if !migrated || ver < authCodeMigration {
		return 0, nil
	}
	res, err := s.RDBMS.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{
		{Kind: rdbmscontract.OpDelete, Table: tblOIDCAuthRequests, Where: map[string]any{"tenant_id": tenantID}},
	}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}

// purgeTenantDataLedgers 真删 C32/C33 站点台账（Lite 保留的六表）。
func (s *System) purgeTenantDataLedgers(ctx context.Context, tenantID string) (int64, error) {
	if s.RDBMS == nil {
		return 0, nil
	}
	ver, migrated, err := readSchemaVersion(ctx, s.RDBMS)
	if err != nil {
		return 0, err
	}
	if !migrated || ver < drtLedgerMigration {
		return 0, nil
	}
	ops := []rdbmscontract.Op{}
	for _, table := range []string{
		tblAdminIdem, tblAdminConfirms,
		tblUserLocales, tblUserIdem, tblUserJobs, tblUserMedia, tblUserScopes,
	} {
		ops = append(ops, rdbmscontract.Op{
			Kind: rdbmscontract.OpDelete, Table: table,
			Where: map[string]any{"tenant_id": tenantID},
		})
	}
	res, err := s.RDBMS.Tx(ctx, rdbmscontract.TxRequest{Ops: ops})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}
