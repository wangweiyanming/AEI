package boot

// C14 → C23：Agent 创建台账持久化适配器。
//
// 此前创建会话、Agent 实例、装配快照、业务规约与转换幂等记录只存
// 进程内（cremem）——serve 重启后 Agent 台账整路消失，实测证据
// WBP-404-003「重启后 Agent 不存在」。C14 的实现对 Store 端口逐次
// 读写（无内部缓存），本适配器即存储本体：跨进程成立靠表本身
// （0015），**不需要启动 Load 重建**——没有第二份真相可失步。
//
// 查询语义与 cremem 逐条对齐：ListSessions / ListAgents 按 UpdatedAt
// 倒序；GetByIdempotency 经 creator_idem 映射；BindKey「只绑一次」
// 用先查后插实现（同键已存在即 nil，不覆盖——「同键异内容」的冲突
// 判定要靠第一次那一条）。
//
// tenant_id 列的口径：**列按
// 业务租户落**——会话/实例/快照从 payload 自带的 TenantID 取，规约
// 由 Commit 调用方显式给，idem/transit 按被绑实例回查；租户缺位的行
// 回平台租户（列 NOT NULL）。列真了，C27 硬删才能按列删（见
// purgetenant.go），不再需要「按 payload 过滤」的挂账绕路。
//
// 写入一律走 C23 的参数化 Op，语句零拼接；适配器零状态（连接由整机
// 持有）。库随进程消亡的演练态不注入（wireCreatorStore），注入了只会
// 把「重启即丢」包装成每次读写失败。

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	cre "github.com/aei/aei/internal/interaction/creator/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// creErrBadRequest 与 cremem 同码同形（CRE-400-006）。
func creErrBadRequest(msg string) error {
	return aerrors.Wrap(cre.ErrBadRequest.Code, msg, nil)
}

// tenantOrPlatform 台账列的业务租户取值。空租户回平台租户：列 NOT NULL，而「这一行没有租户维度」
// 在单机形态里的诚实表达就是平台租户——编一个别的值才会让按列删失真。
func tenantOrPlatform(t string) string {
	if strings.TrimSpace(t) != "" {
		return t
	}
	return PlatformTenant
}

// creatorLedgerStore 是 C14 Store 端口在 C23 上的实现。
type creatorLedgerStore struct {
	db rdbmscontract.Store
}

// creatorLedgerMigration 是 C14 台账表进入迁移序列的版本号。
//
// 0015 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先
// 装配后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const creatorLedgerMigration = "0001"

const (
	tblCreatorSessions = "creator_sessions"
	tblCreatorAgents   = "creator_agents"
	tblCreatorSnaps    = "creator_snapshots"
	tblCreatorSpecs    = "creator_specs"
)

// 编译期断言：适配器实现 C14 的持久化端口形状。
var _ cre.Store = creatorLedgerStore{}

// ---------- 会话 ----------

// PutSession 写入创建会话（同 session_id 覆盖）。
func (s creatorLedgerStore) PutSession(ctx context.Context, sess cre.Session) error {
	if err := storeNeedsMigration(ctx, s.db, creatorLedgerMigration); err != nil {
		return err
	}
	if sess.SessionID == "" {
		return creErrBadRequest("session_id 为空")
	}
	payload, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	now := timeNow().UTC().Format(tsAuditFormat)
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblCreatorSessions,
		ConflictKeys: []string{"session_id"},
		Values: map[string]any{
			"session_id": sess.SessionID,
			"user_id":    sess.UserID,
			"tenant_id":  tenantOrPlatform(sess.TenantID),
			"updated_at": sess.UpdatedAt.UTC().Format(tsAuditFormat),
			"payload":    string(payload),
			"created_at": now,
		},
	}}})
	return err
}

// GetSession 按标识取回创建会话。
func (s creatorLedgerStore) GetSession(ctx context.Context, sessionID string) (cre.Session, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblCreatorSessions+" WHERE session_id = ?",
		[]any{sessionID}, 1)
	if err != nil || len(rows) == 0 {
		return cre.Session{}, false, err
	}
	var sess cre.Session
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &sess); err != nil {
		return cre.Session{}, false, nil // 坏行按不存在处理（与读侧坏行跳过同口径）
	}
	return sess, true, nil
}

// ListSessions 列出某主体的创建会话（最近更新在前）。
func (s creatorLedgerStore) ListSessions(ctx context.Context, userID string, limit int) ([]cre.Session, error) {
	stmt := "SELECT payload FROM " + tblCreatorSessions
	var params []any
	if userID != "" {
		stmt += " WHERE user_id = ?"
		params = append(params, userID)
	}
	rows, err := s.queryRows(ctx, stmt, params, 0)
	if err != nil {
		return nil, err
	}
	out := make([]cre.Session, 0, len(rows))
	for _, r := range rows {
		var sess cre.Session
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &sess); err == nil &&
			sess.SessionID != "" {
			out = append(out, sess)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DropSession 删除创建会话（仅放弃与运维）。
func (s creatorLedgerStore) DropSession(ctx context.Context, sessionID string) error {
	if err := storeNeedsMigration(ctx, s.db, creatorLedgerMigration); err != nil {
		return err
	}
	_, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpDelete, Table: tblCreatorSessions,
		Where: map[string]any{"session_id": sessionID},
	}}})
	return err
}

// ---------- 实例 ----------

// PutAgent 写入 Agent 实例（同 agent_id 覆盖；幂等键索引不动——
// 由 BindKey 单独维护，「只绑一次」）。
func (s creatorLedgerStore) PutAgent(ctx context.Context, a cre.AgentInstance) error {
	if err := storeNeedsMigration(ctx, s.db, creatorLedgerMigration); err != nil {
		return err
	}
	if a.AgentID == "" {
		return creErrBadRequest("agent_id 为空")
	}
	payload, err := json.Marshal(a)
	if err != nil {
		return err
	}
	now := timeNow().UTC().Format(tsAuditFormat)
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblCreatorAgents,
		ConflictKeys: []string{"agent_id"},
		Values: map[string]any{
			"agent_id":   a.AgentID,
			"owner_id":   a.OwnerID,
			"tenant_id":  tenantOrPlatform(a.TenantID),
			"updated_at": a.UpdatedAt.UTC().Format(tsAuditFormat),
			"payload":    string(payload),
			"created_at": now,
		},
	}}})
	return err
}

// GetAgent 按标识取回 Agent 实例。
func (s creatorLedgerStore) GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblCreatorAgents+" WHERE agent_id = ?",
		[]any{agentID}, 1)
	if err != nil || len(rows) == 0 {
		return cre.AgentInstance{}, false, err
	}
	var a cre.AgentInstance
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), &a); err != nil {
		return cre.AgentInstance{}, false, nil
	}
	return a, true, nil
}

// ListAgents 列出某主体的 Agent 实例（最近更新在前）。
func (s creatorLedgerStore) ListAgents(ctx context.Context, userID string, limit int) ([]cre.AgentInstance, error) {
	stmt := "SELECT payload FROM " + tblCreatorAgents
	var params []any
	if userID != "" {
		stmt += " WHERE owner_id = ?"
		params = append(params, userID)
	}
	rows, err := s.queryRows(ctx, stmt, params, 0)
	if err != nil {
		return nil, err
	}
	out := make([]cre.AgentInstance, 0, len(rows))
	for _, r := range rows {
		var a cre.AgentInstance
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &a); err == nil &&
			a.AgentID != "" {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListAgentsByTenant 列出某租户的 Agent 实例。
//
// 走 `tenant_id` 列而不是"全列再在内存里筛"：这一列在 0015 建表时就带着，
// 0019 又把存量行的 `payload.tenant_id` 回填了进去。空租户不落到"全列"——
// 少传一个参数就跨租户列，看起来只是多几行，实则是隔离失效。
//
// 暂时没给 `tenant_id` 加索引：单机形态下 `creator_agents` 的规模是"一个
// 租户里的人各建几个"，而且这条查询只在管理台翻页时走一次；等有了按租户
// 分页的真实压力再补迁移，比现在为一个猜想加一版 schema 更诚实。
func (s creatorLedgerStore) ListAgentsByTenant(ctx context.Context, tenantID string, limit int) ([]cre.AgentInstance, error) {
	want := strings.TrimSpace(tenantID)
	if want == "" {
		return nil, creErrBadRequest("按租户列实例必须指明租户")
	}
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+tblCreatorAgents+" WHERE tenant_id = ?",
		[]any{want}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]cre.AgentInstance, 0, len(rows))
	for _, r := range rows {
		var a cre.AgentInstance
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &a); err == nil &&
			a.AgentID != "" {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ---------- 快照 / 规约 / 转换 ----------

// PutSnapshot 写入装配版本快照（同 ref 覆盖——冲突覆盖写与 cremem 一致）。
func (s creatorLedgerStore) PutSnapshot(ctx context.Context, snap cre.Snapshot) error {
	if err := storeNeedsMigration(ctx, s.db, creatorLedgerMigration); err != nil {
		return err
	}
	if snap.Ref == "" {
		return creErrBadRequest("快照引用为空")
	}
	return s.putByRef(ctx, tblCreatorSnaps, snap.Ref, tenantOrPlatform(snap.TenantID), snap)
}

// GetSnapshot 按引用取回装配版本快照。
func (s creatorLedgerStore) GetSnapshot(ctx context.Context, ref string) (cre.Snapshot, bool, error) {
	var snap cre.Snapshot
	ok, err := s.getByRef(ctx, tblCreatorSnaps, ref, &snap)
	return snap, ok, err
}

// PutSpec 写入一份业务规约（同引用重复写入按覆盖处理——两份内容
// 只可能是重放，覆盖比报「已存在」更接近事实，与 cremem 注释同口径）。
//
// tenantID 落台账列（契约注释见 cre.Store.PutSpec）：规约自身不承载
// 归属，但列按业务租户落。
func (s creatorLedgerStore) PutSpec(ctx context.Context, ref string, spec cre.BusinessSpec, tenantID string) error {
	if err := storeNeedsMigration(ctx, s.db, creatorLedgerMigration); err != nil {
		return err
	}
	if ref == "" {
		return creErrBadRequest("业务规约引用为空")
	}
	return s.putByRef(ctx, tblCreatorSpecs, ref, tenantOrPlatform(tenantID), spec)
}

// GetSpec 按引用取回业务规约。
func (s creatorLedgerStore) GetSpec(ctx context.Context, ref string) (cre.BusinessSpec, bool, error) {
	var spec cre.BusinessSpec
	ok, err := s.getByRef(ctx, tblCreatorSpecs, ref, &spec)
	return spec, ok, err
}

// ---------- 内部 ----------

func (s creatorLedgerStore) putByRef(ctx context.Context, table, ref, tenant string, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	now := timeNow().UTC().Format(tsAuditFormat)
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: table,
		ConflictKeys: []string{"ref"},
		Values: map[string]any{
			"ref":        ref,
			"tenant_id":  tenant,
			"payload":    string(payload),
			"created_at": now,
		},
	}}})
	return err
}

func (s creatorLedgerStore) getByRef(ctx context.Context, table, ref string, out any) (bool, error) {
	rows, err := s.queryRows(ctx,
		"SELECT payload FROM "+table+" WHERE ref = ?", []any{ref}, 1)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	if err := json.Unmarshal([]byte(cellString(rows[0]["payload"])), out); err != nil {
		return false, nil // 坏行按不存在处理
	}
	return true, nil
}

// queryRows 读路径按迁移版本分诊（0015 之前空集是诚实状态）。
func (s creatorLedgerStore) queryRows(ctx context.Context, stmt string, params []any, limit int) ([]map[string]any, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < creatorLedgerMigration {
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

// wireCreatorStore 判定并装配 C14 的创建台账持久化。
//
// 与其他 wire*Store 同一条纪律：库随进程消亡的演练态不注入——注入了
// 只会把「重启即丢」包装成每次读写失败。
func wireCreatorStore(facts StorageFacts, db rdbmscontract.Store) creatorLedgerStore {
	if storeSurvivesProcess(facts) {
		return creatorLedgerStore{db: db}
	}
	return creatorLedgerStore{}
}
