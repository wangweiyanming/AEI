package boot

// C28 脱敏规则台账跨装配实例持久化的端到端判据。
//
// 缺陷形状：业务侧注册的字段级规则只存进程内 + tokenize / hash 的
// HMAC 密钥未注入（确定性弱密钥兜底，安全边界不成立）。可映射性与
// 可比对性 = **规则 + 令牌密钥两半**：规则在 mask_rule_registry（0010），
// 密钥在 dataDir/masking.key——两半必须一起在，缺一半本文件都能抓出来。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	masking "github.com/aei/aei/internal/governance/masking/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedMaskDB 建一个已迁移到 0010 的库文件（对应 aei init）。
func openMigratedMaskDB(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("打开库失败：%v", err)
	}
	if _, err := st.Migrate(context.Background(), rdbmscontract.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关库失败：%v", err)
	}
}

// maskHealthDetail 取 C28 健康面 rules 行的明细。
func maskHealthDetail(sys *System) string {
	for _, c := range sys.Masking.Health().Checks {
		if c.Name == "rules" {
			return c.Detail
		}
	}
	return ""
}

// maskOnce 以固定口径脱敏一次并取字段值与命中记录（判据辅助）。
func maskOnce(t *testing.T, sys *System, field string) (string, []masking.Applied) {
	t.Helper()
	out, err := sys.Masking.Mask(context.Background(),
		map[string]any{field: "13800138000"},
		masking.Policy{Level: masking.LevelPartial, Purpose: masking.PurposeLog})
	if err != nil {
		t.Fatalf("Mask 失败：%v", err)
	}
	m := out.Payload.(map[string]any)
	s, _ := m[field].(string)
	return s, out.AppliedRules
}

// TestMaskRulesSurviveAcrossInstances 写侧（实例一）注册自定义规则，
// 读侧（实例二，冷内存 + 从 masking.key 复钥）必须全部成立：规则
// 生效、注入样串原样存取、跨实例 hash / token 一致（密钥半）。
func TestMaskRulesSurviveAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedMaskDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	if d := maskHealthDetail(sys1); !strings.Contains(d, ",persisted") {
		t.Fatalf("C28 rules 健康行应标 ,persisted，实际 %q", d)
	}

	// 注入样串进 field_path：参数化写入必须原样存取，不拼接。
	injField := "inj'; DROP TABLE mask_rule_registry; --"
	injID, err := sys1.Masking.RegisterRule(ctx, masking.Rule{
		FieldPath: injField, Strategy: masking.StrategyRedact})
	if err != nil {
		t.Fatalf("注册（注入样串）失败：%v", err)
	}
	// tokenize 策略：跨实例 token 一致性要靠它（mask/hash 之外第三种形态）。
	tokID, err := sys1.Masking.RegisterRule(ctx, masking.Rule{
		FieldPath: "contact", Strategy: masking.StrategyTokenize})
	if err != nil {
		t.Fatalf("注册（tokenize）失败：%v", err)
	}
	// 写侧生效基线 + 记录两半齐备时的 hash / token 值。
	injVal, _ := maskOnce(t, sys1, injField)
	if injVal != "[redacted]" {
		t.Fatalf("注册后注入样串字段必须被脱敏，实得 %q", injVal)
	}
	tokVal, _ := maskOnce(t, sys1, "contact")
	if !strings.HasPrefix(tokVal, "tok_") {
		t.Fatalf("tokenize 输出形状不符：%q", tokVal)
	}
	// 内置 hash 规则（amount）：可比对性的主判据载体。
	hashVal1, _ := maskOnce(t, sys1, "amount")
	if !strings.HasPrefix(hashVal1, "msk_") {
		t.Fatalf("hash 输出形状不符：%q", hashVal1)
	}
	// 两半的密钥一半必须落盘。
	if _, err := os.Stat(filepath.Join(dir, "masking.key")); err != nil {
		t.Fatalf("脱敏令牌密钥文件必须落盘：%v", err)
	}

	// 实例二：冷内存 + 从 masking.key 复钥 + 从 0010 台账重建。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	// 规则半：注册的规则活过进程。
	if sens, _ := sys2.Masking.IsSensitive(ctx, injField); !sens {
		t.Fatal("注册的规则必须活过进程（IsSensitive 仍 false）")
	}
	gotInj, applied := maskOnce(t, sys2, injField)
	if gotInj != "[redacted]" {
		t.Fatalf("跨实例脱敏必须生效，实得 %q", gotInj)
	}
	found := false
	for _, a := range applied {
		if a.RuleID == injID {
			found = true
		}
	}
	if !found {
		t.Fatalf("命中记录必须指向重建的规则 %s，实得 %+v", injID, applied)
	}
	// 密钥半：同一值 + 同一密钥 → 同一 hash / token，跨实例可比对。
	hashVal2, _ := maskOnce(t, sys2, "amount")
	if hashVal2 != hashVal1 {
		t.Fatalf("hash 跨实例必须一致（可比对性 = 规则 + 密钥两半）：%q vs %q", hashVal1, hashVal2)
	}
	tokVal2, _ := maskOnce(t, sys2, "contact")
	if tokVal2 != tokVal {
		t.Fatalf("token 跨实例必须一致（可映射性 = 规则 + 密钥两半）：%q vs %q", tokVal, tokVal2)
	}
	_ = tokID
	// 台账真相直查：field_path 注入样串原样存取。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	rows, err := maskPersistStore{db: raw}.LoadRules(ctx)
	if err != nil {
		t.Fatalf("直查规则台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	sawInj := false
	for _, r := range rows {
		if r.FieldPath == injField {
			sawInj = true
		}
	}
	if !sawInj {
		t.Fatal("注入样串 field_path 必须原样存取（参数化零拼接）")
	}
}

// TestMaskingKeyBadFileRefusesSilentRekey 判据：masking.key 读得出但内容
// 坏时装配必须拒绝——静默换钥会让既有 token / 摘要全部失配，「可比对」
// 悄悄断掉。反证锚点：把 loadOrCreateMaskingKey 的坏文件分支改成重新
// 生成，本用例红在装配居然成功。
func TestMaskingKeyBadFileRefusesSilentRekey(t *testing.T) {
	// 手动临时目录：New 失败路径不回收已开的库句柄，Windows 上
	// t.TempDir 的 RemoveAll 会因文件锁把测试判红——既有形状，不是
	// 本判据要看的东西，清理失败可忽略。
	dir, err := os.MkdirTemp("", "aei-badmask-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // 失败路径句柄未释放，Windows 下清理失败可忽略
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedMaskDB(t, dbPath)
	if err := os.WriteFile(filepath.Join(dir, "masking.key"), []byte("not-hex!"), 0o600); err != nil {
		t.Fatal(err)
	}
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err == nil {
		if sys != nil {
			sys.Close()
		}
		t.Fatal("密钥文件坏时装配必须拒绝（拒绝静默换钥）")
	}
	if !strings.Contains(err.Error(), "BOOT-503-000") {
		t.Fatalf("错误码应为 BOOT-503-000，实际 %v", err)
	}
}
