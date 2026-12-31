package boot

// C08 → C23：原始经验库与本地预写队列的持久化适配器。
//
// 此前 C08 的记录库与预写队列都只是进程内存（`l2.go` 的 `memstore.New` 与
// `devRawWAL`）：serve 一重启，专家录入的文字 / 语音原始经验连
// 「列表」都查不回来（raw_records = 0）。复测实测。
//
// 零契约面：C08 的 `contract.Store` / `contract.WAL` 端口本来就存在，本版只把
// 装配位从纯内存换成 C23 适配器；存储端口定义在 impl 包（`memstore.Backing` /
// `memstore.WALBacking`），语义全在 Go 侧重放，SQL 只负责存取 ⇒
// surface_golden.txt 维持 5948 / 1146 不重签。
//
// 两张表分工（0027）：
//   - rawexp_records：**只增不改**的事实表，record_id 唯一，写口只有 INSERT；
//     id 冲突先读后拒（RAW-403-002），与 memstore「map 里没有才写」同一条语义。
//   - rawexp_wal：**交出责任即清空**的待补写队列，无业务唯一键（同 id 允许
//     重复入队，补写按 id 幂等重放）。
//
// tenant_id 归属：C08 的 `Record.TenantID` 自带租户（专家输入天然有归属），
// 列值直接取它，缺失时落平台租户（如实披露，不编一个租户出来）。两表都进
// C27 租户硬删清单（`expertise` 维度），按 tenant_id 列真删。

import (
	"context"
	"encoding/json"
	"fmt"

	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/memstore"
	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// rawexpMigration 是 C08 两张表进入迁移序列的版本号（0027）。
const rawexpMigration = "0001"

const (
	tblRawexpRecords = "rawexp_records"
	tblRawexpWAL     = "rawexp_wal"
)

// rawexpLedgerStore 同时实现记录库与预写队列两个存储端口——两者共用同一套
// opsLedger 存取层，只是表不同。合成一个类型是为了让「这次装配到底有没有
// 落库」只有一个判据（enabled），不会出现记录落了、队列没落的半吊子形态。
type rawexpLedgerStore struct{ opsLedger }

var (
	_ memstore.Backing    = rawexpLedgerStore{}
	_ memstore.WALBacking = rawexpLedgerStore{}
)

// enabled 报告本适配器是否真的连着库（库随进程消亡的演练态返回 false）。
func (s rawexpLedgerStore) enabled() bool { return s.db != nil }

// LoadRecords 按首写序读出全部原始经验记录。
func (s rawexpLedgerStore) LoadRecords(_ context.Context) ([]raw.Record, error) {
	ctx := context.Background()
	rows, err := s.rows(ctx,
		"SELECT seq, tenant_id, payload FROM "+tblRawexpRecords+" ORDER BY seq", nil, 0)
	if err != nil {
		return nil, err
	}
	out := make([]raw.Record, 0, len(rows))
	for _, r := range rows {
		var v raw.Record
		if err := json.Unmarshal(r.payload, &v); err != nil {
			return nil, fmt.Errorf("C08 原始经验记录反序列化失败：%w", err)
		}
		if v.ID == "" {
			continue
		}
		// 转写文本由 archive 读回填充，不落结构化存储（落两遍会分叉）。
		v.Transcript = ""
		out = append(out, v)
	}
	return out, nil
}

// AppendRecord 追加一条记录。**只增不改**：id 已存在即拒（RAW-403-002）。
//
// 先读后拒的那次读不是多余：只增不改是 C08 的语义红线，把它寄托在
// 「INSERT 撞唯一键再翻译错误」上，就得依赖各方言错误文案的差异，
// 而这份契约明确不许新增错误类别。
func (s rawexpLedgerStore) AppendRecord(_ context.Context, r raw.Record) error {
	ctx := context.Background()
	if _, ok, err := s.getRow(ctx, tblRawexpRecords, "record_id", r.ID); err != nil {
		return err
	} else if ok {
		return aerrors.Wrap(raw.ErrImmutable.Code,
			"记录 "+r.ID+" 已存在，原始经验不接受覆盖", nil)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpInsert, Table: tblRawexpRecords,
		Values: map[string]any{
			"record_id": r.ID,
			"tenant_id": tenantOrPlatform(r.TenantID),
			"payload":   string(b),
		},
	})
}

// LoadPending 按入队序读出全部待补写记录。
func (s rawexpLedgerStore) LoadPending(_ context.Context) ([]raw.Record, error) {
	ctx := context.Background()
	rows, err := s.rows(ctx,
		"SELECT seq, tenant_id, payload FROM "+tblRawexpWAL+" ORDER BY seq", nil, 0)
	if err != nil {
		return nil, err
	}
	out := make([]raw.Record, 0, len(rows))
	for _, r := range rows {
		var v raw.Record
		if err := json.Unmarshal(r.payload, &v); err != nil {
			return nil, fmt.Errorf("C08 待补写记录反序列化失败：%w", err)
		}
		if v.ID == "" {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// EnqueuePending 追加一条待补写记录（追加式队列，不去重）。
func (s rawexpLedgerStore) EnqueuePending(_ context.Context, r raw.Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.write(context.Background(), rdbmscontract.Op{
		Kind: rdbmscontract.OpInsert, Table: tblRawexpWAL,
		Values: map[string]any{
			"record_id": r.ID,
			"tenant_id": tenantOrPlatform(r.TenantID),
			"payload":   string(b),
		},
	})
}

// ClearPending 一个事务清空待补写队列（Drain 交出责任时调用）。
//
// 按 seq 逐行删，不用「空 WHERE 全表删」——那是方言各异且容易被误读成
// 误操作的写法（与 旧C41 的 ClearPending 同款）。
func (s rawexpLedgerStore) ClearPending(_ context.Context) error {
	ctx := context.Background()
	rows, err := s.rows(ctx,
		"SELECT seq, tenant_id, payload FROM "+tblRawexpWAL+" ORDER BY seq", nil, 0)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	ops := make([]rdbmscontract.Op, 0, len(rows))
	for _, r := range rows {
		ops = append(ops, rdbmscontract.Op{
			Kind: rdbmscontract.OpDelete, Table: tblRawexpWAL,
			Where: map[string]any{"seq": r.seq},
		})
	}
	return s.write(ctx, ops...)
}

// wireRawexpStore 判定并装配 C08 落库。库随进程消亡的演练态不注入
// （返回零值，`enabled()` 为 false），装配层据此保留纯内存形态。
func wireRawexpStore(facts StorageFacts, db rdbmscontract.Store) rawexpLedgerStore {
	if !storeSurvivesProcess(facts) {
		return rawexpLedgerStore{}
	}
	return rawexpLedgerStore{opsLedger{db: db, migration: rawexpMigration}}
}
