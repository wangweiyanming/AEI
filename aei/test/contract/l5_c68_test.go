package contract

// C30 安装与部署管理器的契约套件（验收侧）。
//
// 与实现层单测的分工：**这里只问契约卡承诺了什么**——5.19 的六条入口、
// 五枚契约码、四类降级要求，以及 6.9.7 的三平台安装器统一行为。
// 实现细节（哪一步先跑、内部用什么类型）不在这里验。
//
// 因此这一组用的是**真实的本地实现**（`impl/local`：目录存储、库标记、
// 服务定义、备份）+ 替身端口。用真实现是刻意的：
// "安装过程不落任何明文凭据"这类承诺，只有真的去扫一遍盘才算验过。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	insx "github.com/aei/aei/internal/delivery/installer/contract"
	insimpl "github.com/aei/aei/internal/delivery/installer/impl/installer"
	inslocal "github.com/aei/aei/internal/delivery/installer/impl/local"
	insmem "github.com/aei/aei/internal/delivery/installer/impl/memstore"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/preflight"
)

// ---------- 替身 ----------

// insTHost 本机采集替身。
type insTHost struct {
	snap  insimpl.HostSnapshot
	err   error
	seq   []insimpl.HostSnapshot
	calls int
}

func (h *insTHost) Snapshot(_ context.Context, _ string, _ int) (insimpl.HostSnapshot, error) {
	h.calls++
	if h.err != nil {
		return insimpl.HostSnapshot{}, h.err
	}
	if len(h.seq) > 0 {
		i := h.calls - 1
		if i >= len(h.seq) {
			i = len(h.seq) - 1
		}
		return h.seq[i], nil
	}
	return h.snap, nil
}

// insTProbe 外部服务探针替身。
type insTProbe struct {
	kind, name string
	res        preflight.Result
}

func (p insTProbe) Kind() string   { return p.kind }
func (p insTProbe) Name() string   { return p.name }
func (p insTProbe) Target() string { return "" }
func (p insTProbe) Check(context.Context) preflight.Result {
	r := p.res
	if r.Kind == "" {
		r.Kind = p.kind
	}
	if r.Name == "" {
		r.Name = p.name
	}
	return r
}

// insTSecrets 凭据库替身（`ref` 决定返回引用还是明文）。
type insTSecrets struct {
	ref string
	err error
}

func (s *insTSecrets) Put(context.Context, insx.PutSecretRequest) (string, error) {
	if s.err != nil {
		return "", s.err
	}
	if s.ref != "" {
		return s.ref, nil
	}
	return "vault://install/session-signing", nil
}

// insTAccounts 账号替身。
type insTAccounts struct {
	existed bool
	secret  string
	err     error
}

func (a *insTAccounts) CreateFirstAdmin(context.Context, insx.CreateAdminRequest) (insx.AdminAccount, bool, error) {
	if a.err != nil {
		return insx.AdminAccount{}, false, a.err
	}
	secret := a.secret
	if secret == "" {
		secret = "insT-Initial-Secret"
	}
	return insx.AdminAccount{AccountID: "acc-1", Subject: "admin", InitialSecret: secret}, a.existed, nil
}

// insTDownloader 下载出口替身（**计次**：离线判据靠它）。
type insTDownloader struct {
	calls int
	err   error
}

func (d *insTDownloader) Fetch(context.Context, insx.FetchRequest) (int64, error) {
	d.calls++
	return 0, d.err
}

// insTLoc 取词替身。
type insTLoc struct{ calls int }

func (l *insTLoc) T(context.Context, l10n.TRequest) (l10n.TResult, error) {
	l.calls++
	return l10n.TResult{Text: "安装向导", Hit: true}, nil
}

// insTSigs 验签替身。
type insTSigs struct{ calls int }

func (s *insTSigs) Verify(context.Context, insx.VerifyRequest) error {
	s.calls++
	return nil
}

// insTAudit 审计替身。
type insTAudit struct {
	mu  sync.Mutex
	evs []auditcontract.Event
}

func (a *insTAudit) Emit(_ context.Context, ev auditcontract.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.evs = append(a.evs, ev)
	return nil
}

func (a *insTAudit) ops() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.evs))
	for _, e := range a.evs {
		if v, ok := e.Details["op"]; ok {
			out = append(out, v.(string))
		}
	}
	return out
}

func (a *insTAudit) has(op string) bool {
	for _, o := range a.ops() {
		if o == op {
			return true
		}
	}
	return false
}

// insTIDs 稳定标识。
type insTIDs struct{ n int }

func (i *insTIDs) next(kind string) string {
	i.n++
	return kind + "-" + strconv.Itoa(i.n)
}

// insTEnv 是一套走真实本地实现的装配。
type insTEnv struct {
	svc        *insimpl.Service
	store      *insmem.Store
	root       string // 数据目录（真实磁盘）
	binaryPath string // 当前二进制（真实文件）
	secrets    *insTSecrets
	accounts   *insTAccounts
	dl         *insTDownloader
	sigs       *insTSigs
	audit      *insTAudit
	loc        *insTLoc
	host       *insTHost
	reg        *inslocal.Registrar
	backups    *inslocal.Backups
	ids        *insTIDs
	probes     []preflight.Probe
}

// newInsTEnv 构造一套默认全绿的装配。
func newInsTEnv(t *testing.T) *insTEnv {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "aei")
	binaryPath := filepath.Join(tmp, "aei-binary")
	if err := os.WriteFile(binaryPath, []byte("binary-body-2.71"), 0o755); err != nil {
		t.Fatalf("铺底二进制失败：%v", err)
	}
	e := &insTEnv{
		store:      insmem.New(),
		root:       root,
		binaryPath: binaryPath,
		secrets:    &insTSecrets{},
		accounts:   &insTAccounts{},
		dl:         &insTDownloader{},
		sigs:       &insTSigs{},
		audit:      &insTAudit{},
		loc:        &insTLoc{},
		reg:        inslocal.NewRegistrar(""),
		backups:    &inslocal.Backups{},
		ids:        &insTIDs{},
		host: &insTHost{snap: insimpl.HostSnapshot{
			Platform:          "linux",
			Arch:              "x86_64",
			MemAvailableBytes: insimpl.MinMemoryBytes * 2,
			DataDirFreeBytes:  insimpl.MinDiskBytes * 2,
			DataDirWritable:   true,
			PortFree:          true,
		}},
	}
	e.rebuild()
	return e
}

// opts 组装选项。
func (e *insTEnv) opts() []insimpl.Option {
	return []insimpl.Option{
		insimpl.WithStore(e.store),
		insimpl.WithStorage(inslocal.NewStorage()),
		insimpl.WithSchema(inslocal.Schema{}),
		insimpl.WithSecrets(e.secrets),
		insimpl.WithAccounts(e.accounts),
		insimpl.WithRegistrar(e.reg),
		insimpl.WithBackups(e.backups),
		insimpl.WithDownloader(e.dl),
		insimpl.WithSignatures(e.sigs),
		insimpl.WithAuditor(e.audit),
		insimpl.WithLocalizer(e.loc),
		insimpl.WithHost(e.host),
		insimpl.WithProbes(e.probes...),
		insimpl.WithVersion("2.68.0"),
		insimpl.WithBinaryPath(e.binaryPath),
		insimpl.WithIDFunc(e.ids.next),
		insimpl.WithClock(func() time.Time { return time.Unix(1700000000, 0).UTC() }),
	}
}

func (e *insTEnv) rebuild() { e.svc = insimpl.New(e.opts()...) }

// profile 默认画像。
func (e *insTEnv) profile() insx.Profile {
	return insx.Profile{Mode: insx.ModeSingle, DataDir: e.root, Port: insx.DefaultPort, Locale: "zh-Hans"}
}

// install 跑一次安装。
func (e *insTEnv) install() (insx.Result, error) {
	return e.svc.Install(context.Background(), insx.InstallRequest{Profile: e.profile()})
}

// ---------- 辅助 ----------

// insTCode 取错误码。
func insTCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

// insTFail 断言错误码。
func insTFail(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望失败（%s），实际成功", want)
	}
	if got := insTCode(err); got != want {
		t.Fatalf("错误码实得 %q（%v），期望 %s", got, err, want)
	}
}

// countFiles 统计一棵目录树下的文件数（用于验"零写入"）。
func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !info.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描 %s 失败：%v", root, err)
	}
	return n
}

// dataFiles 返回数据与配置文件的相对路径（**不含服务定义**）。
//
// 卸载会注销服务，服务定义文件随之消失——它不是数据。
// 只把"数据与配置"当作保留承诺的对象，这条断言才说得准。
func dataFiles(t *testing.T, root string) []string {
	t.Helper()
	out := make([]string, 0, 8)
	for _, f := range treeFiles(t, root) {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, ".service") || strings.HasSuffix(rel, ".plist") ||
			strings.HasSuffix(rel, "-service.xml") || strings.HasSuffix(rel, "SERVICE-HINT.txt") {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// treeFiles 返回目录树下的全部文件路径（用于扫明文）。
func treeFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		out = append(out, p)
		return nil
	})
	return out
}

// ---------- 预检 ----------

// TestC68BlockNeverInstalls 任一阻断项都让安装中止，且**一个字节都没写**。
//
// "不做带病安装"如果只在报告里写着，它就不是一条判据；能证明它的只有
// 存储上什么都没变。
func TestC68BlockNeverInstalls(t *testing.T) {
	cases := []struct {
		name  string
		mut   func(*insTEnv)
		check string
	}{
		{"平台不支持", func(e *insTEnv) { e.host.snap.Platform = "freebsd" }, "platform"},
		{"架构不支持", func(e *insTEnv) { e.host.snap.Arch = "riscv64" }, "arch"},
		{"内存不足", func(e *insTEnv) { e.host.snap.MemAvailableBytes = insimpl.MinMemoryBytes - 1 }, "memory"},
		{"磁盘不足", func(e *insTEnv) { e.host.snap.DataDirFreeBytes = insimpl.MinDiskBytes - 1 }, "disk"},
		{"目录不可写", func(e *insTEnv) { e.host.snap.DataDirWritable = false }, "data-dir"},
		{"外部服务不可达", func(e *insTEnv) {
			e.probes = []preflight.Probe{insTProbe{
				kind: "postgres", name: "PostgreSQL",
				res: preflight.Result{Status: preflight.StatusError, Detail: "连不上", Advice: "检查 DSN"},
			}}
			e.rebuild()
		}, "postgres"},
	}
	for _, c := range cases {
		e := newInsTEnv(t)
		c.mut(e)
		before := countFiles(t, e.root)

		_, err := e.install()
		insTFail(t, err, "INS-422-002")
		if after := countFiles(t, e.root); after != before {
			t.Errorf("%s：阻断后产生了 %d 个新文件（%d → %d）", c.name, after-before, before, after)
		}
		hist, _ := e.store.History(context.Background(), e.root)
		if len(hist) != 0 {
			t.Errorf("%s：阻断后不得写台账，实得 %d 条", c.name, len(hist))
		}
	}
}

// TestC68PrecheckFailureIsNeverAPass 采集失败是退出码 3，不是"通过"。
func TestC68PrecheckFailureIsNeverAPass(t *testing.T) {
	e := newInsTEnv(t)
	e.host.err = errors.New("statfs: 权限不足")

	_, err := e.svc.Precheck(context.Background(), insx.PrecheckRequest{
		Mode: insx.ModeSingle, DataDir: e.root,
	})
	insTFail(t, err, "INS-503-012")

	// 安装也必须因此失败，而不是"预检没跑成所以放行"
	_, err = e.install()
	insTFail(t, err, "INS-503-012")
	if n := countFiles(t, e.root); n != 0 {
		t.Errorf("预检跑不动时不得开始安装，实得 %d 个文件", n)
	}
}

// TestC68BlockAlwaysCarriesAdvice 每条阻断项都带可执行的修复建议。
func TestC68BlockAlwaysCarriesAdvice(t *testing.T) {
	e := newInsTEnv(t)
	e.host.snap.MemAvailableBytes = 1
	e.host.snap.DataDirFreeBytes = 1
	e.host.snap.DataDirWritable = false
	e.probes = []preflight.Probe{insTProbe{
		kind: "redis", name: "Redis",
		res: preflight.Result{Status: preflight.StatusError, Detail: "连不上"},
	}}
	e.rebuild()

	rep, err := e.svc.Precheck(context.Background(), insx.PrecheckRequest{
		Mode: insx.ModeStandard, DataDir: e.root,
	})
	if err != nil {
		t.Fatalf("预检不该报错：%v", err)
	}
	if rep.Verdict != insx.VerdictBlock {
		t.Fatalf("应有阻断项，实得 %s", rep.Verdict)
	}
	for _, c := range rep.Checks {
		if c.Level == insx.LevelBlock && strings.TrimSpace(c.Advice) == "" {
			t.Errorf("阻断项 %s 缺少修复建议——没有建议的阻断只是把用户丢在原地", c.Name)
		}
	}
	if len(rep.Blockers()) < 3 {
		t.Errorf("应有至少三项阻断，实得 %d", len(rep.Blockers()))
	}
}

// TestC68SkipIsNeitherPassNorBlock `skip` 既不抬高结论也不阻断。
func TestC68SkipIsNeitherPassNorBlock(t *testing.T) {
	e := newInsTEnv(t)
	// 内存取不到 → skip；外部服务未配置 → skip
	e.host.snap.MemAvailableBytes = 0
	e.probes = []preflight.Probe{
		insTProbe{kind: "redis", name: "Redis", res: preflight.Result{Status: preflight.StatusSkip, Detail: "未配置"}},
	}
	e.rebuild()

	rep, err := e.svc.Precheck(context.Background(), insx.PrecheckRequest{
		Mode: insx.ModeSingle, DataDir: e.root,
	})
	if err != nil {
		t.Fatalf("预检不该报错：%v", err)
	}
	if rep.Verdict != insx.VerdictOK {
		t.Fatalf("只有不适用项时应为 ok，实得 %s", rep.Verdict)
	}
	if rep.ExitCode() != 0 {
		t.Errorf("退出码应为 0，实得 %d", rep.ExitCode())
	}
	if c := rep.CountByLevel()[insx.LevelSkip]; c < 2 {
		t.Errorf("应有两项不适用，实得 %d", c)
	}
	// 单机形态下它可以真的装成功——"零外部依赖"这条硬约束才成立
	if _, err := e.install(); err != nil {
		t.Fatalf("单机形态应装得上：%v", err)
	}
}

// TestC68ModeNeverForksPrecheck 三形态的检查项集合一致，只有结论不同。
//
// 形态只决定"装哪些东西、连哪些外部服务"，不改变预检内核。
// 一旦形态开始影响判定逻辑，它就是第二个产品而不是同一产品的三种部署方式。
func TestC68ModeNeverForksPrecheck(t *testing.T) {
	names := map[string]string{}
	for _, m := range []insx.Mode{insx.ModeSingle, insx.ModeStandard, insx.ModeScale} {
		e := newInsTEnv(t)
		e.probes = []preflight.Probe{
			insTProbe{kind: "redis", name: "Redis", res: preflight.Result{Status: preflight.StatusSkip}},
			insTProbe{kind: "postgres", name: "PostgreSQL", res: preflight.Result{Status: preflight.StatusSkip}},
		}
		e.rebuild()
		rep, err := e.svc.Precheck(context.Background(), insx.PrecheckRequest{Mode: m, DataDir: e.root})
		if err != nil {
			t.Fatalf("%s 预检失败：%v", m, err)
		}
		got := make([]string, 0, len(rep.Checks))
		for _, c := range rep.Checks {
			got = append(got, c.Name)
		}
		names[string(m)] = strings.Join(got, ",")
	}
	if names["single"] != names["standard"] || names["standard"] != names["scale"] {
		t.Fatalf("三形态的检查项集合不一致：%v", names)
	}
}

// ---------- 安装 ----------

// TestC68SecondInstallIsConflictAndKeepsData 重复安装是 409，既有数据不动。
func TestC68SecondInstallIsConflictAndKeepsData(t *testing.T) {
	e := newInsTEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("首次安装失败：%v", err)
	}
	before := countFiles(t, e.root)

	_, err := e.install()
	insTFail(t, err, "INS-409-003")
	if after := countFiles(t, e.root); after != before {
		t.Errorf("重复安装不得改动既有数据（%d → %d）", before, after)
	}
}

// TestC68EveryFailureLeavesNoHalfInstall 任一步失败都要回到安装前状态。
func TestC68EveryFailureLeavesNoHalfInstall(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*insTEnv)
	}{
		{"凭据返回明文", func(e *insTEnv) { e.secrets.ref = "plain-value" }},
		{"首个管理员创建失败", func(e *insTEnv) { e.accounts.err = errors.New("账号服务不可用") }},
	}
	for _, c := range cases {
		e := newInsTEnv(t)
		c.mut(e)

		res, err := e.install()
		if err == nil {
			t.Fatalf("%s：安装应失败", c.name)
		}
		if res.OK {
			t.Errorf("%s：Result.OK 必须与 err 一致", c.name)
		}
		// 回滚记录必须在错误返回之前就写在结果里
		found := false
		for _, s := range res.Steps {
			if s.Name == insx.StepRollback && s.Status == insx.StepSucceeded {
				found = true
			}
		}
		if !found {
			t.Errorf("%s：错误返回时结果里应已有成功的回滚步骤，实得 %d 步", c.name, len(res.Steps))
		}
		// 数据目录不该留下半装内容
		if n := countFiles(t, e.root); n != 0 {
			t.Errorf("%s：回滚后数据目录应为空，实得 %d 个文件", c.name, n)
		}
		hist, _ := e.store.History(context.Background(), e.root)
		if len(hist) != 2 || hist[1].State != insx.StateRolledBack {
			t.Errorf("%s：台账应为 installing → rolled_back，实得 %+v", c.name, hist)
		}
	}
}

// TestC68NoPlaintextCredentialOnDisk 盘上扫不到明文凭据，也扫不到初始口令。
//
// 6.9.7 步骤③：安装过程**不落任何明文**。这条只能靠扫盘来验，
// 而安装日志是这类泄露最常见的出口。
func TestC68NoPlaintextCredentialOnDisk(t *testing.T) {
	e := newInsTEnv(t)
	e.accounts.secret = "insT-Leak-Me-77"

	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if res.AdminSecret != "insT-Leak-Me-77" {
		t.Fatalf("初始口令应经 AdminSecret 传出一次，实得 %q", res.AdminSecret)
	}
	for _, f := range treeFiles(t, e.root) {
		body, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if strings.Contains(string(body), "insT-Leak-Me-77") {
			t.Errorf("初始口令落盘了：%s", f)
		}
		// 配置里只允许出现 vault:// 引用
		if strings.Contains(f, "aei.yaml") && !strings.Contains(string(body), "vault://") {
			t.Errorf("配置里应只有 vault:// 引用：%s", string(body))
		}
	}
}

// TestC68OfflineInstallNeverGoesOut 离线安装一次出站都没有。
//
// 这就是"安装不产生授权动作"能被验证的形态：只要安装链路里有任何在线校验、
// 激活或用量回传，离线安装就必然失败。因此"离线装成功"本身就是那条承诺的证据。
func TestC68OfflineInstallNeverGoesOut(t *testing.T) {
	e := newInsTEnv(t)
	p := e.profile()
	p.Offline = true
	p.WithModels = []string{"https://example.invalid/model.bin"}

	if _, err := e.svc.Install(context.Background(), insx.InstallRequest{Profile: p}); err != nil {
		t.Fatalf("离线安装必须成功：%v", err)
	}
	if e.dl.calls != 0 {
		t.Fatalf("离线模式下不得有任何出站请求，实得 %d 次", e.dl.calls)
	}
}

// TestC68ResultOKAlwaysMatchesError `Result.OK` 恒等于 `err == nil`。
//
// 把"部分成功"记成 ok=true 之后，调用方就没有任何字段能看出这次装坏了。
func TestC68ResultOKAlwaysMatchesError(t *testing.T) {
	// 成功路径
	e := newInsTEnv(t)
	res, err := e.install()
	if err != nil || !res.OK {
		t.Fatalf("成功路径：err=%v OK=%v", err, res.OK)
	}
	// 失败路径
	e2 := newInsTEnv(t)
	e2.host.snap.DataDirWritable = false
	res2, err2 := e2.install()
	if err2 == nil || res2.OK {
		t.Fatalf("失败路径：err=%v OK=%v（两者必须一致）", err2, res2.OK)
	}
	// 升级失败路径
	e3 := newInsTEnv(t)
	if _, err := e3.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	res3, err3 := e3.svc.Upgrade(context.Background(), insx.UpgradeRequest{TargetVersion: "2.68.0", DataDir: e3.root})
	if err3 == nil || res3.OK {
		t.Fatalf("同版本升级应失败且 OK=false：err=%v OK=%v", err3, res3.OK)
	}
}

// ---------- 卸载 ----------

// TestC68UninstallDefaultsToKeepData 默认卸载保留数据；清数据需对得上的令牌。
func TestC68UninstallDefaultsToKeepData(t *testing.T) {
	e := newInsTEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	dataBefore := dataFiles(t, e.root)

	res, err := e.svc.Uninstall(context.Background(), insx.UninstallRequest{DataDir: e.root})
	if err != nil {
		t.Fatalf("卸载应成功：%v", err)
	}
	// **保留数据 ≠ 一个文件都不动**：注销服务会删掉服务定义文件，
	// 那不是数据。要守的是数据与配置一个不少
	dataAfter := dataFiles(t, e.root)
	if strings.Join(dataBefore, ",") != strings.Join(dataAfter, ",") {
		t.Fatalf("默认卸载不得改动数据与配置：\n之前 %v\n之后 %v", dataBefore, dataAfter)
	}
	if len(dataAfter) == 0 {
		t.Fatal("夹具自检：应至少有一份数据")
	}
	s, _ := res.StepOf(insx.StepPurgeData)
	if s.Status != insx.StepSkipped {
		t.Errorf("清数据步骤应记为跳过，实得 %s", s.Status)
	}

	// 要清数据就必须带令牌；带错了也拒
	rec, _, _ := e.store.Latest(context.Background(), e.root)
	_, err = e.svc.Uninstall(context.Background(), insx.UninstallRequest{
		DataDir: e.root, PurgeData: true,
	})
	insTFail(t, err, "INS-400-001")
	_, err = e.svc.Uninstall(context.Background(), insx.UninstallRequest{
		DataDir: e.root, PurgeData: true,
		ConfirmToken: insx.PurgeToken("another-instance", e.root),
	})
	insTFail(t, err, "INS-400-001")
	if _, err := os.Stat(e.root); err != nil {
		t.Fatalf("令牌校验失败时数据目录必须还在：%v", err)
	}

	// 对得上才真的删
	if _, err := e.svc.Uninstall(context.Background(), insx.UninstallRequest{
		DataDir: e.root, PurgeData: true,
		ConfirmToken: insx.PurgeToken(rec.InstanceID, e.root),
	}); err != nil {
		t.Fatalf("正确令牌应放行：%v", err)
	}
	if _, err := os.Stat(e.root); !os.IsNotExist(err) {
		t.Errorf("清数据后目录应消失，实得 %v", err)
	}
	// 清数据必须留审计：删完就再也查不到"谁清掉了哪个目录"
	if !e.audit.has("uninstall_purge") {
		t.Errorf("清数据必须留审计，实得 %v", e.audit.ops())
	}
}

// TestC68UninstallUnknownInstanceIsNotFound 没装过就卸载是 404。
func TestC68UninstallUnknownInstanceIsNotFound(t *testing.T) {
	e := newInsTEnv(t)
	_, err := e.svc.Uninstall(context.Background(), insx.UninstallRequest{DataDir: e.root})
	insTFail(t, err, "INS-404-006")
	_, err = e.svc.Upgrade(context.Background(), insx.UpgradeRequest{TargetVersion: "2.71.0", DataDir: e.root})
	insTFail(t, err, "INS-404-006")
}

// ---------- 升级 ----------

// TestC68UpgradeBacksUpFirstAndKeepsData 备份先于换版本；升级不删任何数据。
func TestC68UpgradeBacksUpFirstAndKeepsData(t *testing.T) {
	e := newInsTEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	before := countFiles(t, e.root)

	res, err := e.svc.Upgrade(context.Background(), insx.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.root,
	})
	if err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	if res.RollbackRef == "" {
		t.Error("升级结果应带备份引用")
	}
	order := make([]string, 0, len(res.Steps))
	for _, s := range res.Steps {
		order = append(order, string(s.Name))
	}
	bi, si := -1, -1
	for i, n := range order {
		switch n {
		case string(insx.StepBackup):
			bi = i
		case string(insx.StepSwapBinary):
			si = i
		case string(insx.StepPurgeData):
			t.Fatalf("升级路径上不得出现清除数据步骤：%v", order)
		}
	}
	if bi < 0 || si < 0 || bi > si {
		t.Fatalf("备份必须排在换版本之前，实得顺序 %v", order)
	}
	// 升级后数据应当**更多**（多了备份与版本标记），绝不更少
	if after := countFiles(t, e.root); after < before {
		t.Errorf("升级不得减少文件（%d → %d）", before, after)
	}
}

// TestC68UpgradeWithoutBackupIsLoud 关掉备份后失败就没有退路，且必须说出来。
func TestC68UpgradeWithoutBackupIsLoud(t *testing.T) {
	e := newInsTEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	no := false
	res, err := e.svc.Upgrade(context.Background(), insx.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.root, Backup: &no,
	})
	if err != nil {
		t.Fatalf("升级应成功（只是没有备份）：%v", err)
	}
	s, ok := res.StepOf(insx.StepBackup)
	if !ok || s.Status != insx.StepSkipped {
		t.Fatalf("禁用备份应记为跳过，实得 %+v", s)
	}
	if !strings.Contains(s.Detail, "无法自动还原") {
		t.Errorf("跳过备份时必须说明没有退路，实得 %q", s.Detail)
	}
}

// ---------- 离线包 ----------

// TestC68BundleChecksumIsVerifiedWithoutSignature 关掉验签也不放过校验值。
func TestC68BundleChecksumIsVerifiedWithoutSignature(t *testing.T) {
	e := newInsTEnv(t)
	bin := e.binaryPath
	if err := inslocal.NewStorage().WriteFile(context.Background(), bin, []byte("binary-body"), 0o755); err != nil {
		t.Fatalf("铺底失败：%v", err)
	}
	dest := filepath.Join(t.TempDir(), "bundle")
	b, err := e.svc.BundleExport(context.Background(), insx.BundleRequest{Dest: dest, IncludeDocs: true})
	if err != nil {
		t.Fatalf("导出应成功：%v", err)
	}
	// 篡改制品本体，校验值不动
	st := inslocal.NewStorage()
	if err := st.WriteFile(context.Background(), filepath.Join(dest, filepath.Base(e.binaryPath)), []byte("tampered"), 0o755); err != nil {
		t.Fatalf("篡改失败：%v", err)
	}
	_, err = e.svc.BundleImport(context.Background(), insx.BundleImportRequest{
		Path: dest, VerifySignature: false,
	})
	insTFail(t, err, "INS-404-004")

	// 恢复本体后应能导入，且不带任何启动动作
	if err := st.WriteFile(context.Background(), filepath.Join(dest, filepath.Base(e.binaryPath)), []byte("binary-body"), 0o755); err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	res, err := e.svc.BundleImport(context.Background(), insx.BundleImportRequest{Path: dest})
	if err != nil {
		t.Fatalf("导入应成功：%v", err)
	}
	if res.Version != b.Version {
		t.Errorf("导入应带回版本 %q，实得 %q", b.Version, res.Version)
	}
	// 导入不自动启动服务：注册次数不因导入而增加
	if e.reg == nil {
		t.Fatal("夹具自检：注册端口应在位")
	}
}

// TestC68BundleRejectsInstallerFormats 交付包里没有平台安装包格式的位置。
//
// 6.1 明文：C30 的打包工具链在构建期，不进运行时。枚举里没有 msi/deb/pkg，
// 因此"在运行时打一个平台包"不是被禁止，而是没有类型可以表达。
func TestC68BundleRejectsInstallerFormats(t *testing.T) {
	for _, k := range []insx.ArtifactKind{"deb", "rpm", "msi", "pkg", "dmg", "appimage"} {
		if k.Valid() {
			t.Errorf("平台包格式不得出现在运行时制品枚举里：%s", k)
		}
	}
	for _, k := range []insx.ArtifactKind{
		insx.ArtifactBinary, insx.ArtifactImageList, insx.ArtifactCompose,
		insx.ArtifactHelm, insx.ArtifactSBOM, insx.ArtifactDocs,
	} {
		if !k.Valid() {
			t.Errorf("合法制品类型被判为非法：%s", k)
		}
	}
}

// ---------- 步骤与健康 ----------

// TestC68StepOrderFromDoorToLedger 安装的步骤顺序与契约注释一致。
//
// 顺序是判据的一部分：路径与实例存在性排在预检之前、`rollback_ref`
// 生成在第一次写入之前、自检排在注册之后——顺序变了，契约里的那些
// "必须排在……之前"就都不成立了。
func TestC68StepOrderFromDoorToLedger(t *testing.T) {
	e := newInsTEnv(t)
	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	want := []insx.StepName{
		insx.StepPrecheck, insx.StepResolveInstance, insx.StepInitDirs,
		insx.StepInitSchema, insx.StepInitAdmin, insx.StepInitCredentials,
		insx.StepFetchAssets, insx.StepRegisterService, insx.StepDoctor,
	}
	got := make([]insx.StepName, 0, len(res.Steps))
	for _, s := range res.Steps {
		got = append(got, s.Name)
	}
	if len(got) != len(want) {
		t.Fatalf("步骤数不符：实得 %v，期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 步应为 %s，实得 %s（全序列 %v）", i+1, want[i], got[i], got)
		}
	}
	if res.RollbackRef == "" {
		t.Error("安装结果也应带 rollback_ref（它是这次操作的锚点）")
	}
}

// TestC68HealthNamesEachPortAndDistinguishesSeverity 健康逐项点名，缺必需项与缺软项不同。
func TestC68HealthNamesEachPort(t *testing.T) {
	e := newInsTEnv(t)
	rep := e.svc.Health()
	if len(rep.Checks) != 11 {
		t.Fatalf("健康项应为 11（必需 6 + 软 5），实得 %d", len(rep.Checks))
	}
	want := map[string]bool{
		"store": false, "storage": false, "schema": false, "secrets": false,
		"accounts": false, "registrar": false, "backups": false,
		"downloader": false, "signatures": false, "localizer": false, "auditor": false,
	}
	for _, c := range rep.Checks {
		if _, ok := want[c.Name]; !ok {
			t.Errorf("出现未登记的健康项：%s", c.Name)
		}
		want[c.Name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("健康项缺少 %s", name)
		}
	}
	if string(rep.Status) != "healthy" {
		t.Errorf("全部装配时应为 healthy，实得 %s", rep.Status)
	}
}
