package boot

// C20 → C23：凭据台账持久化适配器。
//
// 把 C20 的 Store 端口落到 rdbms 契约上。此前凭据与幂等台账只存进程内：
// serve 重启后 Store 过的凭据全部消失——配好的模型 API key、外部系统
// 连接凭据在跨进程口径下从未成立。
//
// 表结构见 migrations/{sqlite,postgres}/0009_credential_registry.up.sql。
// payload 是 StoredCredential 整条 JSON（Prev 递归链整条嵌在里面，不拆
// 行——拆行会让「宽限期内的旧版本」查不回一个完整可解封形），**只有
// 密文与封装件**，明文值与数据密钥明文永不出现在任何序列化结果里。
// 幂等台账 Sum 是 SHA-256 指纹不是内容，落库不违反「明文永不落库」。
// 写入一律走 C23 的参数化 Op，语句零拼接。
//
// 凭据的**可解封性 = 密文 + 主密钥两半**：密文落库由本适配器负责，
// 主密钥跨进程稳定由 loadOrCreateMasterKey 负责（显式密钥优先 →
// dataDir/master.key 单机密钥文件 → 随机生成并落盘；规模化形态迁
// OpenBao / 云 KMS）。只有密文没有主密钥，重启后照样全解不开——
// 两半必须一起在（与旧C36 的「记录 + 密钥」同一条铁律）。

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	vault "github.com/aei/aei/internal/governance/vault/contract"
	"github.com/aei/aei/internal/platform/metrics"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// vaultPersistStore 是 C20 Store 端口在 C23 上的实现。
type vaultPersistStore struct {
	db     rdbmscontract.Store
	badRow loadFailCounter // 坏行跳过进 aei_vault_load_fail_total
}

// 表名是 credential_registry / vault_idempotency：0001 已有一张 V1.x
// 形状的 credentials 表（无 Prev 链、无幂等列），既有迁移不可 ALTER
// ——新表收纳（与 0006 tenant_registry / 0008 signature_registry
// 同一条铁律）。
const (
	tblCredentialRegistry = "credential_registry"
	tblVaultIdempotency   = "vault_idempotency"
)

// credentialsMigration 是凭据表进入迁移序列的版本号。
//
// 0009 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const credentialsMigration = "0001"

// 编译期断言：适配器实现 C20 的持久化端口形状。
var _ vault.Store = vaultPersistStore{}

// UpsertCredential 覆盖写一条凭据（Store / Rotate / Revoke 共用：
// 同 ref 冲突只更新业务列，Prev 递归链整条随 payload 覆盖）。
func (s vaultPersistStore) UpsertCredential(ctx context.Context, c vault.StoredCredential) error {
	if err := storeNeedsMigration(ctx, s.db, credentialsMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblCredentialRegistry,
		ConflictKeys: []string{"ref"},
		Values: map[string]any{
			"ref":        c.Ref,
			"payload":    string(payload),
			"tenant_id":  PlatformTenant, // 凭据是部署资产
			"created_at": c.LeaseUntil.UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// SaveIdempotency 记幂等台账（同键覆盖——幂等键是「同一个动作只发生
// 一次」的锚，台账里的最新一条就是唯一真相）。
func (s vaultPersistStore) SaveIdempotency(ctx context.Context, key string,
	e vault.IdempotencyEntry) error {
	if err := storeNeedsMigration(ctx, s.db, credentialsMigration); err != nil {
		return err
	}
	_, err := s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: tblVaultIdempotency,
		ConflictKeys: []string{"idempotency_key"},
		Values: map[string]any{
			"idempotency_key": key,
			"version":         e.Version,
			"ref":             e.Ref,
			"sum":             e.Sum,
			"tenant_id":       PlatformTenant,
			"created_at":      timeNow().UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// LoadCredentials 全量读出凭据（按写入序）。坏行跳过——一条坏行的
// 代价是少一个可解封凭据（Resolve 如实回报 ref 不存在），不是整个
// serve 拒起；泄漏到日志的只有 ref 与行号，永不打印 payload。
// 跳过不静默：每跳一次进 aei_vault_load_fail_total（见 loadfail.go
// 的口径对齐说明）。
func (s vaultPersistStore) LoadCredentials(ctx context.Context) ([]vault.StoredCredential, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < credentialsMigration {
		// 凭据表还不存在（init 前窗口）：空集是诚实状态。
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT ref, payload FROM " + tblCredentialRegistry + " ORDER BY seq",
	})
	if err != nil {
		return nil, err
	}
	out := make([]vault.StoredCredential, 0, len(rows.Rows))
	for _, r := range rows.Rows {
		var c vault.StoredCredential
		if err := json.Unmarshal([]byte(cellString(r["payload"])), &c); err != nil {
			s.badRow.note()
			continue
		}
		if c.Ref == "" || len(c.Ciphertext) == 0 {
			s.badRow.note()
			continue
		}
		if c.Ref != cellString(r["ref"]) {
			s.badRow.note()
			continue // 行键与 payload 自述不符：以行键为准判坏行跳过
		}
		out = append(out, c)
	}
	return out, nil
}

// LoadIdempotency 全量读出幂等台账（空键 / 空 ref 是坏行跳过——
// 载入后既命中不了重放、也判不出换内容，只会占位；跳过进
// aei_vault_load_fail_total，与 LoadCredentials 同口径）。
func (s vaultPersistStore) LoadIdempotency(ctx context.Context) (map[string]vault.IdempotencyEntry, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < credentialsMigration {
		return map[string]vault.IdempotencyEntry{}, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT idempotency_key, version, ref, sum FROM " + tblVaultIdempotency,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]vault.IdempotencyEntry, len(rows.Rows))
	for _, r := range rows.Rows {
		k := cellString(r["idempotency_key"])
		if k == "" {
			s.badRow.note()
			continue
		}
		e := vault.IdempotencyEntry{
			Version: cellString(r["version"]),
			Ref:     cellString(r["ref"]),
			Sum:     cellString(r["sum"]),
		}
		if e.Version == "" || e.Ref == "" || e.Sum == "" {
			s.badRow.note()
			continue
		}
		out[k] = e
	}
	return out, nil
}

// loadOrCreateMasterKey 主密钥的单机持久化（C20 的第二半）。
//
// 优先级：显式密钥（MasterKeyHex / AEI_MASTER_KEY，运维口径）→
// dataDir/master.key（存在则复用——既有凭据可解封的前提）→
// crypto/rand 生成并落盘（0600）。**读得出但内容坏的文件拒绝静默
// 换钥**——换钥会让既有凭据全部解不开，这件事必须让人看见，而不是
// 默默生成一把新的把旧密文全废掉。
//
// 为什么是文件而不是库表：主密钥明文进业务库等于把「所有凭据的根」
// 放在每天跑备份导出的地方；专用权限文件的最小面比库表小。规模化
// 形态迁 OpenBao / 云 KMS（契约注释已留位）。DataDir 为空的极简演练
// 态不落盘（退回纯内存密钥，与旧行为一致——不往 cwd 里撒密钥文件）。
func loadOrCreateMasterKey(cfg Config) ([]byte, error) {
	if k, ok := cfg.explicitMasterKey(); ok {
		return k, nil
	}
	if cfg.DataDir == "" {
		return cfg.decodedKey(), nil
	}
	path := filepath.Join(cfg.DataDir, "master.key")
	// 读分支三态分诊：
	//   - 读得出 → 复用（坏内容拒绝静默换钥，既有判据不变）
	//   - **不存在**（fs.ErrNotExist）→ 新部署的唯一诚实形态，生成落盘
	//   - 其余读错（权限/IO/占用）→ fail-closed 拒起：此前任何读错都
	//     落入「生成+覆盖写」分支，权限读错即静默换钥——既有凭据
	//     全部解不开这件事必须让人看见，而不是默默换一把新的
	raw, rerr := os.ReadFile(path)
	switch {
	case rerr == nil:
		if k, err := decodeHex(strings.TrimSpace(string(raw))); err == nil && len(k) == 32 {
			return k, nil
		}
		// 坏文件：拒绝静默换钥（换钥 = 既有凭据全部作废）。
		return nil, os.ErrInvalid
	case errors.Is(rerr, fs.ErrNotExist):
		k := cfg.decodedKey()
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			return nil, err
		}
		// 写不进去就报错退出，绝不让 serve 带着一把「重启即丢」的钥匙
		// 起来——那会把先库后内存的凭据台账悄悄退回 memory-only。
		if err := os.WriteFile(path, []byte(hex.EncodeToString(k)), 0o600); err != nil {
			return nil, err
		}
		return k, nil
	default:
		return nil, fmt.Errorf("master.key 读不出来（%w）：拒绝静默换钥", rerr)
	}
}

// vaultUnmigrated 判定是否「库未迁移到组件表」的窗口（aei init 先装配
// 后迁移）。装配期的预置写入拿它区分「诚实窗口」与「库真坏」——前者
// 告警继续，后者 fail-closed 拒起。
func vaultUnmigrated(err error) bool {
	var target errUnmigratedDB
	return errors.As(err, &target)
}

// wireVaultStore 判定并装配 C20 的凭据台账持久化。
//
// 与 wireSignoffStore 同一条纪律：库随进程消亡的演练态不注入——
// 注入了只会把「重启即丢」包装成每次写入失败。
func wireVaultStore(facts StorageFacts, db rdbmscontract.Store, reg metrics.Registry) vaultPersistStore {
	if storeSurvivesProcess(facts) {
		return vaultPersistStore{db: db, badRow: newLoadFailCounter(reg, "vault")}
	}
	return vaultPersistStore{}
}
