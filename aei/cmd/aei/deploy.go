package main

// 部署与运维入口（6.9）：`aei init` / `aei up` / `aei upgrade` / `aei rollback`。
//
// 这一层之前是四个**占位**：打印一句「该子命令在 L2 及以上组件实现后落地」
// 然后 `return exitOK`。那句话本身就是缺陷的完好样本——命令没做任何事，
// 退出码却是 0，于是任何包装脚本、任何安装向导都会把它当成「装好了」。
// 一键安装程序正是在这上面转了一圈空转：bundle 的 INSTALL.md 让人跑 `aei init`，
// 而 `aei init` 打印「未实现」并返回 0。
//
// 现在这四个入口直接调 **C30 的真实现**（`sys.Installer.Service`）：
// 预检 → 建目录 → 迁移 → 首个管理员 → 凭据 → 服务定义 → 首次自检 → 台账，
// 每一步都是 C30 里带测试的那一套，这里只负责把参数、输出与退出码接对。
//
// 退出码沿用 6.9.3 的固定语义（只判退出码，不要解析文本）：
//   - 0 通过
//   - 1 存在 warning（装上了，但有降级项）
//   - 2 阻断（预检 block 或安装失败——这是「这事不做」）
//   - 3 命令自己没跑完（参数/装配问题，不得视为「检查通过」）

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aei/aei/internal/boot"
	insp "github.com/aei/aei/internal/delivery/installer/contract"
	perr "github.com/aei/aei/internal/platform/errors"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
)

// defaultDataDir 是未指定数据目录时的落点（与 boot 的默认值同一口径）。
const defaultDataDir = "var/lib/aei"

// deployConfig 是 `aei.yaml` 的读侧视图。
//
// 写侧是 C30（`installer/impl/installer/install.go` 的 stepInitCredentials），
// 它写的是五行扁平的 `key: value`。这里**只读不写**——两边各写一份配置，
// 迟早会出现「装的时候写 A、起的时候读 B」这种只有运行到那一步才显形的错位。
type deployConfig struct {
	Profile        string
	DataDir        string
	Port           int
	Locale         string
	SessionSigning string
}

// configPath 是主配置文件的路径。
func configPath(dataDir string) string { return filepath.Join(dataDir, "config", "aei.yaml") }

// readDeployConfig 读 `aei.yaml`，返回「是否已安装」。
//
// 三种情形必须分开——把第三种并进第一种，就是「装好了却按没装跑」：
//   - 文件不存在 → 未安装（installed=false，err=nil）
//   - 文件在、data_dir 与 port 都读得出 → 已安装
//   - 文件在、却读不出来 → **返回错误**。这份文件是安装器写的；读不出来说明
//     它被写坏了（例如写侧用中文分号拼成了一行），此时退回「未安装」会让
//     `aei serve` 落回内存库与 8080——服务看起来正常，重启后数据全没了，
//     而日志里只有一句「演练模式」
//
// 为什么不用 yaml 库：这五行是**扁平标量**，而且写侧是 C30 而非任意 YAML 文档。
// 为五个字段引入一个解析器，等于让「配置长什么样」多一个可以自由发挥的地方。
func readDeployConfig(dataDir string) (deployConfig, bool, error) {
	b, err := os.ReadFile(configPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return deployConfig{}, false, nil
		}
		return deployConfig{}, false, fmt.Errorf("读不了 %s：%w", configPath(dataDir), err)
	}
	var c deployConfig
	for _, ln := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "profile":
			c.Profile = v
		case "data_dir":
			c.DataDir = v
		case "port":
			c.Port, _ = strconv.Atoi(v)
		case "locale":
			c.Locale = v
		case "session_signing":
			c.SessionSigning = v
		}
	}
	if c.DataDir == "" || c.Port <= 0 || c.Port > 65535 {
		// 点名文件与原因：这句话会出现在用户面前，而「未安装」会把排查方向
		// 指向错误的一侧（用户会说"我刚装过"）
		return deployConfig{}, false, fmt.Errorf(
			"%s 存在但读不出有效的 data_dir / port（它应由安装器写出，每行一个 `键: 值`）；"+
				"请重新执行 aei init，或删掉该文件后重装", configPath(dataDir))
	}
	return c, true, nil
}

// sqlitePath 是安装实例的库文件位置。
//
// **不写进 `aei.yaml`**：它由数据目录唯一决定（`<data_dir>/data/aei.db`），
// 两个入口各算一次比「写进去再读出来」少一类不一致。`:memory:` 只属于
// 没有安装现场的演练模式——装完还落内存库，重启即失忆，那不叫部署。
func sqlitePath(dataDir string) string { return filepath.Join(dataDir, "data", "aei.db") }

// resolveSQLitePath 解析 seed 等维护命令的库文件缺省：
// `--sqlite` 显式给出即用之；否则已安装实例（`config/aei.yaml` 在）
// 用安装现场库文件 `<data_dir>/data/aei.db`——与 `aei serve` 同一落点；
// 未安装目录才退内存库（演练态，唯一合法的「不落盘」场景）。
//
// 为什么必须跟随安装现场：缺省 `:memory:` 时，sqlite 形态装机（默认形态）
// 照手册跑 `aei seed --data-dir <目录>`，规则集与工具条目进的是内存库，
// serve 读不到——「投放跨进程留存」在默认形态下不成立。
func resolveSQLitePath(dataDir, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if dir, err := absDataDir(dataDir); err == nil {
		if _, installed, cfgErr := readDeployConfig(dir); cfgErr == nil && installed {
			return sqlitePath(dir)
		}
	}
	return ":memory:"
}

// masterKeyHex 取主密钥（C20）：环境变量优先，其次数据目录里的 key 文件。
//
// 为什么要落一个文件：`boot.New` 在 MasterKeyHex 为空时**每次随机生成**，
// 那是开发用的。装完重启换一把密钥，之前用旧密钥封存的东西就再也解不开——
// 这种故障要等到「某个功能突然读不到自己的凭据」才显形，而且看起来像数据损坏。
//
// 落地权限 0600（仅属主可读）。**它不是口令**，是单机形态的密钥材料；
// 标准/规模化形态应改由 KMS 或 OpenBao 提供，通过 `AEI_MASTER_KEY` 注入，
// 那时这个文件根本不会被创建。
func masterKeyHex(dataDir string) (string, error) {
	if env := strings.TrimSpace(os.Getenv("AEI_MASTER_KEY")); env != "" {
		return env, nil
	}
	p := filepath.Join(dataDir, "config", "master.key")
	if b, err := os.ReadFile(p); err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	k := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(k+"\n"), 0o600); err != nil {
		return "", err
	}
	return k, nil
}

// newSystem 按安装现场装配整机（数据目录、库文件、主密钥三处口径在这一处对齐）。
//
// 这里的调用方都是**维护类命令**（`init` / `upgrade` / `uninstall`），因此关掉
// 外部模型接入这一步：模型配置写错或密钥变量没设时，卸载与升级仍然要能做
func newSystem(dataDir string) (*boot.System, error) {
	key, err := masterKeyHex(dataDir)
	if err != nil {
		return nil, err
	}
	return boot.New(boot.Config{
		DataDir:      dataDir,
		SQLitePath:   sqlitePath(dataDir),
		MasterKeyHex: key,
		Maintenance:  true,
	})
}

// absDataDir 把数据目录规范成绝对路径（C30 要求绝对路径且可写）。
//
// 相对路径在安装器里是危险的：`--data-dir data` 装到的是「当前目录下的 data」，
// 而服务以另一个工作目录启动时会指向别处——装完能在，重启就找不到自己的数据。
func absDataDir(s string) (string, error) {
	if strings.TrimSpace(s) == "" {
		s = defaultDataDir
	}
	return filepath.Abs(s)
}

// initCmd 执行一次安装（`aei init`，`aei install` 同义）。
func initCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	mode := fs.String("mode", "single", "部署形态：single / standard / scale")
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	port := fs.Int("port", 0, "对外端口（默认 8080）")
	locale := fs.String("locale", "zh-Hans", "安装向导语言")
	offline := fs.Bool("offline", false, "离线安装：要求安装期一次出站都没有")
	noninteractive := fs.Bool("noninteractive", false, "无交互（供安装脚本调用）")
	jsonOut := fs.Bool("json", false, "以 JSON 输出安装报告")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	_ = noninteractive // 当前没有交互提问，保留该位是为了让脚本写法固定

	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	if _, ok, cerr := readDeployConfig(dataDir); cerr != nil {
		return exitCmdFailed, cerr
	} else if ok {
		// 已装过：这是 409 语义，不是「又装了一次」。C30 自己也会判，
		// 这里提前拦住是为了给出一句人话 + 一个下一步（aei up），而不是一串步骤表。
		fmt.Fprintf(os.Stderr, "aei init：%s 已存在安装实例（%s）\n", dataDir, configPath(dataDir))
		fmt.Fprintln(os.Stderr, "  要继续使用请执行：aei up；要升级请执行：aei upgrade；要重装请先 aei uninstall")
		return exitError, nil
	}

	sys, err := newSystem(dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	defer sys.Close()

	p := insp.Profile{
		Mode:    insp.Mode(*mode),
		DataDir: dataDir,
		Port:    *port,
		Locale:  *locale,
		Offline: *offline,
	}
	p = p.Normalize()

	// 预检单独跑一遍只为**把结论给人看**：C30 在 Install 里无论如何都会再跑一次
	// （契约明说「以后跑的这一份为准」），这里多跑一次不是判据，是输出。
	rep, perr := sys.Installer.Service.Precheck(context.Background(),
		insp.PrecheckRequest{Mode: p.Mode, DataDir: p.DataDir, Port: p.Port})
	if perr != nil {
		fmt.Fprintf(os.Stderr, "aei init：预检自身没跑完：%v\n", perr)
		return exitCmdFailed, nil
	}
	printPrecheck(rep)

	res, ierr := sys.Installer.Service.Install(context.Background(), insp.InstallRequest{Profile: p})
	if *jsonOut {
		printInstallJSON(res, ierr)
	} else {
		printInstallReport(res, dataDir, ierr)
	}
	if ierr != nil {
		if errors.Is(ierr, insp.ErrPrecheckBlocked) {
			return exitError, nil // 2：阻断，「这事不做」
		}
		return exitWarning, nil // 1：装失败（可能是回滚后的可重试状态）
	}

	if res.AdminSecret != "" {
		fmt.Println()
		fmt.Println("首个管理员（口令只显示这一次，不会落盘）")
		fmt.Printf("  账号：%s\n", adminSubject(res))
		fmt.Printf("  口令：%s\n", res.AdminSecret)
		fmt.Println("  登录后请立刻修改，并妥善保管——重新安装不会重置它")
	}
	if res.RollbackRef != "" {
		fmt.Printf("  清除数据的确认令牌：%s\n", insp.PurgeToken(filepath.Base(res.RollbackRef), p.DataDir))
		fmt.Println("  （aei uninstall --purge-data --confirm <令牌> 才会连数据一起删；默认卸载保留数据）")
	}
	fmt.Println()
	fmt.Printf("下一步：aei up --data-dir %s\n", p.DataDir)
	return exitOK, nil
}

// upCmd 起服务（未安装则先安装）——「一键」的那个入口。
func upCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	mode := fs.String("mode", "single", "部署形态（仅首次安装时使用）")
	port := fs.Int("port", 0, "对外端口（仅首次安装时使用）")
	locale := fs.String("locale", "zh-Hans", "安装向导语言（仅首次安装时使用）")
	offline := fs.Bool("offline", false, "离线安装（仅首次安装时使用）")
	addr := fs.String("addr", "", "监听地址（默认 127.0.0.1:<port>）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}

	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	if _, ok, cerr := readDeployConfig(dataDir); cerr != nil {
		return exitCmdFailed, cerr
	} else if !ok {
		fmt.Printf("aei up：%s 尚未安装，先执行一次安装\n", dataDir)
		code, err := initCmd([]string{
			"--data-dir", dataDir, "--mode", *mode,
			"--port", strconv.Itoa(*port), "--locale", *locale,
			"--offline", strconv.FormatBool(*offline), "--noninteractive",
		})
		if err != nil || code != exitOK {
			return code, err
		}
		fmt.Println()
	} else {
		fmt.Printf("aei up：复用已安装实例 %s\n", dataDir)
	}

	serveArgs := []string{"--data-dir", dataDir}
	if *addr != "" {
		serveArgs = append(serveArgs, "--addr", *addr)
	}
	if err := serve(serveArgs); err != nil {
		return exitCmdFailed, err
	}
	return exitOK, nil
}

// upgradeCmd 执行升级（C30 的真入口：先备份 → 迁移 → 换进程 → 自检）。
//
// 定位方面与 `init` 一致：数据目录决定「升哪一份」，不接受靠进程当前目录去猜。
func upgradeCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	target := fs.String("to", Version, "目标版本（默认当前二进制版本）")
	noBackup := fs.Bool("no-backup", false, "升级前不备份（危险：显式指定才生效）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	if _, ok, cerr := readDeployConfig(dataDir); cerr != nil {
		return exitCmdFailed, cerr
	} else if !ok {
		fmt.Fprintf(os.Stderr, "aei upgrade：%s 没有安装实例，先执行 aei init\n", dataDir)
		return exitCmdFailed, nil
	}
	sys, err := newSystem(dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	defer sys.Close()

	req := insp.UpgradeRequest{TargetVersion: *target, DataDir: dataDir}
	if *noBackup {
		f := false
		req.Backup = &f
	}
	res, uerr := sys.Installer.Service.Upgrade(context.Background(), req)
	printInstallReport(res, dataDir, uerr)
	if uerr != nil {
		code := upgradeExitCode(uerr)
		if code == exitError {
			fmt.Fprintln(os.Stderr, "  aei upgrade：2.28 及更早实例不能原地升级（跨代数据形态不连续）。")
			fmt.Fprintln(os.Stderr, "    处置：先导出数据（BundleExport），再用新安装包 aei init 重装后导入。")
		}
		return code, nil
	}
	return exitOK, nil
}

// upgradeExitCode 把升级失败分档。
//
// 跨代拒绝是「明确不可做」而不是 warning：返回 1 会让包装脚本以为
// 「装上了、只是有点降级」，进而继续往下走。抽成纯函数是为了让这档
// 映射能被单测钉住，而不是藏在命令体里靠人肉复核。
func upgradeExitCode(err error) int {
	if err == nil {
		return exitOK
	}
	if e, ok := perr.As(err); ok && string(e.Code) == "INS-422-014" {
		return exitError
	}
	return exitWarning
}

// rollbackCmd 如实报「没有这个入口」，而不是假装回滚成功。
//
// 为什么不给一个「看起来能用」的实现：C30 目前只有**安装失败时的自动回滚**
// `rollbackInstall`（按 `rollback_ref` 删本次创建的目录），没有独立的
// `Rollback` 契约入口，也没有版本快照。把 `rollbackInstall` 挂到命令上会得到
// 一个语义错误的东西——它删的是「本次安装建的目录」，不是「回到上一个版本」。
//
// 退出码取 1（失败）而不是 0：这条命令没有完成用户要求的事，
// 报 0 会让人以为已经回到上一个版本了。
func rollbackCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	fmt.Fprintln(os.Stderr, "aei rollback：回滚入口尚未实现")
	fmt.Fprintln(os.Stderr, "  现状：C30 只有「安装失败时自动回滚」（按 rollback_ref 删除本次创建的目录），")
	fmt.Fprintln(os.Stderr, "        没有独立的版本回滚入口，也没有版本与配置快照。")
	fmt.Fprintln(os.Stderr, "  可用：aei uninstall 卸载；aei upgrade --to <版本> 升到指定版本。")
	return exitWarning, nil
}

// adminSubject 从安装结果里取首个管理员的账号名。
func adminSubject(res insp.Result) string {
	for _, st := range res.Steps {
		if st.Name != insp.StepInitAdmin {
			continue
		}
		if u := between(st.Detail, "账号 ", "（"); u != "" {
			return u
		}
		if u := between(st.Detail, "账号 ", " "); u != "" {
			return u
		}
	}
	return "admin"
}

// between 取 s 中 a 与 b 之间的片段（找不到返回空串）。
func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	rest := s[i+len(a):]
	if j := strings.Index(rest, b); j >= 0 {
		return rest[:j]
	}
	return ""
}

// printPrecheck 打印预检表（阻断项点名，警告项也点名）。
func printPrecheck(rep insp.Report) {
	fmt.Printf("预检：%s（%s）\n", verdictText(rep.Verdict), rep.Mode)
	for _, c := range rep.Checks {
		mark := "ok  "
		switch c.Level {
		case insp.LevelWarn:
			mark = "warn"
		case insp.LevelBlock:
			mark = "BLOCK"
		case insp.LevelSkip:
			mark = "skip"
		}
		fmt.Printf("  [%-5s] %-18s %s\n", mark, c.Name, c.Detail)
	}
}

// verdictText 把预检结论翻成人话（三值，别混成一个「通过」）。
func verdictText(v insp.Verdict) string {
	switch v {
	case insp.VerdictOK:
		return "通过"
	case insp.VerdictWarn:
		return "有警告，可安装"
	case insp.VerdictBlock:
		return "阻断，不能安装"
	default:
		return string(v)
	}
}

// printInstallReport 打印安装步骤表。
//
// **失败时也打印**：已经做过的步骤、哪一步失败、回滚结果，是运维唯一的现场。
func printInstallReport(res insp.Result, dataDir string, opErr error) {
	fmt.Printf("\n安装结果：ok=%v 形态=%s 版本=%s\n", res.OK, res.Mode, res.Version)
	if res.RollbackRef != "" {
		fmt.Printf("  rollback_ref：%s\n", res.RollbackRef)
	}
	fmt.Println("  步骤：")
	for _, st := range res.Steps {
		mark := string(st.Status)
		switch st.Status {
		case insp.StepSucceeded:
			mark = "ok"
		case insp.StepFailed:
			mark = "FAIL"
		case insp.StepSkipped:
			mark = "skip"
		}
		fmt.Printf("    [%-4s] %-16s %s\n", mark, st.Name, st.Detail)
		if st.Err != "" {
			fmt.Printf("           └─ %s\n", st.Err)
		}
	}
	// 没有失败步骤却带着错误返回：错误是在**步骤开始之前**产生的
	// （例如台账里查不到实例、画像校验不过）。这时步骤表是空的，
	// 不把错误打出来，用户看到的就是「ok=false」加一屏空白——
	// 而这条错误恰恰是唯一有用的信息。
	if opErr != nil {
		failed := false
		for _, st := range res.Steps {
			if st.Status == insp.StepFailed {
				failed = true
				break
			}
		}
		if !failed {
			printOpError(opErr)
		}
	}
	// 服务定义写好了，但装载要提权——这句提示由 C30 落在
	// `<data_dir>/config/SERVICE-HINT.txt`。以前它只被写、没人读，
	// 于是「装完了下一步干什么」只能靠人去翻目录。
	if hint := readHint(res, dataDir); hint != "" {
		fmt.Printf("\n下一步（提权装载服务）：%s\n", hint)
	}
}

// printOpError 打印失败原因，**带上错误细节**。
//
// 只打「码 + 类目」是不够的：确认令牌给错时报的是
// `INS-400-001: 目标路径非法或不可写`——用户会去查路径权限，
// 而真正的原因是 `field=confirm_token`。细节才是那句话里有用的部分。
func printOpError(err error) {
	var ae *perr.Error
	if errors.As(err, &ae) {
		r := ae.Response()
		fmt.Printf("  失败原因：%s %s", r.Code, r.Message)
		if len(r.Details) > 0 {
			keys := make([]string, 0, len(r.Details))
			for k := range r.Details {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%v", k, r.Details[k]))
			}
			fmt.Printf("（%s）", strings.Join(parts, " "))
		}
		fmt.Println()
		return
	}
	fmt.Printf("  失败原因：%v\n", err)
}

// readHint 读安装器落下的服务装载提示。
//
// 落点是 `<data_dir>/config/SERVICE-HINT.txt`（见 C30 的本地注册器）。
// 读不到就返回空串——**不编一条「大概是这样」的命令**：装载服务的命令
// 一旦抄错，现象是「注册成功、服务起不来」。
func readHint(res insp.Result, dataDir string) string {
	if !res.OK || dataDir == "" {
		return ""
	}
	registered := false
	for _, st := range res.Steps {
		if st.Name == insp.StepRegisterService && st.Status == insp.StepSucceeded {
			registered = true
		}
	}
	if !registered {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "config", "SERVICE-HINT.txt"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// printInstallJSON 输出机器可读报告（安装脚本与 CI 用；人看的走 printInstallReport）。
func printInstallJSON(res insp.Result, err error) {
	type stepJSON struct {
		Name   string `json:"name"`
		Status string `json:"status"`
		Detail string `json:"detail,omitempty"`
		Err    string `json:"error,omitempty"`
	}
	out := struct {
		OK          bool       `json:"ok"`
		Mode        string     `json:"mode"`
		Version     string     `json:"version"`
		DataDir     string     `json:"data_dir,omitempty"`
		RollbackRef string     `json:"rollback_ref,omitempty"`
		Steps       []stepJSON `json:"steps"`
		Error       string     `json:"error,omitempty"`
	}{OK: res.OK, Mode: string(res.Mode), Version: res.Version, RollbackRef: res.RollbackRef}
	for _, st := range res.Steps {
		out.Steps = append(out.Steps, stepJSON{Name: string(st.Name), Status: string(st.Status), Detail: st.Detail, Err: st.Err})
	}
	if err != nil {
		out.Error = err.Error()
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
}

// uninstallCmd 卸载（C30 入口四）。
//
// 默认**保留数据**；清除数据要求 `--purge-data` 且带确认令牌。
// 令牌不是"我确定"的勾选框，而是「我知道我在删哪一份数据」的证据——
// 它由实例标识与数据目录共同派生，所以对不上就说明要删的不是你以为的那一份。
func uninstallCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	purge := fs.Bool("purge-data", false, "连同数据一起清除（须配合 --confirm）")
	confirm := fs.String("confirm", "", "清除数据的确认令牌（aei init 输出里给过）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	if _, ok, cerr := readDeployConfig(dataDir); cerr != nil {
		return exitCmdFailed, cerr
	} else if !ok {
		fmt.Fprintf(os.Stderr, "aei uninstall：%s 没有安装实例\n", dataDir)
		return exitCmdFailed, nil
	}
	if *purge && strings.TrimSpace(*confirm) == "" {
		fmt.Fprintln(os.Stderr, "aei uninstall：--purge-data 须同时给 --confirm <令牌>")
		fmt.Fprintln(os.Stderr, "  令牌在 aei init 的输出里给过一次；它由实例标识与数据目录派生，")
		fmt.Fprintln(os.Stderr, "  对不上就说明要删的不是你以为的那一份。")
		return exitCmdFailed, nil
	}
	sys, err := newSystem(dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	defer sys.Close()

	res, uerr := sys.Installer.Service.Uninstall(context.Background(), insp.UninstallRequest{
		DataDir:      dataDir,
		PurgeData:    *purge,
		ConfirmToken: *confirm,
	})
	printInstallReport(res, dataDir, uerr)
	if uerr != nil {
		return exitWarning, nil
	}
	return exitOK, nil
}

// storageCmd 是存储槽的 CLI 入口：
//
//	aei storage init 把 S3 形态需要的三个桶建出来（幂等）
//	aei storage check 校验 storage.json（只读不写，与 doctor 同一份判据）
//	aei storage migrate 把本地 fs 的存量对象复制进当前选中的对象存储
//
// **为什么要有 init**：S3 形态下第一次写对象发生在用户第一次上传经验材料时，
// 那一刻报 `NoSuchBucket` 的人不会想到是自己少敲了一条 `mc mb`。
// 把建桶提前到部署阶段、并且只依赖框架自己的二进制，部署工程师就不需要
// 为了三个桶去装一整套 mc 客户端。
//
// **为什么要有 check**：storage.json 与控制台存储页、doctor 是同一份
// 判据；手改文件后不用等 `serve` 拒启，当场就能知道错在哪。
//
// **为什么要有 migrate**：槽从本地 fs 切到 S3 之后，
// 切换前写进 `<data_dir>/objects` 的模板与产物留在原地，serve 只看 S3——
// 文档链立刻报 `OBJ-404-001`。6.9.9.3 的「不自动搬数据」保持不动
// （启动时顺手批量写对象是另一类事故），但**必须给出一条能搬的路**：
// 对象键与桶名是框架决定的，手工 `mc cp` 必然搬错形状。
//
// 退出码沿用 6.9.3：0 通过 / 2 阻断（桶建不出来或配置校验不过，
// 系统必然在下一次启动或第一次写对象时失败）。
func storageCmd(args []string) (int, error) {
	if len(args) == 0 {
		return exitCmdFailed, errors.New("用法：aei storage <init|check|migrate>")
	}
	switch args[0] {
	case "check":
		return storageCheckCmd(args[1:])
	case "migrate":
		return storageMigrateCmd(args[1:])
	}
	if args[0] != "init" {
		return exitCmdFailed, errors.New("用法：aei storage <init|check|migrate>")
	}
	if !objects3.Enabled() {
		fmt.Println("未配置 " + objects3.EndpointEnv + "：当前是本地 fs 形态，没有桶需要初始化。")
		return exitOK, nil
	}
	st, err := objects3.New(objects3.FromEnv(), nil)
	if err != nil {
		return exitCmdFailed, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	names, err := boot.EnsureObjectBuckets(ctx, st)
	if err != nil {
		fmt.Fprintln(os.Stderr, "建桶失败："+err.Error())
		fmt.Fprintln(os.Stderr, "建议：① 确认 "+objects3.EndpointEnv+" 可达；"+
			"② 确认凭据有 CreateBucket 权限（或桶已由运维预先建好）；"+
			"③ 自建服务通常需要 "+objects3.PathStyleEnv+"=1")
		return exitError, err
	}
	fmt.Println("对象存储已就绪，桶：" + strings.Join(names, ", "))
	return exitOK, nil
}

// storageMigrateCmd 把本地 fs 的存量对象复制进当前选中的对象存储。
//
// 三件事必须一起成立，缺一条就会把「搬过」变成「以为搬过」：
//   - **搬去哪里由同一份判据决定**：`boot.ResolveObjectTarget` 走的是
//     `resolveStorage` 的双源合并——搬去的目标必须就是 serve 下次会读的那个，
//     否则搬完照样读不回，只是把问题挪了个位置；
//   - **桶先建好**：与 `storage init` 同一条理由，首次写对象得 `NoSuchBucket`
//     的人不会想到是自己少敲了一条命令；
//   - **源一个不删**：复制不是搬走（见 storagemigrate.go）。
//
// 当前就是本地 fs 形态时**不假装做事**：没有可搬的目标，返回 2 并说明
// 「切到 S3 之后、serve 重启之前来跑这条命令」——退出码 0 会让人以为已经搬过。
func storageMigrateCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("storage migrate", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	dry := fs.Bool("dry-run", false, "只清点要搬的对象，不写目标")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	target, terr := boot.ResolveObjectTarget(dataDir)
	if terr != nil {
		fmt.Fprintln(os.Stderr, "aei storage migrate："+terr.Error())
		fmt.Fprintln(os.Stderr, "  storage.json 读不懂时 serve / up 也会拒绝启动；先修好或删掉这份文件")
		return exitCmdFailed, nil
	}
	if target.Kind != "s3" {
		fmt.Fprintln(os.Stderr, "当前对象存储就是本地 fs（"+
			filepath.Join(dataDir, "objects")+"），没有可搬的目标。")
		fmt.Fprintln(os.Stderr, "  搬迁的时机是「已经切到 S3、serve 还没重启」——"+
			"先配好 storage.json 的 s3 槽（或 "+objects3.EndpointEnv+"），再来跑这条命令。")
		return exitError, nil
	}
	srcRoot := filepath.Join(dataDir, "objects")
	st, serr := objects3.New(*target.S3, nil)
	if serr != nil {
		fmt.Fprintln(os.Stderr, "目标对象存储构造失败："+serr.Error())
		return exitCmdFailed, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if !*dry {
		if _, berr := boot.EnsureObjectBuckets(ctx, st); berr != nil {
			fmt.Fprintln(os.Stderr, "建桶失败（搬迁前必须先有桶）："+berr.Error())
			return exitError, nil
		}
	}
	rep, merr := boot.MigrateLocalObjects(ctx, srcRoot, st, *dry)
	if merr != nil {
		// 部分成功要如实说：说「失败」而实际搬了大半，重跑的人会以为前一次白干。
		fmt.Fprintf(os.Stderr, "搬迁中断（已搬 %d/%d 个，%d 字节）：%s\n",
			rep.Copied, rep.Objects, rep.Bytes, merr.Error())
		fmt.Fprintln(os.Stderr, "  源对象一个都没删，重跑这条命令即可（同名键覆盖写，不会多出第二份）")
		return exitError, nil
	}
	if rep.Objects == 0 {
		fmt.Println("本地 fs（" + srcRoot + "）没有存量对象，无需搬迁。")
		return exitOK, nil
	}
	verb := "已复制"
	if *dry {
		verb = "将复制"
	}
	fmt.Printf("%s %d 个对象（%d 字节）到 S3 目标 %s\n",
		verb, rep.Copied, rep.Bytes, target.From)
	if len(rep.Buckets) > 0 {
		fmt.Println("  涉及桶：" + strings.Join(rep.Buckets, ", "))
	}
	fmt.Println("  源对象保留在 " + srcRoot + "（复制不是搬走）；核对无误后自行清理")
	if !*dry {
		fmt.Println("  下一步：重启 serve，它会从 S3 读这些对象（aei doctor 的「运行时存储实现」应写 s3）")
	}
	return exitOK, nil
}

// storageCheckCmd 校验 storage.json：只读不写，判据与 doctor 的
// 「存储配置文件」行、控制台存储页的 Problems 完全同一份。
func storageCheckCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("storage check", flag.ContinueOnError)
	dir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	dataDir, err := absDataDir(*dir)
	if err != nil {
		return exitCmdFailed, err
	}
	sc, problems, cerr := boot.InspectStorageConfig(dataDir)
	if cerr != nil {
		fmt.Fprintln(os.Stderr, "aei storage check："+cerr.Error())
		fmt.Fprintln(os.Stderr, "  文件读不懂时 serve / up 会直接拒绝启动；修好或删掉这份文件")
		return exitError, nil
	}
	if sc == nil {
		fmt.Println("storage.json 不存在——三槽全走默认或环境变量，属正常情形")
		return exitOK, nil
	}
	if len(problems) > 0 {
		fmt.Fprintln(os.Stderr, "存储配置校验不过（serve / up 会拒绝启动）：")
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "  - "+p)
		}
		return exitError, nil
	}
	set := make([]string, 0, 3)
	if sc.Postgres != nil {
		set = append(set, "postgres → "+boot.SanitizeDSN(sc.Postgres.DSN))
	}
	if sc.Redis != nil {
		set = append(set, "redis → "+sc.Redis.Addr)
	}
	if sc.S3 != nil {
		set = append(set, "s3 → "+sc.S3.Endpoint)
	}
	fmt.Println("存储配置校验通过（重启后生效）：")
	for _, line := range set {
		fmt.Println("  " + line)
	}
	return exitOK, nil
}
