package installer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/platform/preflight"
)

// ---------- 夹具 ----------

// insHost 是本机采集的替身。
//
// `seq` 让"第一次预检通过、第二次（doctor）阻断"这种时序场景可测——
// 而它恰好是「首次启动自检失败要回滚」这条判据唯一能被验到的形态
type insHost struct {
	snap  HostSnapshot
	err   error
	seq   []HostSnapshot
	calls int
}

func (h *insHost) Snapshot(_ context.Context, _ string, _ int) (HostSnapshot, error) {
	h.calls++
	if h.err != nil {
		return HostSnapshot{}, h.err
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

// insProbe 是一条外部服务探针。
type insProbe struct {
	kind, name, target string
	res                preflight.Result
}

func (p insProbe) Kind() string   { return p.kind }
func (p insProbe) Name() string   { return p.name }
func (p insProbe) Target() string { return p.target }
func (p insProbe) Check(context.Context) preflight.Result {
	r := p.res
	if r.Kind == "" {
		r.Kind = p.kind
	}
	if r.Name == "" {
		r.Name = p.name
	}
	return r
}

// insStorage 是目录存储的替身（全部在内存里，可注入指定路径的失败）。
type insStorage struct {
	mu      sync.Mutex
	files   map[string][]byte
	dirs    map[string]bool
	ops     []string
	removed []string

	failEnsure  map[string]error
	failWrite   map[string]error
	failRemove  map[string]error
	failRead    map[string]error
	mutateWrite map[string][]byte
	failRename  map[string]error
	failStat    map[string]error
}

func newInsStorage() *insStorage {
	return &insStorage{
		files:       map[string][]byte{},
		dirs:        map[string]bool{},
		failEnsure:  map[string]error{},
		failWrite:   map[string]error{},
		failRemove:  map[string]error{},
		failRead:    map[string]error{},
		mutateWrite: map[string][]byte{},
		failRename:  map[string]error{},
		failStat:    map[string]error{},
	}
}

func (s *insStorage) Stat(_ context.Context, path string) (contract.FileInfo, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failStat[path]; err != nil {
		return contract.FileInfo{}, false, err
	}
	if s.dirs[path] {
		return contract.FileInfo{Path: path, Dir: true}, true, nil
	}
	if b, ok := s.files[path]; ok {
		return contract.FileInfo{Path: path, Size: int64(len(b))}, true, nil
	}
	return contract.FileInfo{Path: path}, false, nil
}

func (s *insStorage) EnsureDir(_ context.Context, path string, _ uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failEnsure[path]; err != nil {
		return err
	}
	s.dirs[path] = true
	s.ops = append(s.ops, "mkdir:"+path)
	return nil
}

func (s *insStorage) WriteFile(_ context.Context, path string, data []byte, _ uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failWrite[path]; err != nil {
		return err
	}
	if m, ok := s.mutateWrite[path]; ok {
		data = m // 注入「写进去的不是读出来的」：读回校验必须挡住
	}
	s.files[path] = data
	s.ops = append(s.ops, "write:"+path)
	return nil
}

func (s *insStorage) ReadFile(_ context.Context, path string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failRead[path]; err != nil {
		return nil, err
	}
	if b, ok := s.files[path]; ok {
		return b, nil
	}
	return nil, os.ErrNotExist
}

func (s *insStorage) Remove(_ context.Context, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failRemove[path]; err != nil {
		return err
	}
	delete(s.dirs, path)
	for k := range s.files {
		if strings.HasPrefix(k, path+"/") || strings.HasPrefix(k, path+`\`) || k == path {
			delete(s.files, k)
		}
	}
	s.removed = append(s.removed, path)
	s.ops = append(s.ops, "remove:"+path)
	return nil
}

func (s *insStorage) Rename(_ context.Context, from, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failRename[from]; err != nil {
		return err
	}
	if b, ok := s.files[from]; ok {
		delete(s.files, from)
		s.files[to] = b
		return nil
	}
	if s.dirs[from] {
		delete(s.dirs, from)
		s.dirs[to] = true
		return nil
	}
	return os.ErrNotExist
}

// wrote 报告是否有过任何写入（用于验"预检阻断时零写入"）。
func (s *insStorage) wrote() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ops) > 0
}

// insSchema 是库迁移的替身。
type insSchema struct {
	calls int
	req   []contract.MigrateRequest
	err   error
}

func (s *insSchema) Migrate(_ context.Context, req contract.MigrateRequest) error {
	s.calls++
	s.req = append(s.req, req)
	return s.err
}

// insSecrets 是凭据库的替身。
type insSecrets struct {
	puts  int
	ref   string
	err   error
	empty bool
}

func (s *insSecrets) Put(_ context.Context, _ contract.PutSecretRequest) (string, error) {
	s.puts++
	if s.err != nil {
		return "", s.err
	}
	if s.ref != "" {
		return s.ref, nil
	}
	if s.empty {
		return "", nil
	}
	return "vault://install/session-signing", nil
}

// insAccounts 是账号的替身。
type insAccounts struct {
	existed bool
	secret  string
	err     error
	calls   int
}

func (s *insAccounts) CreateFirstAdmin(_ context.Context, _ contract.CreateAdminRequest) (contract.AdminAccount, bool, error) {
	s.calls++
	if s.err != nil {
		return contract.AdminAccount{}, false, s.err
	}
	secret := s.secret
	if secret == "" {
		secret = "S3cr3t-Initial"
	}
	return contract.AdminAccount{AccountID: "acc-1", Subject: "admin", InitialSecret: secret}, s.existed, nil
}

// insRegistrar 是服务注册的替身。
type insRegistrar struct {
	supported    bool
	err          error
	registered   int
	unregistered int
	specs        []contract.ServiceSpec
}

func newInsRegistrar() *insRegistrar { return &insRegistrar{supported: true} }

func (r *insRegistrar) Register(_ context.Context, spec contract.ServiceSpec) error {
	r.specs = append(r.specs, spec)
	r.registered++
	return r.err
}
func (r *insRegistrar) Unregister(_ context.Context, _ string) error {
	r.unregistered++
	return r.err
}
func (r *insRegistrar) Supported() bool { return r.supported }

// insBackups 是备份的替身。
type insBackups struct {
	backups    int
	restores   int
	err        error
	restoreErr error
}

func (b *insBackups) Backup(_ context.Context, _ contract.BackupRequest) (contract.BackupRef, error) {
	b.backups++
	if b.err != nil {
		return contract.BackupRef{}, b.err
	}
	return contract.BackupRef{Ref: "/tmp/bk-1", Checksum: "abc123456789", Bytes: 42}, nil
}

func (b *insBackups) Restore(_ context.Context, _ contract.RestoreRequest) error {
	b.restores++
	return b.restoreErr
}

// insDownloader 是下载出口的替身（**记录调用次数**：离线判据靠它）。
type insDownloader struct {
	calls int
	err   error
}

func (d *insDownloader) Fetch(_ context.Context, _ contract.FetchRequest) (int64, error) {
	d.calls++
	return 0, d.err
}

// insSignatures 是验签的替身。
type insSignatures struct {
	calls int
	err   error
}

func (s *insSignatures) Verify(_ context.Context, _ contract.VerifyRequest) error {
	s.calls++
	return s.err
}

// insLocalizer 是取词的替身（缺了实现退回内置中文，因此它只是"更贴心"）。
type insLocalizer struct{ calls int }

func (l *insLocalizer) T(context.Context, l10n.TRequest) (l10n.TResult, error) {
	l.calls++
	return l10n.TResult{Text: "安装向导", Hit: true}, nil
}

// insAuditor 是审计的替身。
type insAuditor struct {
	mu     sync.Mutex
	events []auditcontract.Event
}

func (a *insAuditor) Emit(_ context.Context, ev auditcontract.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
	return nil
}

// find 按 op 找一条审计事件。
func (a *insAuditor) find(op string) (auditcontract.Event, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.events {
		if v, ok := e.Details["op"]; ok && v == op {
			return e, true
		}
	}
	return auditcontract.Event{}, false
}

// insIDs 是稳定标识生成器。
type insIDs struct {
	n int
}

func (i *insIDs) next(kind string) string {
	i.n++
	return fmt.Sprintf("%s-%d", kind, i.n)
}

// insStore 是台账的可注入替身（包一层内存表，另加失败注入）。
type insStore struct {
	mu   sync.Mutex
	recs []contract.Record
	err  error
	seq  int
}

func newInsStore() *insStore { return &insStore{} }

func (s *insStore) Append(_ context.Context, rec contract.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.seq++
	if rec.RecordID == "" {
		rec.RecordID = fmt.Sprintf("rec-%d", s.seq)
	}
	s.recs = append(s.recs, rec)
	return nil
}

func (s *insStore) Latest(_ context.Context, dataDir string) (contract.Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return contract.Record{}, false, s.err
	}
	for i := len(s.recs) - 1; i >= 0; i-- {
		if s.recs[i].DataDir == dataDir {
			return s.recs[i], true, nil
		}
	}
	return contract.Record{}, false, nil
}

func (s *insStore) History(_ context.Context, dataDir string) ([]contract.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contract.Record, 0, 4)
	for _, r := range s.recs {
		if r.DataDir == dataDir {
			out = append(out, r)
		}
	}
	return out, nil
}

// states 返回某目录下的状态序列（用于验"只增不改"）。
func (s *insStore) states(dataDir string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, 4)
	for _, r := range s.recs {
		if r.DataDir == dataDir {
			out = append(out, string(r.State))
		}
	}
	return out
}

// insEnv 是一套完整装配。
type insEnv struct {
	svc      *Service
	store    *insStore
	storage  *insStorage
	schema   *insSchema
	secrets  *insSecrets
	accounts *insAccounts
	reg      *insRegistrar
	backups  *insBackups
	dl       *insDownloader
	sigs     *insSignatures
	audit    *insAuditor
	loc      *insLocalizer
	host     *insHost
	probes   []preflight.Probe
	ids      *insIDs
	dataDir  string
}

// newInsEnv 构造一套默认全绿的装配。
func newInsEnv(t *testing.T) *insEnv {
	t.Helper()
	e := &insEnv{
		store:    newInsStore(),
		storage:  newInsStorage(),
		schema:   &insSchema{},
		secrets:  &insSecrets{},
		accounts: &insAccounts{},
		reg:      newInsRegistrar(),
		backups:  &insBackups{},
		dl:       &insDownloader{},
		sigs:     &insSignatures{},
		audit:    &insAuditor{},
		loc:      &insLocalizer{},
		ids:      &insIDs{},
		dataDir:  t.TempDir(),
		host: &insHost{snap: HostSnapshot{
			Platform:          "linux",
			Arch:              "x86_64",
			MemAvailableBytes: MinMemoryBytes * 2,
			DataDirFreeBytes:  MinDiskBytes * 2,
			DataDirWritable:   true,
			PortFree:          true,
		}},
	}
	// install / upgrade 都要把当前二进制落进实例内，源必须真实可读。
	// 直接写 files 而非走 WriteFile：铺底是夹具初态，不该计入「零写入」判据的 ops。
	e.storage.files["/usr/local/bin/aei"] = []byte("binary-body-2.71")
	e.rebuild()
	return e
}

// opts 组装 Option 列表（**逐个判 nil 才注入**，这样 `drop` 能真的摘掉端口）。
func (e *insEnv) opts() []Option {
	out := []Option{
		WithVersion("2.68.0"),
		WithBinaryPath("/usr/local/bin/aei"),
		WithClock(func() time.Time { return time.Unix(1700000000, 0).UTC() }),
		WithIDFunc(e.ids.next),
		WithMetrics(metrics.NewMem()),
		// 读可执行文件的退避不真等——用例要的是「重试发生了」，
		// 不是「机器睡了 150ms」。
		WithSleeper(func(time.Duration) {}),
	}
	if e.store != nil {
		out = append(out, WithStore(e.store))
	}
	if e.storage != nil {
		out = append(out, WithStorage(e.storage))
	}
	if e.schema != nil {
		out = append(out, WithSchema(e.schema))
	}
	if e.secrets != nil {
		out = append(out, WithSecrets(e.secrets))
	}
	if e.accounts != nil {
		out = append(out, WithAccounts(e.accounts))
	}
	if e.reg != nil {
		out = append(out, WithRegistrar(e.reg))
	}
	if e.backups != nil {
		out = append(out, WithBackups(e.backups))
	}
	if e.dl != nil {
		out = append(out, WithDownloader(e.dl))
	}
	if e.sigs != nil {
		out = append(out, WithSignatures(e.sigs))
	}
	if e.audit != nil {
		out = append(out, WithAuditor(e.audit))
	}
	if e.loc != nil {
		out = append(out, WithLocalizer(e.loc))
	}
	if e.host != nil {
		out = append(out, WithHost(e.host))
	}
	out = append(out, WithProbes(e.probes...))
	return out
}

// rebuild 重建 Service。
func (e *insEnv) rebuild() { e.svc = New(e.opts()...) }

// drop 摘掉若干端口（按名字）。
func (e *insEnv) drop(names ...string) {
	for _, n := range names {
		switch n {
		case "store":
			e.store = nil
		case "storage":
			e.storage = nil
		case "schema":
			e.schema = nil
		case "secrets":
			e.secrets = nil
		case "accounts":
			e.accounts = nil
		case "registrar":
			e.reg = nil
		case "backups":
			e.backups = nil
		case "downloader":
			e.dl = nil
		case "signatures":
			e.sigs = nil
		case "auditor":
			e.audit = nil
		case "localizer":
			e.loc = nil
		case "host":
			e.host = nil
		}
	}
	e.rebuild()
}

// profile 返回一份默认画像。
func (e *insEnv) profile() contract.Profile {
	return contract.Profile{Mode: contract.ModeSingle, DataDir: e.dataDir, Port: contract.DefaultPort, Locale: "zh-Hans"}
}

// install 跑一次安装。
func (e *insEnv) install() (contract.Result, error) {
	return e.svc.Install(context.Background(), contract.InstallRequest{Profile: e.profile()})
}

// ---------- 辅助 ----------

// insCode 取错误码字符串。
func insCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

// insDetail 取错误详情里的某一项。
//
// 断言「点名了哪个端口」只能走这里：`Error()` 只带码与消息，详情在
// `Details` 里——6.9.3 要求的「可执行的修复建议」也走同一条路，
// 而它正是靠详情才能递给调用方
func insDetail(err error, key string) (any, bool) {
	e, ok := perrors.As(err)
	if !ok {
		return nil, false
	}
	v, ok := e.Details[key]
	return v, ok
}

// insPath 拼路径（用 filepath，保证在 Windows 上与实现拼出同一串）。
func insPath(parts ...string) string { return filepath.Join(parts...) }

// stepNames 取步骤名序列。
func stepNames(res contract.Result) []string {
	out := make([]string, 0, len(res.Steps))
	for _, s := range res.Steps {
		out = append(out, string(s.Name))
	}
	return out
}

// hasStep 结果里是否有某一步且状态为给定值。
func hasStep(res contract.Result, name contract.StepName, st contract.StepStatus) bool {
	for _, s := range res.Steps {
		if s.Name == name && s.Status == st {
			return true
		}
	}
	return false
}

// insFail 断言错误码。
func insFail(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望失败（%s），实际成功", want)
	}
	if got := insCode(err); got != want {
		t.Fatalf("错误码实得 %q（%v），期望 %s", got, err, want)
	}
}

// ---------- 预检 ----------

// TestPrecheckReturnsErrorWhenHostUnavailable 采集失败是退出码 3，不是"通过"。
//
// 6.9.3 把"命令自身执行失败"单列成退出码 3 并要求**不得视为检查通过**。
// 一台采集不到任何信息的机器若被判成"环境健康"，接下来就是装上、然后
// 启动失败，而失败原因与"采集失败"毫无关系。
func TestPrecheckReturnsErrorWhenHostUnavailable(t *testing.T) {
	e := newInsEnv(t)
	e.host.err = errors.New("statfs: permission denied")

	rep, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeSingle, DataDir: e.dataDir,
	})
	insFail(t, err, "INS-503-012")
	if len(rep.Checks) != 0 {
		t.Errorf("采集失败时不应产出任何检查项，实得 %d 条", len(rep.Checks))
	}
}

// TestPrecheckSkipsUnknownMemoryButBlocksOnLowDisk 取不到不等于不足；磁盘不足才阻断。
func TestPrecheckSkipsUnknownMemoryButBlocksOnLowDisk(t *testing.T) {
	e := newInsEnv(t)
	e.host.snap = HostSnapshot{
		Platform: "linux", Arch: "x86_64",
		MemAvailableBytes: 0, // 取不到
		DataDirFreeBytes:  MinDiskBytes - 1,
		DataDirWritable:   true,
		PortFree:          true,
	}
	rep, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeSingle, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("预检不该报错：%v", err)
	}
	if rep.Verdict != contract.VerdictBlock {
		t.Fatalf("磁盘不足应阻断，实得 %s", rep.Verdict)
	}
	byName := map[string]contract.Check{}
	for _, c := range rep.Checks {
		byName[c.Name] = c
	}
	if got := byName[contract.CheckMemory].Level; got != contract.LevelSkip {
		t.Errorf("取不到内存应为 skip（macOS 与容器常见），实得 %s", got)
	}
	if got := byName[contract.CheckDisk].Level; got != contract.LevelBlock {
		t.Errorf("磁盘不足应为 block，实得 %s", got)
	}
	if byName[contract.CheckDisk].Advice == "" {
		t.Error("阻断项必须带可执行的修复建议（6.9.3）")
	}
}

// TestPrecheckWarnsOnOccupiedPortInsteadOfBlocking 端口占用是 warn，不是 block。
//
// **这条判据决定了升级能不能装得上**：升级时占用端口的多半是本实例自己。
// 判成 block 会让每一次升级都被自己的服务挡住，而那个失败是确定会发生的
// 误判。真冲突会在首次启动自检里以"启动失败"的形式暴露，那时它是确凿的。
func TestPrecheckWarnsOnOccupiedPort(t *testing.T) {
	e := newInsEnv(t)
	e.host.snap.PortFree = false

	rep, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeSingle, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("预检不该报错：%v", err)
	}
	if rep.Verdict != contract.VerdictWarn {
		t.Fatalf("端口占用应判 warn，实得 %s", rep.Verdict)
	}
	for _, c := range rep.Checks {
		if c.Name != contract.CheckPort {
			continue
		}
		if c.Level != contract.LevelWarn {
			t.Errorf("端口项应为 warn，实得 %s", c.Level)
		}
		if !strings.Contains(c.Advice, "本实例") {
			t.Errorf("建议里应说明「本实例正在运行」这种正常情形，实得 %q", c.Advice)
		}
	}
}

// TestPrecheckMapsProbeStatusOneToOne 外部服务结论一一映射，不做折叠。
//
// `skip` 折叠成 `ok` 是"没查过也记成通过"；`error` 折叠成 `warn` 是
// 把"不得启动"降级成"可以启动"。两条都会让报告失去意义。
func TestPrecheckMapsProbeStatusOneToOne(t *testing.T) {
	cases := []struct {
		in   preflight.Status
		want contract.CheckLevel
	}{
		{preflight.StatusOK, contract.LevelOK},
		{preflight.StatusWarn, contract.LevelWarn},
		{preflight.StatusSkip, contract.LevelSkip},
		{preflight.StatusError, contract.LevelBlock},
	}
	for _, c := range cases {
		e := newInsEnv(t)
		e.probes = []preflight.Probe{insProbe{
			kind: "redis", name: "Redis 缓存与队列",
			res: preflight.Result{Status: c.in, Detail: "探测结论"},
		}}
		e.rebuild()

		rep, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
			Mode: contract.ModeSingle, DataDir: e.dataDir,
		})
		if err != nil {
			t.Fatalf("%s：预检不该报错：%v", c.in, err)
		}
		var got contract.CheckLevel
		for _, ck := range rep.Checks {
			if ck.Name == "redis" {
				got = ck.Level
			}
		}
		if got != c.want {
			t.Errorf("%s 应映射为 %s，实得 %s", c.in, c.want, got)
		}
		if c.want == contract.LevelBlock {
			var advice string
			for _, ck := range rep.Checks {
				if ck.Name == "redis" {
					advice = ck.Advice
				}
			}
			if advice == "" {
				t.Error("外部服务阻断时必须补一条修复建议")
			}
		}
	}
}

// TestPrecheckTreatsUnconfiguredServiceAsWarnInStandardMode 标准形态下"没配置"是配置缺失。
//
// 单机形态反之：把它判成缺失，等于逼用户去违反"零外部依赖"这条硬约束。
func TestPrecheckTreatsUnconfiguredServiceAsWarnInStandardMode(t *testing.T) {
	e := newInsEnv(t)
	e.probes = []preflight.Probe{insProbe{
		kind: "postgres", name: "PostgreSQL",
		res: preflight.Result{Status: preflight.StatusSkip, Detail: "未配置"},
	}}
	e.rebuild()

	single, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeSingle, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("单机形态预检不该报错：%v", err)
	}
	standard, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeStandard, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("标准形态预检不该报错：%v", err)
	}
	if single.Verdict != contract.VerdictOK {
		t.Errorf("单机形态下未配置外部服务应视为不适用，实得 %s", single.Verdict)
	}
	if standard.Verdict != contract.VerdictWarn {
		t.Errorf("标准形态下未配置外部服务应判 warn，实得 %s", standard.Verdict)
	}
}

// TestPrecheckOrderIsStable 两次预检的检查项顺序完全一致。
//
// 顺序不稳，安装日志里那份报告就没办法与人手里那份逐行 diff，
// 排障退化成"猜哪一次的结论才是真的"。
func TestPrecheckOrderIsStable(t *testing.T) {
	e := newInsEnv(t)
	e.probes = []preflight.Probe{
		insProbe{kind: "redis", name: "Redis", res: preflight.Result{Status: preflight.StatusSkip}},
		insProbe{kind: "postgres", name: "PostgreSQL", res: preflight.Result{Status: preflight.StatusSkip}},
	}
	e.rebuild()

	first, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeStandard, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("预检失败：%v", err)
	}
	second, err := e.svc.Precheck(context.Background(), contract.PrecheckRequest{
		Mode: contract.ModeStandard, DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("预检失败：%v", err)
	}
	a, b := make([]string, 0, len(first.Checks)), make([]string, 0, len(second.Checks))
	for _, c := range first.Checks {
		a = append(a, c.Name)
	}
	for _, c := range second.Checks {
		b = append(b, c.Name)
	}
	if strings.Join(a, ",") != strings.Join(b, ",") {
		t.Fatalf("检查项顺序不稳定：\n第一次 %v\n第二次 %v", a, b)
	}
	// 顺序也必须是约定的那个：本地项在前、外部服务在后
	want := []string{
		contract.CheckPlatform, contract.CheckArch, contract.CheckMemory,
		contract.CheckDisk, contract.CheckPort, contract.CheckDataDir,
		"redis", "postgres",
	}
	if strings.Join(a, ",") != strings.Join(want, ",") {
		t.Errorf("检查项顺序不符：实得 %v，期望 %v", a, want)
	}
}

// ---------- 安装：失败与回滚 ----------

// TestInstallFailsWhenPortsMissing 缺必需端口即拒绝，且点名缺哪个。
func TestInstallFailsWhenPortsMissing(t *testing.T) {
	e := newInsEnv(t)
	e.drop("store")

	res, err := e.install()
	insFail(t, err, "INS-503-013")
	if res.OK {
		t.Error("Result.OK 必须与 err 一致")
	}
	if v, ok := insDetail(err, "missing"); !ok || !strings.Contains(fmt.Sprint(v), "store") {
		t.Errorf("错误应点名缺失的端口，实得：%v", err)
	}
	if e.storage.wrote() {
		t.Error("端口不全时不得产生任何写入")
	}
}

// TestInstallRejectsRelativePath 数据目录必须绝对。
//
// 相对路径在安装成功后就没有意义了——服务的工作目录是它自己注册的那一个，
// 而"安装时在哪个目录敲的命令"不会被记住。
func TestInstallRejectsRelativePath(t *testing.T) {
	e := newInsEnv(t)
	req := contract.InstallRequest{Profile: e.profile()}
	req.Profile.DataDir = "data/aei"

	_, err := e.svc.Install(context.Background(), req)
	insFail(t, err, "INS-400-001")
	if e.storage.wrote() {
		t.Error("画像非法时不得产生任何写入")
	}
}

// TestPrecheckBlockedAbortsBeforeAnyWrite 预检阻断时零写入。
//
// "不做带病安装"如果只在报告里写着，它就不是一条判据；能证明它的只有
// **存储上一个字节都没变**。
func TestPrecheckBlockedAbortsBeforeAnyWrite(t *testing.T) {
	e := newInsEnv(t)
	e.host.snap.DataDirWritable = false

	res, err := e.install()
	insFail(t, err, "INS-422-002")
	if e.storage.wrote() {
		t.Errorf("预检阻断后不得有任何写入，实得操作 %v", e.storage.ops)
	}
	if len(e.store.recs) != 0 {
		t.Errorf("预检阻断后不得写台账，实得 %d 条", len(e.store.recs))
	}
	if !hasStep(res, contract.StepPrecheck, contract.StepFailed) {
		t.Errorf("预检应记为失败，实得 %v", stepNames(res))
	}
}

// TestInstallFailureRollsBackAndRemovesCreatedDir 装到一半失败要回滚，不留半装。
func TestInstallFailureRollsBack(t *testing.T) {
	e := newInsEnv(t)
	e.schema.err = errors.New("迁移脚本执行失败")

	res, err := e.install()
	if err == nil {
		t.Fatal("迁移失败时安装必须失败")
	}
	if res.OK {
		t.Error("Result.OK 必须与 err 一致")
	}
	// rollback_ref 必须在第一次写入之前就存在——否则失败时没有东西可回滚
	if res.RollbackRef == "" {
		t.Fatal("失败结果必须带 rollback_ref")
	}
	if !hasStep(res, contract.StepRollback, contract.StepSucceeded) {
		t.Fatalf("应记录一步成功的回滚，实得 %v", stepNames(res))
	}
	if len(e.storage.removed) == 0 {
		t.Fatal("回滚必须删除本次创建的目录")
	}
	got := e.store.states(e.dataDir)
	want := []string{string(contract.StateInstalling), string(contract.StateRolledBack)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("台账状态序列不符：实得 %v，期望 %v", got, want)
	}
}

// TestRollbackFailureOverridesOriginalError 回滚也失败时，结论必须盖过原始失败。
//
// 用原始错误盖住"还原也没成功"，用户会以为重跑一次就好，
// 而机器停在一个既不新也不旧的中间状态。
func TestRollbackFailureOverridesOriginalError(t *testing.T) {
	e := newInsEnv(t)
	e.schema.err = errors.New("迁移脚本执行失败")
	e.storage.failRemove[e.dataDir] = errors.New("目录被占用，无法删除")

	_, err := e.install()
	insFail(t, err, "INS-503-008") // ErrRollbackFailed
	if !strings.Contains(err.Error(), "迁移脚本执行失败") {
		t.Errorf("回滚失败的错误里必须保留原始原因，实得：%v", err)
	}
	got := e.store.states(e.dataDir)
	if got[len(got)-1] != string(contract.StateFailed) {
		t.Errorf("回滚失败后台账状态应为 failed，实得 %v", got)
	}
}

// TestInstallKeepsPreExistingDataDir 回滚不得删掉本来就存在的目录。
//
// 删掉一个本来就在的目录，就是把别人的数据当成自己装的。
func TestInstallKeepsPreExistingDataDir(t *testing.T) {
	e := newInsEnv(t)
	e.storage.dirs[e.dataDir] = true // 目录预先存在
	e.schema.err = errors.New("迁移失败")

	res, _ := e.install()
	for _, r := range e.storage.removed {
		if r == e.dataDir {
			t.Fatalf("回滚不得删除预先存在的数据目录（%v）", e.storage.removed)
		}
	}
	if s, ok := res.StepOf(contract.StepRollback); !ok || !strings.Contains(s.Detail, "无需删除") {
		t.Errorf("回滚步骤应说明「未创建新目录」，实得 %+v", s)
	}
}

// TestPlaintextCredentialIsRejected 凭据不是 vault:// 引用即拒绝写入。
//
// 6.9.7 要求"安装过程不落任何明文"。这条落成一个会失败的检查，
// 而不是"实现记得别写"——告警之后继续写，泄露已经发生了。
func TestPlaintextCredentialIsRejected(t *testing.T) {
	e := newInsEnv(t)
	e.secrets.ref = "plain-secret-value"

	res, err := e.install()
	insFail(t, err, "INS-422-009")
	if !hasStep(res, contract.StepInitCredentials, contract.StepFailed) {
		t.Errorf("凭据步骤应记为失败，实得 %v", stepNames(res))
	}
	for path, body := range e.storage.files {
		if strings.Contains(string(body), "plain-secret-value") {
			t.Errorf("明文凭据不得落盘（%s）", path)
		}
	}
}

// ---------- 安装：成功路径 ----------

// TestInstallSucceedsAndRecordsLedger 全流程成功，台账只增两条。
func TestInstallSucceedsAndRecordsLedger(t *testing.T) {
	e := newInsEnv(t)

	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if !res.OK {
		t.Error("成功时 Result.OK 必须为真")
	}
	if res.Version != "2.68.0" {
		t.Errorf("版本应为 2.68.0，实得 %q", res.Version)
	}
	// **台账只增**：installing → installed，两次追加而不是一次改写
	got := e.store.states(e.dataDir)
	want := []string{string(contract.StateInstalling), string(contract.StateInstalled)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("台账状态序列不符：实得 %v，期望 %v", got, want)
	}
	// 计划里的九步全部走完（含两步前置锚点）
	for _, n := range []contract.StepName{
		contract.StepPrecheck, contract.StepResolveInstance, contract.StepInitDirs,
		contract.StepInitSchema, contract.StepInitAdmin, contract.StepInitCredentials,
		contract.StepRegisterService, contract.StepDoctor,
	} {
		if _, ok := res.StepOf(n); !ok {
			t.Errorf("缺少步骤 %s（实得 %v）", n, stepNames(res))
		}
	}
	if e.reg.registered != 1 {
		t.Errorf("服务应注册一次，实得 %d", e.reg.registered)
	}
	if !strings.Contains(mustText(res.StepOf(contract.StepDoctor)), "用户站点") {
		t.Error("首次自检通过后应指向用户站点（6.9.7 步骤⑥）")
	}
}

// TestAdminSecretNeverLeaksIntoSteps 初始口令只出现在 AdminSecret 一个字段里。
//
// 步骤详情会进安装日志、进工单、进聊天窗口。"展示一次"是必要的，
// "写进日志"是泄露——两者之差只有一处字段。
func TestAdminSecretNeverLeaksIntoSteps(t *testing.T) {
	e := newInsEnv(t)
	e.accounts.secret = "S3cr3t-Initial-9f2a"

	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if res.AdminSecret != "S3cr3t-Initial-9f2a" {
		t.Fatalf("初始口令应出现在 AdminSecret，实得 %q", res.AdminSecret)
	}
	// 除 AdminSecret 之外的任何地方都不许有它
	clone := res
	clone.AdminSecret = ""
	b, err := json.Marshal(clone)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	if strings.Contains(string(b), "S3cr3t-Initial-9f2a") {
		t.Fatalf("初始口令泄漏到其它字段：%s", string(b))
	}
	// 也不许落盘
	for path, body := range e.storage.files {
		if strings.Contains(string(body), "S3cr3t-Initial-9f2a") {
			t.Errorf("初始口令不得落盘（%s）", path)
		}
	}
}

// TestAdminIsNotResetWhenAlreadyExists 重装不重置首个管理员口令。
//
// 用户重装是为了修别的问题，结果把自己锁在门外——这是最容易发生、
// 也最容易被忽略的一类破坏。
func TestAdminIsNotResetWhenAlreadyExists(t *testing.T) {
	e := newInsEnv(t)
	e.accounts.existed = true
	e.accounts.secret = "" // 已存在时不该有口令

	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if res.AdminSecret != "" {
		t.Errorf("管理员已存在时不得产出新口令，实得 %q", res.AdminSecret)
	}
	s, _ := res.StepOf(contract.StepInitAdmin)
	if !strings.Contains(s.Detail, "未重置") {
		t.Errorf("步骤详情应说明未重置口令，实得 %q", s.Detail)
	}
}

// TestOfflineModeNeverTouchesDownloader 离线路径上一次出站都没有。
//
// 这就是"安装不产生授权动作"能被验证的形态：只要安装过程里存在任何
// 在线校验、激活或用量回传，离线安装就必然失败。因此"离线能装成功"
// 本身就是那条承诺的证据——不需要任何人去数有没有激活逻辑。
func TestOfflineModeNeverTouchesDownloader(t *testing.T) {
	e := newInsEnv(t)
	p := e.profile()
	p.Offline = true
	p.WithModels = []string{"https://example.com/model.bin"}

	res, err := e.svc.Install(context.Background(), contract.InstallRequest{Profile: p})
	if err != nil {
		t.Fatalf("离线安装必须成功：%v", err)
	}
	if e.dl.calls != 0 {
		t.Fatalf("离线模式下不得有任何下载调用，实得 %d 次", e.dl.calls)
	}
	if !hasStep(res, contract.StepFetchAssets, contract.StepSkipped) {
		t.Errorf("离线模式下可选资产应记为跳过，实得 %v", stepNames(res))
	}
}

// TestMissingDownloaderIsAFailureNotASkip 要下但下不了，是失败不是跳过。
//
// 三种情形不能合并：没指定（跳过）、离线（跳过）、端口没装配（失败）。
// 合成一个"跳过"之后，用户会在几天后发现模型不存在，
// 而安装日志里写着"跳过：未指定可选资产"。
func TestMissingDownloaderIsAFailureNotASkip(t *testing.T) {
	e := newInsEnv(t)
	e.drop("downloader")
	p := e.profile()
	p.WithModels = []string{"https://example.com/model.bin"}

	res, err := e.svc.Install(context.Background(), contract.InstallRequest{Profile: p})
	insFail(t, err, "INS-503-005")
	if !hasStep(res, contract.StepFetchAssets, contract.StepFailed) {
		t.Errorf("下载端口缺失应记为失败，实得 %v", stepNames(res))
	}
}

// TestNoModelsMeansSkip 没指定可选资产是跳过。
func TestNoModelsMeansSkip(t *testing.T) {
	e := newInsEnv(t)
	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if !hasStep(res, contract.StepFetchAssets, contract.StepSkipped) {
		t.Errorf("未指定可选资产应记为跳过，实得 %v", stepNames(res))
	}
}

// TestRegistrarUnsupportedDegradesToSkip 平台不支持时降级为手动启动并如实记录。
func TestRegistrarUnsupportedDegradesToSkip(t *testing.T) {
	e := newInsEnv(t)
	e.reg.supported = false

	res, err := e.install()
	if err != nil {
		t.Fatalf("安装应成功：%v", err)
	}
	if !hasStep(res, contract.StepRegisterService, contract.StepSkipped) {
		t.Errorf("不支持服务注册时应记跳过，实得 %v", stepNames(res))
	}
	s, _ := res.StepOf(contract.StepRegisterService)
	if !strings.Contains(s.Detail, "aei serve") {
		t.Errorf("跳过时应给出手动启动命令，实得 %q", s.Detail)
	}
}

// TestRegistrationFailureRollsBack 注册失败要回滚（它是最后一次写入）。
func TestRegistrationFailureRollsBack(t *testing.T) {
	e := newInsEnv(t)
	e.reg.err = errors.New("systemctl 拒绝：权限不足")

	res, err := e.install()
	insFail(t, err, "INS-503-005")
	if !hasStep(res, contract.StepRollback, contract.StepSucceeded) {
		t.Errorf("注册失败后必须回滚，实得 %v", stepNames(res))
	}
}

// TestDoctorFailureRollsBack 首次自检失败要回滚。
//
// 前面那份预检是**安装前**的环境；这一步回答的是"装完之后还能不能跑"。
// 目录建了、库迁了、服务注册了，任何一项做坏了都会在这里显形。
func TestDoctorFailureRollsBack(t *testing.T) {
	e := newInsEnv(t)
	ok := e.host.snap
	blocked := ok
	blocked.DataDirWritable = false
	// 第一次（预检）通过，第二次（doctor）阻断
	e.host.seq = []HostSnapshot{ok, blocked}

	res, err := e.install()
	insFail(t, err, "INS-422-002")
	if !hasStep(res, contract.StepDoctor, contract.StepFailed) {
		t.Errorf("doctor 应记为失败，实得 %v", stepNames(res))
	}
	if !hasStep(res, contract.StepRollback, contract.StepSucceeded) {
		t.Errorf("doctor 失败后必须回滚，实得 %v", stepNames(res))
	}
}

// TestInstallRejectsExistingInstance 已装过的机器再装是 409，且状态点名。
func TestInstallRejectsExistingInstance(t *testing.T) {
	e := newInsEnv(t)
	if err := e.store.Append(context.Background(), contract.Record{
		InstanceID: "inst-old", DataDir: e.dataDir,
		State: contract.StateInstalled, Version: "1.60",
	}); err != nil {
		t.Fatalf("铺底数据失败：%v", err)
	}

	_, err := e.install()
	insFail(t, err, "INS-409-003")
	if v, ok := insDetail(err, "state"); !ok || fmt.Sprint(v) != "installed" {
		t.Errorf("409 应点名当前状态，实得：%v", err)
	}
	if e.storage.wrote() {
		t.Error("已存在实例时不得产生任何写入")
	}
}

// TestInstallAllowedAfterRolledBack 回滚过的机器可以再装。
func TestInstallAllowedAfterRolledBack(t *testing.T) {
	e := newInsEnv(t)
	if err := e.store.Append(context.Background(), contract.Record{
		InstanceID: "inst-old", DataDir: e.dataDir, State: contract.StateRolledBack,
	}); err != nil {
		t.Fatalf("铺底数据失败：%v", err)
	}
	if _, err := e.install(); err != nil {
		t.Fatalf("回滚过的机器应能重装：%v", err)
	}
}

// TestLedgerFailureDoesNotFailTheInstall 台账写不进只告警，不把已发生的安装报成失败。
func TestLedgerFailureDoesNotFailTheInstall(t *testing.T) {
	e := newInsEnv(t)
	// 只让 Append 失败：读路径（Latest）正常，于是"没有实例"的判定仍然成立
	e.svc.store = &insStoreFailAppend{inner: e.store}

	res, err := e.install()
	if err != nil {
		t.Fatalf("台账不可用不应让安装失败：%v", err)
	}
	if !res.OK {
		t.Error("安装成功时 Result.OK 必须为真")
	}
}

// insStoreFailAppend 只让 Append 失败（读路径正常）。
type insStoreFailAppend struct{ inner *insStore }

func (s *insStoreFailAppend) Append(context.Context, contract.Record) error {
	return errors.New("C23 不可用")
}
func (s *insStoreFailAppend) Latest(ctx context.Context, d string) (contract.Record, bool, error) {
	return s.inner.Latest(ctx, d)
}
func (s *insStoreFailAppend) History(ctx context.Context, d string) ([]contract.Record, error) {
	return s.inner.History(ctx, d)
}

// ---------- 升级 ----------

// TestUpgradeRequiresInstance 没装过就升级是 404。
func TestUpgradeRequiresInstance(t *testing.T) {
	e := newInsEnv(t)
	_, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.68.0", DataDir: e.dataDir,
	})
	insFail(t, err, "INS-404-006")
}

// TestUpgradeSameVersionConflicts 同版本升级是 409。
//
// 报成功会让脚本化的重复部署永远停在这里，而它以为自己每次都升上去了。
func TestUpgradeSameVersionConflicts(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	_, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.68.0", DataDir: e.dataDir,
	})
	insFail(t, err, "INS-409-007")
}

// TestUpgradeBackupsBeforeSwapping 备份必须发生在换版本之前。
func TestUpgradeBackupsBeforeSwapping(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	res, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	if e.backups.backups != 1 {
		t.Fatalf("升级应备份一次，实得 %d", e.backups.backups)
	}
	names := stepNames(res)
	bi, si := -1, -1
	for i, n := range names {
		switch n {
		case string(contract.StepBackup):
			bi = i
		case string(contract.StepSwapBinary):
			si = i
		}
	}
	if bi < 0 || si < 0 || bi > si {
		t.Fatalf("备份必须排在换版本之前，实得顺序 %v", names)
	}
	if res.RollbackRef != "/tmp/bk-1" {
		t.Errorf("升级结果的 rollback_ref 应指向备份，实得 %q", res.RollbackRef)
	}
}

// TestUpgradeAbortsWhenBackupFails 备份失败即中止（还没写任何东西）。
func TestUpgradeAbortsWhenBackupFails(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.backups.err = errors.New("磁盘已满，备份失败")

	res, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.dataDir,
	})
	if err == nil {
		t.Fatal("备份失败时升级必须中止")
	}
	if hasStep(res, contract.StepSwapBinary, contract.StepSucceeded) {
		t.Errorf("备份失败后不得换版本，实得 %v", stepNames(res))
	}
	if e.schema.calls != 1 {
		t.Errorf("备份失败后不得执行迁移，迁移调用 %d 次", e.schema.calls)
	}
}

// TestUpgradeNeverPurgesData 升级路径上不存在清除数据的步骤。
//
// 这条不是靠"实现记得别删"，而是 `StepAllowed(OpUpgrade, StepPurgeData)`
// 恒为 false——计划里根本造不出那一步。
func TestUpgradeNeverPurgesData(t *testing.T) {
	if contract.StepAllowed(contract.OpUpgrade, contract.StepPurgeData) {
		t.Fatal("升级计划不得包含清除数据步骤")
	}
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	res, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.dataDir,
	})
	if err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	for _, s := range res.Steps {
		if s.Name == contract.StepPurgeData {
			t.Fatalf("升级结果里出现了清除数据步骤：%v", stepNames(res))
		}
	}
	for _, p := range e.storage.removed {
		// 之后二进制替换会清理自己的旧副本 / 临时文件；那不是清除数据。
		// 但**任何数据子树都不许删**——判据按被删路径的形状判，不按「有没有删」判。
		if !strings.HasSuffix(p, ".previous") && !strings.HasSuffix(p, ".new") {
			t.Errorf("升级不得删除数据，实得 %v", e.storage.removed)
		}
	}
	// 升级必须真的把二进制落到实例内，而不是只写一个 version 标记。
	dst := installedBinaryPath(e.dataDir, "/usr/local/bin/aei")
	got, err := e.storage.ReadFile(context.Background(), dst)
	if err != nil || string(got) != "binary-body-2.71" {
		t.Errorf("升级后实例二进制应与当前可执行文件逐字节一致，实得 %q / %v", got, err)
	}
	sw, ok := res.StepOf(contract.StepSwapBinary)
	if !ok || sw.Status != contract.StepSucceeded || !strings.Contains(sw.Detail, "二进制已原地替换") {
		t.Errorf("换二进制步骤必须真的替换，实得 %+v", sw)
	}
}

// TestUpgradeWithoutBackupCannotRollback 显式关掉备份时，失败就没有退路。
//
// 这种情况下必须**大声说出来**：回滚步骤要失败、结论要盖过原始失败，
// 而不是悄悄把"没备份"当成"回滚成功"。
func TestUpgradeWithoutBackupCannotRollback(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.schema.err = errors.New("迁移失败")
	no := false

	res, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: "2.71.0", DataDir: e.dataDir, Backup: &no,
	})
	if err == nil {
		t.Fatal("迁移失败时升级必须失败")
	}
	if !hasStep(res, contract.StepBackup, contract.StepSkipped) {
		t.Errorf("禁用备份应记为跳过，实得 %v", stepNames(res))
	}
	if !hasStep(res, contract.StepRollback, contract.StepFailed) {
		t.Errorf("没有备份时回滚必须失败（而不是假装成功），实得 %v", stepNames(res))
	}
	insFail(t, err, "INS-503-008")
}

// ---------- 卸载 ----------

// TestUninstallKeepsDataByDefault 默认卸载保留数据。
func TestUninstallKeepsDataByDefault(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	before := len(e.storage.files)

	res, err := e.svc.Uninstall(context.Background(), contract.UninstallRequest{DataDir: e.dataDir})
	if err != nil {
		t.Fatalf("卸载应成功：%v", err)
	}
	if len(e.storage.removed) != 0 {
		t.Fatalf("默认卸载不得删除目录，实得 %v", e.storage.removed)
	}
	if !hasStep(res, contract.StepPurgeData, contract.StepSkipped) {
		t.Errorf("清数据步骤应记为跳过，实得 %v", stepNames(res))
	}
	if len(e.storage.files) != before {
		t.Errorf("默认卸载不得改动文件，实得 %d → %d", before, len(e.storage.files))
	}
	if e.reg.unregistered != 1 {
		t.Errorf("服务应注销一次，实得 %d", e.reg.unregistered)
	}
}

// TestUninstallPurgeRequiresMatchingToken 清数据必须带对得上的确认令牌。
func TestUninstallPurgeRequiresMatchingToken(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	rec, ok, _ := e.store.Latest(context.Background(), e.dataDir)
	if !ok {
		t.Fatal("应有一条台账")
	}

	// 不带令牌
	_, err := e.svc.Uninstall(context.Background(), contract.UninstallRequest{
		DataDir: e.dataDir, PurgeData: true,
	})
	insFail(t, err, "INS-400-001")
	if len(e.storage.removed) != 0 {
		t.Fatal("令牌缺失时不得删除任何东西")
	}

	// 拿别的实例的令牌
	_, err = e.svc.Uninstall(context.Background(), contract.UninstallRequest{
		DataDir: e.dataDir, PurgeData: true,
		ConfirmToken: contract.PurgeToken("inst-other", e.dataDir),
	})
	insFail(t, err, "INS-400-001")
	if len(e.storage.removed) != 0 {
		t.Fatal("令牌不符时不得删除任何东西")
	}

	// 对得上才放行
	if _, err := e.svc.Uninstall(context.Background(), contract.UninstallRequest{
		DataDir: e.dataDir, PurgeData: true,
		ConfirmToken: contract.PurgeToken(rec.InstanceID, e.dataDir),
	}); err != nil {
		t.Fatalf("正确令牌应放行：%v", err)
	}
	if len(e.storage.removed) != 1 {
		t.Fatalf("应删除一次目录，实得 %v", e.storage.removed)
	}
	// 审计必须在删除之前落：删完就再也查不到"谁清掉了哪个目录"
	if _, ok := e.audit.find("uninstall_purge"); !ok {
		t.Error("清数据必须留审计")
	}
}

// TestUninstallPurgeFailureLeavesFailedRecord 删一半失败停在 failed，须人工介入。
func TestUninstallPurgeFailureLeavesFailedRecord(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	rec, _, _ := e.store.Latest(context.Background(), e.dataDir)
	e.storage.failRemove[e.dataDir] = errors.New("权限不足")

	_, err := e.svc.Uninstall(context.Background(), contract.UninstallRequest{
		DataDir: e.dataDir, PurgeData: true,
		ConfirmToken: contract.PurgeToken(rec.InstanceID, e.dataDir),
	})
	insFail(t, err, "INS-503-008")
	got := e.store.states(e.dataDir)
	if got[len(got)-1] != string(contract.StateFailed) {
		t.Errorf("删除失败后台账应为 failed，实得 %v", got)
	}
}

// TestUninstallUnknownInstance 没装过就卸载是 404。
func TestUninstallUnknownInstance(t *testing.T) {
	e := newInsEnv(t)
	_, err := e.svc.Uninstall(context.Background(), contract.UninstallRequest{DataDir: e.dataDir})
	insFail(t, err, "INS-404-006")
}

// ---------- 离线包 ----------

// TestBundleExportRequiresBinary 没有可执行文件路径就不导出。
//
// 导出的包看起来完整，但装上去之后没有任何东西能证明二进制没被换过——
// 那样的包比没有包更危险。
func TestBundleExportRequiresBinary(t *testing.T) {
	e := newInsEnv(t)
	e.svc = New(append(e.opts(), WithBinaryPath(""))...)
	_, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out")})
	insFail(t, err, "INS-400-001")
}

// TestBundleRoundTrip 导出再导入，校验值逐件对上。
func TestBundleRoundTrip(t *testing.T) {
	e := newInsEnv(t)
	if err := e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("binary-body"), 0o755); err != nil {
		t.Fatalf("铺底失败：%v", err)
	}
	b, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out"), IncludeDocs: true})
	if err != nil {
		t.Fatalf("导出应成功：%v", err)
	}
	if b.Checksum == "" || len(b.Artifacts) != 2 {
		t.Fatalf("导出结果不完整：%+v", b)
	}
	for _, a := range b.Artifacts {
		if !a.Kind.Valid() {
			t.Errorf("制品类型不在冻结枚举内：%s", a.Kind)
		}
	}

	res, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{Path: insPath("/tmp/out")})
	if err != nil {
		t.Fatalf("导入应成功：%v", err)
	}
	if !res.OK {
		t.Error("导入成功时 Result.OK 必须为真")
	}
	if res.Version != "2.68.0" {
		t.Errorf("导入应带回版本，实得 %q", res.Version)
	}
}

// TestBundleImportVerifiesChecksumWithoutSignature 关掉验签也不放过校验值。
//
// `verify_signature=false` 只放弃签名（离线环境未必有发布方公钥），
// **不放弃校验值**——把两者合成一个开关是最自然的误读，
// 而那个误读正好等于 6.9.7 明令禁止的那个降级选项。
func TestBundleImportVerifiesChecksumWithoutSignature(t *testing.T) {
	e := newInsEnv(t)
	_ = e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("binary-body"), 0o755)
	if _, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out")}); err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	// 篡改制品本体（校验值不变）
	e.storage.files[insPath(insPath("/tmp/out"), "aei")] = []byte("binary-body-tampered")

	_, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{
		Path: insPath("/tmp/out"), VerifySignature: false,
	})
	insFail(t, err, "INS-404-004")
	if v, ok := insDetail(err, "why"); !ok || !strings.Contains(fmt.Sprint(v), "校验值") {
		t.Errorf("应点名校验值不符，实得：%v", err)
	}
}

// TestBundleImportRequiresSignaturePortWhenAsked 要验签就必须真验。
func TestBundleImportRequiresSignaturePortWhenAsked(t *testing.T) {
	e := newInsEnv(t)
	_ = e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("bin"), 0o755)
	if _, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out")}); err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	e.drop("signatures")

	_, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{
		Path: insPath("/tmp/out"), VerifySignature: true,
	})
	insFail(t, err, "INS-503-013")
	if v, ok := insDetail(err, "port"); !ok || fmt.Sprint(v) != "signatures" {
		t.Errorf("应点名缺少验签端口，实得：%v", err)
	}
}

// TestBundleImportRejectsUnknownFormatVersion 先判格式版本再解析。
func TestBundleImportRejectsUnknownFormatVersion(t *testing.T) {
	e := newInsEnv(t)
	_ = e.storage.EnsureDir(context.Background(), insPath("/tmp/out"), 0o750)
	body := []byte(`{"format_version":"99","version":"2.68.0","artifacts":[],"checksum":"x"}`)
	_ = e.storage.WriteFile(context.Background(), insPath(insPath("/tmp/out"), "manifest.json"), body, 0o644)

	_, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{Path: insPath("/tmp/out")})
	insFail(t, err, "INS-404-004")
	if v, ok := insDetail(err, "format_version"); !ok || fmt.Sprint(v) != "99" {
		t.Errorf("应点名格式版本，实得：%v", err)
	}
}

// TestBundleImportRejectsUnknownArtifactKind 枚举之外的制品一律拒绝。
func TestBundleImportRejectsUnknownArtifactKind(t *testing.T) {
	e := newInsEnv(t)
	_ = e.storage.EnsureDir(context.Background(), insPath("/tmp/out"), 0o750)
	// 一份"清单自洽"但制品类型是 msi 的包
	mf := contract.Bundle{
		FormatVersion: "1", Version: "2.68.0",
		Artifacts: []contract.Artifact{{Kind: "msi", Name: "aei.msi", Size: 1, SHA256: sum([]byte("x"))}},
	}
	mf.Checksum = bundleChecksum(mf)
	_ = e.storage.WriteFile(context.Background(), insPath(insPath("/tmp/out"), "manifest.json"), mustJSON(mf), 0o644)
	_ = e.storage.WriteFile(context.Background(), insPath(insPath("/tmp/out"), "aei.msi"), []byte("x"), 0o644)

	_, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{Path: insPath("/tmp/out")})
	insFail(t, err, "INS-404-004")
	if v, ok := insDetail(err, "kind"); !ok || fmt.Sprint(v) != "msi" {
		t.Errorf("应点名非法制品类型，实得：%v", err)
	}
}

// TestBundleArtifactKindHasNoInstallerFormats 运行时枚举里没有平台包格式。
func TestBundleArtifactKindHasNoInstallerFormats(t *testing.T) {
	for _, k := range []contract.ArtifactKind{"deb", "rpm", "msi", "pkg", "dmg"} {
		if k.Valid() {
			t.Errorf("平台包格式不得出现在运行时制品枚举里：%s", k)
		}
	}
}

// ---------- 健康与进度 ----------

// TestHealthNamesEachPort 健康逐项点名。
func TestHealthNamesEachPort(t *testing.T) {
	e := newInsEnv(t)
	rep := e.svc.Health()
	if rep.Status != health.Healthy {
		t.Fatalf("全部装配时应为 healthy，实得 %s（%+v）", rep.Status, rep.Checks)
	}
	if len(rep.Checks) != 11 {
		t.Fatalf("健康项应为 11（必需 6 + 软 5），实得 %d", len(rep.Checks))
	}

	e.drop("store")
	rep = e.svc.Health()
	if rep.Status != health.Down {
		t.Errorf("缺必需端口应为 down，实得 %s", rep.Status)
	}

	e2 := newInsEnv(t)
	e2.drop("downloader")
	rep = e2.svc.Health()
	if rep.Status != health.Degraded {
		t.Errorf("缺软端口应为 degraded（离线形态本来就没有下载器），实得 %s", rep.Status)
	}
	if !strings.Contains(healthText(rep), "downloader") {
		t.Errorf("降级时应点名 downloader，实得 %s", healthText(rep))
	}
}

// TestProgressLifecycle 长任务能查到进度，结束后再查仍在，取消则报任务不存在。
func TestProgressLifecycle(t *testing.T) {
	e := newInsEnv(t)
	res, err := e.install()
	if err != nil {
		t.Fatalf("安装失败：%v", err)
	}
	if res.TaskID == "" {
		t.Fatal("结果必须带 TaskID")
	}
	p, err := e.svc.Progress(context.Background(), res.TaskID)
	if err != nil {
		t.Fatalf("应查得到进度：%v", err)
	}
	if p.State != contract.TaskSucceeded {
		t.Errorf("已结束后状态应为 succeeded，实得 %s", p.State)
	}
	if p.Total == 0 || p.Index == 0 {
		t.Errorf("进度应带步数与当前步，实得 %+v", p)
	}
	// 已结束的任务不能再取消
	if err := e.svc.Cancel(context.Background(), res.TaskID); err == nil {
		t.Error("已结束的任务不该能取消")
	}
	// 不存在的任务
	_, err = e.svc.Progress(context.Background(), "task-nope")
	insFail(t, err, "INS-404-011")
}

// ---------- 小工具 ----------

// mustText 取步骤详情。
func mustText(s contract.Step, ok bool) string {
	if !ok {
		return ""
	}
	return s.Detail
}

// healthText 把健康报告压成一行。
func healthText(r health.Report) string {
	parts := make([]string, 0, len(r.Checks))
	for _, c := range r.Checks {
		parts = append(parts, c.Name+"="+string(c.Status))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}
