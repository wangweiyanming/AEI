package boot

// C19 → C23：决策链台账持久化适配器。
//
// 把 C19 的 Store 端口落到 rdbms 契约上。此前决策链只存进程内：
// serve 重启后链史清零——「全程记录一次决策的依据与过程」从未跨进程
// 成立，Verify 在空链上恒过（缺证据长得跟没发生过一模一样）。
//
// 表结构见 migrations/{sqlite,postgres}/0007_decision_chain.up.sql。
// 链序由库的自增 seq 承载：Load 与 Query 都按 seq 走，重放（同键
// 幂等 upsert，冲突时只更新业务列）不挪序。payload 存**规范 JSON**
// （canonical）：hash 是对 payload 的规范序列化算的，读回用数字字面量
// 承载（json.Number），跨进程重算才能一字不差——普通 Unmarshal 会把
// 大整数漂成 float64（2^53 之外必失真），链一断 Verify 就成了误报。
// 写入一律走 C23 的参数化 Op，**语句零拼接**；ts 用固定九位小数
// RFC3339 文本（与 auditstore 同格式），From/To 区间过滤按字典序即
// 时间序。与 configstore / auditstore 同一套装配纪律：加载侧按迁移
// 版本分诊（0007 之前空集是诚实状态）、写侧前置判定点名「先 upgrade」。

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/locator"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// decisionStore 是 C19 Store 端口在 C23 上的实现。
type decisionStore struct {
	db rdbmscontract.Store
}

const tblDecisionChain = "decision_chain"

// decisionChainMigration 是 decision_chain 表进入迁移序列的版本号。
//
// 0007 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const decisionChainMigration = "0001"

// 编译期断言：适配器实现 C19 的持久化端口形状。
var _ dc.Store = decisionStore{}

// Append 追加一条已定链的记录（同键幂等：冲突时只更新业务列，seq 不动）。
func (s decisionStore) Append(ctx context.Context, ev dc.DecisionEvent) error {
	if err := storeNeedsMigration(ctx, s.db, decisionChainMigration); err != nil {
		return err
	}
	payload, err := canonical.Bytes(ev.Payload)
	if err != nil {
		return err
	}
	refs := "[]"
	if len(ev.Refs) > 0 {
		if b, err := json.Marshal(ev.Refs); err == nil {
			refs = string(b)
		}
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblDecisionChain,
		ConflictKeys: []string{"id"},
		Values: map[string]any{
			"id":                 ev.ID,
			"trace_id":           ev.TraceID,
			"agent_id":           ev.AgentID,
			"step":               string(ev.Step),
			"actor":              ev.Actor,
			"payload":            string(payload),
			"refs":               refs,
			"config_fingerprint": ev.ConfigFingerprint,
			"ts":                 ev.Ts.UTC().Format(tsAuditFormat),
			"tenant_id":          ev.TenantID,
			"hash":               ev.Hash,
			"prev_hash":          ev.PrevHash,
		},
	}}})
	return err
}

// Load 全量读出（按链序）。payload 用 UseNumber 解码保数字字面量
// （hash 复算的前提，见文件头）；坏行跳过——一条坏 payload 的代价是
// 链上少一条记录且 Verify 必红（可见），不是整个 serve 拒起。
func (s decisionStore) Load(ctx context.Context) ([]dc.DecisionEvent, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < decisionChainMigration {
		// 链表还不存在（init 前窗口）：空集是诚实状态。
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT id, trace_id, agent_id, step, actor, payload, refs," +
			" config_fingerprint, ts, tenant_id, hash, prev_hash FROM " + tblDecisionChain +
			" ORDER BY seq",
	})
	if err != nil {
		return nil, err
	}
	out := make([]dc.DecisionEvent, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		ev, ok := s.rowToEvent(r)
		if ok {
			out = append(out, ev)
		}
	}
	return out, nil
}

// Query 检索：字段名是本函数里的白名单常量、值一律走占位符，链序
// （seq 升序）返回；cursor 走 keyset 翻页（cursor=id → 查该行 seq →
// seq 之后）。游标行查不到时与内存版行为一致（从头返回）。
func (s decisionStore) Query(ctx context.Context, q dc.Query) (dc.QueryResult, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return dc.QueryResult{}, err
	}
	if !migrated || ver < decisionChainMigration {
		return dc.QueryResult{}, nil
	}

	var where []string
	var params []any
	if q.TraceID != "" {
		where = append(where, "trace_id = ?")
		params = append(params, q.TraceID)
	}
	if q.AgentID != "" {
		where = append(where, "agent_id = ?")
		params = append(params, q.AgentID)
	}
	if q.Step != "" {
		where = append(where, "step = ?")
		params = append(params, string(q.Step))
	}
	if q.TenantID != "" {
		where = append(where, "tenant_id = ?")
		params = append(params, q.TenantID)
	}
	if !q.From.IsZero() {
		where = append(where, "ts >= ?")
		params = append(params, q.From.UTC().Format(tsAuditFormat))
	}
	if !q.To.IsZero() {
		where = append(where, "ts <= ?")
		params = append(params, q.To.UTC().Format(tsAuditFormat))
	}
	if q.Cursor != "" {
		rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
			Statement: "SELECT seq FROM " + tblDecisionChain + " WHERE id = ?",
			Params:    []any{q.Cursor},
			Limit:     1,
		})
		if err != nil {
			return dc.QueryResult{}, err
		}
		if len(rows.Rows) > 0 {
			cursorSeq := rows.Rows[0]["seq"]
			where = append(where, "seq > ?")
			params = append(params, cursorSeq)
		}
	}

	limit := q.Limit
	if limit <= 0 {
		limit = dc.DefaultLimit
	}
	if limit > dc.MaxLimit {
		limit = dc.MaxLimit
	}

	stmt := "SELECT id, trace_id, agent_id, step, actor, payload, refs," +
		" config_fingerprint, ts, tenant_id, hash, prev_hash FROM " + tblDecisionChain
	if len(where) > 0 {
		stmt += " WHERE " + strings.Join(where, " AND ")
	}
	stmt += " ORDER BY seq"
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: stmt,
		Params:    params,
		Limit:     limit,
	})
	if err != nil {
		return dc.QueryResult{}, err
	}
	out := dc.QueryResult{Items: make([]dc.DecisionEvent, 0, len(rows.Rows))}
	for _, r := range rows.Rows {
		if ev, ok := s.rowToEvent(r); ok {
			out.Items = append(out.Items, ev)
		}
	}
	// 满页才有下一页：不满页再给 cursor 只会让调用方多发一次空请求。
	if len(rows.Rows) >= limit && len(out.Items) > 0 {
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, nil
}

// rowToEvent 把库行还原成 DecisionEvent；解不开的行跳过（false）。
func (s decisionStore) rowToEvent(r map[string]any) (dc.DecisionEvent, bool) {
	ev := dc.DecisionEvent{
		ID:                cellString(r["id"]),
		TraceID:           cellString(r["trace_id"]),
		AgentID:           cellString(r["agent_id"]),
		Step:              dc.Step(cellString(r["step"])),
		Actor:             cellString(r["actor"]),
		ConfigFingerprint: cellString(r["config_fingerprint"]),
		TenantID:          cellString(r["tenant_id"]),
		Hash:              cellString(r["hash"]),
		PrevHash:          cellString(r["prev_hash"]),
	}
	if ev.ID == "" || ev.TraceID == "" {
		return dc.DecisionEvent{}, false
	}
	// payload：UseNumber 保数字字面量——hash 复算的前提（见文件头）。
	if p := cellString(r["payload"]); p != "" {
		dec := json.NewDecoder(bytes.NewReader([]byte(p)))
		dec.UseNumber()
		var payload map[string]any
		if err := dec.Decode(&payload); err != nil {
			return dc.DecisionEvent{}, false
		}
		ev.Payload = payload
	}
	if refs := cellString(r["refs"]); refs != "" && refs != "[]" {
		var list []locator.Ref
		if err := json.Unmarshal([]byte(refs), &list); err == nil {
			ev.Refs = list
		}
	}
	if ts := cellString(r["ts"]); ts != "" {
		if t, err := time.Parse(tsAuditFormat, ts); err == nil {
			ev.Ts = t
		} else if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ev.Ts = t
		}
	}
	return ev, true
}

// wireDecisionStore 判定并装配 C19 的决策链持久化。
//
// 与 wireConfigVersionStore / wireAuditStore 同一条纪律：库随进程
// 消亡的演练态不注入——注入了只会把「重启即丢」包装成每次写入失败。
func wireDecisionStore(facts StorageFacts, db rdbmscontract.Store) decisionStore {
	if storeSurvivesProcess(facts) {
		return decisionStore{db: db}
	}
	return decisionStore{}
}
