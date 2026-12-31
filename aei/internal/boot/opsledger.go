package boot

// 旧C59/旧C65 台账持久化适配器的共享基础设施。
//
// 此前旧C59 的试跑报告、旧C65 的投递/幂等/偏好三本台账，以及 boot 层
// 旧C31→旧C65 适配器的「通知键 → 投递标识」索引都只在进程内：serve 重启后
// 报告查不回、投递状态答不出、「这条通知到底送到了没有」在跨进程后恒
// false。两个 Store 端口本就存在于各自契约（runner.New(store, ...)、
// notifier.New(store, w, ...)），本次零契约面变更，只把装配位从
// memstore 换成 C23/rdbms 适配器；surface_golden 不重签。
//
// 与四通道的一处关键差别：旧C59 的 RunReport、旧C65 的 Delivery / Preference
// / SendRequest **自带 TenantID**，因此 tenant_id 归属优先取 record 自带
// （不再需要父表回查）。但两张主表（dryrun_reports / notifysvc_deliveries）
// 的 tenant_id 不是冲突键，OpUpsert 的 DO UPDATE SET 会覆盖它——覆盖写
// 仍必须 ① 先沿用已有行列值，否则不带租户的更新路径会把业务租户冲回
// 平台租户，C27 按列删便成漏删。三张映射表的 tenant_id
// 本身是复合冲突键之一，DO UPDATE SET 不会冲列。
//
// 语义对齐口径：payload 存整份契约对象 JSON，读回直接反序列化；稳定排序、
// Due 判定、四维过滤、limit 截断全部在 Go 侧逐条重放 memstore，SQL 只
// 负责存取——不把语义拆进方言各异的 SQL 里。
//
// tenant_id 归属四级优先（写口统一走 opsLedger.tenantFor）：
//   ① 覆盖写沿用已有行的 tenant_id；
//   ② record 自带的 TenantID（本组的主要来源）；
//   ③ boot 主派发入口经 context 注入的 req.TenantID；
//   ④ 平台租户（无租户维度的部署级/系统级事件，如实披露）。

import (
	"context"
	"fmt"

	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// opsLedgerMigration 是 旧C59/旧C65 台账表进入迁移序列的版本号（0023 建的表）。
const opsLedgerMigration = "0001"

// drtLedgerMigration 是交付与运行时台账表进入迁移序列的版本号
const drtLedgerMigration = "0001"

// finalLedgerMigration 是台账表进入迁移序列的版本号
const finalLedgerMigration = "0001"

// ---------- Lite 保留的台账表（C32 / C33 / C22） ----------
const (
	tblAdminIdem     = "adminconsole_idem"
	tblAdminConfirms = "adminconsole_confirms"
	tblUserLocales   = "userportal_locales"
	tblUserIdem      = "userportal_idem"
	tblUserJobs      = "userportal_jobs"
	tblUserMedia     = "userportal_media"
	tblUserScopes    = "userportal_agent_scopes"
)

const tblIsolationInstances = "isolation_instances"

// ---------- context 租户注入（零契约面） ----------

// opsTenantKey 是 boot 主派发入口把 req.TenantID 传给适配器的私有键。
// 不导出、不放进任何契约包：Store 端口签名冻结不动，租户只能在装配层
// 随调用链透传，作为 record 自带之外的兜底来源。
type opsTenantKey struct{}

func withOpsTenant(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if tenantID == "" {
		return ctx
	}
	return context.WithValue(ctx, opsTenantKey{}, tenantID)
}

func opsTenantOf(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(opsTenantKey{}).(string)
	return v
}

// ---------- 共享存取层 ----------

// opsLedger 是各台账适配器共享的 C23 存取层，本身不实现任何 Store
// 接口。migration 是该组表进入迁移序列的版本号：读路径按它分诊（此前
// 空集是诚实状态），写路径按它拦住未迁移库。参数化，让 0023
// 与 0024 两组表共用同一套 tenantFor / rows / write，不复制一份语义。
type opsLedger struct {
	db        rdbmscontract.Store
	migration string
}

func (l opsLedger) version() string {
	if l.migration != "" {
		return l.migration
	}
	return opsLedgerMigration
}

// opsRow 是一行台账：seq 首写序 + 租户列 + 整份 payload。
type opsRow struct {
	seq     int64
	tenant  string
	payload []byte
}

// queryRows 读路径按迁移版本分诊（0023 之前空集是诚实状态）。
func (l opsLedger) queryRows(ctx context.Context, stmt string, params []any, limit int) ([]map[string]any, error) {
	ver, migrated, err := readSchemaVersion(ctx, l.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < l.version() {
		return nil, nil
	}
	req := rdbmscontract.QueryRequest{Statement: stmt, Params: params}
	if limit > 0 {
		req.Limit = limit
	}
	rows, err := l.db.Query(ctx, req)
	if err != nil {
		return nil, err
	}
	return rows.Rows, nil
}

// rows 读出一组台账行（按 stmt 给出的顺序）。
func (l opsLedger) rows(ctx context.Context, stmt string, params []any, limit int) ([]opsRow, error) {
	raw, err := l.queryRows(ctx, stmt, params, limit)
	if err != nil {
		return nil, err
	}
	out := make([]opsRow, 0, len(raw))
	for _, r := range raw {
		out = append(out, opsRow{
			seq:     channelSeq(r["seq"]),
			tenant:  cellString(r["tenant_id"]),
			payload: []byte(cellString(r["payload"])),
		})
	}
	return out, nil
}

// getRow 按业务键读一行。
func (l opsLedger) getRow(ctx context.Context, table, keyCol, key string) (opsRow, bool, error) {
	rs, err := l.rows(ctx,
		"SELECT seq, tenant_id, payload FROM "+table+" WHERE "+keyCol+" = ?",
		[]any{key}, 1)
	if err != nil || len(rs) == 0 {
		return opsRow{}, false, err
	}
	return rs[0], true, nil
}

// tenantFor 决定这一行落哪个 tenant_id（四级优先，见文件头）。
// recordTenant 是调用方从 record 自带字段取到的租户，空串表示没带。
func (l opsLedger) tenantFor(ctx context.Context, table, keyCol, key, recordTenant string) (string, error) {
	// ① 覆盖写沿用已有行列值（最重要：拦住 DO UPDATE SET 冲列）。
	if r, ok, err := l.getRow(ctx, table, keyCol, key); err != nil {
		return "", err
	} else if ok && r.tenant != "" {
		return r.tenant, nil
	}
	// ② record 自带（旧C59 RunReport / 旧C65 Delivery 的主要来源）。
	if recordTenant != "" {
		return tenantOrPlatform(recordTenant), nil
	}
	// ③ 主派发入口注入的租户。两条装配层私有键都认：旧C59/旧C65 主入口用
	//    opsTenant，旧C31 的 DispatchTicket 用 channelTenant——旧C31→旧C65 的
	//    Message 契约不带租户，SendRequest 也不带（见 notifyadapterids 注释），
	//    这一级就是那条链路的投递台账能按业务租户落列的唯一来源。
	if t := opsTenantOf(ctx); t != "" {
		return tenantOrPlatform(t), nil
	}
	// ④ 平台租户（无租户维度的系统级事件，如实披露）。
	return PlatformTenant, nil
}

// write 写路径的前置判定 + 一个事务（多个 Op 同生共死）。
func (l opsLedger) write(ctx context.Context, ops ...rdbmscontract.Op) error {
	_, err := l.writeResult(ctx, ops...)
	return err
}

// writeResult 与 write 走**同一条闸门**，只是把事务结果带回来。
//
// 条件写要靠 `TxResult.Affected` 判「我这一写生效了没有」：upsert 的
// `Where` 落在 `DO UPDATE` 分支上，条件不满足时那一行不写、affected 少计一行、
// 事务照常提交（C23 契约）。所以判"没生效"只能看这个数，不能看 err。
func (l opsLedger) writeResult(ctx context.Context, ops ...rdbmscontract.Op) (rdbmscontract.TxResult, error) {
	if err := storeNeedsMigration(ctx, l.db, l.version()); err != nil {
		return rdbmscontract.TxResult{}, err
	}
	return l.db.Tx(ctx, rdbmscontract.TxRequest{Ops: ops})
}

// countRows 计数（空集/未迁移窗口返回 0 是诚实状态）。
func (l opsLedger) countRows(ctx context.Context, table string) (int, error) {
	rows, err := l.queryRows(ctx, "SELECT COUNT(*) AS n FROM "+table, nil, 1)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	n, ok := cellNumber(rows[0]["n"])
	if !ok {
		return 0, fmt.Errorf("台账计数返回了无法识别的形状：%T", rows[0]["n"])
	}
	return n, nil
}

// wireDrtLedger 判定并装配 C32/C33 台账持久化（分诊版本 0024）。
func wireDrtLedger(facts StorageFacts, db rdbmscontract.Store) opsLedger {
	if storeSurvivesProcess(facts) {
		return opsLedger{db: db, migration: drtLedgerMigration}
	}
	return opsLedger{}
}

// wireFinalLedger 判定并装配 C22 隔离台账持久化（分诊版本 0025）。
func wireFinalLedger(facts StorageFacts, db rdbmscontract.Store) opsLedger {
	if storeSurvivesProcess(facts) {
		return opsLedger{db: db, migration: finalLedgerMigration}
	}
	return opsLedger{}
}

// channelSeq 把 COUNT/seq 列的方言形状归一成 int64。
func channelSeq(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case []byte:
		var i int64
		if _, err := fmt.Sscanf(string(n), "%d", &i); err == nil {
			return i
		}
	}
	return 0
}
