package boot

// C21 → C23：审计台账持久化适配器。
//
// 把 C21 的 Store 端口落到 rdbms 契约上。此前审计事件只存进程内：
// serve 重启后台账清零，「可审计、可追责」在跨进程口径下从未成立。
//
// 表结构见 migrations/{sqlite,postgres}/0001_l0_l1.up.sql（audit_events）。
// 写入一律走 C23 的参数化 Op（值 map → 占位符按方言渲染），
// **语句零拼接**——#3 的注入虚惊正是在这类写路径上会变成实祸。
// Append 用同键 upsert 而不是裸 insert：Recover 从 WAL 补写与 Emit
// 可能对同一条事件重复到达（至少一次投递的代价），幂等覆盖让重放
// 无害——重放回同一条记录，而不是报错或造出第二条。
//
// ts 用**固定九位小数**的 RFC3339 文本（UTC）：可变小数位的
// RFC3339Nano 在 TEXT 列里字典序≠时间序（".15Z" < ".5Z" 而
// 0.15s > 0.05s），排序与 keyset 翻页都会静默错页；固定精度后
// 字典序即时间序，两个方言都不用再算时间函数。
//
// 与 configstore 同一套装配纪律：加载侧按迁移版本分诊（0001 之前
// 空集是诚实状态）、写侧前置判定点名「先 upgrade」。

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// auditStore 是 C21 Store 端口在 C23 上的实现。
type auditStore struct {
	db rdbmscontract.Store
}

const tblAuditEvents = "audit_events"

// auditEventsMigration 是 audit_events 表进入迁移序列的版本号。
//
// 0001 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const auditEventsMigration = "0001"

// tsAuditFormat 审计时间戳的库内文本格式：固定九位小数、UTC——
// 字典序即时间序（见文件头注释）。
const tsAuditFormat = "2006-01-02T15:04:05.000000000Z07:00"

// 编译期断言：适配器实现 C21 的持久化端口形状。
var _ audit.Store = auditStore{}

// Append 追加一条审计事件（同键幂等，见文件头）。
func (s auditStore) Append(ctx context.Context, ev audit.Event) error {
	if err := storeNeedsMigration(ctx, s.db, auditEventsMigration); err != nil {
		return err
	}
	details := ""
	if len(ev.Details) > 0 {
		if b, err := json.Marshal(ev.Details); err == nil {
			details = string(b)
		}
	}
	_, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblAuditEvents,
		ConflictKeys: []string{"id"},
		Values: map[string]any{
			"id":        ev.ID,
			"ts":        ev.Ts.UTC().Format(tsAuditFormat),
			"actor":     ev.Actor,
			"action":    string(ev.Action),
			"object":    ev.Object,
			"result":    string(ev.Result),
			"reason":    ev.Reason,
			"trace_id":  ev.TraceID,
			"tenant_id": ev.TenantID,
			"details":   details,
		},
	}}})
	return err
}

// Query 按检索条件查询台账：过滤条件**全部参数化**（字段名是本函数里的
// 白名单常量、值一律走占位符——语句里拼进来的只有字段名与 SQL 关键字，
// 永远没有用户值），时间倒序，cursor 走 keyset 翻页。
func (s auditStore) Query(ctx context.Context, q audit.SearchQuery) (audit.SearchResult, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return audit.SearchResult{}, err
	}
	if !migrated || ver < auditEventsMigration {
		// 台账表还不存在（init 前窗口）：空集是诚实状态。
		return audit.SearchResult{}, nil
	}

	var where []string
	var params []any
	if q.Actor != "" {
		where = append(where, "actor = ?")
		params = append(params, q.Actor)
	}
	if q.Action != "" {
		where = append(where, "action = ?")
		params = append(params, string(q.Action))
	}
	if q.Object != "" {
		where = append(where, "object = ?")
		params = append(params, q.Object)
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
	// cursor 是上一页末条的 id：keyset 翻页——按 (ts, id) 找到翻页起点。
	// 游标行查不到时与内存版行为一致（从头返回）。
	if q.Cursor != "" {
		rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
			Statement: "SELECT ts FROM " + tblAuditEvents + " WHERE id = ?",
			Params:    []any{q.Cursor},
			Limit:     1,
		})
		if err != nil {
			return audit.SearchResult{}, err
		}
		if len(rows.Rows) > 0 {
			cursorTs := cellString(rows.Rows[0]["ts"])
			where = append(where, "(ts < ? OR (ts = ? AND id < ?))")
			params = append(params, cursorTs, cursorTs, q.Cursor)
		}
	}

	limit := q.Limit
	if limit <= 0 {
		limit = audit.DefaultLimit
	}
	if limit > audit.MaxLimit {
		limit = audit.MaxLimit
	}

	stmt := "SELECT id, ts, actor, action, object, result, reason, trace_id," +
		" tenant_id, details FROM " + tblAuditEvents
	if len(where) > 0 {
		stmt += " WHERE " + strings.Join(where, " AND ")
	}
	stmt += " ORDER BY ts DESC, id DESC"
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: stmt,
		Params:    params,
		Limit:     limit,
	})
	if err != nil {
		return audit.SearchResult{}, err
	}
	out := audit.SearchResult{Items: make([]audit.Event, 0, len(rows.Rows))}
	for _, r := range rows.Rows {
		ev := audit.Event{
			ID:       cellString(r["id"]),
			Ts:       parseAuditTS(cellString(r["ts"])),
			Actor:    cellString(r["actor"]),
			Action:   audit.Action(cellString(r["action"])),
			Object:   cellString(r["object"]),
			Result:   audit.Result(cellString(r["result"])),
			Reason:   cellString(r["reason"]),
			TraceID:  cellString(r["trace_id"]),
			TenantID: cellString(r["tenant_id"]),
		}
		if d := cellString(r["details"]); d != "" {
			var m map[string]any
			if json.Unmarshal([]byte(d), &m) == nil && len(m) > 0 {
				ev.Details = m
			}
		}
		if ev.ID != "" {
			out.Items = append(out.Items, ev)
		}
	}
	// 满页才有下一页：不满页再给 cursor 只会让调用方多发一次空请求。
	if len(rows.Rows) >= limit && len(out.Items) > 0 {
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, nil
}

// parseAuditTS 解析库内时间戳。写入恒为 tsAuditFormat；解析失败给零值——
// 一条坏时间戳的代价是那一行的排序失真，不是整个查询面拒绝。
func parseAuditTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(tsAuditFormat, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Time{}
}

// wireAuditStore 判定并装配 C21 的台账持久化。
//
// 与 wireConfigVersionStore 同一条纪律：库随进程消亡的演练态不注入——
// 注入了只会把「重启即丢」包装成每次写入失败。
func wireAuditStore(facts StorageFacts, db rdbmscontract.Store) auditStore {
	if storeSurvivesProcess(facts) {
		return auditStore{db: db}
	}
	return auditStore{}
}
