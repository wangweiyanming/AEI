package installer

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/platform/preflight"
)

// 指标名（契约卡五枚 + 工程两枚）。
const (
	MetricInstallTotal      = "aei_install_total"
	MetricInstallFailTotal  = "aei_install_fail_total"
	MetricInstallDurationMs = "aei_install_duration_ms"
	MetricInstallRollback   = "aei_install_rollback_total"
	MetricInstallBundleByte = "aei_install_bundle_bytes"
	// MetricStepDurationMs 每一步的耗时（工程）。
	//
	// 为什么要单独一枚：安装总耗时 900s 说明不了任何问题，
	// 而"卡在 fetch-assets 上 400s"能直接指出是网络还是磁盘
	MetricStepDurationMs = "aei_install_step_duration_ms"
	// MetricPrecheckBlock 预检阻断次数（工程）。
	MetricPrecheckBlock = "aei_install_precheck_block_total"
)

// Service 是 C30 的实现。
//
// 端口分两类：
//
//   - **必需**（fail-closed）：台账、目录、库、凭据、账号、服务注册。
//     少任何一个都不能开始安装——装到一半才发现台账写不进去，
//     留下的就是一个没有任何记录的半装系统
//   - **可选**（软）：备份、下载、签名校验、取词、审计。缺了只降级并
//     在健康态点名：离线环境没有下载器是正常的，没有取词就退回中文
type Service struct {
	store      contract.Store
	storage    contract.Storage
	schema     contract.Schema
	secrets    contract.Secrets
	accounts   contract.Accounts
	registrar  contract.Registrar
	backups    contract.Backups
	downloader contract.Downloader
	signatures contract.Signatures
	localizer  contract.Localizer
	auditor    contract.Auditor

	// bundleSigner 离线包导出签名器（可选；见 WithBundleSigner）。
	// 导出时签名、导入时 `signatures` 验签——签名与验签是两个端口，
	// 一个在发布侧、一个在安装侧
	bundleSigner func(payload []byte) (signature, keyRef string, err error)

	host   HostProbe
	probes []preflight.Probe

	// binaryPath 当前可执行文件路径（导出离线包时要把它算进校验值）。
	binaryPath string
	// version 构建版本。
	version string

	now   func() time.Time
	newID func(kind string) string
	// sleep 退避钩子：`placeBinary` 读当前可执行文件遇到短暂文件锁时
	// 要等一会儿再试。判据注入空实现，避免用例真等。
	sleep func(time.Duration)

	tasks *taskTracker
	meter metrics.Registry
}

// Option 是构造参数。
type Option func(*Service)

// WithStore 注入安装台账（必需）。
func WithStore(v contract.Store) Option { return func(s *Service) { s.store = v } }

// WithStorage 注入数据目录与包体存储（必需）。
func WithStorage(v contract.Storage) Option { return func(s *Service) { s.storage = v } }

// WithSchema 注入库初始化与迁移（必需）。
func WithSchema(v contract.Schema) Option { return func(s *Service) { s.schema = v } }

// WithSecrets 注入凭据库（必需；**只有 Put，没有 Reveal**）。
func WithSecrets(v contract.Secrets) Option { return func(s *Service) { s.secrets = v } }

// WithAccounts 注入账号（必需；只用来建首个管理员）。
func WithAccounts(v contract.Accounts) Option { return func(s *Service) { s.accounts = v } }

// WithRegistrar 注入服务注册（必需）。
func WithRegistrar(v contract.Registrar) Option { return func(s *Service) { s.registrar = v } }

// WithBackups 注入备份与还原（可选；升级时必需）。
func WithBackups(v contract.Backups) Option { return func(s *Service) { s.backups = v } }

// WithDownloader 注入可选资产下载（可选；**离线时不注入**）。
//
// 离线装配时**不给**它，比"给了再判 Offline 跳过"更可靠：
// 前者是一次出站都不可能发生，后者依赖实现每一处都记得判
func WithDownloader(v contract.Downloader) Option { return func(s *Service) { s.downloader = v } }

// WithSignatures 注入签名校验（可选）。
func WithSignatures(v contract.Signatures) Option { return func(s *Service) { s.signatures = v } }

// WithLocalizer 注入取词（可选；缺了退回内置中文）。
func WithLocalizer(v contract.Localizer) Option { return func(s *Service) { s.localizer = v } }

// WithAuditor 注入审计（可选；缺了只告警）。
func WithAuditor(v contract.Auditor) Option { return func(s *Service) { s.auditor = v } }

// WithHost 注入本机环境采集（可选；缺了用生产实现）。
func WithHost(v HostProbe) Option { return func(s *Service) { s.host = v } }

// WithProbes 注入外部服务探针（可选）。
func WithProbes(v ...preflight.Probe) Option {
	return func(s *Service) { s.probes = v }
}

// WithBinaryPath 注入当前可执行文件路径（离线包导出要用）。
func WithBinaryPath(p string) Option { return func(s *Service) { s.binaryPath = p } }

// WithVersion 注入构建版本。
func WithVersion(v string) Option { return func(s *Service) { s.version = v } }

// WithClock 注入时钟（测试用）。
func WithClock(f func() time.Time) Option {
	return func(s *Service) {
		if f != nil {
			s.now = f
		}
	}
}

// WithIDFunc 注入标识生成器（测试用）。
func WithIDFunc(f func(kind string) string) Option {
	return func(s *Service) {
		if f != nil {
			s.newID = f
		}
	}
}

// WithMetrics 注入指标注册中心。
func WithMetrics(reg metrics.Registry) Option { return func(s *Service) { s.meter = reg } }

// WithSleeper 注入退避钩子。
//
// 只服务于「读可执行文件遇到短暂文件锁时的重试」：判据要造「前两次失败、
// 第三次成功」，真等退避会让用例白等 150ms，注入空实现即可。
func WithSleeper(f func(time.Duration)) Option {
	return func(s *Service) {
		if f != nil {
			s.sleep = f
		}
	}
}

// New 构造实现。
//
// **不在这里做端口校验**：装配没接好属于装配层的问题（`internal/boot`
// 会先做 fail-closed 前置检查，缺一就不开组件），构造再报一次错只会
// 让两个地方各有一份"必需端口"的清单，然后它们迟早不一致。
// 每个入口自己用 `requirePorts` 兜一层，点名是哪个端口缺
func New(opts ...Option) *Service {
	s := &Service{
		host:    LocalHost{},
		version: "dev",
		now:     time.Now,
		newID:   defaultID,
		sleep:   time.Sleep,
		tasks:   newTaskTracker(),
	}
	for _, o := range opts {
		if o != nil {
			o(s)
		}
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.newID == nil {
		s.newID = defaultID
	}
	if s.sleep == nil {
		s.sleep = time.Sleep
	}
	if s.host == nil {
		s.host = LocalHost{}
	}
	return s
}

// defaultID 生成一个带前缀的标识。
func defaultID(kind string) string {
	return fmt.Sprintf("%s-%d", kind, time.Now().UnixNano())
}

// requirePorts 检查必需端口是否装配，缺哪个点名哪个。
//
// 与 C16 的 fail-closed 检查同一口径：**缺端口不是"功能少一点"，
// 是"这一层编不出结论"**。安装器尤其如此——装到一半才发现台账写不进去，
// 留下的就是一个没有任何记录的半装系统，而它下次启动时会被当成"没装过"
func (s *Service) requirePorts(names ...string) error {
	missing := make([]string, 0, len(names))
	for _, n := range names {
		switch n {
		case "store":
			if s.store == nil {
				missing = append(missing, n)
			}
		case "storage":
			if s.storage == nil {
				missing = append(missing, n)
			}
		case "schema":
			if s.schema == nil {
				missing = append(missing, n)
			}
		case "secrets":
			if s.secrets == nil {
				missing = append(missing, n)
			}
		case "accounts":
			if s.accounts == nil {
				missing = append(missing, n)
			}
		case "registrar":
			if s.registrar == nil {
				missing = append(missing, n)
			}
		case "backups":
			if s.backups == nil {
				missing = append(missing, n)
			}
		case "signatures":
			if s.signatures == nil {
				missing = append(missing, n)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return contract.ErrPortUnavailable.Clone().WithDetail("missing", missing)
}

// Health 三态健康检查（工程入口）。
//
// **逐项点名**：安装器在装机现场排障的代价极高（没人能 SSH 上去看日志），
// 一句 "store 缺失" 与一句 "不健康" 之间，是十分钟与半天的差别。
//
// fail-closed 六项缺任一 → `down`（装不了）；软五项缺任一 → `degraded`
// （能装，但某些路径会拒绝或降级）
func (s *Service) Health() health.Report {
	checks := make([]health.Check, 0, 11)

	failClosed := []struct {
		name   string
		ok     bool
		detail string
	}{
		{"store", s.store != nil, "安装台账（C23）"},
		{"storage", s.storage != nil, "数据目录与包体存储（C25 / 本地文件系统）"},
		{"schema", s.schema != nil, "库初始化与迁移（C23）"},
		{"secrets", s.secrets != nil, "凭据库（C20，只写引用）"},
		{"accounts", s.accounts != nil, "首个管理员账号（C26）"},
		{"registrar", s.registrar != nil, "服务注册（systemd / Windows Service / launchd）"},
	}
	for _, f := range failClosed {
		checks = append(checks, portCheck(f.name, f.ok, f.detail, true))
	}

	soft := []struct {
		name   string
		ok     bool
		detail string
	}{
		{"backups", s.backups != nil, "备份与还原（升级前置）"},
		{"downloader", s.downloader != nil, "可选资产下载（离线形态本来就没有）"},
		{"signatures", s.signatures != nil, "离线包签名校验"},
		{"localizer", s.localizer != nil, "取词（C29，缺了退回中文）"},
		{"auditor", s.auditor != nil, "审计（C21，缺了只告警）"},
	}
	for _, f := range soft {
		checks = append(checks, portCheck(f.name, f.ok, f.detail, false))
	}

	return health.Aggregate(contract.Component, checks...)
}

// portCheck 构造一条端口检查项。
func portCheck(name string, ok bool, detail string, required bool) health.Check {
	st := health.Healthy
	if !ok {
		if required {
			st = health.Down
		} else {
			st = health.Degraded
		}
	}
	if !ok && !required {
		// 软端口没接上 = 本形态按设计不具备，不是故障。
		return health.Unassembled(name, detail+"：未装配（降级）")
	}
	msg := detail
	if !ok {
		msg = detail + "：未装配（必需）"
	}
	return health.Check{Name: name, Status: st, Detail: msg}
}

// Progress 查一轮长任务的进度（工程入口）。
func (s *Service) Progress(ctx context.Context, taskID string) (contract.Progress, error) {
	if err := s.requirePorts(); err != nil {
		return contract.Progress{}, err
	}
	p, ok := s.tasks.get(taskID)
	if !ok {
		return contract.Progress{}, contract.ErrTaskNotFound.Clone().WithDetail("task_id", taskID)
	}
	return p, nil
}

// Cancel 请求取消一轮长任务（工程入口）。
//
// **取消等同于失败后的处置**：已经发生的写入必须回滚，因为"用户改主意了"
// 与"装到一半失败"在机器上留下的状态完全一样。这里只置一个取消信号，
// 真正的回滚由正在跑的那一轮在下一个步骤边界上完成
func (s *Service) Cancel(ctx context.Context, taskID string) error {
	if err := s.requirePorts(); err != nil {
		return err
	}
	if !s.tasks.cancel(taskID) {
		return contract.ErrTaskNotFound.Clone().WithDetail("task_id", taskID)
	}
	return nil
}

// warn 记一条告警（审计通道缺装配时退回日志）。
func (s *Service) warn(ctx context.Context, msg string, kv ...any) {
	ev := auditcontract.Event{
		Ts:     s.now(),
		Actor:  contract.Component,
		Action: auditcontract.ActionInstallDeploy,
		Object: "installer",
		// `Result` 只有 success / denied / error 三值，没有 warn。
		// 用 error 记、再用 `Details["level"]` 区分严重程度——
		// 为了一个告警去改一个被审计检索依赖的冻结枚举，代价远大于收益
		Result:  auditcontract.ResultError,
		Reason:  msg,
		Details: map[string]any{"op": "warn", "level": "warning"},
	}
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		if k != "" {
			ev.Details[k] = kv[i+1]
		}
	}
	_ = s.emit(ctx, ev)
}

// emit 落一条审计（缺装配时只告警，不影响主流程）。
//
// 审计失败不阻止安装：装不上就查不到"为什么装不上"——
// 那比"这一条审计没落上"糟得多
func (s *Service) emit(ctx context.Context, ev auditcontract.Event) error {
	if s.auditor == nil {
		return nil
	}
	if ev.Ts.IsZero() {
		ev.Ts = s.now()
	}
	return s.auditor.Emit(ctx, ev)
}

// audit 落一条操作审计（安装 / 升级 / 卸载 / 导入）。
func (s *Service) audit(ctx context.Context, action, object, result, reason string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	_ = s.emit(ctx, auditcontract.Event{
		Ts:      s.now(),
		Actor:   contract.Component,
		Action:  auditcontract.ActionInstallDeploy,
		Object:  object,
		Result:  auditcontract.Result(result),
		Reason:  reason,
		Details: withOp(details, action),
	})
}

// withOp 把这一次操作的 `op` 落进详情。
//
// 六类操作共用一个审计动作（见 C21 的 `ActionInstallDeploy`），
// 因此 `op` 是**唯一能区分它们的东西**——漏了它，六件事在审计里
// 就变成六条一模一样的记录
func withOp(details map[string]any, op string) map[string]any {
	out := make(map[string]any, len(details)+1)
	for k, v := range details {
		out[k] = v
	}
	out["op"] = op
	return out
}

// tr 取词（缺装配时返回原文）。
//
// **不返回空串**：安装向导上出现一个空白提示，用户只会以为程序坏了。
// 与 C29 的"缺词回退默认语言、绝不返回空串或键名"是同一条
func (s *Service) tr(ctx context.Context, key, fallback string) string {
	if s.localizer == nil {
		return fallback
	}
	res, err := s.localizer.T(ctx, l10n.TRequest{Key: key})
	if err != nil || res.Text == "" {
		return fallback
	}
	return res.Text
}

// counter 取一个计数器（未装配指标时返回空实现）。
func (s *Service) counter(name string) metrics.Counter {
	if s.meter == nil {
		return nopCounter{}
	}
	return s.meter.Counter(name)
}

// histogram 取一个直方图（未装配指标时返回空实现）。
func (s *Service) histogram(name string) metrics.Histogram {
	if s.meter == nil {
		return nopHistogram{}
	}
	return s.meter.Histogram(name)
}

// nopCounter 是指标未装配时的空实现。
type nopCounter struct{}

func (nopCounter) Inc()           {}
func (nopCounter) Add(v float64)  {}
func (nopCounter) Value() float64 { return 0 }

// nopHistogram 是指标未装配时的空实现。
type nopHistogram struct{}

func (nopHistogram) Observe(v float64) {}
func (nopHistogram) Count() int64      { return 0 }
func (nopHistogram) Sum() float64      { return 0 }
func (nopHistogram) Max() float64      { return 0 }
func (nopHistogram) Last() float64     { return 0 }

// ---------- 进度任务 ----------

// maxTasks 保留的进度任务上限。
//
// 安装器是短命进程，但 `aei serve` 同进程部署时它会一直在。
// 不设上限的话，每一次无人值守部署都会在内存里留一条永不回收的记录
const maxTasks = 64

// taskTracker 记录长任务的进度与取消信号。
type taskTracker struct {
	mu    sync.Mutex
	order []string
	m     map[string]*taskEntry
}

// taskEntry 是一个任务的可变状态。
type taskEntry struct {
	prog   contract.Progress
	cancel context.CancelFunc
}

// newTaskTracker 构造进度表。
func newTaskTracker() *taskTracker {
	return &taskTracker{m: map[string]*taskEntry{}}
}

// start 登记一个任务。
func (t *taskTracker) start(id string, op contract.Op, total int, now time.Time, cancel context.CancelFunc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.m[id] = &taskEntry{
		prog: contract.Progress{
			TaskID:    id,
			Op:        op,
			State:     contract.TaskRunning,
			Index:     0,
			Total:     total,
			UpdatedAt: now,
		},
		cancel: cancel,
	}
	t.order = append(t.order, id)
	// 超限即淘汰最旧的一条（先进先出，与保留期无关——它只是内存护栏）
	for len(t.order) > maxTasks {
		delete(t.m, t.order[0])
		t.order = t.order[1:]
	}
}

// step 更新当前步骤。
func (t *taskTracker) step(id string, name contract.StepName, idx int, msg string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[id]
	if !ok {
		return
	}
	e.prog.Step = name
	e.prog.Index = idx
	e.prog.Message = msg
	e.prog.UpdatedAt = now
}

// finish 置终态。
func (t *taskTracker) finish(id, state string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[id]
	if !ok {
		return
	}
	e.prog.State = state
	e.prog.UpdatedAt = now
	// 取消信号用完即弃：留着它会让后续一次 Cancel 作用到一个已结束的任务上
	e.cancel = nil
}

// get 读一个任务的进度。
func (t *taskTracker) get(id string) (contract.Progress, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[id]
	if !ok {
		return contract.Progress{}, false
	}
	return e.prog, true
}

// cancel 请求取消；任务不存在或已结束返回 false。
func (t *taskTracker) cancel(id string) bool {
	t.mu.Lock()
	e, ok := t.m[id]
	if !ok || e.prog.State != contract.TaskRunning {
		t.mu.Unlock()
		return false
	}
	fn := e.cancel
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
	return true
}
