// Command aei 是 AEI 主程序：init / serve / up / doctor / upgrade / rollback（见 6.9）。
//
// 骨架阶段先落地 `doctor` 与 `version`：`doctor` 装配 L0 + L1 并逐组件输出三态健康，
// 是 6.11.2「故障注入」与 5.2.1「底座先稳」在日常运维中的可验证入口。
//
// B0-⑤ 起，doctor 同时覆盖 **Redis / PostgreSQL / 对象存储** 三类外部服务的
// 连通性与版本检查（internal/platform/preflight），并按 6.9.3 的固定退出码返回：
// 0 通过 / 1 warning / 2 error / 3 命令自身执行失败。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/aei/aei/internal/boot"
	"github.com/aei/aei/internal/delivery/siteserver"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/preflight"
)

// Version 由构建注入（见 Makefile 的 ldflags）；裸构建时的缺省版本。
var Version = "1.0.0"

// 6.9.3 的固定退出码。**只判退出码，不要解析文本输出。**
const (
	exitOK        = 0 // 全部通过
	exitWarning   = 1 // 存在 warning，可启动但须记录
	exitError     = 2 // 存在 error，阻断启动
	exitCmdFailed = 3 // doctor 自身没跑完——不得视为"检查通过"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return exitOK
	}
	switch args[0] {
	case "version":
		fmt.Println("aei " + Version)
		return exitOK
	case "doctor":
		code, err := doctor(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "serve":
		if err := serve(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return exitOK
	case "apikey":
		code, err := apikeyCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "init", "install":
		code, err := initCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "up":
		code, err := upCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "upgrade":
		code, err := upgradeCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "rollback":
		code, err := rollbackCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "model":
		code, err := modelCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return code
		}
		return code
	case "storage":
		code, err := storageCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return code
		}
		return code
	case "admin":
		code, err := adminCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return code
		}
		return code
	case "uninstall":
		code, err := uninstallCmd(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "aei: "+err.Error())
			return exitCmdFailed
		}
		return code
	case "help", "-h", "--help":
		usage()
		return exitOK
	default:
		usage()
		fmt.Fprintln(os.Stderr, "aei: 未知子命令："+args[0])
		// 命令没能执行，按 6.9.3 的 3 处理，而不是 0——
		// 把"没跑起来"报成 0 会让上层误以为环境健康。
		return exitCmdFailed
	}
}

func usage() {
	fmt.Print(`aei —— AEI Framework 主程序

用法：
  aei version                 输出版本
  aei doctor [--json]         自检：内部组件三态 + 外部服务连通性与版本
  aei serve [--addr ...]      站点服务：C15 工作台 / C32 管理控制台 / C33 用户站点
  aei admin --username <u>   创建/补授 IAM 管理员：不存在则建（口令打印一次），
                              已存在只补授 tenant_admin
  aei apikey issue|list|revoke
                              API 密钥：签发（Secret 只显示一次）/ 列出 / 吊销。
                              写路径，须趁 serve 关闭时执行
  aei init [--mode ...]       一键安装：预检 → 建目录 → 迁移 → 首个管理员 → 服务定义
                              → 首次自检 → 台账（C30）；--noninteractive 供脚本调用
  aei up                      装好就起：未安装则先安装，然后前台运行站点服务
  aei upgrade [--to <ver>]    升级：先备份 → 迁移 → 交换 → 自检（C30）
  aei uninstall [--purge-data --confirm <token>]
                              卸载：默认保留数据，清除数据须二次确认令牌
  aei rollback                回滚：**尚未实现**，如实返回 1（C30 只有安装失败时自动回滚）

aei init 退出码（6.9.3，与 doctor 同一套语义）：
  0  安装完成      1  安装失败（可回滚）      2  预检阻断/安装被拒      3  命令自身没跑完

aei doctor 退出码（6.9.3，固定不变）：
  0  全部通过      1  存在 warning      2  存在 error      3  命令自身执行失败
`)
}

// serve 装配整机并启动站点 HTTP 服务（C15 工作台 / C32 管理控制台 / C33 用户站点）。
//
// 传输层只有一处：internal/delivery/siteserver——它把三个站点的 Service
// 暴露在同一个进程、同一个端口下按路径前缀分流（/api/portal、/api/admin、
// /api/workbench），静态资源内嵌（单二进制硬约束）。
// 会话统一走 C26 校验（cookie aei_session 优先、Bearer 兜底），
// 前端与 C16 共用同一套 API 契约，不享有任何额外特权接口。
func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "", "监听地址（默认 127.0.0.1:<port>）")
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	sqlite := fs.String("sqlite", "", "SQLite 路径（未安装时默认内存库，仅演练用）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := absDataDir(*dataDir)
	if err != nil {
		return err
	}
	// 安装现场优先：装了就读 `<data_dir>/config/aei.yaml` 恢复端口与库文件，
	// 于是「装完 → 重启 → 还是那套数据」。没装则退回演练模式（内存库），
	// **并且把这件事说出来**——静默用内存库，会让「重启后数据没了」看起来像丢数据。
	cfg, installed, cfgErr := readDeployConfig(dir)
	if cfgErr != nil {
		// 装过但读不出配置：**不能**退回演练模式。静默降级到这里，
		// 用户看到的是"服务起来了"，重启后看到的是"数据没了"
		return cfgErr
	}
	path, listen, key := *sqlite, *addr, ""
	switch {
	case installed:
		dir = cfg.DataDir
		if path == "" {
			path = sqlitePath(dir)
		}
		if listen == "" {
			listen = fmt.Sprintf("127.0.0.1:%d", cfg.Port)
		}
		if key, err = masterKeyHex(dir); err != nil {
			return err
		}
	default:
		if path == "" {
			path = ":memory:"
		}
		if listen == "" {
			listen = "127.0.0.1:8080"
		}
	}

	sys, err := boot.New(boot.Config{DataDir: dir, SQLitePath: path, MasterKeyHex: key, DevDemo: devDemoOn()})
	if err != nil {
		// 装配失败 = 服务没能起来，如实上报，不伪装成"启动成功但部分降级"。
		return err
	}
	defer sys.Close()

	// 授权码流没装配时给 nil 接口，站点层据此不注册 /oauth2/*。
	var authCode siteserver.AuthCodeFlow
	if sys.AuthCode != nil {
		authCode = boot.NewAuthCodeHTTP(sys.AuthCode)
	}

	srv := siteserver.New(siteserver.Deps{
		Portal:    sys.UserPortal.Service,
		Admin:     sys.AdminConsole.Service,
		Workbench: sys.Workbench.Service,
		Sessions:  sys.IAM, // C26：C15 的 Subject/TenantID 唯一来源
		AuthCode:  authCode,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if installed {
		fmt.Printf("aei serve：实例 %s（profile=%s，库 %s）\n", dir, cfg.Profile, path)
	} else {
		fmt.Println("aei serve：演练模式（未安装：内存库，进程退出即失忆）")
	}
	fmt.Printf("aei serve：监听 http://%s（Ctrl+C 优雅退出）\n", listen)
	fmt.Println("  用户站点    /api/portal/*    （C33）")
	fmt.Println("  管理控制台  /api/admin/*     （C32）")
	fmt.Println("  工作台      /api/workbench/* （C15）")
	fmt.Println("  健康汇总    /api/health")
	if sys.AuthCode != nil {
		fmt.Println("  OIDC 登录   /oauth2/authorize （授权码 + PKCE）")
	}
	return srv.ListenAndServe(ctx, listen)
}

// doctorReport 是 doctor 的完整输出结构。
type doctorReport struct {
	Version   string             `json:"version"`
	ExitCode  int                `json:"exit_code"`
	Internal  []preflight.Result `json:"internal"` // 框架内部组件（boot 装配的 L0+L1）
	External  []preflight.Result `json:"external"` // 独立外部服务（Redis / PostgreSQL / 对象存储）
	Storage   []preflight.Result `json:"storage"`  // 装配期**实际选中**的存储实现
	Model     []preflight.Result `json:"model"`    // 模型接入配置
	OIDC      []preflight.Result `json:"oidc"`     // OIDC 外部身份配置
	Runner    []preflight.Result `json:"runner"`   // 模型执行形态
	WorstWhat string             `json:"worst"`    // 最坏结论来自哪一类
}

// doctor 执行自检，返回退出码与可能的执行错误。
func doctor(args []string) (int, error) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	sqlite := fs.String("sqlite", "", "SQLite 路径（缺省：已安装实例用安装现场库文件；未安装退内存库）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}

	// 维护态：doctor 要能在一套配坏了的现场跑起来——包括 models.json 写错那种。
	// 那正是它最该出场的时候，所以模型接入这一步跳过，改由下面单独一行报告。
	// 库路径缺省跟随安装现场：对已装实例跑内存库自检，等于没查真库
	// ——库文件坏了 doctor 还报健康，「检查不通过」就永远看不见。
	// 装配日志走 stderr：`--json` 的 stdout
	// 必须只有报告——装配日志（模板自投放等）混进去，机器消费者解析就碎。
	sys, err := boot.New(boot.Config{DataDir: *dataDir,
		SQLitePath:  resolveSQLitePath(*dataDir, *sqlite),
		Maintenance: true,
		LogOutput:   os.Stderr,
		DevDemo:     devDemoOn()})
	if err != nil {
		// 装配失败 = doctor 没能完成检查，不是"检查不通过"。
		return exitCmdFailed, err
	}
	defer sys.Close()

	internal := fromHealth(sys.Health())
	// 开发态替身几处：这不是故障而是部署事实，但必须**可枚举**——
	// 「跑通了」与「做对了」在替身在场时不是一回事，而此前没有任何一处
	// 能回答「这台机器上有几处是替身」。
	internal = append(internal, fromDevSubstitutes(sys))
	// 本地经验包：C11 的 ModeLocal 有了入口，于是"放了包却没生效"
	// 成了一种新的可能。这一行把"加载了哪些、跳过了哪些、为什么"一次答全。
	internal = append(internal, fromLocalPackages(sys))
	external := preflight.Run(context.Background(), preflight.ExternalProbesFromEnv()).Checks
	storage := fromStorage(sys.Storage(), *dataDir)
	model := fromModelConfig(*dataDir)
	oidcRows := fromOIDCConfig(context.Background(), *dataDir)
	runner := fromModelForms(context.Background(), sys)

	// 装配期选中的存储实现也参与退出码：**「配了 A、用了 B」必须是 error**。
	// 之前这一类问题在 doctor 里完全看不见——探针看环境变量、
	// 运行时看代码里写死的那一行，两者从来没有并列出现过。
	all := make([]preflight.Result, 0, len(internal)+len(storage)+len(model))
	all = append(all, internal...)
	all = append(all, storage...)
	all = append(all, model...)
	all = append(all, oidcRows...)
	code, worst := combineExitCode(all, external)
	rep := doctorReport{
		Version:   Version,
		ExitCode:  code,
		Internal:  internal,
		External:  external,
		Storage:   storage,
		Model:     model,
		OIDC:      oidcRows,
		Runner:    runner,
		WorstWhat: worst,
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return code, enc.Encode(rep)
	}
	printReport(rep)
	return code, nil
}

// combineExitCode 合并内部与外部两类检查的退出码。
//
// 内部组件的 `degraded` 对应 1、`down` 对应 2，与外部服务的 warning / error 同一套语义。
func combineExitCode(internal, external []preflight.Result) (int, string) {
	worst := preflight.Report{Checks: internal}.ExitCode()
	what := "internal"
	externalReport := preflight.Report{Checks: external}
	if ext := externalReport.ExitCode(); ext > worst {
		worst = ext
		what = "external"
	}
	return worst, what
}

// fromStorage 把「装配期实际选中的存储实现」渲染成检查行。
//
// 这一段的判据只有一条：**环境变量说的和实现选的必须一致**。
// 它不是装饰性输出——`doctor` 的价值在于「报告」与「运行」共用同一个事实，
// 而这一缺口恰恰是两者各说各话：探针报 PostgreSQL ok，
// 数据却写进 `aei.db`。那一次报告是对的、结论是错的，比报错更难查。
func fromStorage(f boot.StorageFacts, dataDir string) []preflight.Result {
	if f.RDBMS == "" {
		return nil
	}
	pgSet := strings.TrimSpace(os.Getenv(boot.EnvPostgresDSN)) != ""
	s3Set := strings.TrimSpace(os.Getenv(boot.EnvS3Endpoint)) != ""
	redisSet := strings.TrimSpace(os.Getenv(boot.EnvRedisAddr)) != ""

	rows := []preflight.Result{
		storageRow("关系库（C23）", f.RDBMS, f.RDBMSHint, f.RDBMSFrom,
			pgSet && f.RDBMS != "postgres",
			"配置了 "+boot.EnvPostgresDSN+"，但装配出来的仍是 "+f.RDBMS+
				"——DSN 没有被用来选实现，业务数据会写进本地文件"),
		storageRow("缓存与队列（C24）", f.Cache, f.CacheHint, f.CacheFrom,
			redisSet && f.Cache != "redis",
			"配置了 "+boot.EnvRedisAddr+"，但装配出来的仍是 "+f.Cache),
		storageRow("对象存储（C25）", f.Object, f.ObjectHint, f.ObjectFrom,
			s3Set && f.Object != "s3",
			"配置了 "+boot.EnvS3Endpoint+"，但装配出来的仍是 "+f.Object+
				"——对象会落在本地目录，别的副本读不到"),
	}
	return append(rows, fromStorageConfig(dataDir)...)
}

// fromStorageConfig 检查存储配置文件。
//
// doctor 自己装配时处于维护态：storage.json 坏了（读不懂 / 校验不过 /
// 与环境变量冲突）不影响装配——但**必须在报告里补回来**，跳过还被
// 静默吞掉，操作者就会以为「配置没问题」而重启进不了门。
func fromStorageConfig(dataDir string) []preflight.Result {
	name := "存储配置文件（storage.json）"
	sc, problems, err := boot.InspectStorageConfig(dataDir)
	switch {
	case err != nil:
		return []preflight.Result{{
			Kind: "storage", Name: name, Target: boot.StorageConfigPath(dataDir),
			Status: preflight.StatusError, Detail: err.Error(),
			Advice: "修好或删掉这份文件再启动：serve / up 会因它直接拒绝启动",
		}}
	case sc == nil:
		return []preflight.Result{{
			Kind: "storage", Name: name, Target: boot.StorageConfigPath(dataDir),
			Status: preflight.StatusOK, Detail: "不存在——三槽全走默认或环境变量，属正常情形",
		}}
	case len(problems) > 0:
		return []preflight.Result{{
			Kind: "storage", Name: name, Target: boot.StorageConfigPath(dataDir),
			Status: preflight.StatusError, Detail: "校验不过：" + strings.Join(problems, "；"),
			Advice: "**serve / up 会因此拒绝启动**；在管理控制台存储页修正，或手改后用本命令复查",
		}}
	}
	set := make([]string, 0, 3)
	if sc.Postgres != nil {
		set = append(set, "postgres")
	}
	if sc.Redis != nil {
		set = append(set, "redis")
	}
	if sc.S3 != nil {
		set = append(set, "s3")
	}
	return []preflight.Result{{
		Kind: "storage", Name: name, Target: boot.StorageConfigPath(dataDir),
		Status: preflight.StatusOK,
		Detail: "已配置：" + strings.Join(set, " / ") + "（重启后生效；两源冲突会拒绝启动）",
	}}
}

// storageRow 造一行存储实现检查。
func storageRow(name, impl, hint, from string, mismatch bool, why string) preflight.Result {
	r := preflight.Result{
		Kind:   "storage",
		Name:   name,
		Target: hint,
		Status: preflight.StatusOK,
		Detail: impl + "（依据：" + from + "）",
	}
	if mismatch {
		r.Status = preflight.StatusError
		r.Detail = why
		r.Advice = "装配层的实现选择见 internal/boot/storage.go；" +
			"确认环境变量名与 6.9.9 的配置项总表一致"
	}
	return r
}

// fromOIDCConfig 检查 OIDC 外部身份配置。
//
// 三态与运维语义一一对应：未配置 → skip（本地账号登录，正常形态）；
// 配置非法 → error（**serve 态会直接拒起**，doctor 在维护态仍要能跑完，
// 这里把同一事实报出来）；配置就绪 → 探活 discovery / JWKS——「配了但
// IdP 探不活」必须在部署前置自检里看得见，而不是等第一枚 ID Token
// 换来 503。探活失败是 warning 而不是 error：IdP 可能就是暂时抖动，
// 拦住部署的应该是「配置写错」，不是「网络此刻不通」。
func fromOIDCConfig(ctx context.Context, dataDir string) []preflight.Result {
	path := boot.OIDCConfigPath(dataDir)
	name := "OIDC 外部身份（C26）"
	cfg, ok, err := boot.LoadOIDCConfig(dataDir)
	if err != nil {
		return []preflight.Result{{
			Kind:   "oidc",
			Name:   name,
			Target: path,
			Status: preflight.StatusError,
			Detail: err.Error(),
			Advice: "修好配置文件（issuer / client_id / subject_map）；" +
				"**配置写错时 `aei serve` 会直接启动失败**",
		}}
	}
	if !ok {
		return []preflight.Result{{
			Kind:   "oidc",
			Name:   name,
			Target: "(未配置)",
			Status: preflight.StatusSkip,
			Detail: "没有 oidc.json——本地账号登录，属正常情形",
		}}
	}
	ver, verr := boot.NewOIDCVerifier(cfg)
	if verr != nil {
		return []preflight.Result{{
			Kind: "oidc", Name: name, Target: path,
			Status: preflight.StatusError, Detail: verr.Error(),
		}}
	}
	keys, perr := ver.Probe(ctx)
	detail := fmt.Sprintf("issuer=%s client_id=%s 映射 %d 条，JWKS 可用密钥 %d 把",
		cfg.Issuer, cfg.ClientID, len(cfg.SubjectMap), keys)
	if perr != nil {
		return []preflight.Result{{
			Kind:   "oidc",
			Name:   name,
			Target: cfg.Issuer,
			Status: preflight.StatusWarn,
			Detail: "配置合法，但 IdP 探不活：" + perr.Error(),
			Advice: "确认 IdP 地址可达、discovery 开放；登录时拉不到 JWKS 会报 IAM-503-007",
		}}
	}
	return []preflight.Result{{
		Kind: "oidc", Name: name, Target: path,
		Status: preflight.StatusOK, Detail: detail,
	}}
}

// fromModelConfig 检查模型接入配置。
//
// 为什么 doctor 要单独判它：`doctor` 自己装配时处于维护态（跳过模型接入），
// 否则一份写错的 models.json 会让「用来排查问题的命令」先死在装配上。
// 跳过就必须在报告里**补回来**——配错了要看得见，而不是被静默跳过后
// 让人以为「配置没问题」。
func fromModelConfig(dataDir string) []preflight.Result {
	path := boot.ModelConfigPath(dataDir)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return []preflight.Result{{
				Kind:   "model",
				Name:   "模型接入（C01）",
				Target: "(未配置)",
				Status: preflight.StatusSkip,
				Detail: "没有 models.json——单机形态用内置 dev 回显替身，属正常情形",
			}}
		}
		return []preflight.Result{{
			Kind:   "model",
			Name:   "模型接入（C01）",
			Target: path,
			Status: preflight.StatusError,
			Detail: "读不到模型配置：" + err.Error(),
			Advice: "确认数据目录权限；配置文件应在 <data_dir>/config/models.json",
		}}
	}

	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return []preflight.Result{{
			Kind:   "model",
			Name:   "模型接入（C01）",
			Target: path,
			Status: preflight.StatusError,
			Detail: err.Error(),
			Advice: "改完用 `aei model check` 复查（只校验不写盘）；" +
				"**配置写错时 `aei serve` 会直接启动失败**",
		}}
	}
	return []preflight.Result{{
		Kind:   "model",
		Name:   "模型接入（C01）",
		Target: path,
		Status: preflight.StatusOK,
		Detail: fmt.Sprintf("%d 个厂商 / %d 个模型 / %d 条路由（重启后生效）",
			len(cfg.Providers), len(cfg.Models), len(cfg.Routes)),
	}}
}

// fromHealth 把 health 三态报告映射成 preflight 的结论，
// 使内部组件与外部服务共用同一套退出码判定（避免两套语义各算一次）。
func fromHealth(rep health.Report) []preflight.Result {
	out := make([]preflight.Result, 0, len(rep.Checks))
	for _, c := range rep.Checks {
		out = append(out, preflight.Result{
			Kind:   "component",
			Name:   c.Name,
			Status: mapHealthStatus(c.Status),
			Detail: c.Detail,
		})
	}
	// 按组件编号的**数值**排序（C02 < C10），而不是字典序——
	// 字典序会把 C10 排到 C02 前面，一屏看下来很难找到某个组件。
	sort.SliceStable(out, func(i, j int) bool {
		ni, oki := componentNo(out[i].Name)
		nj, okj := componentNo(out[j].Name)
		if oki && okj && ni != nj {
			return ni < nj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// componentNo 从 "旧C27" 这类名字里取出编号。
func componentNo(name string) (int, bool) {
	if len(name) < 2 || name[0] != 'C' {
		return 0, false
	}
	n := 0
	for i := 1; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return 0, false
		}
		n = n*10 + int(name[i]-'0')
	}
	return n, true
}

// mapHealthStatus 把 health 三态映射到 doctor 的四态。
//
// `degraded` 是"还能跑但已降级"——与 6.9.3 的 warning（可启动、须记录）语义一致；
// `down` 与 error（不得对外服务）一致。
func mapHealthStatus(s health.Status) preflight.Status {
	switch s {
	case health.Healthy:
		return preflight.StatusOK
	case health.Degraded:
		return preflight.StatusWarn
	case health.Down:
		return preflight.StatusError
	default:
		return preflight.StatusError // 未知状态按最坏处理
	}
}

// printReport 输出人可读的检查表。
func printReport(rep doctorReport) {
	fmt.Printf("AEI %s —— 部署前置自检（aei doctor）\n", rep.Version)
	fmt.Println()

	fmt.Println("内部组件（框架装配的 L0 + L1）")
	printTable(rep.Internal)

	fmt.Println()
	fmt.Println("运行时存储实现（装配期实际选中）")
	printTable(rep.Storage)

	fmt.Println()
	fmt.Println("模型接入")
	printTable(rep.Model)

	fmt.Println()
	fmt.Println("OIDC 外部身份（配了但 IdP 探不活，登录时才知道就太晚了）")
	printTable(rep.OIDC)

	fmt.Println()
	fmt.Println("模型执行形态（dev = 进程内替身，不是真实推理；http = 远端契约 v1）")
	printTable(rep.Runner)

	fmt.Println()
	fmt.Println("外部服务（Redis / PostgreSQL / 对象存储）")
	printTable(rep.External)

	fmt.Println()
	fmt.Printf("退出码：%d（%s）\n", rep.ExitCode, exitMeaning(rep.ExitCode))
}

// printTable 输出一张检查表。
//
// 列宽按**显示宽度**而不是字节数补齐：组件名与说明里有中文，
// 用 `%-32s` 会按 rune 数补空格，而中文在终端里占两列，表格必然歪掉。
func printTable(rows []preflight.Result) {
	fmt.Printf("%s %s %s %s\n", pad("检查项", 32), pad("结论", 9), pad("目标", 26), "说明")
	fmt.Println(strings.Repeat("-", 104))
	for _, r := range rows {
		fmt.Printf("%s %s %s %s\n", pad(r.Name, 32), pad(string(r.Status), 9), pad(r.Target, 26), r.Detail)
		if r.Advice != "" {
			fmt.Printf("%s %s %s %s\n", pad("", 32), pad("↳建议", 9), pad("", 26), r.Advice)
		}
	}
}

// displayWidth 计算字符串的终端显示宽度：CJK 与全角标点占 2 列。
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		if r > 0x2E7F { // CJK 统一表意文字及以后（含全角标点、日文假名等）
			w += 2
		} else {
			w++
		}
	}
	return w
}

// pad 按显示宽度右补空格到指定列宽。
func pad(s string, width int) string {
	if d := width - displayWidth(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

// exitMeaning 给出退出码的人读含义，避免运维去翻文档。
func exitMeaning(code int) string {
	switch code {
	case exitOK:
		return "全部通过，可正常启动 / 对外服务"
	case exitWarning:
		return "存在 WARNING，可启动但须记录并在下次维护窗口处理"
	case exitError:
		return "存在 ERROR，阻断启动 / 阻断对外服务，按上述建议处理"
	default:
		return "命令自身执行失败（不得视为检查通过）"
	}
}

// fromModelForms 把「模型 → 执行形态」投影成自检行。
//
// **不参与退出码**：单机形态满屏 `dev` 是设计，不是降级。让它参与退出码，
// 每一台单机部署的 doctor 都会返回 1，那条信号很快就没人看了——「到处都是警告」
// 与「没有警告」在效果上是一样的。
func fromModelForms(ctx context.Context, sys *boot.System) []preflight.Result {
	forms, err := sys.ModelForms(ctx)
	if err != nil {
		return []preflight.Result{{
			Kind: "runner", Name: "模型清单", Status: preflight.StatusWarn,
			Detail: "读取模型配置失败：" + err.Error(),
			Advice: "先修好注册中心或存储，再看这张表——这张表缺内容不等于没有模型在跑",
		}}
	}
	if len(forms) == 0 {
		return []preflight.Result{{
			Kind: "runner", Name: "（无可路由模型）", Status: preflight.StatusOK,
			Detail: "当前没有在用的模型",
		}}
	}
	out := make([]preflight.Result, 0, len(forms))
	for _, f := range forms {
		detail := f.Endpoint
		if f.Runner == "dev" {
			detail += "（进程内替身，不是真实推理）"
		}
		out = append(out, preflight.Result{
			Kind: "runner", Name: f.ModelID, Target: f.Runner,
			Status: preflight.StatusOK, Detail: detail,
		})
	}
	return out
}
