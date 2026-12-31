package boot

// C26 账号跨装配实例持久化的端到端判据。
//
// 缺陷形状：`aei init` 建的首个管理员与 `aei serve` 的登录校验是两个
// 进程，账号只存在内存里时管理员在 serve 进程里恒 401。这里用同一
// 个库文件装配两个 System 实例（各自独立的连接池与内存 map）替代
// 「两个进程」；真跨进程的判据由安装包验收（rv_v230）完成。
//
// 库由真迁移脚本建出（AEI_MIGRATIONS_DIR 指向仓内 migrations/sqlite），
// 不是手工造表——迁移脚本写错只有走真迁移才抓得到。

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// TestIAMAccountsSurviveAcrossInstances 写侧（实例一）建账号，读侧
// （实例二）认证成功——写侧与读侧必须跨装配边界见过面。
func TestIAMAccountsSurviveAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	dbPath := filepath.Join(dir, "data", "aei.db")

	// 预置一个已迁移的库：对应 `aei init` 在 Install 步骤里跑的那次迁移。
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

	ctx := context.Background()
	const adminPwd = "P@ss-Init-2026"

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	// defer 兜底：断言失败走 Goexit 时也必须释放文件句柄
	// （Windows 上句柄不放手，TempDir 都清不掉）。
	defer sys1.Close()
	// 健康态必须把持久化状态说出来（memory-only 是「配了没生效」的形状）。
	detail := ""
	for _, c := range sys1.IAM.Health().Checks {
		if c.Name == "store" {
			detail = c.Detail
		}
	}
	if !strings.Contains(detail, "persisted") {
		t.Fatalf("C26 store 健康行应标 persisted，实际 %q", detail)
	}
	if err := sys1.IAM.CreateAccount(ctx, "admin", adminPwd, "default", []string{"tenant_admin"}); err != nil {
		t.Fatalf("建管理员失败：%v", err)
	}
	if err := sys1.IAM.RegisterAccount(ctx, "user01", "P@ss-User-01", "default", []string{"operator"}); err != nil {
		t.Fatalf("注册失败：%v", err)
	}
	if err := sys1.IAM.GrantRole(ctx, "admin", "security_admin"); err != nil {
		t.Fatalf("授予角色失败：%v", err)
	}
	if err := sys1.IAM.Disable(ctx, "user01"); err != nil {
		t.Fatalf("停用失败：%v", err)
	}
	// 实例二的边界判据不在「另一个进程」而在「另一份冷内存」：
	// LoadPersisted 在 New 里把一张空 map 从库里填起来——serve 进程
	// 读到的就是这份数据。真跨进程判据由安装包验收（rv_v230）完成。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()

	sess, err := sys2.IAM.Authenticate(ctx, iamcontract.Credential{Type: iamcontract.CredLocal,
		Payload: map[string]string{"username": "admin", "password": adminPwd}})
	if err != nil {
		t.Fatalf("管理员在第二个实例里应能登录（P0 的核心判据）：%v", err)
	}
	if !hasRole(sess.Roles, "tenant_admin") || !hasRole(sess.Roles, "security_admin") {
		t.Fatalf("角色应随账号持久化，实际 %v", sess.Roles)
	}

	// 停用位也要跨实例：被停用的主体在实例二里同样不可认证。
	if _, err := sys2.IAM.Authenticate(ctx, iamcontract.Credential{Type: iamcontract.CredLocal,
		Payload: map[string]string{"username": "user01", "password": "P@ss-User-01"}}); err == nil {
		t.Fatal("被停用主体应认证失败")
	} else if e, ok := aerrors.As(err); !ok || e.Code != iamcontract.ErrDisabled.Code {
		t.Fatalf("应报 IAM-409-003，实际 %v", err)
	}

	// 已存在用户名的注册在第二个实例里同样拒绝。
	if err := sys2.IAM.RegisterAccount(ctx, "user01", "another-pwd", "default", nil); err == nil {
		t.Fatal("已存在用户名不应再建")
	} else if e, ok := aerrors.As(err); !ok || e.Code != iamcontract.ErrAccountExists.Code {
		t.Fatalf("应报已存在，实际 %v", err)
	}
}

// TestBootOnUnmigratedFileDB 全新库（init 进程装配先于迁移）必须能装配——
// 空账号集此刻是诚实状态，不是故障。建管理员发生在迁移之后（Install 的
// 步骤顺序），这里不替那条链做断言。
func TestBootOnUnmigratedFileDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	sys, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("全新文件库上装配应成功（aei init 先装配后迁移）：%v", err)
	}
	defer sys.Close()
	if sys.IAM.HasAccount("admin") {
		t.Fatal("全新库不该有账号")
	}
}

func hasRole(roles []string, want string) bool {
	for _, r := range roles {
		if r == want {
			return true
		}
	}
	return false
}
