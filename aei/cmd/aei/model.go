package main

// `aei model`——模型接入的**外部配置入口**。
//
// 缺口原文：「登记模型、登记路由、存凭据三个动作**都只有 Go API**」，
// 而 3.2 / 4.6 / 6.5.2 承诺过模型接入入口。这一组子命令就是那个入口：
// 它写的是 `<data_dir>/config/models.json`，装配期由 `boot` 一次性完成
// C20 存凭据 → C01 建适配器 → 旧C7 登记 → 旧C8 建路由。
//
// **为什么是「写配置 + 重启生效」而不是热插**：
// 模型接入是部署事实（端点、密钥、能力），与「加一台数据库」同类。
// 运行期换模型属于旧C37 配置发布的范畴，那一层有自己的审批与回滚；
// 在这里再开一个热插口，等于让「现在到底在用哪个模型」有两个真值来源。
//
// 退出码沿用 6.9.3：0 通过 / 2 阻断（配置本身不合法）/ 3 命令没跑完（用法错）。

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/aei/aei/internal/boot"
)

func modelCmd(args []string) (int, error) {
	if len(args) == 0 {
		return exitCmdFailed, errors.New(modelUsage)
	}
	switch args[0] {
	case "list":
		return modelList(args[1:])
	case "check":
		return modelCheck(args[1:])
	case "add":
		return modelAdd(args[1:])
	case "rm":
		return modelRemove(args[1:])
	case "provider":
		return modelProvider(args[1:])
	case "route":
		return modelRoute(args[1:])
	default:
		return exitCmdFailed, errors.New("未知子命令：" + args[0] + "\n" + modelUsage)
	}
}

const modelUsage = `用法：
  aei model list                           列出当前配置（厂商 / 模型 / 路由）
  aei model check                          只校验配置文件，不写盘
  aei model add --id M --kind K --provider P [--native-id N] [--version V]
                [--context N] [--function-call] [--vision]
                [--io-schema FILE]
                [--provider-endpoint URL] [--provider-kind openai|anthropic|gemini]
                [--api-key-env ENV | --api-key KEY]
  aei model rm --id M                      删模型（连带清掉指向它的路由）
  aei model provider rm --id P             删厂商（仍有模型引用时拒绝）
  aei model route set --task T --model M [--version V] [--priority N] [--timeout S]
  aei model route rm --task T              删掉该任务类型的全部路由（回到示范表）
公共参数：-data-dir <目录>（默认 var/lib/aei）`

// modelFS 造一个带公共参数的命令行集合。
func modelFS(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("model "+name, flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	return fs, dir
}

// resolveDataDir 把空值换成默认数据目录（与 boot / 安装器同一口径）。
func resolveDataDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return defaultDataDir
	}
	return dir
}

// modelList 打印现状。
func modelList(args []string) (int, error) {
	fs, dir := modelFS("list")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir := resolveDataDir(*dir)
	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return exitError, err
	}
	fmt.Println("配置文件：" + boot.ModelConfigPath(dataDir))
	if len(cfg.Providers) == 0 && len(cfg.Models) == 0 && len(cfg.Routes) == 0 {
		fmt.Println("（空——未配置外部模型，C01 只有内置 dev 模型）")
		return exitOK, nil
	}

	if len(cfg.Providers) > 0 {
		fmt.Println("\n厂商：")
		for _, p := range cfg.Providers {
			cred := "无"
			switch {
			case p.APIKeyEnv != "":
				cred = "环境变量 " + p.APIKeyEnv
			case p.APIKey != "":
				cred = "明文（0600 文件内）"
			}
			fmt.Printf("  %-12s %-40s 凭据：%s\n", p.ID, p.Endpoint, cred)
		}
	}
	if len(cfg.Models) > 0 {
		fmt.Println("\n模型：")
		for _, m := range cfg.Models {
			extra := ""
			if m.NativeID != "" {
				extra = "  原生名：" + m.NativeID
			}
			if m.IOSchema != nil {
				if t, ok := m.IOSchema.Output["type"].(string); ok {
					extra += "  io_schema：已覆盖（产出 " + t + "）"
				} else {
					extra += "  io_schema：已覆盖"
				}
			}
			fmt.Printf("  %-16s %-10s %-12s%s\n", m.ID, m.Kind, m.Provider, extra)
		}
	}
	if len(cfg.Routes) > 0 {
		fmt.Println("\n路由（按任务类型覆盖示范表）：")
		for _, r := range cfg.Routes {
			fmt.Printf("  %-20s → %-16s priority=%d timeout=%ds\n",
				r.Task, r.Model, r.Priority, r.TimeoutSeconds)
		}
	}
	fmt.Println("\n改动在服务重启后生效。")
	return exitOK, nil
}

// modelCheck 只校验，不写盘。部署工程师在重启前跑它最省事。
func modelCheck(args []string) (int, error) {
	fs, dir := modelFS("check")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir := resolveDataDir(*dir)
	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return exitError, err
	}
	// `LoadModelConfig` 内部已经跑过与装配期同一份 `validate`：
	// 跨引用（模型→厂商、路由→模型）、专用模型的 http 端点、版本格式都在那里判。
	// 这里不再重复一遍——**判据只有一份**，重复的判据迟早会分叉。
	fmt.Printf("配置可用：%d 个厂商 / %d 个模型 / %d 条路由\n",
		len(cfg.Providers), len(cfg.Models), len(cfg.Routes))
	if len(cfg.Models) == 0 {
		fmt.Println("提示：没有外部模型，只有内置 dev 模型（单机形态的正常状态）。")
	}
	return exitOK, nil
}

// modelAdd 加一个模型；`--provider-endpoint` 给定时顺带建厂商。
func modelAdd(args []string) (int, error) {
	fs, dir := modelFS("add")
	id := fs.String("id", "", "模型标识（模型标识）")
	kind := fs.String("kind", boot.ModelKindChat, strings.Join(boot.ModelKinds(), " / "))
	provider := fs.String("provider", "", "厂商标识")
	native := fs.String("native-id", "", "发给厂商的原生模型名（默认同 id）")
	version := fs.String("version", "", "版本（默认 1.0，须为点分数字）")
	contextLen := fs.Int("context", 0, "上下文长度（缺省 chat=32768、embedding=1024）")
	functionCall := fs.Bool("function-call", false, "是否支持工具调用")
	vision := fs.Bool("vision", false, "chat 模型是否接受视觉输入（仅对 chat 有意义）")
	ioSchemaPath := fs.String("io-schema", "", "形状契约覆盖文件（JSON：{\"input\":{...},\"output\":{...}}；不给则用该 kind 的默认契约，重新 add 不带此参数即清除覆盖）")
	pEndpoint := fs.String("provider-endpoint", "", "顺带建/改这个厂商的端点")
	pKind := fs.String("provider-kind", "", "厂商协议：openai / anthropic / gemini（新建缺省 openai；厂商已存在且不给则保持原值）")
	keyEnv := fs.String("api-key-env", "", "密钥所在的环境变量名（推荐）")
	key := fs.String("api-key", "", "密钥明文（兜底，文件 0600）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	if *id == "" || *provider == "" {
		return exitCmdFailed, errors.New("--id 与 --provider 必填\n" + modelUsage)
	}

	dataDir := resolveDataDir(*dir)
	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return exitError, err
	}
	// io_schema 覆盖从文件读：命令行塞整份 JSON
	// 在 shell 里引号转义必错，文件才是运维写得对、diff 看得清的形态。
	var ioSchema *boot.ModelIOSchema
	if *ioSchemaPath != "" {
		ioSchema, err = loadIOSchemaFile(*ioSchemaPath)
		if err != nil {
			return exitError, err
		}
	}
	if *pEndpoint != "" {
		pk := strings.TrimSpace(*pKind)
		if pk != "" && !boot.IsProviderKind(pk) {
			return exitCmdFailed, errors.New("--provider-kind 不支持：" + pk + "（可选：openai / anthropic / gemini）")
		}
		if pk == "" {
			// 空 = 不改：已存在的厂商保持原协议，新建才取缺省。
			if old, ok := cfg.ProviderKindOf(*provider); ok {
				pk = old
			} else {
				pk = "openai"
			}
		}
		cfg.UpsertProvider(boot.ModelProvider{
			ID: *provider, Kind: pk, Endpoint: *pEndpoint,
			APIKeyEnv: *keyEnv, APIKey: *key,
		})
	}
	cfg.UpsertModel(boot.ModelEndpoint{
		ID: *id, Kind: *kind, Provider: *provider, NativeID: *native,
		Version:       *version,
		ContextLength: *contextLen, FunctionCall: *functionCall,
		Vision: *vision, IOSchema: ioSchema,
	})
	if err := cfg.Save(dataDir); err != nil {
		return exitError, err
	}
	fmt.Printf("已写入 %s：模型 %s（%s）\n", boot.ModelConfigPath(dataDir), *id, *kind)
	if ioSchema != nil {
		fmt.Println("io_schema：已按覆盖文件登记（重启后装配校验按此契约）")
	}
	fmt.Println("重启服务后生效；重启前可先跑 `aei model check` 校验。")
	return exitOK, nil
}

// loadIOSchemaFile 读形状契约覆盖文件。
//
// 顶层键只认小写 `input` / `output`：Go 的 JSON 解析对字段名大小写不敏感，
// `{"Input":…}` 会被静默当成配上了——那份「看起来写了」的覆盖比没写更坏，
// 所以先按裸 map 收一遍、逐键点名，再进结构体。
func loadIOSchemaFile(path string) (*boot.ModelIOSchema, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 io_schema 文件失败（%s）：%w", path, err)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("io_schema 文件不是合法 JSON（%s）：%w", path, err)
	}
	for k := range probe {
		if k != "input" && k != "output" {
			return nil, fmt.Errorf("io_schema 文件含未知键 %q（%s，只认 input / output，且须小写）", k, path)
		}
	}
	var s boot.ModelIOSchema
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("io_schema 文件不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	return &s, nil
}

// modelRemove 删模型。
func modelRemove(args []string) (int, error) {
	fs, dir := modelFS("rm")
	id := fs.String("id", "", "要删的模型标识")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	if *id == "" {
		return exitCmdFailed, errors.New("--id 必填")
	}
	dataDir := resolveDataDir(*dir)
	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return exitError, err
	}
	if !cfg.RemoveModel(*id) {
		return exitError, errors.New("没有这个模型：" + *id)
	}
	if err := cfg.Save(dataDir); err != nil {
		return exitError, err
	}
	fmt.Println("已删除模型 " + *id + "（指向它的路由一并清掉）")
	return exitOK, nil
}

// modelProvider 管厂商连接。
func modelProvider(args []string) (int, error) {
	if len(args) == 0 || args[0] != "rm" {
		return exitCmdFailed, errors.New("用法：aei model provider rm --id P\n" + modelUsage)
	}
	fs, dir := modelFS("provider rm")
	id := fs.String("id", "", "要删的厂商标识")
	if err := fs.Parse(args[1:]); err != nil {
		return exitCmdFailed, err
	}
	if *id == "" {
		return exitCmdFailed, errors.New("--id 必填")
	}
	dataDir := resolveDataDir(*dir)
	cfg, err := boot.LoadModelConfig(dataDir)
	if err != nil {
		return exitError, err
	}
	// 引用护栏与查无此物的判定在 `RemoveProvider` 里——与 C32 管理控制台
	// 走同一条写路径，判据不可能分叉。
	if err := cfg.RemoveProvider(*id); err != nil {
		return exitError, err
	}
	if err := cfg.Save(dataDir); err != nil {
		return exitError, err
	}
	fmt.Println("已删除厂商 " + *id)
	return exitOK, nil
}

// modelRoute 管任务路由。
func modelRoute(args []string) (int, error) {
	if len(args) == 0 {
		return exitCmdFailed, errors.New("用法：aei model route set|rm\n" + modelUsage)
	}
	switch args[0] {
	case "set":
		fs, dir := modelFS("route set")
		task := fs.String("task", "", "任务类型（如 experience_asr）")
		model := fs.String("model", "", "目标模型标识")
		version := fs.String("version", "", "钉住版本（默认跟随生效版本）")
		priority := fs.Int("priority", 0, "优先级，越小越优先")
		timeout := fs.Int("timeout", 0, "单路超时（秒）")
		if err := fs.Parse(args[1:]); err != nil {
			return exitCmdFailed, err
		}
		if *task == "" || *model == "" {
			return exitCmdFailed, errors.New("--task 与 --model 必填")
		}
		dataDir := resolveDataDir(*dir)
		cfg, err := boot.LoadModelConfig(dataDir)
		if err != nil {
			return exitError, err
		}
		cfg.UpsertRoute(boot.ModelRoute{
			Task: *task, Model: *model, Version: *version,
			Priority: *priority, TimeoutSeconds: *timeout,
		})
		if err := cfg.Save(dataDir); err != nil {
			return exitError, err
		}
		fmt.Printf("已设置路由：%s → %s\n", *task, *model)
		fmt.Println("重启服务后生效。")
		return exitOK, nil
	case "rm":
		fs, dir := modelFS("route rm")
		task := fs.String("task", "", "要恢复示范表的任务类型")
		if err := fs.Parse(args[1:]); err != nil {
			return exitCmdFailed, err
		}
		if *task == "" {
			return exitCmdFailed, errors.New("--task 必填")
		}
		dataDir := resolveDataDir(*dir)
		cfg, err := boot.LoadModelConfig(dataDir)
		if err != nil {
			return exitError, err
		}
		if n := cfg.RemoveRoute(*task); n == 0 {
			return exitError, errors.New("这个任务类型没有配置路由：" + *task)
		}
		if err := cfg.Save(dataDir); err != nil {
			return exitError, err
		}
		fmt.Println("已删除 " + *task + " 的配置路由，该任务回到示范表")
		return exitOK, nil
	default:
		return exitCmdFailed, errors.New("未知子命令：" + args[0])
	}
}
