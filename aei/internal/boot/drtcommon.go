package boot

// 第五组共享存取层（C32/旧C70/C33/旧C37/旧C54 十二表）。
//
// 五个 Store 端口本就在各自契约里，装配层只把 memstore 换成这里的适配器。
// 与 0023 组共用 opsLedger 的 tenantFor / rows / write（分诊版本换成 0024），
// 这里只补三个本组特有的形状：
//   - 复合唯一表的键是 (tenant_id, 业务键...)，读路径按完整复合键过滤，
//     不能像主表那样只按单键 getRow 拿到任意租户的行；
//   - 状态镜像列（done / used）是「仅未完成才释放」「未用才消费」的
//     条件更新依据，Where 等值匹配只能作用在列上，payload 里那份不算；
//   - 条件更新的 Affected 必须回读：0 表示并发对手已经把这一行改掉了，
//     按重放语义返回 false，绝不静默当成自己成功。

import (
	"context"
	"encoding/json"
	"fmt"

	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// drtLedger 是本组五个适配器共享的 C23 存取层。
type drtLedger struct{ opsLedger }

func wireDrt(facts StorageFacts, db rdbmscontract.Store) drtLedger {
	return drtLedger{wireDrtLedger(facts, db)}
}

func (l drtLedger) enabled() bool { return l.db != nil }

// rowBy 按一组等值条件读一行（返回原始列 map，供调用方取镜像列）。
func (l drtLedger) rowBy(ctx context.Context, stmt string, params []any) (map[string]any, bool, error) {
	rows, err := l.queryRows(ctx, stmt, params, 1)
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	return rows[0], true, nil
}

// payloadOf 从一行里取整份 JSON 并反序列化。
func payloadOf(row map[string]any, out any) error {
	if err := json.Unmarshal([]byte(cellString(row["payload"])), out); err != nil {
		return fmt.Errorf("台账行反序列化失败：%w", err)
	}
	return nil
}

// marshal 把契约对象整份序列化成 payload 列值。
func marshal(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// upsert 写一个事务（values 必须含 tenant_id 与 payload，conflicts 给出
// 冲突键）。不做语义判定：排序、TTL、窗口推进都在各适配器里重放 memstore。
func (l drtLedger) upsert(ctx context.Context, table string, conflicts []string,
	values map[string]any) error {
	return l.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpUpsert, Table: table,
		ConflictKeys: conflicts, Values: values,
	})
}

// insertOnly 首写竞争用：不带 ON CONFLICT，靠复合唯一约束兜底。调用方
// 必须在失败后重读一次并按「同内容=幂等命中 / 异内容=冲突 / 仍无=上抛」
// 分诊，绝不把并发冲突吞成成功。
func (l drtLedger) insertOnly(ctx context.Context, table string, values map[string]any) error {
	return l.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpInsert, Table: table, Values: values,
	})
}

// deleteWhere 条件删除（Where 必须非空，validateOps 会拦无条件删）。
func (l drtLedger) deleteWhere(ctx context.Context, table string, where map[string]any) error {
	return l.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpDelete, Table: table, Where: where,
	})
}

// updateAffected 条件更新并回读受影响行数：0 表示 Where 没命中
// （并发对手已改状态），按重放语义返回 false。
func (l drtLedger) updateAffected(ctx context.Context, op rdbmscontract.Op) (int64, error) {
	if err := storeNeedsMigration(ctx, l.db, l.version()); err != nil {
		return 0, err
	}
	res, err := l.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{op}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}

// allRows 读全表（按 seq 首写序），供 Go 侧重放过滤与排序。
func (l drtLedger) allRows(ctx context.Context, table string) ([]map[string]any, error) {
	return l.queryRows(ctx, "SELECT * FROM "+table+" ORDER BY seq", nil, 0)
}

// boolCol 读状态镜像列（INTEGER 0/1）。
func boolCol(row map[string]any, col string) bool {
	n, ok := cellNumber(row[col])
	return ok && n != 0
}

// ---------- 确定性交错钩子（仅判据使用） ----------
//
// 教训 13：竞态判据不能靠真并发碰运气，要在「关键读已拿到结果之后、
// 条件更新之前」挂起点，让两个调用方都拿着同一份旧值再做条件更新。
// 生产路径为 nil，零开销；判据设置后即可证明 Affected=0 那一支不是摆设
// （拆掉它，两个并发调用会同时拿到配额/同一枚令牌）。

var drtConsumeHook func()
var drtRateHook func()
