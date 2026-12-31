package boot

// 迁移台账读取的分诊判据。
//
// 此前 readSchemaVersion 把一切查询失败折叠成 (false, nil)——「台账
// 还没建」与「库坏了」共享同一个出口，库真坏时 serve 照常起、管理员
// 恒 401 而日志一句报错都没有。判据按三态钉死：
//   - 表不存在（RDS-404-003）→ ("", false, nil)：全新库，init 装配先于迁移；
//   - 其余失败（含非 AEI 错误透传）→ 如实上抛：库坏了必须拦下装配；
//   - 读得出来 → 如实给最高版本号。
//
// 判据打在错误码语义上而不是错误对象上：装配层拿到的只有契约端口，
// 替身按契约错误码注入（与生产 sqlcore.wrap 的产出同形）。

import (
	"context"
	"testing"

	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// fakeLedgerStore 按契约形状注入 Query 失败的替身。
type fakeLedgerStore struct {
	queryErr error
	rows     rdbmscontract.Rows
}

func (f *fakeLedgerStore) Tx(ctx context.Context, req rdbmscontract.TxRequest) (rdbmscontract.TxResult, error) {
	return rdbmscontract.TxResult{}, f.queryErr
}

func (f *fakeLedgerStore) Query(ctx context.Context, req rdbmscontract.QueryRequest) (rdbmscontract.Rows, error) {
	if f.queryErr != nil {
		return rdbmscontract.Rows{}, f.queryErr
	}
	return f.rows, nil
}

func (f *fakeLedgerStore) Migrate(ctx context.Context, req rdbmscontract.MigrateRequest) (rdbmscontract.Migration, error) {
	return rdbmscontract.Migration{}, nil
}

func (f *fakeLedgerStore) Backup(ctx context.Context) (rdbmscontract.Snapshot, error) {
	return rdbmscontract.Snapshot{}, nil
}

func (f *fakeLedgerStore) Restore(ctx context.Context, snap rdbmscontract.Snapshot) error { return nil }

func (f *fakeLedgerStore) Close() error { return nil }

func (f *fakeLedgerStore) Health() health.Report { return health.Report{} }

// TestReadSchemaVersionFreshDBIsHonestEmpty 表不存在＝全新库：
// (false, nil) 是事实不是故障——`aei init` 装配先于迁移，必经此态。
func TestReadSchemaVersionFreshDBIsHonestEmpty(t *testing.T) {
	db := &fakeLedgerStore{queryErr: aerrors.New(rdbmscontract.ErrNotFound.Code, "表不存在")}
	ver, migrated, err := readSchemaVersion(context.Background(), db)
	if err != nil {
		t.Fatalf("全新库应是无错空态，实际报错：%v", err)
	}
	if migrated {
		t.Fatal("台账表不存在时 migrated 必须为 false")
	}
	if ver != "" {
		t.Fatalf("全新库版本号应为空，实际 %q", ver)
	}
}

// TestReadSchemaVersionBrokenDBFailsLoud 库坏了（非 404 的任何失败）必须
// 如实上抛——这是本轮修复的红线判据：把它折叠成 (false, nil) 的旧实现
// 在这条上必然绿着放走真故障。
func TestReadSchemaVersionBrokenDBFailsLoud(t *testing.T) {
	for name, qerr := range map[string]error{
		"库不可用":  aerrors.New(rdbmscontract.ErrUnavailable.Code, "连接池耗尽或存储不可用"),
		"裸错误透传": fakePlainErr{},
	} {
		db := &fakeLedgerStore{queryErr: qerr}
		ver, migrated, err := readSchemaVersion(context.Background(), db)
		if err == nil {
			t.Fatalf("%s：库坏了必须报错，实际被吞成 (%q,%v,nil)", name, ver, migrated)
		}
		if migrated {
			t.Fatalf("%s：报错时不得同时声明已迁移", name)
		}
	}
}

// fakePlainErr 非 AEI 契约错误：装配层不认识它，也不许替它打掩护——
// 透传是契约 downstream 的既有口径（见 5.18）。
type fakePlainErr struct{}

func (fakePlainErr) Error() string { return "库文件被整个删了" }

// TestReadSchemaVersionReadsMaxVersion 台账读得出来时如实给最高版本号
// （多行乱序也按最大值收口）。
func TestReadSchemaVersionReadsMaxVersion(t *testing.T) {
	db := &fakeLedgerStore{rows: rdbmscontract.Rows{Rows: []map[string]any{
		{"version": "0002"},
		{"version": "0010"},
		{"version": "0005"},
	}}}
	ver, migrated, err := readSchemaVersion(context.Background(), db)
	if err != nil || !migrated {
		t.Fatalf("台账可读应 (ver,true,nil)，实际 (%q,%v,%v)", ver, migrated, err)
	}
	if ver != "0010" {
		t.Fatalf("应取最高版本号 0010，实际 %q", ver)
	}
}

// TestStoreNeedsMigrationPropagatesBrokenDB 写路径同享分诊：库坏了报的是
// 库的错，而不是拿「先 upgrade」的未迁移错误打掩护——后者只在台账
// 真读得出来时才允许出现。
func TestStoreNeedsMigrationPropagatesBrokenDB(t *testing.T) {
	db := &fakeLedgerStore{queryErr: aerrors.New(rdbmscontract.ErrUnavailable.Code, "连接池耗尽或存储不可用")}
	err := storeNeedsMigration(context.Background(), db, iamAPIKeysMigration)
	if err == nil {
		t.Fatal("库坏了写路径必须报错")
	}
	if _, ok := err.(errUnmigratedDB); ok {
		t.Fatalf("库坏了不应报「先 upgrade」，实际：%v", err)
	}
}

// TestIAMStoreLoadFailsClosedOnBrokenDB 装配链的收口判据：iamAccountStore
// （账号与 API 密钥两个端口的适配器）在库坏时报错而不是给空集——
// LoadPersisted 会把它上抛，boot 在 serve 入口拦下整机。
func TestIAMStoreLoadFailsClosedOnBrokenDB(t *testing.T) {
	db := &fakeLedgerStore{queryErr: aerrors.New(rdbmscontract.ErrUnavailable.Code, "连接池耗尽或存储不可用")}
	st := iamAccountStore{db: db}
	if _, _, err := st.Load(context.Background()); err == nil {
		t.Fatal("库坏了 Load 必须报错，空账号集是打掩护")
	}
	if _, err := st.LoadAPIKeys(context.Background()); err == nil {
		t.Fatal("库坏了 LoadAPIKeys 必须报错")
	}
}
