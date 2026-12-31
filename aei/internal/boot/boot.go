// Package boot 是装配层（不是组件，不占 C 编号）。
//
// 本包把六层 72 个组件装配成一个可运行的完整系统，供 `aei doctor`、
// 集成测试与各交付入口（CLI / 站点）做依赖注入使用。
//
// 装配遵守 6.4.1 的三条组件化规则：
//  1. 一个组件 = 一个包
//  2. 组件间只依赖契约——本包只 import 各组件的 contract 与其 impl，不互相穿透
//  3. 纵切组件（C19 决策链、C21 审计）以回调方式注入，不嵌入业务代码
package boot

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	aei18n "github.com/aei/aei/i18n"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	auditlocal "github.com/aei/aei/internal/governance/audit/impl/local"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	dchash "github.com/aei/aei/internal/governance/decisionchain/impl/hashchain"
	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	oidc "github.com/aei/aei/internal/governance/iam/impl/oidc"
	isolationlocal "github.com/aei/aei/internal/governance/isolation/impl/local"
	localizationcontract "github.com/aei/aei/internal/governance/localization/contract"
	bundle "github.com/aei/aei/internal/governance/localization/impl/bundle"
	maskingcontract "github.com/aei/aei/internal/governance/masking/contract"
	maskingrules "github.com/aei/aei/internal/governance/masking/impl/rules"
	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	tenantmem "github.com/aei/aei/internal/governance/tenant/impl/memory"
	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	vaultenv "github.com/aei/aei/internal/governance/vault/impl/envelope"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/logx"
	"github.com/aei/aei/internal/platform/metrics"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
	cachemem "github.com/aei/aei/internal/storage/cache/impl/memory"
	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	objectcontract "github.com/aei/aei/internal/storage/object/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// Config 装配配置。
type Config struct {
	DataDir      string // 数据根目录；为空时用 var/lib/aei
	SQLitePath   string // SQLite 路径；":memory:" 用内存库
	MasterKeyHex string // C20 主密钥（hex，32 字节）；为空时随机生成（仅开发用）
	Registry     metrics.Registry

	// Maintenance 让装配跳过「外部模型接入」这一步。
	Maintenance bool

	// LogOutput 装配期日志的落点；nil = os.Stdout。
	LogOutput io.Writer

	// DevDemo 历史字段（Input 模块演示连接已随输入链删除，Lite 下无效果）。
	DevDemo bool
}

// pickLogOutput 装配日志落点：nil = stdout。
func pickLogOutput(w io.Writer) io.Writer {
	if w == nil {
		return os.Stdout
	}
	return w
}

// System 是装配后的 Lite 整机：只包含 LLM（C01—C06）+ Expertise（C07—C13）
// 两个功能模块与保留的系统层组件。
type System struct {
	Registry metrics.Registry
	Logger   *logx.Logger

	// L0 底座
	RDBMS        rdbmscontract.Store               // C23
	Cache        cachecontract.Cache               // C24
	Object       objectcontract.ObjectStore        // C25
	Audit        *auditlocal.Service               // C21
	Isolation    *isolationlocal.Isolator          // C22
	IAM          *iamlocal.Service                 // C26
	Tenant       *tenantmem.Manager                // C27
	Localization localizationcontract.Localization // C29
	// AuthCode OIDC 授权码 + PKCE 流。未开启时为 nil。
	AuthCode *oidc.AuthCodeFlow

	// L1 治理与可信
	DecisionChain *dchash.Recorder      // C19
	Vault         *vaultenv.Vault       // C20
	Masking       *maskingrules.Service // C28

	// L2 能力层（LLM C01—C06 + C08/C11 + C18），见 l2.go
	L2 *L2
	// 专家技能链（C07/C09/C10/C12/C13），见 expertise.go
	Expertise *Expertise
	// 智能体执行链（C17），见 runtime.go
	Runtime *Runtime
	// Agent 创建代理（C14），见 creator.go
	Creator *Creator
	// 工作台与门户（C15），见 workbench.go
	Workbench *Workbench
	// 开放接口网关（C16），见 gateway.go
	Gateway *Gateway
	// 安装与部署管理器（C30），见 installer.go
	Installer *Installer
	// Agent 管理器（C31），见 agentmgr.go
	AgentManager *AgentManager
	// 用户站点（C33），见 userportal.go
	UserPortal *UserPortal
	// 管理控制台（C32），见 adminconsole.go
	AdminConsole *AdminConsole

	// flowRebuilds 流程换代去重键。
	flowRebuilds sync.Map

	// poolMu / poolState 运行期服务池的探测状态与故障冷却（见 servicepools.go）。
	poolMu    sync.Mutex
	poolState map[string]poolProbeState

	// dataDir 数据根目录。
	dataDir string

	// alerts 是装配层统一的告警落点（供 aei doctor 汇总）。
	alerts *alertSink

	// memReplay 是 C18 补写队列的重放驱动（见 polldriver.go）。
	memReplay *pollDriver

	// devFlowOnce 是「流程降级为开发态」告警的去重表，见 flowsource.go。
	devFlowOnce devFlowOnce

	// cacheClose 释放 C24 实现持有的资源（Redis 实现会持有连接池）。
	cacheClose func()

	// modelCfg 是 `<data_dir>/config/models.json`（见 models.go）。
	modelCfg *ModelConfig

	// modelCfgMu 保护 modelCfg 的换指针；热重载写、调用方读。
	modelCfgMu sync.RWMutex

	// reloadMu 让热重载串行。
	reloadMu sync.Mutex

	// storage 记录装配期**实际选中**的存储实现（见 storage.go）。
	storage StorageFacts

	// devSubs 是开发态替身台账（见 devsubs.go）。
	devSubs devSubLedger
}

// New 装配 Lite 整机。
func New(cfg Config) (*System, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join("var", "lib", "aei")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	reg := cfg.Registry
	if reg == nil {
		reg = metrics.NewMem()
	}

	var modelCfg *ModelConfig
	if !cfg.Maintenance {
		loaded, loadErr := loadModelConfig(cfg.DataDir)
		if loadErr != nil {
			return nil, loadErr
		}
		modelCfg = loaded
	}

	var storageCfg *StorageConfig
	if loaded, sErr := loadStorageConfig(cfg.DataDir); sErr == nil {
		storageCfg = loaded
	} else if !cfg.Maintenance {
		return nil, sErr
	}
	storageRes, err := resolveStorage(storageCfg, cfg.Maintenance)
	if err != nil {
		return nil, err
	}

	// ---- L0 ----
	store, rdbmsFacts, err := openRDBMS(cfg, storageRes)
	if err != nil {
		return nil, err
	}
	cache, cacheClose, cacheFacts, err := openCache(storageRes, reg)
	if err != nil {
		return nil, err
	}
	obj, objFacts, err := openObject(cfg, storageRes, reg)
	if err != nil {
		return nil, err
	}
	// C21 审计服务。
	auditOpts := []auditlocal.Option{
		auditlocal.WithRegistry(reg),
		auditlocal.WithWAL(filepath.Join(cfg.DataDir, "audit.wal")),
	}
	if aStore := wireAuditStore(rdbmsFacts, store); aStore.db != nil {
		auditOpts = append(auditOpts, auditlocal.WithStore(aStore))
	}
	auditSvc := auditlocal.New(auditOpts...)
	_, _ = auditSvc.Recover(context.Background())
	// C22 实例登记持久化。
	isolationOpts := []isolationlocal.Option{isolationlocal.WithRegistry(reg)}
	if isoStore := wireIsolationStore(rdbmsFacts, store); isoStore.db != nil {
		isolationOpts = append(isolationOpts, isolationlocal.WithInstanceStore(isoStore))
	}
	isolator := isolationlocal.New(isolationlocal.Policy{
		DedicatedTenants: map[string]bool{},
	}, isolationOpts...)
	if err := isolator.LoadPersisted(); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "C22 实例登记恢复失败", err)
	}
	// C26 账号与 API 密钥。
	iamOpts := []iamlocal.Option{iamlocal.WithRegistry(reg)}
	if iamStore := wireIAMAccountStore(rdbmsFacts, store); iamStore.db != nil {
		iamOpts = append(iamOpts,
			iamlocal.WithAccountStore(iamStore),
			iamlocal.WithAPIKeyStore(iamStore))
	}
	var authFlow *oidc.AuthCodeFlow
	if !cfg.Maintenance {
		oidcVer, oErr := loadOIDCVerifier(cfg.DataDir)
		if oErr != nil {
			return nil, oErr
		}
		if oidcVer != nil {
			iamOpts = append(iamOpts, iamlocal.WithOIDC(oidcVer))
			authFlow, oErr = loadAuthCodeFlow(cfg.DataDir, oidcVer, rdbmsFacts, store)
			if oErr != nil {
				return nil, oErr
			}
		}
	}
	iamSvc := iamlocal.New(iamOpts...)
	if err := iamSvc.LoadPersisted(context.Background()); err != nil {
		return nil, aerrors.Wrap(iamcontract.ErrBadCredential.Code,
			"IAM 已存账号加载失败（库未迁移到当前版本？先执行 aei init 或 aei upgrade）", err)
	}
	grantRuntimeCredentialRoles(iamSvc)
	// C27 租户台账。
	tenantOpts := []tenantmem.Option{tenantmem.WithRegistry(reg)}
	tStore := wireTenantStore(rdbmsFacts, store, reg)
	if tStore.db != nil {
		tenantOpts = append(tenantOpts, tenantmem.WithStore(tStore))
	}
	tenantSvc := tenantmem.New(tenantOpts...)
	if err := tenantSvc.Load(context.Background()); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "租户台账恢复失败（C27 Store）", err)
	}
	tenantDeferred := false
	if err := ensureDefaultTenant(context.Background(), tenantSvc); err != nil {
		if !errors.Is(err, errDefaultTenantDeferred) {
			return nil, aerrors.Wrap("BOOT-503-000", "默认租户登记失败（C27）", err)
		}
		tenantDeferred = true
	}
	// C29 语言资源包。
	localizationSvc, err := openLocalization(reg)
	if err != nil {
		return nil, err
	}

	// ---- L1 ----
	chainOpts := []dchash.Option{
		dchash.WithRegistry(reg),
		dchash.WithWAL(filepath.Join(cfg.DataDir, "decision.wal")),
	}
	if dStore := wireDecisionStore(rdbmsFacts, store); dStore.db != nil {
		chainOpts = append(chainOpts, dchash.WithStore(dStore))
	}
	chain := dchash.New(chainOpts...)
	if err := chain.Load(context.Background()); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "决策链台账恢复失败（C19 Store）", err)
	}
	_, _ = chain.Flush(context.Background())
	chain.Auditor = func(ctx context.Context, kind string, ev dc.DecisionEvent) error {
		return auditSvc.Emit(ctx, auditcontract.Event{
			Ts:       ev.Ts,
			Actor:    ev.Actor,
			Action:   auditcontract.ActionConfigChange,
			Object:   "decision_chain:" + ev.TraceID,
			Result:   auditcontract.ResultSuccess,
			Reason:   kind,
			TraceID:  ev.TraceID,
			TenantID: ev.TenantID,
		})
	}

	key, err := loadOrCreateMasterKey(cfg)
	if err != nil {
		return nil, aerrors.Wrap(vaultcontract.ErrBackendUnavailable.Code,
			"主密钥不可用（dataDir/master.key 读不出或写不进）", err)
	}
	vaultOpts := []vaultenv.Option{
		vaultenv.WithRegistry(reg),
		vaultenv.WithAuthorizer(iamSvc),
		vaultenv.WithAuditor(func(ctx context.Context, ev vaultenv.AuditEvent) {
			res := auditcontract.ResultSuccess
			if ev.Denied {
				res = auditcontract.ResultDenied
			}
			actor := ev.Actor
			if actor == "" {
				actor = vaultcontract.Component
			}
			tenant := ev.TenantID
			if tenant == "" {
				tenant = "platform"
			}
			_ = auditSvc.Emit(ctx, auditcontract.Event{
				Ts:       timeNow(),
				Actor:    actor,
				Action:   auditcontract.ActionCredentialAccess,
				Object:   "vault://" + ev.Ref,
				Result:   res,
				Reason:   ev.Action,
				TenantID: tenant,
			})
		}),
	}
	if vStore := wireVaultStore(rdbmsFacts, store, reg); vStore.db != nil {
		vaultOpts = append(vaultOpts, vaultenv.WithStore(vStore))
	}
	vaultSvc, err := vaultenv.New(key, vaultOpts...)
	if err != nil {
		return nil, err
	}
	if err := vaultSvc.Load(context.Background()); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "凭据台账恢复失败（C20 Store）", err)
	}
	maskKey, err := loadOrCreateMaskingKey(cfg.DataDir)
	if err != nil {
		return nil, aerrors.Wrap("BOOT-503-000",
			"脱敏令牌密钥不可用（dataDir/masking.key 读不出或写不进）", err)
	}
	maskOpts := []maskingrules.Option{maskingrules.WithRegistry(reg)}
	if maskKey != nil {
		maskOpts = append(maskOpts, maskingrules.WithTokenKey(maskKey))
	}
	if mStore := wireMaskStore(rdbmsFacts, store, reg); mStore.db != nil {
		maskOpts = append(maskOpts, maskingrules.WithStore(mStore))
	}
	maskSvc := maskingrules.New(maskOpts...)
	if err := maskSvc.Load(context.Background()); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "脱敏规则台账恢复失败（C28 Store）", err)
	}

	sys := &System{
		Registry:      reg,
		Logger:        logx.New("boot", pickLogOutput(cfg.LogOutput), logx.WithMaskHook(maskHook(maskSvc))),
		RDBMS:         store,
		Cache:         cache,
		Object:        obj,
		Audit:         auditSvc,
		Isolation:     isolator,
		IAM:           iamSvc,
		Tenant:        tenantSvc,
		Localization:  localizationSvc,
		AuthCode:      authFlow,
		DecisionChain: chain,
		Vault:         vaultSvc,
		Masking:       maskSvc,
		alerts:        &alertSink{},
		modelCfg:      modelCfg,
		cacheClose:    cacheClose,
		dataDir:       cfg.DataDir,
		storage: StorageFacts{
			RDBMS:      rdbmsFacts.RDBMS,
			RDBMSHint:  rdbmsFacts.RDBMSHint,
			RDBMSFrom:  rdbmsFacts.RDBMSFrom,
			Cache:      cacheFacts.Cache,
			CacheHint:  cacheFacts.CacheHint,
			CacheFrom:  cacheFacts.CacheFrom,
			Object:     objFacts.Object,
			ObjectHint: objFacts.ObjectHint,
			ObjectFrom: objFacts.ObjectFrom,
		},
	}
	assembled := false
	defer func() {
		if !assembled {
			sys.Close()
		}
	}()

	if tenantDeferred {
		sys.bootLog(logx.Warn, "库未迁移到 0006：默认租户暂未登记（迁移后重启补上）", nil)
	}

	// L2 能力层自下而上装配（依赖顺序见 l2.go）。
	l2, err := sys.wireL2()
	if err != nil {
		return nil, err
	}
	sys.L2 = l2
	sys.wirePurgeHooks()
	// 对象存储切换后的存量告警。
	sys.warnOrphanLocalObjects()
	// 专家技能链装配（C08 → C09 → C11，见 expertise.go）。
	exp, err := sys.wireExpertise()
	if err != nil {
		return nil, err
	}
	sys.Expertise = exp
	// 智能体执行链装配（C17，见 runtime.go）。
	rt, err := sys.wireRuntime()
	if err != nil {
		return nil, err
	}
	sys.Runtime = rt
	// Agent 创建代理（C14）。
	cr, err := sys.wireCreator()
	if err != nil {
		return nil, err
	}
	sys.Creator = cr
	// 工作台与门户（C15）。
	wb, err := sys.wireWorkbench()
	if err != nil {
		return nil, err
	}
	sys.Workbench = wb
	// 开放接口网关（C16）。
	gw, err := sys.wireGateway()
	if err != nil {
		return nil, err
	}
	sys.Gateway = gw
	// 运行期服务池：挂在 C01 入口，管理员配置的多大模型端点按优先级故障转移。
	if sys.L2 != nil && sys.L2.Gateway != nil {
		sys.L2.Gateway.SetChatHook(sys.poolChatHook)
	}
	// 安装与部署管理器（C30）。
	inst, err := sys.wireInstaller()
	if err != nil {
		return nil, err
	}
	sys.Installer = inst
	// Agent 管理器（C31）。
	am, err := sys.wireAgentManager()
	if err != nil {
		return nil, err
	}
	sys.AgentManager = am
	// 用户站点（C33）。
	up, err := sys.wireUserPortal()
	if err != nil {
		return nil, err
	}
	sys.UserPortal = up
	// 管理控制台（C32）。
	ac, err := sys.wireAdminConsole()
	if err != nil {
		return nil, err
	}
	sys.AdminConsole = ac
	// 开发态替身汇总。
	sys.announceDevSubstitutes()
	assembled = true
	return sys, nil
}

// Health 汇总全部组件的三态健康检查结果（供 /healthz 与 aei doctor）。
func (s *System) Health() health.Report {
	return health.Merge(s.healthReports()...)
}

// AlertCount 装配层告警通道累计收到的条数。
func (s *System) AlertCount() int {
	if s.alerts == nil {
		return 0
	}
	return s.alerts.Count()
}

// LastAlert 最近一条告警（`"级别：内容"`），没有告警时返回空串。
func (s *System) LastAlert() string {
	if s.alerts == nil {
		return ""
	}
	return s.alerts.Last()
}

// healthReports 返回未合并的逐组件报告。
func (s *System) healthReports() []health.Report {
	reps := []health.Report{
		s.RDBMS.Health(),
		s.Cache.Health(),
		s.Object.Health(),
		s.Audit.Health(),
		s.Isolation.Health(),
		s.IAM.Health(),
		s.Tenant.Health(),
		s.Localization.Health(),
		s.DecisionChain.Health(),
		s.Vault.Health(),
		s.Masking.Health(),
	}
	reps = append(reps, s.L2.healthReports()...)
	reps = append(reps, s.Expertise.healthReports()...)
	reps = append(reps, s.Runtime.healthReports()...)
	reps = append(reps, s.Creator.healthReports()...)
	reps = append(reps, s.Workbench.healthReports()...)
	reps = append(reps, s.Gateway.healthReports()...)
	reps = append(reps, s.Installer.healthReports()...)
	reps = append(reps, s.AgentManager.healthReports()...)
	reps = append(reps, s.UserPortal.healthReports()...)
	reps = append(reps, s.AdminConsole.healthReports()...)
	return reps
}

// closeFail 关机失败必须留下声音。
func (s *System) closeFail(stage string, err error) {
	if err == nil {
		return
	}
	if s.alerts != nil {
		s.alerts.emit("error", "关机失败["+stage+"]："+err.Error())
	}
	if s.Logger != nil {
		s.Logger.Error("关机失败", logx.Fields{"stage": stage, "error": err.Error()})
	}
}

// Close 释放资源。
func (s *System) Close() {
	if s.memReplay != nil {
		s.memReplay.stop()
	}
	if s.Audit != nil {
		s.closeFail("audit", s.Audit.Close())
	}
	if s.DecisionChain != nil {
		s.closeFail("decision_chain", s.DecisionChain.Close())
	}
	if c, ok := s.RDBMS.(interface{ Close() error }); ok {
		s.closeFail("rdbms", c.Close())
	}
	if s.cacheClose != nil {
		s.cacheClose()
	}
}

// openCache 选择 C24 的实现。
func openCache(res resolvedStorage, reg metrics.Registry) (cachecontract.Cache, func(), StorageFacts, error) {
	if res.redisAddr == "" {
		c := cachemem.New(reg)
		return c, func() { c.Close() }, StorageFacts{
			Cache: "memory", CacheHint: "进程内", CacheFrom: res.redisFrom,
		}, nil
	}
	c, err := cacheredis.Open(cacheredis.Options{
		Addr:     res.redisAddr,
		Username: res.redisUser,
		Password: res.redisPass,
	}, reg)
	if err != nil {
		return nil, nil, StorageFacts{}, err
	}
	return c, func() { _ = c.Close() }, StorageFacts{
		Cache: "redis", CacheHint: res.redisAddr, CacheFrom: res.redisFrom,
	}, nil
}

// i18nDirEnv 是指向语言资源目录的环境变量。
const i18nDirEnv = "AEI_I18N_DIR"

// openLocalization 选择 C29 的资源来源。
func openLocalization(reg metrics.Registry) (localizationcontract.Localization, error) {
	dirs := make([]string, 0, 2)
	if v := strings.TrimSpace(os.Getenv(i18nDirEnv)); v != "" {
		dirs = append(dirs, v)
	}
	dirs = append(dirs, "i18n")

	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "manifest.json")); err != nil {
			continue
		}
		svc, err := bundle.Open(os.DirFS(d), reg)
		if err != nil {
			return nil, err
		}
		return svc, nil
	}
	svc, err := bundle.Open(aei18n.FS, reg)
	if err != nil {
		return nil, err
	}
	return svc, nil
}

// maskHook 把 C28 接进日志：日志中的敏感字段 100% 被处理。
func maskHook(svc *maskingrules.Service) logx.MaskHook {
	return func(f logx.Fields) logx.Fields {
		out := make(logx.Fields, len(f))
		for k, v := range f {
			out[k] = v
		}
		res, err := svc.Mask(context.Background(), map[string]any(out), maskingcontract.Policy{
			Level:   maskingcontract.LevelPartial,
			Role:    "system",
			Purpose: maskingcontract.PurposeLog,
		})
		if err != nil {
			for k := range out {
				out[k] = "[redacted]"
			}
			return out
		}
		if m, ok := res.Payload.(map[string]any); ok {
			return logx.Fields(m)
		}
		return out
	}
}

// explicitMasterKey 显式主密钥（运维口径）：MasterKeyHex → AEI_MASTER_KEY。
func (c Config) explicitMasterKey() ([]byte, bool) {
	if c.MasterKeyHex != "" {
		if k, err := decodeHex(c.MasterKeyHex); err == nil && len(k) == 32 {
			return k, true
		}
	}
	if env := os.Getenv("AEI_MASTER_KEY"); env != "" {
		if k, err := decodeHex(env); err == nil && len(k) == 32 {
			return k, true
		}
	}
	return nil, false
}

func (c Config) decodedKey() []byte {
	if k, ok := c.explicitMasterKey(); ok {
		return k
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("boot: 开发态主密钥随机源不可用：" + err.Error())
	}
	return k
}

func decodeHex(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, errOddHex
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		hi := hexVal(s[2*i])
		lo := hexVal(s[2*i+1])
		if hi < 0 || lo < 0 {
			return nil, errBadHex
		}
		out[i] = byte(hi<<4 | lo)
	}
	return out, nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

var (
	errOddHex = errors.New("boot: hex 长度必须为偶数")
	errBadHex = errors.New("boot: 非法 hex 字符")
)

func timeNow() time.Time { return time.Now().UTC() }

// BootstrapRoles 预置的引导角色，供 C26 与 C27 初始账号使用。
var BootstrapRoles = []string{iamcontract.Component, tenantcontract.Component}
