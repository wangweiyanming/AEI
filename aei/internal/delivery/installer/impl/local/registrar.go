package local

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// serviceFileName 按平台给出服务定义文件名。
//
// 命名沿用各平台原生习惯（systemd unit / launchd plist / Windows 服务 XML），
// 这样运维人员能直接用 kubectl 之外的老办法去查——**安装器的输出要能被
// 系统管理员用他熟悉的工具接管**，而不是逼他学一套新的
func serviceFileName() string {
	switch runtime.GOOS {
	case "linux":
		return "aei.service"
	case "darwin":
		return "aei.plist"
	case "windows":
		return "aei-service.xml"
	default:
		return "aei.service"
	}
}

// Registrar 把服务注册落成**平台原生的服务定义文件**。
//
// 它**不调用 systemctl / sc / launchctl**：那三个动作都需要提权，
// 且在 CI 与容器里不可用。写文件是安装器真正能负责的那一半——
// 让服务定义出现在正确的位置，并给出可执行的下一条命令。
//
// 生产替换点：接平台原生的注册接口（需要 root / SYSTEM 权限）。
// 这一层保留的理由是"注册失败要按 `INS-503-005` 失败并回滚"这条判据
// 需要一个可测的实现——真的去调 systemctl 之后，这条只能靠一台
// 有 systemd 且有 root 的机器来验
type Registrar struct {
	// Dir 服务定义落地目录（通常是 `<data_dir>/config`）。
	Dir string

	mu      sync.Mutex
	lastDir string
}

// NewRegistrar 构造本地服务注册。
func NewRegistrar(dir string) *Registrar { return &Registrar{Dir: dir} }

// Supported 当前平台是否支持服务注册（三平台之外一律不支持）。
func (r *Registrar) Supported() bool {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		return true
	default:
		return false
	}
}

// Register 写服务定义并返回落地路径。
func (r *Registrar) Register(ctx context.Context, spec contract.ServiceSpec) error {
	dir := strings.TrimSpace(r.Dir)
	if dir == "" {
		dir = filepath.Join(spec.DataDir, "config")
	}
	r.mu.Lock()
	r.lastDir = dir
	r.mu.Unlock()

	st := Storage{}
	if err := st.EnsureDir(ctx, dir, 0o750); err != nil {
		return err
	}
	body := serviceDefinition(spec)
	if err := st.WriteFile(ctx, filepath.Join(dir, serviceFileName()), []byte(body), 0o644); err != nil {
		return err
	}
	// 定义写好之后还需要提权装载一次。这句话必须落在同一个目录里——
	// 无人值守安装跑完之后，没人会去翻安装日志找"下一步该敲什么"
	return writeHint(ctx, dir, spec)
}

// Unregister 删除服务定义（**幂等**：不存在时返回 nil）。
func (r *Registrar) Unregister(ctx context.Context, name string) error {
	dir := strings.TrimSpace(r.Dir)
	if dir == "" {
		r.mu.Lock()
		dir = r.lastDir
		r.mu.Unlock()
	}
	if dir == "" {
		// 不知道定义在哪，就没有可删的：注销是幂等的，
		// 把"我不知道"报成失败会让卸载卡在一个无法自愈的位置
		return nil
	}
	st := Storage{}
	if err := st.Remove(ctx, filepath.Join(dir, serviceFileName())); err != nil {
		return err
	}
	_ = name
	return nil
}

// serviceDefinition 按平台生成服务定义内容。
func serviceDefinition(spec contract.ServiceSpec) string {
	return serviceDefinitionFor(runtime.GOOS, spec)
}

// serviceDefinitionFor 按 goos 生成服务定义内容（可测形态：三平台分支
// 不依赖宿主机是什么系统，判据才能把每个分支都走到）。
//
// **AutoStart 必须传导到每个平台的分支**：macOS 走 `RunAtLoad`、
// Windows 走 `startmode`，Linux 走 `[Install]` 段——unit 没有 `[Install]`
// 就无法被 `systemctl enable`，恰好是"注册了但不随开机启动"的原生表达。
// 曾经 Linux 分支无条件写 `WantedBy=multi-user.target`，导致
// `AutoStart=false` 在 Linux 上的语义完全没有兑现
func serviceDefinitionFor(goos string, spec contract.ServiceSpec) string {
	cmd := spec.Binary
	if cmd == "" {
		cmd = "/usr/local/bin/aei"
	}
	args := strings.Join(spec.Args, " ")
	switch goos {
	case "linux":
		body := "[Unit]\n" +
			"Description=AEI Framework (" + spec.Name + ")\n" +
			"After=network-online.target\n\n" +
			"[Service]\n" +
			"Type=simple\n" +
			"WorkingDirectory=" + spec.DataDir + "\n" +
			"ExecStart=" + strings.TrimSpace(cmd+" "+args) + "\n" +
			"Restart=on-failure\n" +
			"Environment=AEI_DATA_DIR=" + spec.DataDir + "\n"
		if !spec.AutoStart {
			// 不带 [Install]：这份定义可以被 `systemctl start` 手动启动，
			// 但 `systemctl enable` 会因为没有 WantedBy 而失败——
			// 也就是注册在位、开机自启关着，与 AutoStart=false 的语义一致
			return body
		}
		return body + "\n[Install]\n" +
			"WantedBy=multi-user.target\n"
	case "darwin":
		return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
			`<plist version="1.0"><dict>` + "\n" +
			`  <key>Label</key><string>` + spec.Name + `</string>` + "\n" +
			`  <key>ProgramArguments</key><array><string>` + cmd + `</string>` +
			argsPlist(spec.Args) + `</array>` + "\n" +
			`  <key>WorkingDirectory</key><string>` + spec.DataDir + `</string>` + "\n" +
			`  <key>RunAtLoad</key><` + boolPlist(spec.AutoStart) + `/>` + "\n" +
			`</dict></plist>` + "\n"
	default: // windows
		return `<service name="` + spec.Name + `">` + "\n" +
			`  <executable>` + cmd + `</executable>` + "\n" +
			`  <arguments>` + args + `</arguments>` + "\n" +
			`  <workingdir>` + spec.DataDir + `</workingdir>` + "\n" +
			`  <startmode>` + boolStartMode(spec.AutoStart) + `</startmode>` + "\n" +
			`</service>` + "\n"
	}
}

// argsPlist 把参数拼成 plist 的 string 数组片段。
func argsPlist(args []string) string {
	var b strings.Builder
	for _, a := range args {
		b.WriteString("<string>")
		b.WriteString(a)
		b.WriteString("</string>")
	}
	return b.String()
}

// boolPlist 输出 plist 的布尔字面量。
func boolPlist(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// boolStartMode 输出 Windows 服务的启动模式。
func boolStartMode(v bool) string {
	if v {
		return "auto"
	}
	return "demand"
}

// unitHint 给出管理员装载服务定义的下一条命令（供安装结果提示）。
func unitHint(dir string, spec contract.ServiceSpec) string {
	return unitHintFor(runtime.GOOS, dir, spec)
}

// unitHintFor 按 goos 给出装载命令（可测形态）。
//
// **Windows 这条以前给的是错的**：`sc create` 的 `binPath` 要的是可执行文件，
// 而当时传的是那份 XML。命令照抄下去，`sc` 会接受创建、启动时失败——
// 也就是「注册成功、服务起不来」，排障的人会先怀疑服务本身。
// 服务定义文件是给人看的记录，装载命令必须指向真二进制。
//
// **hint 必须跟着 AutoStart 走**：定义文件传导了语义，装载命令也要传导。
// 曾经 Linux 无条件教人 `enable --now`——`AutoStart=false` 的包定义
// 关掉了开机自启，下一句命令又把它打开，两句互相打架
func unitHintFor(goos string, dir string, spec contract.ServiceSpec) string {
	path := filepath.Join(dir, serviceFileName())
	switch goos {
	case "linux":
		if !spec.AutoStart {
			return "sudo cp " + path + " /etc/systemd/system/ && sudo systemctl start aei"
		}
		return "sudo cp " + path + " /etc/systemd/system/ && sudo systemctl enable --now aei"
	case "darwin":
		return "sudo cp " + path + " /Library/LaunchDaemons/ && sudo launchctl load /Library/LaunchDaemons/" + serviceFileName()
	default:
		cmd := strings.TrimSpace(strings.TrimSpace(spec.Binary) + " " + strings.Join(spec.Args, " "))
		if cmd == "" {
			cmd = "aei serve"
		}
		if !spec.AutoStart {
			// 不注册计划任务：手动启动就是这份定义的兑现方式
			return "手动启动：" + cmd
		}
		// onlogon 不需要提权；onstart 需要管理员，交给运维按需改。
		return "schtasks /create /tn \"AEI Framework\" /tr \"" + cmd + "\" /sc onlogon"
	}
}

// hintFile 是服务定义同目录下的提示文件名。
const hintFile = "SERVICE-HINT.txt"

// writeHint 把"下一条命令"写进同目录，供安装完成后打印。
//
// 写文件而不是只打日志：安装可能在无人值守下跑完，
// 而"服务定义写好之后还要做什么"这句话，事后只能从这个文件里找回来
func writeHint(ctx context.Context, dir string, spec contract.ServiceSpec) error {
	if dir == "" {
		return nil
	}
	return Storage{}.WriteFile(ctx, filepath.Join(dir, hintFile), []byte(unitHint(dir, spec)+"\n"), 0o644)
}

// 编译期断言。
var (
	_ contract.Registrar = (*Registrar)(nil)
	_ contract.Schema    = Schema{}
	_ contract.Storage   = Storage{}
)
