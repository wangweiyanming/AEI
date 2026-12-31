package boot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	insp "github.com/aei/aei/internal/delivery/installer/contract"
	"github.com/aei/aei/internal/platform/health"
)

// newInsSys 构造一套单机形态的整机装配。
//
// 关闭动作挂在这里而不是每条测试各写一句 defer：整机装配会打开
// audit.wal / decision.wal 等文件句柄，漏关一条就会在 t.TempDir() 清理时
// 报"文件被另一个进程占用"——那看起来像业务失败，实则只是夹具没收拾。
// 收拾的地方只该有一处。
func newInsSys(t *testing.T) *System {
	t.Helper()
	// 迁移脚本必须给到真的一份：`go test` 的 cwd 是包目录，相对路径
	// `migrations/sqlite` 找不到东西；而 「空迁移目录 + 空库」是
	// 硬错误。以前这条不算错——于是整机安装用例跑了一整套流程，
	// 库里一张业务表都没有，`init-admin` 之后的断言也全是空转。
	if abs, err := filepath.Abs(filepath.Join("..", "..", "migrations", "sqlite")); err == nil {
		t.Setenv("AEI_MIGRATIONS_DIR", abs)
	}
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)
	return sys
}

// insBootEnv 造一份安装画像（数据目录与整机数据根分开，避免互相覆盖）。
func insBootEnv(t *testing.T, sys *System) insp.Profile {
	t.Helper()
	return insp.Profile{
		Mode:    insp.ModeSingle,
		DataDir: filepath.Join(t.TempDir(), "aei-instance"),
		Port:    18080,
		Locale:  "zh-Hans",
	}
}

// TestInstallerIsWired 安装器接进整机，且健康逐项点名。
func TestInstallerIsWired(t *testing.T) {
	sys := newInsSys(t)
	if sys.Installer == nil || sys.Installer.Service == nil {
		t.Fatal("C30 未装配")
	}
	rep := sys.Installer.Health()
	if rep.Component != "C30" {
		t.Errorf("健康报告组件号应为 C30，实得 %q", rep.Component)
	}
	// 必需六项 + 软五项
	want := []string{
		"store", "storage", "schema", "secrets", "accounts", "registrar",
		"backups", "downloader", "signatures", "localizer", "auditor",
	}
	got := map[string]health.Status{}
	for _, c := range rep.Checks {
		got[c.Name] = c.Status
	}
	for _, n := range want {
		if _, ok := got[n]; !ok {
			t.Errorf("健康项缺少 %s（实得 %v）", n, got)
		}
	}
	// **验签端口如实留空**：离线环境未必有发布方公钥，装一个假验签器
	// 比不装更糟——它会给出"验过了"的结论，而那个结论没有密码学依据
	if got["signatures"] != health.Degraded {
		t.Errorf("验签端口应如实报告为降级，实得 %s", got["signatures"])
	}
	// 整机健康里必须能看到 C30
	merged := sys.Health()
	found := false
	for _, c := range merged.Checks {
		if c.Name == "C30" {
			found = true
		}
	}
	if !found {
		t.Error("整机健康报告里应有 C30")
	}
}

// TestInstallerPrecheckThroughSystem 在真环境下跑一轮预检。
//
// 用的是真的本机采集（平台、架构、内存、磁盘、端口、目录可写），
// 因此这一条验的是"安装器对真机器给出的结论"，不是替身给的结论。
func TestInstallerPrecheckThroughSystem(t *testing.T) {
	sys := newInsSys(t)
	req := insp.PrecheckRequest{Mode: insp.ModeSingle, DataDir: t.TempDir(), Port: 18081}

	rep, err := sys.Installer.Service.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("预检不该报错（跑不动才报错）：%v", err)
	}
	if len(rep.Checks) < 6 {
		t.Fatalf("本地检查项应至少 6 条，实得 %d", len(rep.Checks))
	}
	// 外部服务未配置 → 三条 skip（单机形态的零外部依赖是硬约束）
	skips := 0
	for _, c := range rep.Checks {
		if c.Level == insp.LevelSkip {
			skips++
		}
		if c.Level == insp.LevelBlock && strings.TrimSpace(c.Advice) == "" {
			t.Errorf("阻断项 %s 缺少修复建议", c.Name)
		}
	}
	if skips == 0 {
		t.Error("单机形态下未配置的外部服务应报 skip 而不是消失")
	}
	// 两次预检的检查项顺序必须一致（安装日志要能 diff）
	rep2, err := sys.Installer.Service.Precheck(context.Background(), req)
	if err != nil {
		t.Fatalf("二次预检失败：%v", err)
	}
	if len(rep2.Checks) != len(rep.Checks) {
		t.Fatalf("两次预检的检查项数量不一致：%d vs %d", len(rep.Checks), len(rep2.Checks))
	}
	for i := range rep.Checks {
		if rep.Checks[i].Name != rep2.Checks[i].Name {
			t.Fatalf("检查项顺序不稳定：第 %d 项 %s vs %s", i, rep.Checks[i].Name, rep2.Checks[i].Name)
		}
	}
}

// TestInstallerInstallThroughSystem 在真系统上装一次（真目录、真库迁移、真账号）。
//
// 这条是"接一个组件常暴露下游缺陷"的入口：替身不看的那一位，
// 只有把真 C20 / C23 / C26 接上才会显形。
func TestInstallerInstallThroughSystem(t *testing.T) {
	sys := newInsSys(t)
	p := insBootEnv(t, sys)

	res, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p})
	if err != nil {
		t.Fatalf("安装失败：%v（步骤：%+v）", err, res.Steps)
	}
	if !res.OK {
		t.Error("成功时 Result.OK 必须为真")
	}
	// 目录与配置真的落在盘上
	for _, rel := range []string{"data", "logs", "config"} {
		if st, err := os.Stat(filepath.Join(p.DataDir, rel)); err != nil || !st.IsDir() {
			t.Errorf("应建成 %s：%v", rel, err)
		}
	}
	cfg, err := os.ReadFile(filepath.Join(p.DataDir, "config", "aei.yaml"))
	if err != nil {
		t.Fatalf("配置未写出：%v", err)
	}
	// **配置必须按行、按冒号都解得出来**。
	//
	// 这条以前只查 `strings.Contains(cfg, "vault://")`——于是「五行用中文分号
	// 拼成一行」的写法照样通过。而读侧（`aei serve`）是按行切、按冒号切，
	// 切完 `data_dir` 为空，它就把一台**已经装好**的机器当成「未安装」，
	// 落回内存库与 8080：服务看起来起来了，重启后数据全没。
	// 判据要照读侧的用法写，否则测的是「文件里有这几个字」。
	lines := strings.Split(strings.TrimSpace(string(cfg)), "\n")
	if len(lines) != 5 {
		t.Fatalf("配置应为 5 行扁平标量，实得 %d 行：%q", len(lines), string(cfg))
	}
	got := make(map[string]string, len(lines))
	for _, ln := range lines {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			t.Fatalf("配置行必须是 `键: 值`：%q", ln)
		}
		got[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if got["profile"] != string(p.Mode) {
		t.Errorf("profile 应为 %q，实得 %q", string(p.Mode), got["profile"])
	}
	if got["data_dir"] != p.DataDir {
		t.Errorf("data_dir 应为 %q，实得 %q", p.DataDir, got["data_dir"])
	}
	if got["port"] != strconv.Itoa(p.Port) {
		t.Errorf("port 应为 %d，实得 %q", p.Port, got["port"])
	}
	if !strings.HasPrefix(got["session_signing"], "vault://") {
		t.Errorf("session_signing 必须是 vault:// 引用，实得 %q", got["session_signing"])
	}
	// 首个管理员的初始口令经一个字段传出一次，且不落盘
	if res.AdminSecret == "" {
		t.Error("首次安装应产出初始口令")
	}
	if strings.Contains(string(cfg), res.AdminSecret) {
		t.Error("初始口令不得落盘")
	}
	// 服务定义写出来了（平台不支持时记为跳过）
	if _, ok := res.StepOf(insp.StepRegisterService); !ok {
		t.Error("缺少服务注册步骤")
	}
}

// TestInstallerUninstallAcrossProcesses 装完之后**换一个进程**卸载。
//
// 这条用例针对的是一个只有跨进程才显形的断裂：安装台账以前是内存实现，
// `aei init` 退出后台账就没了，于是 `aei uninstall` / `aei upgrade`
// 对一台装好的机器报「没有安装实例」——而目录、配置、服务定义全都在。
// 单进程用例永远看不见它：装和卸用的是同一个台账对象。
//
// 这里用两个 System 实例模拟两次进程启动，共享同一个数据根。
func TestInstallerUninstallAcrossProcesses(t *testing.T) {
	if abs, err := filepath.Abs(filepath.Join("..", "..", "migrations", "sqlite")); err == nil {
		t.Setenv("AEI_MIGRATIONS_DIR", abs)
	}
	ctx := context.Background()
	root := t.TempDir()
	cfg := Config{DataDir: root, SQLitePath: ":memory:"}

	// 进程一：安装
	sys1, err := New(cfg)
	if err != nil {
		t.Fatalf("首次装配失败：%v", err)
	}
	p := insp.Profile{Mode: insp.ModeSingle, DataDir: filepath.Join(root, "inst"), Port: 18086, Locale: "zh-Hans"}
	if res, ierr := sys1.Installer.Service.Install(ctx, insp.InstallRequest{Profile: p}); ierr != nil {
		sys1.Close()
		t.Fatalf("安装失败：%v（步骤：%+v）", ierr, res.Steps)
	}
	sys1.Close()

	// 台账必须落在盘上，且与 aei.yaml 同目录
	ledger := filepath.Join(root, "config", "install-records.json")
	if _, serr := os.Stat(ledger); serr != nil {
		t.Fatalf("安装台账未落盘（%s）：%v", ledger, serr)
	}

	// 进程二：卸载（只销服务、保留数据）
	sys2, err := New(cfg)
	if err != nil {
		t.Fatalf("二次装配失败：%v", err)
	}
	defer sys2.Close()
	u, uerr := sys2.Installer.Service.Uninstall(ctx, insp.UninstallRequest{DataDir: p.DataDir})
	if uerr != nil {
		t.Fatalf("换进程后卸载失败：%v（步骤：%+v）", uerr, u.Steps)
	}
	if !u.OK {
		t.Error("卸载成功时 Result.OK 必须为真")
	}
	if _, ok := u.StepOf(insp.StepUnregisterService); !ok {
		t.Error("卸载缺少服务注销步骤")
	}
	// 默认保留数据：目录与配置都还在（这里库是内存库，盘上的判据是 aei.yaml）
	if _, serr := os.Stat(filepath.Join(p.DataDir, "config", "aei.yaml")); serr != nil {
		t.Errorf("默认卸载必须保留数据目录与配置：%v", serr)
	}
}

// TestInstallerSecondInstallIsConflict 重复安装是 409（既有数据不动）。
func TestInstallerSecondInstallIsConflict(t *testing.T) {
	sys := newInsSys(t)
	p := insBootEnv(t, sys)
	if _, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p}); err != nil {
		t.Fatalf("首次安装失败：%v", err)
	}
	_, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p})
	if err == nil {
		t.Fatal("重复安装应失败")
	}
	if !strings.Contains(err.Error(), "已存在安装实例") {
		t.Errorf("应报 INS-409-003，实得 %v", err)
	}
}

// TestInstallerUninstallKeepsData 卸载默认保留数据。
func TestInstallerUninstallKeepsData(t *testing.T) {
	sys := newInsSys(t)
	p := insBootEnv(t, sys)
	if _, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p}); err != nil {
		t.Fatalf("安装失败：%v", err)
	}
	if _, err := sys.Installer.Service.Uninstall(context.Background(), insp.UninstallRequest{DataDir: p.DataDir}); err != nil {
		t.Fatalf("卸载失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(p.DataDir, "config", "aei.yaml")); err != nil {
		t.Errorf("默认卸载不得删配置：%v", err)
	}
}

// TestInstallerOfflineHasNoDownloaderPort 全局离线时不注入下载端口。
//
// 这是"离线时一次出站都没有"最硬的一层：**没有端口可调**，
// 而不是"实现每一处都记得判 Offline"。
func TestInstallerOfflineHasNoDownloaderPort(t *testing.T) {
	t.Setenv("AEI_OFFLINE", "1")
	sys := newInsSys(t)

	rep := sys.Installer.Health()
	got := health.Status("")
	for _, c := range rep.Checks {
		if c.Name == "downloader" {
			got = c.Status
		}
	}
	if got != health.Degraded {
		t.Errorf("离线装配时下载端口应如实报告为降级，实得 %s", got)
	}

	// 即便要了可选资产，安装也必须成功（离线路径不许有出站）
	p := insBootEnv(t, sys)
	p.Offline = true
	p.WithModels = []string{"https://example.invalid/m.bin"}
	res, err := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p})
	if err != nil {
		t.Fatalf("离线安装必须成功：%v（步骤 %+v）", err, res.Steps)
	}
	if s, ok := res.StepOf(insp.StepFetchAssets); !ok || s.Status != insp.StepSkipped {
		t.Errorf("离线时可选资产应记为跳过，实得 %+v", s)
	}
}

// TestInstDownloaderVerifiesChecksum 下载器带校验值时必须校验，不符即删并报错。
//
// 一个下完不校验的下载器，等于把"装的是不是我们发的那份"这个问题的答案
// 交给了网络。
func TestInstDownloaderVerifiesChecksum(t *testing.T) {
	body := []byte("model-bytes")
	good := sha256.Sum256(body)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dl := instDownloader{client: srv.Client()}
	dir := t.TempDir()

	// 校验值不符 → 报错且不留残文件
	dest := filepath.Join(dir, "bad.bin")
	_, err := dl.Fetch(context.Background(), insp.FetchRequest{
		URL: srv.URL, Dest: dest, SHA256: strings.Repeat("0", 64),
	})
	if err == nil {
		t.Fatal("校验值不符时必须报错")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Errorf("校验失败后必须删掉残文件，实得 %v", statErr)
	}

	// 校验值相符 → 成功且落盘
	ok := filepath.Join(dir, "ok.bin")
	n, err := dl.Fetch(context.Background(), insp.FetchRequest{
		URL: srv.URL, Dest: ok, SHA256: hex.EncodeToString(good[:]),
	})
	if err != nil {
		t.Fatalf("下载应成功：%v", err)
	}
	if n != int64(len(body)) {
		t.Errorf("返回字节数应为 %d，实得 %d", len(body), n)
	}
	got, err := os.ReadFile(ok)
	if err != nil || string(got) != string(body) {
		t.Errorf("落盘内容不符：%q（%v）", string(got), err)
	}

	// 服务端 500 → 报错
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, err := dl.Fetch(context.Background(), insp.FetchRequest{URL: bad.URL, Dest: filepath.Join(dir, "x.bin")}); err == nil {
		t.Error("非 200 响应必须报错")
	}
	// 缺参数 → 报错
	if _, err := dl.Fetch(context.Background(), insp.FetchRequest{}); err == nil {
		t.Error("缺 url / dest 必须报错")
	}
}
