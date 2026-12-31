package sqlcore

// C23 条件写：`Op.Where` 落在 upsert 的
// `ON CONFLICT … DO UPDATE … WHERE` 上，只约束**冲突分支**。
//
// 这一组的靶子不是"语句能不能跑"，是那条语义的分界线：
//   - 行不存在时 `Where` **不该生效**（没有前置状态可比，第一个写者天然获胜）；
//   - 行存在且前置状态对得上 ⇒ 生效，`Affected` 计 1；
//   - 行存在但前置状态对不上 ⇒ **那一行不写、`Affected` 计 0、且不报错**。
//
// 最后一条是整个 CAS 的地基：把"没生效"报成失败，调用方会去重试一个必然不成立的
// 前置条件；把它当成功，被覆盖这件事就永远看不见（旧C19 断点写正是靠这个数）。

import (
	"context"
	"testing"

	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

func TestSQLUpsertConditionalWhere(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	if _, err := s.db.ExecContext(ctx,
		"CREATE TABLE cv (k TEXT PRIMARY KEY, v TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	up := func(v string, where map[string]any) (rdbms.TxResult, error) {
		return s.Tx(ctx, rdbms.TxRequest{SkipTenantCheck: true, Ops: []rdbms.Op{{
			Kind: rdbms.OpUpsert, Table: "cv", ConflictKeys: []string{"k"},
			Values: map[string]any{"k": "a", "v": v},
			Where:  where,
		}}})
	}
	value := func() string {
		rows, err := s.Query(ctx, rdbms.QueryRequest{
			Statement: "SELECT v FROM cv WHERE k = ?", Params: []any{"a"}, Limit: 1})
		if err != nil || len(rows.Rows) == 0 {
			t.Fatalf("读值失败：%v %#v", err, rows.Rows)
		}
		return str(rows.Rows[0]["v"])
	}

	// ① 插入分支：前置条件**不问**（行还不存在）。条件写成对不上的样子也必须写进去，
	//    否则"第一次写"要挑一个能对上条件的值，那等于让调用方去凑条件。
	res, err := up("1", map[string]any{"v": "对不上"})
	if err != nil {
		t.Fatalf("插入分支不该因为条件不成立而失败：%v", err)
	}
	if res.Affected != 1 || value() != "1" {
		t.Fatalf("插入分支应生效：affected=%d v=%q", res.Affected, value())
	}

	// ② 前置状态对得上 ⇒ 生效。
	res, err = up("2", map[string]any{"v": "1"})
	if err != nil {
		t.Fatalf("条件成立时不该报错：%v", err)
	}
	if res.Affected != 1 || value() != "2" {
		t.Fatalf("条件成立应生效：affected=%d v=%q", res.Affected, value())
	}

	// ③ 前置状态对不上 ⇒ 不写、不报错、affected 0（CAS 的判据就是这三个数）。
	res, err = up("3", map[string]any{"v": "1"})
	if err != nil {
		t.Fatalf("条件不成立**不是错误**（事务照常提交），实得 %v", err)
	}
	if res.Affected != 0 {
		t.Fatalf("条件不成立时应 affected=0，实得 %d", res.Affected)
	}
	if got := value(); got != "2" {
		t.Fatalf("条件不成立时那一行不得被改写，实得 v=%q", got)
	}
}

// 多个条件列是 AND：任一不成立就不写（旧C19 只用一个，但契约说的是"等值匹配"，
// 多列一处的语义必须同样成立——否则下一次有人加一列就悄悄变成"或"）。
func TestSQLUpsertConditionalWhereAndSemantics(t *testing.T) {
	ctx := context.Background()
	s := openMem(t)
	if _, err := s.db.ExecContext(ctx,
		"CREATE TABLE cv2 (k TEXT PRIMARY KEY, a TEXT NOT NULL, b TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	seed := rdbms.TxRequest{SkipTenantCheck: true, Ops: []rdbms.Op{{
		Kind: rdbms.OpInsert, Table: "cv2",
		Values: map[string]any{"k": "x", "a": "1", "b": "1"},
	}}}
	if _, err := s.Tx(ctx, seed); err != nil {
		t.Fatal(err)
	}
	try := func(a, b string, where map[string]any) int64 {
		res, err := s.Tx(ctx, rdbms.TxRequest{SkipTenantCheck: true, Ops: []rdbms.Op{{
			Kind: rdbms.OpUpsert, Table: "cv2", ConflictKeys: []string{"k"},
			Values: map[string]any{"k": "x", "a": a, "b": b},
			Where:  where,
		}}})
		if err != nil {
			t.Fatalf("条件写不该报错：%v", err)
		}
		return res.Affected
	}
	// 只对上 a（b 对不上）⇒ 不生效。若条件被拼成 OR，这一条会变 1。
	if n := try("2", "2", map[string]any{"a": "1", "b": "对不上"}); n != 0 {
		t.Fatalf("多条件必须是 AND：只对上 a 时 affected 应为 0，实得 %d", n)
	}
	// 两条都对上 ⇒ 生效。
	if n := try("3", "3", map[string]any{"a": "1", "b": "1"}); n != 1 {
		t.Fatalf("两条都对上时应生效，实得 affected=%d", n)
	}
}

// str 把单元格值转成字符串（Query 回来的是 any）。
func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
