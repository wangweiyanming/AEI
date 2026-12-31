package boot

// SQL 存储适配器的共享判定与助手。
//
// 本文件只放「两个适配器（rulesetstore.go / toolregstore.go）与既有
// iamstore.go 共用」的三样东西；各适配器自己的表访问逻辑各归各文件。
// 持久化判据只有一条且只写一遍：**库随不随进程消亡**——`:memory:` 是
// 演练态，内存 map 与内存库同生共死，落库不改变任何事实，不装；
// 文件 SQLite 与 PostgreSQL 必须装。

import (
	"context"
	"strings"

	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// storeSurvivesProcess 判定装配期实际选中的库是否随进程消亡。
//
// 输入是 StorageFacts（openRDBMS 的唯一结论，含 storage.json 合并后的
// 真实形态）而不是 Config：判据要回答的是「这个进程连的库会不会活到
// 下一个进程」，Config 里的原始写法在两源合并之后可能已经不是事实。
func storeSurvivesProcess(facts StorageFacts) bool {
	switch facts.RDBMS {
	case implPostgres:
		return true
	case implSQLite:
		// sqliteHint 对 ":memory:" 原样返回；空路径与默认路径都指向真实文件。
		return facts.RDBMSHint != ":memory:"
	default:
		return false
	}
}

// readSchemaVersion 读 schema_migrations 的最高已应用版本。
//
// migrated=false 只表示一件事：**台账表还不存在**——全新库里连
// schema_migrations 都没有，那是 `aei init` 装配之后才建的东西，此刻各
// 业务表不存在是事实而不是异常。台账读得出来时如实给版本号，表在不在
// 由调用方按版本号判定（与 iamstore.Load 同一口径）。
//
// 台账读不出来**不等于**库没毛病：查询失败按错误码分诊——
// RDS-404-003（表不存在）是上面那种诚实状态；其余失败（断连、权限、
// 库损坏）如实上抛。此前这里把一切失败都折叠成 (false, nil)，库真坏时
// serve 照常起、管理员恒 401，而日志里一句报错都没有——「读不出来」
// 与「读出来是空的」是两件事，折叠它们等于替库打掩护。
func readSchemaVersion(ctx context.Context, db rdbmscontract.Store) (string, bool, error) {
	rows, err := db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT version FROM schema_migrations",
	})
	if err != nil {
		if ae, ok := aerrors.As(err); ok && ae.Code == rdbmscontract.ErrNotFound.Code {
			return "", false, nil
		}
		return "", false, err
	}
	ver := ""
	for _, r := range rows.Rows {
		if v := cellString(r["version"]); v > ver {
			ver = v
		}
	}
	return ver, true, nil
}

// versionNewer 点分数字版本比较：**按点分段逐段比数字**，段数不等时以较长者为准。
//
// 不用字符串比较：`"2.10" < "2.9"` 在字符串序里成立，而实际上 2.10 更新。
// 与 旧C27/旧C51 两个 memstore 的排序口径一致（见各自 impl 的 splitVersion/newer）；
// 这里留一份而不是引用它们，是因为那两个函数未导出，而导出它们等于让
// 装配层反向规定组件实现该长什么样。
func versionNewer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x = atoiSegment(as[i])
		}
		if i < len(bs) {
			y = atoiSegment(bs[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// atoiSegment 解析版本号的一段数字（遇非数字即停）。
func atoiSegment(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// storeNeedsMigration 写路径的前置判定：台账还没走到 minMigration 时，
// 业务表必然不存在——直接写只会换来一句方言各异的库层报错。
// 这里点名要跑的命令，让「为什么投不进去」一眼可判。
func storeNeedsMigration(ctx context.Context, db rdbmscontract.Store, minMigration string) error {
	ver, migrated, err := readSchemaVersion(ctx, db)
	if err != nil {
		return err
	}
	if !migrated || ver < minMigration {
		return errUnmigratedDB{missing: minMigration}
	}
	return nil
}

// errUnmigratedDB 库未迁移到组件所需的最低版本。
type errUnmigratedDB struct{ missing string }

func (e errUnmigratedDB) Error() string {
	return "库未迁移到 " + e.missing + "（该组件的表还不存在）：先执行 aei init 或 aei upgrade"
}
