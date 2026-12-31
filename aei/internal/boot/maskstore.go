package boot

// C28 → C23：脱敏规则台账持久化适配器。
//
// 把 C28 的 Store 端口落到 rdbms 契约上。此前业务侧经 RegisterRule
// 注册的字段级规则只存进程内——serve 重启后配好的脱敏规则全部消失，
// 安强制项「脱敏」的配置面在跨进程口径下从未成立。
//
// 表结构见 migrations/{sqlite,postgres}/0010_mask_rule_registry.up.sql。
// 表名是 mask_rule_registry：0001 已有一张 V1.x 形状的 masking_rules
// 旧表（当时 C28 纯内存、表从未被写入），既有迁移不可 ALTER——新表
// 收纳（与 0006/0008/0009 同一条铁律）。payload 是 Rule 整条 JSON
// （Params map 整份嵌在里面，不拆列）。内置规则（msk-builtin-*）每次
// 启动自灌、静态幂等，不经本适配器。写入一律走 C23 的参数化 Op，
// 语句零拼接。
//
// tokenize / hash 的可映射性与可比对性 = **规则 + 令牌密钥两半**：
// 规则落库由本适配器负责，HMAC 密钥（tokenKey）跨进程稳定由
// loadOrCreateMaskingKey 负责（dataDir/masking.key 单机密钥文件）。
// 只有规则没有稳定密钥，重启后同一值得到不同摘要、「可比对」照样
// 不成立——两半必须一起在（与旧C36/C20 同一条铁律）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	masking "github.com/aei/aei/internal/governance/masking/contract"
	"github.com/aei/aei/internal/platform/metrics"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// maskPersistStore 是 C28 Store 端口在 C23 上的实现。
type maskPersistStore struct {
	db     rdbmscontract.Store
	badRow loadFailCounter // 坏行跳过进 aei_mask_load_fail_total
}

// maskRulesMigration 是脱敏规则表进入迁移序列的版本号。
//
// 0010 建的表：库还没初始化到这一版时空集是诚实状态（aei init 先装配
// 后迁移的窗口）；已走到这一版却读不出表，才是库的真问题。
const maskRulesMigration = "0001"

// 编译期断言：适配器实现 C28 的持久化端口形状。
var _ masking.Store = maskPersistStore{}

// SaveRule 覆盖写一条规则（同 rule_id 冲突只更新业务列）。
func (s maskPersistStore) SaveRule(ctx context.Context, r masking.Rule) error {
	if err := storeNeedsMigration(ctx, s.db, maskRulesMigration); err != nil {
		return err
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind: rdbmscontract.OpUpsert, Table: "mask_rule_registry",
		ConflictKeys: []string{"rule_id"},
		Values: map[string]any{
			"rule_id":    r.ID,
			"field_path": r.FieldPath,
			"payload":    string(payload),
			"tenant_id":  PlatformTenant, // 脱敏规则是平台级安全强制配置（Rule 无租户维度）
			"created_at": timeNow().UTC().Format(time.RFC3339),
		},
	}}})
	return err
}

// LoadRules 按写入序全量读出。坏行跳过——一条坏行的代价是一条规则
// 不生效（Mask 对该字段按漏规则处理，IsSensitive 如实回报不敏感），
// 不是整个 serve 拒起。行键与 payload 自述不符的也判坏行：以行键为
// 准，绝不把 field_path 对不上的规则灌进 byPath。跳过不静默：每跳
// 一次进 aei_mask_load_fail_total（见 loadfail.go 的口径对齐说明）。
func (s maskPersistStore) LoadRules(ctx context.Context) ([]masking.Rule, error) {
	ver, migrated, err := readSchemaVersion(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if !migrated || ver < maskRulesMigration {
		// 规则表还不存在（init 前窗口）：空集是诚实状态。
		return nil, nil
	}
	rows, err := s.db.Query(ctx, rdbmscontract.QueryRequest{
		Statement: "SELECT rule_id, field_path, payload FROM mask_rule_registry ORDER BY seq",
	})
	if err != nil {
		return nil, err
	}
	out := make([]masking.Rule, 0, len(rows.Rows))
	for _, row := range rows.Rows {
		var r masking.Rule
		if err := json.Unmarshal([]byte(cellString(row["payload"])), &r); err != nil {
			s.badRow.note()
			continue
		}
		if r.ID == "" || r.FieldPath == "" {
			s.badRow.note()
			continue
		}
		if r.ID != cellString(row["rule_id"]) || r.FieldPath != cellString(row["field_path"]) {
			s.badRow.note()
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// loadOrCreateMaskingKey tokenize / hash 的 HMAC 密钥单机持久化
// （C28 的密钥半）。
//
// dataDir/masking.key 存在则复用（既有 token / 摘要可比对的前提），
// 不存在则 crypto/rand 生成并落盘（0600）。**读得出但内容坏：拒绝
// 静默换钥**——换钥会让既有 token 与摘要全部失配，「可比对」悄悄断
// 掉，这件事必须让人看见，而不是默默生成一把新的。DataDir 为空的
// 极简演练态返回 nil（不注入，退回实现的确定性兜底密钥——不往 cwd
// 里撒密钥文件）。
//
// 为什么是文件而不是库表：HMAC 密钥明文进业务库等于把「所有脱敏
// token 的根」放在每天跑备份导出的地方；专用权限文件的最小面比库表
// 小。规模化形态迁 C20 凭据库的受控封存（契约注释已留位）。
func loadOrCreateMaskingKey(dataDir string) ([]byte, error) {
	if dataDir == "" {
		return nil, nil
	}
	path := filepath.Join(dataDir, "masking.key")
	// 读分支三态分诊：
	//   - 读得出 → 复用（坏内容拒绝静默换钥，既有判据不变）
	//   - **不存在** → 新部署的唯一诚实形态，生成落盘
	//   - 其余读错 → fail-closed 拒起：此前任何读错都落入「生成+
	//     覆盖写」分支，权限读错即静默换钥——既有 token 与摘要
	//     全部失配这件事必须让人看见
	raw, rerr := os.ReadFile(path)
	switch {
	case rerr == nil:
		if k, err := decodeHex(strings.TrimSpace(string(raw))); err == nil && len(k) == 32 {
			return k, nil
		}
		// 坏文件：拒绝静默换钥（换钥 = 既有 token / 摘要全部失配）。
		return nil, os.ErrInvalid
	case errors.Is(rerr, fs.ErrNotExist):
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			// 随机源不可用宁可拒启：拿一把坏密钥脱敏，比对面静默断掉。
			return nil, err
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, err
		}
		// 写不进去就报错退出，绝不让 serve 带着一把「重启即换」的密钥
		// 起来——那会把规则台账的跨进程成立悄悄退回 memory-only。
		if err := os.WriteFile(path, []byte(hex.EncodeToString(k)), 0o600); err != nil {
			return nil, err
		}
		return k, nil
	default:
		return nil, fmt.Errorf("masking.key 读不出来（%w）：拒绝静默换钥", rerr)
	}
}

// wireMaskStore 判定并装配 C28 的脱敏规则台账持久化。
//
// 与 wireVaultStore 同一条纪律：库随进程消亡的演练态不注入——
// 注入了只会把「重启即丢」包装成每次写入失败。
func wireMaskStore(facts StorageFacts, db rdbmscontract.Store, reg metrics.Registry) maskPersistStore {
	if storeSurvivesProcess(facts) {
		return maskPersistStore{db: db, badRow: newLoadFailCounter(reg, "mask")}
	}
	return maskPersistStore{}
}
