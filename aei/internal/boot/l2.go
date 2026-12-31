// Package boot：L2 能力层装配（Lite）。
//
// 装配顺序严格自下而上：
// C02 路由器 → C01 模型网关 → C05 输出解析器 → C06 内容安全过滤器
// → C11 专业技能包仓库 → C04 提示词装配器 → C18 记忆 → C03 上下文管理器 → C08 原始经验库。
//
// Lite 形态只保留 LLM（C01–C06）与 Expertise（C07–C13）两个模块：
// 旧C7 模型注册中心、旧C25 血缘、旧C9 推理运行时、旧C10 预处理、旧C11 后处理与
// 旧C27 规则集均已随 ML / Input / Execution 模块删除。
package boot

import (
	"context"
	"path/filepath"
	"sync"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/impl/repo"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/archive"
	"github.com/aei/aei/internal/expertise/rawexp/impl/memstore"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	dchash "github.com/aei/aei/internal/governance/decisionchain/impl/hashchain"
	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	window "github.com/aei/aei/internal/llm/contextmgr/impl/window"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	multiprovider "github.com/aei/aei/internal/llm/gateway/impl/multiprovider"
	jsonrepair "github.com/aei/aei/internal/llm/parser/impl/jsonrepair"
	prm "github.com/aei/aei/internal/llm/prompter/contract"
	render "github.com/aei/aei/internal/llm/prompter/impl/render"
	rtr "github.com/aei/aei/internal/llm/router/contract"
	policy "github.com/aei/aei/internal/llm/router/impl/policy"
	lexicon "github.com/aei/aei/internal/llm/safety/impl/lexicon"
	rulescan "github.com/aei/aei/internal/llm/safety/impl/rulescan"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/logx"
	scoped "github.com/aei/aei/internal/runtime/memory/impl/scoped"
)

// l2Tenant 单机形态的默认租户标识。
const l2Tenant = "platform"

// PlatformTenant 单机形态默认租户的对外别名（供部署工具使用）。
const PlatformTenant = l2Tenant

// 开发态模型标识（由 devProvider 直接回显）。
const (
	devModelEcho    = "dev-echo"
	devModelEmbed   = "dev-embed"
	devModelDistill = "dev-distill"
)

// 开发态模型标识的导出版本（测试与 `aei doctor` 用）。
const (
	DevModelEcho    = devModelEcho
	DevModelEmbed   = devModelEmbed
	DevModelDistill = devModelDistill
)

// L2 是装配后的能力层（Lite）。
type L2 struct {
	Router     *policy.Service        // C02
	Gateway    *multiprovider.Service // C01
	Parser     *jsonrepair.Service    // C05
	Safety     *rulescan.Service      // C06
	PkgRepo    *pkgrepo.Service       // C11
	Prompt     *render.Service        // C04
	Memory     *scoped.Service        // C18
	Context    *window.Service        // C03
	RawArchive *archive.Service       // C08
	RawStore   *memstore.Memory       // C08 的记录库
	RawWAL     *memstore.WAL          // C08 的本地预写队列

	pkgSys    *pkgSystemStore
	pkgLocal  *pkgLoader
	alerts    *alertSink
	tokenizer ctxm.Tokenizer
}

// alertSink 收集组件告警，供 `aei doctor` 与测试观察。
type alertSink struct {
	mu    sync.Mutex
	count int
	last  string
	all   []string
}

func (a *alertSink) emit(level, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.count++
	a.last = level + "：" + message
	a.all = append(a.all, a.last)
}

// Count 累计告警条数。
func (a *alertSink) Count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.count
}

// Last 最近一条告警（无告警时为空）。
func (a *alertSink) Last() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last
}

// AlertCount 暴露给 System 的方法，便于 doctor 汇总。
func (l *L2) AlertCount() int {
	if l == nil || l.alerts == nil {
		return 0
	}
	return l.alerts.Count()
}

// wireL2 装配能力层。
func (s *System) wireL2() (*L2, error) {
	ctx := context.Background()
	reg := s.Registry
	sink := s.alerts

	pkgLedger := wirePkgSystemStore(s.storage, s.RDBMS)
	var pkgBackingIn pkgSystemBacking
	if pkgLedger.enabled() {
		pkgBackingIn = pkgLedger
	}
	l := &L2{
		pkgSys: newPkgSystemStore(pkgBackingIn),
		alerts: sink,
	}
	l.pkgLocal = newPkgLoader(filepath.Join(s.dataDir, localPkgDirName),
		func(ctx context.Context, domain, name string) (bool, error) {
			vs, err := l.pkgSys.Versions(ctx, pkg.PackageRef{Domain: domain, Name: name})
			if err != nil {
				return false, err
			}
			return len(vs) > 0, nil
		}, sink.emit)
	if err := l.pkgSys.Restore(ctx); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "C11 系统专家包库恢复失败（0029）", err)
	}
	l.pkgLocal.Scan(ctx)

	// ---- C02 智能路由器 ----
	rt := policy.New(
		policy.WithRegistry(reg),
		policy.WithDecisionChain(routeChain{chain: s.DecisionChain}),
		policy.WithAuditor(rtrAuditor(s.auditOut())),
	)
	l.Router = rt

	// ---- C01 模型网关 ----
	s.Vault.Grant("llm/", mgw.Component)
	if _, err := s.Vault.Store(ctx, vaultcontract.StoreRequest{
		Ref:            "vault://llm/dev",
		Value:          []byte("dev-provider-key"),
		IdempotencyKey: "boot-vault-llm-dev",
	}); err != nil {
		s.bootLog(logx.Warn, "开发凭据 vault://llm/dev 未预置："+err.Error(), nil)
	}
	extProviders, err := s.buildModelProviders(ctx)
	if err != nil {
		return nil, err
	}
	gwOpts := append([]multiprovider.Option{multiprovider.WithRegistry(reg)}, extProviders...)
	gwOpts = append(gwOpts, providerSpecOptions(devProviderSpecs())...)
	s.noteDevSub(DevSubstitute{
		Key: "c01.dev-provider", Component: "C01 模型网关（dev / dev-distill 两个厂商）",
		Consequence: "`dev-echo` 把提示词回显、`dev-embed` 回确定性的伪向量、`dev-distill` 只认「类型: 内容」行；" +
			"它们让 C01 永远可用，代价是**任何模型调用都能「成功」，哪怕一个真模型都没接**",
		ReplaceAt: "`<data_dir>/config/models.json` 的 `providers` + 管理台「模型接入」页（写盘即换表）",
	})
	gwOpts = append(gwOpts,
		multiprovider.WithRouter(routerAdapter{r: rt}),
		multiprovider.WithVault(vaultAdapter{v: s.Vault}),
		multiprovider.WithAuditor(gwAuditor(s.auditOut())),
	)
	gw := multiprovider.New(gwOpts...)
	l.Gateway = gw

	// ---- C05 输出解析器（修正走 C01）----
	l.Parser = jsonrepair.New(
		jsonrepair.WithRegistry(reg),
		jsonrepair.WithRepairer(gatewayRepairer{gw: gw, defaultModel: devModelEcho}),
	)

	// ---- C06 内容安全过滤器（内置词库，安全强制项）----
	l.Safety = rulescan.New(
		rulescan.WithRegistry(reg),
		rulescan.WithLexicon(lexicon.New()),
		rulescan.WithAuditor(safAuditor(s.auditOut())),
		rulescan.WithAlerter(safAlerter(sink.emit)),
	)

	// ---- C11 专业技能包仓库 ----
	pr := pkgrepo.New(
		pkgrepo.WithRegistry(reg),
		pkgrepo.WithSystemStore(l.pkgSys),
		pkgrepo.WithLocalStore(l.pkgLocal),
		pkgrepo.WithObjectStore(objectStoreAdapter{obj: s.Object, bucket: "aei"}),
		pkgrepo.WithAlerter(alertAdapter{emit: sink.emit}),
	)
	l.PkgRepo = pr

	// ---- C04 提示词装配器（模板来自 C11）----
	l.Prompt = render.New(
		render.WithRegistry(reg),
		render.WithTemplateRepo(pkgTemplateRepo{repo: pr}),
	)

	// ---- C18 记忆组件（脱敏 C28、隔离 C22、留痕 C21）----
	memOpts := []scoped.Option{
		scoped.WithRegistry(reg),
		scoped.WithIndexStore(newDevMemoryIndex()),
		scoped.WithMasker(maskerAdapter{svc: s.Masking}),
		scoped.WithIsolator(isolatorFunc(s.Isolation)),
		scoped.WithAuditor(memAuditor(s.auditOut())),
		scoped.WithAlerter(memAlerter(sink.emit)),
		scoped.WithPendingFile(filepath.Join(s.dataDir, "memory.pending.wal")),
	}
	if memStore := wireMemoryStore(s.storage, s.RDBMS, s.Registry); memStore.db != nil {
		memOpts = append(memOpts, scoped.WithStore(memStore))
	}
	l.Memory = scoped.New(memOpts...)
	if err := l.Memory.Load(ctx); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "记忆台账恢复失败（C18 Store）", err)
	}
	s.memReplay = newPollDriver("记忆补写队列重放", memoryReplayPoll,
		func(rctx context.Context) error {
			if _, failed := l.Memory.Replay(rctx); failed > 0 {
				return aerrors.New("BOOT-503-000", "待补写记忆仍有未落台账条目")
			}
			return nil
		}, sink.emit)
	s.memReplay.tickOnce(ctx)
	s.memReplay.start()

	// ---- C03 上下文管理器（记忆来源来自 C18）----
	assemblyModel := s.assemblyModelID()
	chatModels := len(configuredChatModels(s.ModelConfig()))
	tok, tokReal, tokSource, terr := loadTokenizerFor(s.dataDir, assemblyModel, chatModels)
	if terr != nil {
		return nil, terr
	}
	if !tokReal {
		hint := "放一份与所用模型匹配的词表到 `<data_dir>/tokenizers/tokenizer.json`（HF `tokenizer.json` 的 BPE 子集，`model.type` 须为 `BPE`）"
		if assemblyModel != "" {
			hint = "放一份与所用模型匹配的词表到 `<data_dir>/tokenizers/" + assemblyModel +
				".json`（HF `tokenizer.json` 的 BPE 子集，`model.type` 须为 `BPE`），装配即自动切换并摘掉这一行"
		}
		s.noteDevSub(DevSubstitute{
			Key: "c03.tokenizer", Component: "C03 上下文管理器的分词器",
			Consequence: "上下文裁剪按**估算**（字符数 / 4 与 rune 数取大）而不是真分词数：估算偏大⇒提前截断丢上下文，偏小⇒多塞可能超模型上限",
			ReplaceAt:   hint,
		})
	} else if tokSource != "" {
		s.bootLog(logx.Info, "C03 分词器已接入真词表", logx.Fields{
			"source": tokSource, "model": assemblyModel,
		})
	}
	l.Context = window.New(
		window.WithRegistry(reg),
		window.WithMemory(memorySourceAdapter{mem: l.Memory, tenantID: l2Tenant}),
		window.WithTokenizer(tok),
	)
	l.tokenizer = l.Context.Tokenizer()

	// ---- C08 原始经验库 ----
	rawLedger := wireRawexpStore(s.storage, s.RDBMS)
	storeOpts := make([]memstore.Option, 0, 1)
	walOpts := make([]memstore.WALOption, 0, 1)
	if rawLedger.enabled() {
		storeOpts = append(storeOpts, memstore.WithBacking(rawLedger))
		walOpts = append(walOpts, memstore.WithWALBacking(rawLedger))
	}
	l.RawStore = memstore.New(storeOpts...)
	l.RawWAL = memstore.NewWAL(walOpts...)
	if err := l.RawStore.Restore(ctx); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "C08 原始经验库恢复失败（0027）", err)
	}
	if err := l.RawWAL.Restore(ctx); err != nil {
		return nil, aerrors.Wrap("BOOT-503-000", "C08 预写队列恢复失败（0027）", err)
	}
	l.RawArchive = archive.New(
		archive.WithStore(l.RawStore),
		archive.WithContentStore(rawContentStore{obj: s.Object, bucket: "aei"}),
		archive.WithWAL(l.RawWAL),
		archive.WithAlerter(pkgAlerter(l.alerts.emit)),
		archive.WithMetrics(reg),
		archive.WithTenant(l2Tenant),
		archive.WithClock(nowUTC),
	)
	return l, nil
}

// Health 汇总 L2 各组件的三态健康（供 /healthz）。
func (l *L2) Health() health.Report {
	return health.Merge(l.healthReports()...)
}

// healthReports 返回**未合并**的逐组件报告。
func (l *L2) healthReports() []health.Report {
	if l == nil {
		return []health.Report{health.Aggregate("L2")}
	}
	return []health.Report{
		l.Router.Health(),
		l.Gateway.Health(""),
		l.Parser.Health(),
		l.Safety.Health(),
		l.PkgRepo.Health(),
		l.Prompt.Health(),
		l.Memory.Health(),
		l.Context.Health(),
		l.RawArchive.Health(),
	}
}

// SeedExamplePackage 往系统库放一个示例专业技能包（只在演示与测试里调用）。
func (l *L2) SeedExamplePackage(ctx context.Context) error {
	_, err := l.PkgRepo.Publish(ctx, pkg.PublishRequest{
		Package: pkg.Package{
			Name:        "complaint_civil",
			Domain:      "legal",
			Version:     "4.2",
			Contributor: "boot",
			Description: "民事诉讼起诉状要点",
			Triggers:    []pkg.Trigger{{Keyword: "起诉状"}},
			Prompts: map[string]string{
				"system":  "你是民事诉讼助理。请依据以下事实起草起诉状要点：{{facts}}",
				"outline": "请按「事实、理由、请求」三段输出，理由部分引用 {{law_ref}}。",
			},
			Rules: []pkg.Rule{{
				Condition: "争议金额 > 10 万元", Conclusion: "建议适用普通程序", Confidence: 0.8,
			}},
			Evaluation: pkg.Evaluation{SuccessCriteria: "要点齐全、可直接交付律师复核"},
		},
		Mode:           pkg.ModeSystem,
		IdempotencyKey: "boot-seed-legal-complaint-4.2",
		Actor:          "boot",
	})
	return err
}

// RecordRawExperience 存档一次专家原始输入（C25 → C08）。
func (s *System) RecordRawExperience(ctx context.Context, req raw.AppendRequest) (string, error) {
	if req.TenantID == "" {
		req.TenantID = l2Tenant
	}
	return s.L2.RawArchive.Append(ctx, req)
}

// routeChain C02 → C19：把路由决策写进决策链（可复盘"为什么发给它"）。
type routeChain struct{ chain *dchash.Recorder }

func (a routeChain) Record(ctx context.Context, rec rtr.DecisionRecord) error {
	_, err := a.chain.Record(ctx, dc.DecisionEvent{
		TraceID: rec.TraceID,
		AgentID: rec.AgentID,
		Step:    dc.StepReason,
		Actor:   rtr.Component,
		Payload: map[string]any{
			"action":   rec.Action,
			"model_id": rec.Decision.ModelID,
			"provider": rec.Decision.Provider,
			"reason":   rec.Decision.Reason,
			"source":   rec.Decision.Source,
			"fallback": rec.Decision.FallbackChain,
		},
		Ts: rec.CreatedAt,
	})
	return err
}

// 编译期断言：适配器必须满足各端口契约。
var (
	_ rtr.Router       = (*policy.Service)(nil)
	_ mgw.Gateway      = (*multiprovider.Service)(nil)
	_ prm.TemplateRepo = pkgTemplateRepo{}
)
