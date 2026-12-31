package boot_test

// 判据：C11 的本地经验包有了入口。
//
// 这一处此前是台账里的一行（`c16.pkg-local`：本地库恒空、全仓没有一处写它）。
// 补入口之后要守四件事，每一条都能被反证打红：
//  1. **合规包真的被读到**（`Fetch(mode=local)` 拿得到，sha256 与文件一致）；
//  2. **坏包跳过而不拒起**，但必须点名到文件与原因（数得出来也要说得清）；
//  3. **同名拒绝覆盖**：系统库有同名包时本地那份不可见——启动时判，运行期也判；
//  4. 目录不存在是**空态**，不是故障。
//
// 走的是真装配（`boot.New` 扫目录）+ 真 C11 调用（`PkgRepo.Fetch`），
// 不直调 loader：直调测的是函数，装配测的是"这条通道通不通"。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aei/aei/internal/boot"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// localPkgDir 造一个 `<dataDir>/packages/` 目录并返回数据目录。
func localPkgDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "packages"), 0o755); err != nil {
		t.Fatalf("建包目录失败：%v", err)
	}
	return dir
}

// writeLocalPkg 写一个包文件（内容由调用方给，可以是坏 JSON）。
func writeLocalPkg(t *testing.T, dataDir, rel, body string) string {
	t.Helper()
	p := filepath.Join(dataDir, "packages", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("建子目录失败：%v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("写包文件失败：%v", err)
	}
	return p
}

// localPkgJSON 一个合规的最小包（带 prompts 与 rules，便于断言"内容真的被读到了"）。
func localPkgJSON(name, version string) string {
	return `{
	  "name": "` + name + `",
	  "domain": "finance",
	  "version": "` + version + `",
	  "description": "本地包判据用",
	  "prompts": {"judge": "请判断：{{input}}"},
	  "rules": [{"condition": "amount > 1000", "conclusion": "需复核", "confidence": 0.8}],
	  "triggers": [{"keyword": "报销"}]
	}`
}

// newSystemWithPkgs 用给定数据目录装配（目录里的包会在装配期被扫到）。
func newSystemWithPkgs(t *testing.T, dataDir string) *boot.System {
	t.Helper()
	sys, err := boot.New(boot.Config{DataDir: dataDir, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败（本地包不该让系统起不来）：%v", err)
	}
	t.Cleanup(sys.Close)
	return sys
}

// migratedDBForTest 造一个已迁移的库文件（等价于 `aei init` 跑过迁移）。
//
// 与 `seed_persist_test.go` 里的 `migratedSQLite` 同一件事，但那份在 `package boot`
// 内部测试里，外部测试包用不到——复制四行比导出它更省事，也更不容易被误用。
func migratedDBForTest(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "aei.db")
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("打开库失败：%v", err)
	}
	if _, err := st.Migrate(context.Background(), rdbmscontract.MigrateRequest{}); err != nil {
		st.Close()
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关库失败：%v", err)
	}
	return dbPath
}

// TestLocalPackageIsLoadedAndReadable：合规包被读到，且内容逐字对得上。
func TestLocalPackageIsLoadedAndReadable(t *testing.T) {
	dir := localPkgDir(t)
	path := writeLocalPkg(t, dir, "finance/reimb@1.0.json", localPkgJSON("reimb", "1.0"))
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 1 {
		t.Fatalf("应有 1 个本地包被加载，实得 %d：%+v", len(rep.Loaded), rep)
	}
	// sha256 必须与文件字节一致：这一版的产品口径是"不验签、但记摘要"，
	// 摘要算错了，"记了"就等于没记。
	raw, _ := os.ReadFile(path)
	want := sha256.Sum256(raw)
	if rep.Loaded[0].SHA256 != hex.EncodeToString(want[:]) {
		t.Fatalf("sha256 与文件不一致：%s vs %s", rep.Loaded[0].SHA256, hex.EncodeToString(want[:]))
	}
	if rep.Loaded[0].File != "finance/reimb@1.0.json" {
		t.Fatalf("报告里应给相对路径，实得 %q", rep.Loaded[0].File)
	}

	p, err := sys.L2.PkgRepo.Fetch(context.Background(), "finance/reimb@1.0", pkg.ModeLocal)
	if err != nil {
		t.Fatalf("按引用取本地包失败：%v", err)
	}
	if p.Prompts["judge"] != "请判断：{{input}}" {
		t.Fatalf("包内容没被完整读到：%+v", p.Prompts)
	}
	if p.Source != pkg.ModeLocal {
		t.Fatalf("取到的包应标 ModeLocal，实得 %q", p.Source)
	}
}

// TestLocalPackageBadJSONIsSkippedNotFatal：坏 JSON 跳过、装配照常、原因点名到文件。
func TestLocalPackageBadJSONIsSkippedNotFatal(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "bad.json", `{"name": "x", `)
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 0 {
		t.Fatalf("坏 JSON 不该被加载：%+v", rep.Loaded)
	}
	if len(rep.Skipped) != 1 {
		t.Fatalf("应有 1 条跳过，实得 %d：%+v", len(rep.Skipped), rep.Skipped)
	}
	if rep.Skipped[0].File != "bad.json" {
		t.Fatalf("跳过记录应点名文件，实得 %q", rep.Skipped[0].File)
	}
	if !strings.Contains(rep.Skipped[0].Reason, "JSON") {
		t.Fatalf("原因应说清是 JSON 解不开，实得 %q", rep.Skipped[0].Reason)
	}
}

// TestLocalPackageInvalidIsSkipped：不合规的包（版本 latest）跳过，理由是包自己的规则。
func TestLocalPackageInvalidIsSkipped(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "latest.json", localPkgJSON("reimb", "latest"))
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 0 || len(rep.Skipped) != 1 {
		t.Fatalf("版本 latest 必须被拒：%+v", rep)
	}
	// 校验走的是 C11 自己的 Validate，不另写一套——所以原因里应有它的话。
	if !strings.Contains(rep.Skipped[0].Reason, "包不合规") {
		t.Fatalf("原因应是「包不合规」，实得 %q", rep.Skipped[0].Reason)
	}
}

// TestLocalPackageRefusesToShadowSystemPackage：同名时本地不可见（拒绝覆盖）。
//
// 这条不是洁癖：C11 的 `List` 在混合模式下**本地优先**，所以能放一个本地包
// 顶掉系统包——那等于一个文件就能改线上行为。这一版选择"系统库永远赢"。
func TestLocalPackageRefusesToShadowSystemPackage(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "dup.json", localPkgJSON("reimb", "1.0"))
	sys := newSystemWithPkgs(t, dir)
	ctx := context.Background()

	// 先让系统库有同名包：走 C11 的 Publish（受治理的写路径）。
	if _, err := sys.L2.PkgRepo.Publish(ctx, pkg.PublishRequest{
		Mode:           pkg.ModeSystem,
		IdempotencyKey: "v291-dup-publish",
		Package: pkg.Package{
			Name: "reimb", Domain: "finance", Version: "1.0",
			Description: "系统库版本",
		},
	}); err != nil {
		t.Fatalf("系统库发布失败：%v", err)
	}

	// 装配期已经加载过本地那份；运行期再取必须被挡住。
	if _, err := sys.L2.PkgRepo.Fetch(ctx, "finance/reimb@1.0", pkg.ModeLocal); err == nil {
		t.Fatal("系统库已有同名包时，本地包不该还能取到——一个文件就能改线上行为")
	}
	// 系统库那份仍然正常。
	if _, err := sys.L2.PkgRepo.Fetch(ctx, "finance/reimb@1.0", pkg.ModeSystem); err != nil {
		t.Fatalf("系统库自己的包被挡住了：%v", err)
	}
	// 列表里也不该出现本地那条（否则界面上"有两个同名的"）。
	metas, err := sys.L2.PkgRepo.List(ctx, pkg.ModeLocal, "")
	if err != nil {
		t.Fatalf("列本地包失败：%v", err)
	}
	if len(metas) != 0 {
		t.Fatalf("同名时本地列表应为空，实得 %+v", metas)
	}
}

// TestLocalPackageHiddenWhenSystemAppearsLater：系统包是后来发布的，本地那份也要立刻失效。
//
// 这条专门打"只靠启动时快照"的实现：启动那一刻系统库是空的，快照里本地是合法的；
// 之后 Publish 进来，如果运行时不再问一次，本地就会一直盖着系统包。
func TestLocalPackageHiddenWhenSystemAppearsLater(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "late.json", localPkgJSON("late", "2.0"))
	sys := newSystemWithPkgs(t, dir)
	ctx := context.Background()

	// 启动时：本地可见。
	if _, err := sys.L2.PkgRepo.Fetch(ctx, "finance/late@2.0", pkg.ModeLocal); err != nil {
		t.Fatalf("启动时本地包应可见：%v", err)
	}
	// 系统库后来发布同名包。
	if _, err := sys.L2.PkgRepo.Publish(ctx, pkg.PublishRequest{
		Mode:           pkg.ModeSystem,
		IdempotencyKey: "v291-late-publish",
		Package: pkg.Package{
			Name: "late", Domain: "finance", Version: "1.0",
			Description: "后到的系统库版本",
		},
	}); err != nil {
		t.Fatalf("系统库发布失败：%v", err)
	}
	// 本地那份必须立刻不可见：拒绝覆盖在两种时序下都成立。
	if _, err := sys.L2.PkgRepo.Fetch(ctx, "finance/late@2.0", pkg.ModeLocal); err == nil {
		t.Fatal("系统库后发布了同名包，本地那份仍可见——说明只判了启动快照")
	}
}

// TestLocalPackageSkippedAtScanWhenSystemAlreadyHasIt：启动那一刻系统库已有同名包时，
// 本地那份**在扫描阶段就被跳过**，并且跳过记录里说清是被系统库挡的。
//
// 与上一条是两个时点：上一条打"先本地后系统"，这一条打"先系统后本地"。
// 两条都要有——只判一个时点，"拒绝覆盖"就只在一种时序下成立。
func TestLocalPackageSkippedAtScanWhenSystemAlreadyHasIt(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "dup.json", localPkgJSON("dup", "1.0"))
	// 用文件库：系统库要活过一次装配（内存库随进程消亡，第二次装配就空了）。
	// 而且必须是**已迁移**的库——「先装配后迁移」形态下 0029 三张表还不存在，
	// Publish 会以 PKG-409-003 拒写（这条在装机侧是正常的，在判据里就是夹具错）。
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	dbPath := migratedDBForTest(t, dir)

	first, err := boot.New(boot.Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("第一次装配失败：%v", err)
	}
	if _, err := first.L2.PkgRepo.Publish(context.Background(), pkg.PublishRequest{
		Mode:           pkg.ModeSystem,
		IdempotencyKey: "v291-scan-dup",
		Package: pkg.Package{
			Name: "dup", Domain: "finance", Version: "1.0", Description: "系统库版本",
		},
	}); err != nil {
		first.Close()
		t.Fatalf("发布系统包失败：%v", err)
	}
	first.Close()

	// 第二次装配：系统库恢复出同名包，本地那份应在扫描阶段被拒。
	second, err := boot.New(boot.Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("第二次装配失败：%v", err)
	}
	defer second.Close()

	rep := second.LocalPackages()
	if len(rep.Loaded) != 0 {
		t.Fatalf("系统库已有同名包时本地不该被加载：%+v", rep.Loaded)
	}
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0].Reason, "不得覆盖") {
		t.Fatalf("跳过记录应说清是被系统库挡的：%+v", rep.Skipped)
	}
}

// TestLocalPackageDirMissingIsEmptyState：目录不存在是空态，不是故障。
func TestLocalPackageDirMissingIsEmptyState(t *testing.T) {
	dataDir := t.TempDir() // 不建 packages/
	sys := newSystemWithPkgs(t, dataDir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 0 || len(rep.Skipped) != 0 {
		t.Fatalf("缺目录应是干净的空态，实得 %+v", rep)
	}
	if !rep.Scanned {
		t.Fatal("扫过与没扫过要说得出区别：Scanned 应为 true")
	}
	// 目录也不该被自动创建：建了等于承诺"放这里就行"，而真正的约定是部署方按需创建。
	if _, err := os.Stat(filepath.Join(dataDir, "packages")); !os.IsNotExist(err) {
		t.Fatalf("装配层不该替部署方建目录（err=%v）", err)
	}
}

// TestLocalPackageNonJSONIgnored：目录里的非 JSON 文件不算"被跳过"。
//
// 包目录里放个 README 是正常事。把它算成"跳过"，doctor 的数字会常年虚高，
// 而虚高的数字等于没有数字。
func TestLocalPackageNonJSONIgnored(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "README.md", "# 这里是包目录\n")
	writeLocalPkg(t, dir, "finance/ok@1.0.json", localPkgJSON("ok", "1.0"))
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Skipped) != 0 {
		t.Fatalf("README 不该算跳过：%+v", rep.Skipped)
	}
	if len(rep.Loaded) != 1 {
		t.Fatalf("应只加载 1 个包，实得 %+v", rep.Loaded)
	}
}

// TestLocalPackageReportIsCopy：报告是拷贝，"拿到之后台账又变了"不该影响已有结论。
func TestLocalPackageReportIsCopy(t *testing.T) {
	dir := localPkgDir(t)
	writeLocalPkg(t, dir, "a.json", localPkgJSON("a", "1.0"))
	sys := newSystemWithPkgs(t, dir)

	first := sys.LocalPackages()
	if len(first.Loaded) != 1 {
		t.Fatalf("前置条件不成立：%+v", first)
	}
	first.Loaded[0].SHA256 = "被改过"
	if again := sys.LocalPackages(); again.Loaded[0].SHA256 == "被改过" {
		t.Fatal("报告必须是拷贝：调用方改它不该影响下一次读数")
	}
	if _, err := json.Marshal(first); err != nil {
		t.Fatalf("报告应可序列化：%v", err)
	}
}
