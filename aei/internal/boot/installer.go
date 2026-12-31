package boot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	insp "github.com/aei/aei/internal/delivery/installer/contract"
	inspimpl "github.com/aei/aei/internal/delivery/installer/impl/installer"
	inslocal "github.com/aei/aei/internal/delivery/installer/impl/local"
	insmem "github.com/aei/aei/internal/delivery/installer/impl/memstore"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	l10n "github.com/aei/aei/internal/governance/localization/contract"
	vault "github.com/aei/aei/internal/governance/vault/contract"
	vaultenv "github.com/aei/aei/internal/governance/vault/impl/envelope"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/preflight"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// Installer 是 C30 安装与部署管理器的装配结果。
type Installer struct {
	Service *inspimpl.Service
}

// Health 返回本组件的三态健康。
func (i *Installer) Health() health.Report { return i.Service.Health() }

// healthReports 返回报告清单（供 `System.Health` 汇总）。
func (i *Installer) healthReports() []health.Report {
	if i == nil || i.Service == nil {
		return nil
	}
	return []health.Report{i.Service.Health()}
}

// wireInstaller 装配 C30。
//
// 位置：**排在 C16 之后，是 L5 的最后一个**。它不是排班而是依赖——
// 安装器要能"真的装出一套系统"，就得判环境（C23 的库）、写凭据（C20）、
// 建首个管理员（C26）；这些端口缺一个都不该开组件。
// 装一个只会在 Install 时返回 503 的安装器，只是把故障点往后挪一层。
//
// 端口分两档（与 5.19 的"降级与失败行为"一致）：
//
//   - **必需**：台账（C23）、目录（C25 / 本地 fs）、库迁移（C23）、
//     凭据（C20）、账号（C26）、服务注册（平台原生）
//   - **可选**：备份、下载、验签、取词、审计。缺了只降级并在健康态点名——
//     离线环境没有下载器是正常的，没有取词就退回中文
func (s *System) wireInstaller() (*Installer, error) {
	// fail-closed 前置检查：缺一即不开组件
	if s.RDBMS == nil {
		return nil, errors.New("boot: C30 需要 C23（库初始化与迁移）")
	}
	if s.Vault == nil {
		return nil, errors.New("boot: C30 需要 C20（凭据初始化，只写 vault:// 引用）")
	}
	if s.IAM == nil {
		return nil, errors.New("boot: C30 需要 C26（首个管理员账号）")
	}

	// 服务定义落在配置目录里，与 `aei.yaml` 同处一地：
	// 运维要在一处就能看到"这个实例的服务长什么样、配置文件在哪"
	reg := inslocal.NewRegistrar(filepath.Join(s.dataDir, "config"))

	// 台账落盘（`<data_dir>/config/install-records.json`），**不再用内存实现**。
	//
	// 内存台账把"装过"这件事困在安装那一个进程里：`aei uninstall` 与
	// `aei upgrade` 是另外两个进程，查不到实例，于是对一台装好的机器
	// 报「没有安装实例」。单进程测试里一切正常，断的是进程边界。
	// 不进业务库的理由不变（"装过几次"不该依赖业务库还活着），
	// 所以落成一个与 `aei.yaml` 同处的小 JSON。
	var store insp.Store = insmem.New()
	if s.dataDir != "" {
		store = inslocal.NewRecords(filepath.Join(s.dataDir, "config"))
	}
	// 没有数据目录（演练态）时无处落盘，退回内存实现：此时本来也没有可卸载的实例。
	opts := []inspimpl.Option{
		inspimpl.WithStore(store),
		inspimpl.WithStorage(inslocal.NewStorage()),
		inspimpl.WithSchema(instSchema{db: s.RDBMS}),
		inspimpl.WithSecrets(instSecrets{v: s.Vault}),
		inspimpl.WithAccounts(instAccounts{iam: s.IAM}),
		inspimpl.WithRegistrar(reg),
		inspimpl.WithBackups(inslocal.NewBackups()),
		inspimpl.WithHost(inspimpl.LocalHost{}),
		inspimpl.WithProbes(preflight.ExternalProbesFromEnv()...),
		inspimpl.WithVersion(instVersion),
		inspimpl.WithBinaryPath(executablePath()),
		inspimpl.WithMetrics(s.Registry),
	}
	// 审计：接真的 C21。安装 / 升级 / 卸载 / 清数据都要留痕，
	// 尤其清数据——"谁在某台机器上清掉了哪个目录"事后只能从审计里查
	if s.Audit != nil {
		opts = append(opts, inspimpl.WithAuditor(ruleAudit{sink: s.auditOut()}))
	}
	// 取词：接 C29。缺了退回内置中文，不影响流程
	if s.Localization != nil {
		opts = append(opts, inspimpl.WithLocalizer(instLocalizer{lo: s.Localization}))
	}
	// 下载：只有非离线装配才注入。`AEI_OFFLINE=1` 时**不给**它，
	// 于是"离线时一次出站都没有"不是靠实现每一处记得判，而是**没有端口可调**
	if !offlineEnv() {
		opts = append(opts, inspimpl.WithDownloader(instDownloader{client: &http.Client{Timeout: 10 * time.Minute}}))
	}
	// 验签：**不注入**。离线环境未必有发布方公钥，装一个假验签器比不装更糟——
	// 它会给出"验过了"的结论，而那个结论没有任何密码学依据。
	// 需要验签的调用方会拿到 `INS-503-013`（点名 signatures），
	// 这是如实留空，不是缺陷
	return &Installer{Service: inspimpl.New(opts...)}, nil
}

// offlineEnv 读全局离线开关。
func offlineEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AEI_OFFLINE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// executablePath 取当前可执行文件路径（离线包导出要把它算进校验值）。
func executablePath() string {
	if p, err := os.Executable(); err == nil {
		return p
	}
	return ""
}

// instVersion 是安装器写入台账的版本号。
//
// 与 `aei --version` 同源：由构建期注入（`-ldflags -X`，Makefile 与
// scripts/package.py 各注入 main.Version 与本变量）。留变量而不是
// 常量、也不去读 git——运行时读版本控制信息会把「从哪装的」变成一个
// 只有开发机才回答得了的问题。
//
// 缺省值只在该二进制未经正式构建流程时出现（`go run` / 裸 `go build`）：
// 那种形态本来就不用于安装，台账里读到 1.0.0 说明跑的是开发二进制。
var instVersion = "1.0.0"

// ---------- C23 → C30：库初始化与迁移 ----------

// instSchema 把 C30 的"初始化库并迁移"落到 C23 的迁移器上。
//
// **不自带 DDL**：安装器自带一份建表语句之后，安装时的建表与升级时的迁移
// 就是两套定义，而它们分叉的第一天，新装的机器与升级上来的机器
// 就是两个 schema。
type instSchema struct {
	db rdbmscontract.Store
}

// scriptVerifier 是「这份迁移脚本够不够新」的自检口。
//
// **为什么不写进 rdbms 契约**：这是一条构建级的不变量（二进制与它旁边的
// 脚本必须同版），不是存储组件的对外能力——塞进契约会让每台存储实现都
// 背一个与自己无关的期望值。这里用**必需的**断言而不是可选的（`ok` 为假
// 就报错）：少一个实现就少一道闸，而少闸这件事在安装阶段完全看不出来。
type scriptVerifier interface {
	VerifyScripts() error
}

// Migrate 执行迁移。**先校验脚本完整性，再动手**。
//
// 顺序不能反：迁移一旦跑过，库就带着「部分表」的状态，事后报错也只是
// 事后——而漏脚本的现场恰恰是「迁到 0014 就报成功」，库里没有 0015–0019
// 的表，落库 store 静默回退进程内，故障直到第一次创建 Agent 才以 503 出现。
func (a instSchema) Migrate(ctx context.Context, req insp.MigrateRequest) error {
	if a.db == nil {
		return insp.ErrPortUnavailable.Clone().WithDetail("port", "schema")
	}
	v, ok := a.db.(scriptVerifier)
	if !ok {
		return insp.ErrPortUnavailable.Clone().
			WithDetail("port", "schema").
			WithDetail("why", "存储实现未提供迁移脚本完整性校验（VerifyScripts），拒绝在无法确认脚本齐全的情况下建库")
	}
	if err := v.VerifyScripts(); err != nil {
		return err
	}
	_, err := a.db.Migrate(ctx, rdbmscontract.MigrateRequest{
		TargetVersion: req.ToVersion,
		DryRun:        req.DryRun,
	})
	return err
}

// ---------- C20 → C30：凭据初始化（**只写不读**） ----------

// instSecrets 把 C30 的"写一条凭据"落到 C20。
//
// 这里有一处**只有接真才会发现的差异**：`Vault.Store` 返回的是**版本号**
// （uuidv7），不是引用。直接把它的返回值当引用写进配置，配置里就会躺着一个
// 裸 UUID——既不是 `vault://` 引用，也解析不出任何东西。
// 而 C30 的判据是"引用必须以 `vault://` 开头"，于是它会在那一步失败，
// 报"明文凭据"。用替身测永远看不到这一条：替身只回一个合法的引用。
type instSecrets struct {
	v *vaultenv.Vault
}

// Put 写入凭据并返回**引用**。
func (a instSecrets) Put(ctx context.Context, req insp.PutSecretRequest) (string, error) {
	if a.v == nil {
		return "", insp.ErrPortUnavailable.Clone().WithDetail("port", "secrets")
	}
	ref := vault.RefPrefix + strings.Trim(strings.TrimSpace(req.Namespace), "/") + "/" + strings.TrimSpace(req.Name)
	// 幂等键与引用同源：同一个安装实例重跑一次，写的是同一条凭据而不是再攒一条
	if _, err := a.v.Store(ctx, vault.StoreRequest{
		Ref: ref, Value: req.Value, IdempotencyKey: "install:" + ref,
	}); err != nil {
		return "", err
	}
	return ref, nil
}

// ---------- C26 → C30：首个管理员 ----------

// defaultAdminUser 首个管理员的用户名。
//
// 固定而不是随机：安装完成后要打印"用 admin 登录"，
// 而一个安装器自己也想不起来第二次的用户名，等于让人去翻安装日志
const defaultAdminUser = "admin"

// defaultTenant 单机形态的默认租户（C27）。
const defaultTenant = "default"

// instAccounts 把"建首个管理员"落到 C26。
type instAccounts struct {
	iam *iamlocal.Service
}

// CreateFirstAdmin 创建首个管理员；已存在时返回 `existed=true` 且不重置口令。
//
// **不重置**这一条靠 `HasAccount` 只读判定来实现：`CreateAccount` 是覆盖语义
// （它不报"已存在"，直接覆盖散列），没有这个判定就只能靠"先建再试"去猜，
// 而猜错一次的代价是用户再也登不进去。
func (a instAccounts) CreateFirstAdmin(ctx context.Context, req insp.CreateAdminRequest) (insp.AdminAccount, bool, error) {
	if a.iam == nil {
		return insp.AdminAccount{}, false, insp.ErrPortUnavailable.Clone().WithDetail("port", "accounts")
	}
	if a.iam.HasAccount(defaultAdminUser) {
		return insp.AdminAccount{AccountID: defaultAdminUser, Subject: defaultAdminUser}, true, nil
	}
	pwd, err := randomPassword()
	if err != nil {
		return insp.AdminAccount{}, false, err
	}
	tenant := strings.TrimSpace(req.TenantID)
	if tenant == "" {
		tenant = defaultTenant
	}
	// `tenant_admin` 是 6.15 里管理控制台的最小管理员角色
	if err := a.iam.CreateAccount(ctx, defaultAdminUser, pwd, tenant, []string{"tenant_admin"}); err != nil {
		return insp.AdminAccount{}, false, err
	}
	return insp.AdminAccount{
		AccountID:     defaultAdminUser,
		Subject:       defaultAdminUser,
		InitialSecret: pwd,
	}, false, nil
}

// randomPassword 生成一次性初始口令。
//
// 24 字节 base64url ≈ 192 bit：安装期的初始口令只需要"不可猜"，
// 不需要"好记"——它被设计成装完就改
func randomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// AddIAMAdmin 把一个账号设成 IAM(C26) 管理员（`tenant_admin`）：
//
//   - 账号不存在 → 创建（口令在此生成、只返回这一次）；
//   - 账号已存在 → 只补授角色，**不碰口令**——覆盖口令会把人锁在门外
//     （覆盖语义属于 CreateAccount，这里刻意不走它）。
//
// 为什么需要它：`aei seed` 的起草人与审批人都必须持有 IAM 的
// `tenant_admin` 且不得同一人，而 `aei init` 只建一个 admin——此前
// IAM 侧没有第二个管理员的入口。管理控制台「授予角色」操作的是
// C27 租户成员，碰不到 C26 的角色表，于是投放永远走不完整
//
// 已存在账号补授后须**重新登录**才生效：已签发的会话带着旧角色，
// 这是 C26 的会话语义，不是本方法的缺陷。
func (s *System) AddIAMAdmin(ctx context.Context, username, tenantID string) (password string, created bool, err error) {
	if s == nil || s.IAM == nil {
		return "", false, fmt.Errorf("boot: IAM 未装配")
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return "", false, fmt.Errorf("boot: 用户名不能为空")
	}
	if s.IAM.HasAccount(username) {
		if err := s.IAM.GrantRole(ctx, username, "tenant_admin"); err != nil {
			return "", false, err
		}
		return "", false, nil
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = defaultTenant
	}
	pwd, err := randomPassword()
	if err != nil {
		return "", false, err
	}
	// RegisterAccount 的原子「不存在才创建」：即使维护态下有并发入口先建了
	// 同名账号，这里也会得到明确的「已存在」错误，而不是覆盖对方的口令。
	if err := s.IAM.RegisterAccount(ctx, username, pwd, tenantID, []string{"tenant_admin"}); err != nil {
		return "", false, err
	}
	return pwd, true, nil
}

// ---------- 可选资产下载 ----------

// instDownloader 是可选资产下载的真实实现。
//
// 只有非离线装配才注入它（见 `wireInstaller`）。**带校验值时必须校验**：
// 一个下完不校验的下载器，等于把"装的是不是我们发的那份"这个问题的答案
// 交给了网络
type instDownloader struct {
	client *http.Client
}

// Fetch 下载一个文件到目标路径。
func (d instDownloader) Fetch(ctx context.Context, req insp.FetchRequest) (int64, error) {
	if strings.TrimSpace(req.URL) == "" || strings.TrimSpace(req.Dest) == "" {
		return 0, fmt.Errorf("boot: 下载缺少 url 或 dest")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return 0, err
	}
	client := d.client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("boot: 下载返回 %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(req.Dest), 0o750); err != nil {
		return 0, err
	}
	f, err := os.Create(req.Dest)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	if req.SHA256 != "" {
		got := hex.EncodeToString(h.Sum(nil))
		// 常量时间比较：这里不是抗侧信道的关键路径，但用同一套写法
		// 能让"比较摘要"在代码里只有一种形态，不会有人顺手改成 `==`
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(got)), []byte(strings.ToLower(req.SHA256))) != 1 {
			_ = os.Remove(req.Dest)
			return n, fmt.Errorf("boot: 下载校验值不符")
		}
	}
	return n, nil
}

// ---------- C29 → C30：取词 ----------

// instLocalizer 把取词落到 C29。
type instLocalizer struct {
	lo l10n.Localization
}

// T 取词。
func (a instLocalizer) T(ctx context.Context, req l10n.TRequest) (l10n.TResult, error) {
	if a.lo == nil {
		return l10n.TResult{}, errors.New("boot: 本地化未装配")
	}
	return a.lo.T(ctx, req)
}

// 编译期断言：适配器实现了契约要求的形状。
var (
	_ insp.Schema     = instSchema{}
	_ insp.Secrets    = instSecrets{}
	_ insp.Accounts   = instAccounts{}
	_ insp.Downloader = instDownloader{}
	_ insp.Localizer  = instLocalizer{}
)
