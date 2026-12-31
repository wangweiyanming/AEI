package boot

// C26 → C23：账号与角色持久化适配器。
//
// 把 iam/impl/local 的 AccountStore 端口落到 rdbms 契约上。此前 C26 本地
// 实现的账号只存在内存 map 里：`aei init` 建的首个管理员与 `aei serve`
// 的登录校验是两个进程，管理员在 serve 进程里查无此人、恒 401——
// 「写侧与读侧从没在两个进程里见过面」的又一样本。
//
// 表结构见 migrations/{sqlite,postgres}/0002_iam_accounts.up.sql。
// 账号行与角色行写在同一个事务里；「不存在才建」的存在性判定用带参
// 查询（占位符写中性的 ?，由 C23 按方言渲染）。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// iamAccountStore 是 AccountStore 端口在 C23 上的实现。
//
// 端口约定（见 iam/impl/local/store.go）由这里兑现：
//   - PutAccount / CreateAccountIfAbsent 的账号行与角色行同一个事务；
//   - CreateAccountIfAbsent 先原子查询后写入——同进程内调用方持锁，
//     跨进程的竞态由库端主键兜底（后到者拿到错误，不静默双建）。
type iamAccountStore struct {
	db rdbmscontract.Store
}

const (
	tblIAMAccounts = "iam_accounts"
	tblIAMRoles    = "iam_roles"
	tblIAMAPIKeys  = "iam_api_keys"
)

// iamAccountsMigration 是账号表进入迁移序列的版本号。
//
// 加载侧按它对齐迁移状态机：库还没走到这一版时，iam_accounts 本来就
// 不存在，空账号集是**诚实状态**而不是故障（`aei init` 进程先装配、
// 后迁移，全新库必然经过这里）；已走到这一版却读不出表，才是真问题。
const iamAccountsMigration = "0001"

// iamAPIKeysMigration 是密钥表进入迁移序列的版本号。
//
// 比 0002 晚：老库升级途中会出现「账号已持久化、密钥还没有」的窗口，
// 读侧按它把空密钥集判成诚实状态，写侧点名「先 upgrade」。
const iamAPIKeysMigration = "0001"

func (a iamAccountStore) Load(ctx context.Context) ([]iamlocal.StoredAccount, map[string][]string, error) {
	ver, migrated, err := a.migrationVersion(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !migrated || ver < iamAccountsMigration {
		return nil, nil, nil
	}
	rows, err := a.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT username, tenant_id, hash, disabled, created_at FROM " + tblIAMAccounts,
	})
	if err != nil {
		return nil, nil, err
	}
	accs := make([]iamlocal.StoredAccount, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		accs = append(accs, iamlocal.StoredAccount{
			Username:  cellString(r["username"]),
			TenantID:  cellString(r["tenant_id"]),
			Hash:      cellString(r["hash"]),
			Disabled:  cellBool(r["disabled"]),
			CreatedAt: cellTime(r["created_at"]),
		})
	}
	rrows, err := a.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT subject, role FROM " + tblIAMRoles,
	})
	if err != nil {
		return nil, nil, err
	}
	roles := make(map[string][]string)
	for _, r := range rrows.Rows {
		sub := cellString(r["subject"])
		roles[sub] = append(roles[sub], cellString(r["role"]))
	}
	return accs, roles, nil
}

func (a iamAccountStore) PutAccount(ctx context.Context, acc iamlocal.StoredAccount, roles []string) error {
	ops := []rdbmscontract.Op{accountOp(acc)}
	ops = append(ops, roleOps(acc.Username, acc.TenantID, roles)...)
	_, err := a.db.Tx(ctx, rdbmscontract.TxRequest{Ops: ops})
	return err
}

func (a iamAccountStore) CreateAccountIfAbsent(ctx context.Context, acc iamlocal.StoredAccount, roles []string) (bool, error) {
	// 存在性判定用带参查询（? 由 C23 按方言渲染）；判定与写入之间的
	// 跨进程竞态由 iam_accounts 主键兜底——后到者的事务失败并如实报错。
	rows, err := a.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT username FROM " + tblIAMAccounts + " WHERE username = ?",
		Params:    []any{acc.Username},
		Limit:     1,
	})
	if err != nil {
		return false, err
	}
	if len(rows.Rows) > 0 {
		return false, nil
	}
	ops := []rdbmscontract.Op{{
		Kind: rdbmscontract.OpInsert, Table: tblIAMAccounts,
		Values: accountValues(acc),
	}}
	ops = append(ops, roleOps(acc.Username, acc.TenantID, roles)...)
	if _, err := a.db.Tx(ctx, rdbmscontract.TxRequest{Ops: ops}); err != nil {
		return false, err
	}
	return true, nil
}

func (a iamAccountStore) PutRoles(ctx context.Context, subject string, roles []string, tenantID string) error {
	// 角色组为空时这里只剩一条清空操作——「主体被剥光角色」同样是合法状态，
	// 必须落库而不是被「无事可做」吞掉。
	_, err := a.db.Tx(ctx, rdbmscontract.TxRequest{Ops: roleOps(subject, tenantID, roles)})
	return err
}

func (a iamAccountStore) PutDisabled(ctx context.Context, username string, disabled bool, tenantID string) error {
	vals := map[string]any{"disabled": disabled}
	if tenantID != "" {
		vals["tenant_id"] = tenantID
	}
	_, err := a.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpdate, Table: tblIAMAccounts,
		Values: vals, Where: map[string]any{"username": username},
	}}})
	return err
}

// migrationVersion 读 schema_migrations 的最高已应用版本。
//
// 判定逻辑与共享助手 readSchemaVersion（sqlstore.go）同一条；
// 保留方法是为了让 Load 的调用点读起来是「IAM 在问自己的台账」。
func (a iamAccountStore) migrationVersion(ctx context.Context) (string, bool, error) {
	return readSchemaVersion(ctx, a.db)
}

// LoadAPIKeys 读出全部 API 密钥。
//
// 台账还没走到 0005 时空集是诚实状态（老库升级途中）；已吊销与已过期
// 照载——那是校验时的事，存储不替校验做第二套判定。
func (a iamAccountStore) LoadAPIKeys(ctx context.Context) ([]iamlocal.StoredAPIKey, error) {
	ver, migrated, err := a.migrationVersion(ctx)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < iamAPIKeysMigration {
		return nil, nil
	}
	rows, err := a.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT key_id, subject, tenant_id, secret_hash, scopes, expires_at, revoked FROM " + tblIAMAPIKeys,
	})
	if err != nil {
		return nil, err
	}
	out := make([]iamlocal.StoredAPIKey, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var scopes []iamcontract.Scope
		if err := json.Unmarshal([]byte(cellString(r["scopes"])), &scopes); err != nil {
			// 单条坏行不拖垮整机：跳过它，让一把坏密钥的代价只是少一把密钥
			//（与加载侧 iamlocal 的逐条容错同口径）。
			continue
		}
		out = append(out, iamlocal.StoredAPIKey{
			KeyID:      cellString(r["key_id"]),
			Subject:    cellString(r["subject"]),
			TenantID:   cellString(r["tenant_id"]),
			SecretHash: cellString(r["secret_hash"]),
			Scopes:     scopes,
			ExpiresAt:  cellTime(r["expires_at"]),
			Revoked:    cellBool(r["revoked"]),
		})
	}
	return out, nil
}

// PutAPIKey 覆盖写一条密钥记录（签发与吊销共用：吊销只是 Revoked 位的覆盖）。
//
// 写路径前置判定：老库还没升级到 0005 时点名「先 upgrade」——
// 那时签发出来的密钥重启即失，比这次调用失败更难查。
func (a iamAccountStore) PutAPIKey(ctx context.Context, key iamlocal.StoredAPIKey) error {
	if err := storeNeedsMigration(ctx, a.db, iamAPIKeysMigration); err != nil {
		return err
	}
	scopes := make([]string, 0, len(key.Scopes))
	for _, sc := range key.Scopes {
		scopes = append(scopes, string(sc))
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return err
	}
	_, err = a.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind:  rdbmscontract.OpUpsert,
		Table: tblIAMAPIKeys,
		Values: map[string]any{
			"key_id":      key.KeyID,
			"subject":     key.Subject,
			"tenant_id":   key.TenantID,
			"secret_hash": key.SecretHash,
			"scopes":      string(scopesJSON),
			"expires_at":  key.ExpiresAt.UTC().Format(time.RFC3339),
			"revoked":     key.Revoked,
			"created_at":  time.Now().UTC().Format(time.RFC3339),
		},
		ConflictKeys: []string{"key_id"},
	}}})
	return err
}

// accountValues 展开成一行账号。
func accountValues(acc iamlocal.StoredAccount) map[string]any {
	return map[string]any{
		"username": acc.Username, "tenant_id": acc.TenantID, "hash": acc.Hash,
		"disabled": acc.Disabled, "created_at": acc.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// accountOp 是覆盖语义的账号行（upsert，冲突键 = 主键 username）。
func accountOp(acc iamlocal.StoredAccount) rdbmscontract.Op {
	return rdbmscontract.Op{
		Kind: rdbmscontract.OpUpsert, Table: tblIAMAccounts,
		Values: accountValues(acc), ConflictKeys: []string{"username"},
	}
}

// roleOps 生成「清空该主体旧角色 + 插入新角色组」的操作序列，
// 与账号行同事务时保证两者不会只落一半。
func roleOps(subject, tenantID string, roles []string) []rdbmscontract.Op {
	ops := []rdbmscontract.Op{{
		Kind: rdbmscontract.OpDelete, Table: tblIAMRoles,
		Where: map[string]any{"subject": subject},
	}}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range roles {
		ops = append(ops, rdbmscontract.Op{
			Kind: rdbmscontract.OpInsert, Table: tblIAMRoles,
			Values: map[string]any{
				"subject": subject, "role": r, "tenant_id": tenantID, "created_at": now,
			},
		})
	}
	return ops
}

// cellString 读 TEXT 列（驱动可能给出 string 或 []byte）。
func cellString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case nil:
		return ""
	default:
		return ""
	}
}

// cellNumber 读整数列（驱动可能给出 int64 / []byte 数字串）。
func cellNumber(v any) (int, bool) {
	switch n := v.(type) {
	case int64:
		return int(n), true
	case int:
		return n, true
	case float64:
		return int(n), true
	case []byte:
		var i int
		_, err := fmt.Sscanf(string(n), "%d", &i)
		return i, err == nil
	}
	return 0, false
}

// cellBool 读布尔列：SQLite 回 INTEGER 0/1，PostgreSQL 回 bool。
func cellBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int64:
		return t != 0
	case int:
		return t != 0
	default:
		return false
	}
}

// cellTime 读 RFC3339 时间列。
func cellTime(v any) time.Time {
	s := cellString(v)
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts
	}
	return time.Time{}
}

// 编译期断言：适配器实现 iamlocal 的两个持久化端口形状。
var _ iamlocal.AccountStore = iamAccountStore{}
var _ iamlocal.APIKeyStore = iamAccountStore{}

// wireIAMAccountStore 判定并装配 C26 的身份持久化（账号 + API 密钥）。
//
// 判据只有一条且与旧C27/旧C51 的适配器共用（storeSurvivesProcess）：
// **库是不是随进程消亡**。`:memory:` 是演练态（未安装），内存 map 与
// 内存库同生共死，落库不改变任何事实，不装；其余（文件 SQLite、
// PostgreSQL）必须装——init 写下的管理员与签发的密钥都要让 serve 读得到。
//
// 返回具体类型；nil = 演练态，两个端口都不注入。
//
// 判据输入从 Config 换成 StorageFacts：storage.json 的 postgres
// 槽能让进程连上 PostgreSQL 而 Config.SQLitePath 仍是
// `:memory:`——只看 Config 会漏判，而 facts 是 openRDBMS 的唯一结论。
func wireIAMAccountStore(facts StorageFacts, db rdbmscontract.Store) iamAccountStore {
	if storeSurvivesProcess(facts) {
		return iamAccountStore{db: db}
	}
	return iamAccountStore{}
}
