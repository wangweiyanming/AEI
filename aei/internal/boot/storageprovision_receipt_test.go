package boot

// 判据：`pg_set` 回执要**逐句可验证**。
//
// 黑盒症状（同事原文）：「切 PG 后立即登录正常，手动重启 serve 后 admin 报
// 401 用户名或口令无效」。回执当时写的是「目标库已迁移到 0031」——
// 读的人理解成「数据（含账号）搬过去了」，于是重启后登不进被当成缺陷报上来，
// 而实际行为从头到尾没变过：`ApplyPG` 只建表结构 + 建首管理员，**账号与
// 业务数据一条都不搬**。
//
// 所以判据不是「文案好看」，而是三件事：
//  1. 说了**不做什么**（不搬迁），且不再出现「目标库已迁移」这种歧义句
//  2. 版本号**由调用方传入**（写死的数字会在下一次迁移后变成谎话）
//  3. 回执与真实结果**同向**：没建管理员就绝不能提「初始口令仅本次显示」，
//     否则操作者会去找一个根本不存在的东西

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

func TestPGSetReceiptSaysWhatItDoesNotDo(t *testing.T) {
	msg := pgSetReceipt("0031", true)

	if !strings.Contains(msg, "schema 已迁移到 0031") {
		t.Fatalf("回执必须说清是 schema 迁移，实得：%s", msg)
	}
	if !strings.Contains(msg, "原有账号与业务数据不搬迁") {
		t.Fatalf("回执必须写明「账号与业务数据不搬迁」——少了这句，切库后看不见旧账号就会被当成缺陷：%s", msg)
	}
	for _, bad := range []string{"目标库已迁移", "数据已迁移", "账号已迁移", "业务数据已迁移"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("回执不得出现歧义句「%s」（它被读成「数据搬过去了」）：%s", bad, msg)
		}
	}
}

func TestPGSetReceiptVersionComesFromCaller(t *testing.T) {
	a := pgSetReceipt("0031", true)
	b := pgSetReceipt("0099", true)
	if !strings.Contains(a, "0031") || strings.Contains(a, "0099") {
		t.Fatalf("版本号必须取调用方给的 0031，不得串到别的版本：%s", a)
	}
	if !strings.Contains(b, "0099") || strings.Contains(b, "0031") {
		t.Fatalf("版本号必须跟着调用方走（写死会在下次迁移后变成谎话）：%s", b)
	}
}

func TestPGSetReceiptMatchesAdminOutcome(t *testing.T) {
	created := pgSetReceipt("0031", true)
	if !strings.Contains(created, "初始口令仅本次显示") {
		t.Fatalf("建了首管理员就必须提示口令只显示一次：%s", created)
	}
	existing := pgSetReceipt("0031", false)
	if !strings.Contains(existing, "未重置口令") {
		t.Fatalf("管理员已存在时要说明没重置口令：%s", existing)
	}
	// 反方向：没建管理员时**不许**提「初始口令仅本次显示」——
	// 那会让操作者去找一个根本没生成的口令。
	if strings.Contains(existing, "初始口令仅本次显示") {
		t.Fatalf("没建管理员却提了初始口令：%s", existing)
	}
	if strings.Contains(existing, "已在新库创建") {
		t.Fatalf("没建管理员却说创建了：%s", existing)
	}
}

// TestPGSetReceiptNeverSaysUseOriginalPassword H-1 就出在这句话上。
//
// 原话是「未重置口令，用原口令登录」。在操作者读来，「原口令」＝**我现在用的
// 这个**；而它实际指的是**那个库当初设定的口令**。两者毫无关系，于是真机上
// 的表现是：预检通过、回执确认已写入、health 200，重启后 admin 登录 401，
// 删 storage.json 回滚才恢复。
//
// 判据两条：不许再出现「用原口令」这种把人推向错动作的表述；必须给出**出路**
// （清空目标库账号 / 回滚），否则操作者知道"不是这个口令"之后仍然无路可走。
func TestPGSetReceiptNeverSaysUseOriginalPassword(t *testing.T) {
	for _, created := range []bool{true, false} {
		msg := pgSetReceipt("0031", created)
		if strings.Contains(msg, "用原口令") {
			t.Fatalf("created=%v：回执不得说「用原口令」——它被读成「用你现在这个」：%s", created, msg)
		}
	}
	existing := pgSetReceipt("0031", false)
	for _, want := range []string{"不是同一个", "清空 iam_accounts", "storage.json"} {
		if !strings.Contains(existing, want) {
			t.Fatalf("管理员已存在时必须指路（缺「%s」）：%s", want, existing)
		}
	}
	// 建了管理员的那一支也不许把话说满：口令是新生成的，不是旧的。
	if created := pgSetReceipt("0031", true); !strings.Contains(created, "不再生效") {
		t.Fatalf("建了新管理员就要说明旧库口令从此作废：%s", created)
	}
}

// TestPGEnsureLoginableProvesReadAndLoginPaths H-1 的结构半边。
//
// 预检原来只做「写完在内存里查一下」，而重启做的是「从库里 Load 回来再验口令」。
// 判据就压在这条缝上：`pgEnsureLoginable` 必须用**重启后会走的那两条路径**
// 证明一次——另一个实例靠 Load 读回来、再用刚给出去的口令走一遍 Authenticate。
//
// 本机没有真 PG（`storageprovision_test.go` 开头已写明），所以这里用 SQLite
// 当「目标库」：它走的是同一个 `iamAccountStore` / `rdbmscontract.Store` 面，
// 能验的是**判据接没接上读路径与登录路径**，不能替代真机验收（H-2 归测试环境）。
func TestPGEnsureLoginableProvesReadAndLoginPaths(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "target", "aei.db")
	openMigratedVaultDB(t, dbPath)
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开目标库：%v", err)
	}
	defer st.Close()
	ctx := context.Background()

	created, secret, err := pgEnsureLoginable(ctx, st)
	if err != nil {
		t.Fatalf("空库上准备管理员：%v", err)
	}
	if !created || secret == "" {
		t.Fatalf("空库必须建首管理员并给出一次性口令：created=%v secret=%q", created, secret)
	}

	// 再跑一次：不许重置口令（目标库可能还有别的部署在用）。
	again, againSecret, err := pgEnsureLoginable(ctx, st)
	if err != nil {
		t.Fatalf("重复执行：%v", err)
	}
	if again || againSecret != "" {
		t.Fatalf("已有 admin 时不得重置口令：created=%v secret=%q", again, againSecret)
	}

	// 独立证一次：全新实例、只靠 Load，用那串口令走站点登录入口。
	svc := iamlocal.New(iamlocal.WithAccountStore(iamAccountStore{db: st}))
	if err := svc.LoadPersisted(ctx); err != nil {
		t.Fatalf("Load：%v", err)
	}
	sess, err := svc.Authenticate(ctx, iam.Credential{
		Type:    iam.CredLocal,
		Payload: map[string]string{"username": defaultAdminUser, "password": secret},
	})
	if err != nil {
		t.Fatalf("回执里给出去的口令必须真的能登录：%v", err)
	}
	if sess.Subject != defaultAdminUser || len(sess.Roles) == 0 {
		t.Fatalf("登录出来的会话不对：%+v", sess)
	}
}
