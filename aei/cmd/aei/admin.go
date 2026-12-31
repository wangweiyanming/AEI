package main

// `aei admin`：IAM(C26) 管理员的 CLI 入口。
//
// `aei seed` 的起草人与审批人都必须持有 IAM 的 `tenant_admin` 且不得同一人，
// 而 `aei init` 只建一个 admin；管理控制台「授予角色」授的是 C27 租户角色，
// 碰不到 C26——此前第二个 IAM 管理员没有任何入口，投放永远走不完整。
//
// 语义（与 `boot.System.AddIAMAdmin` 一一对应）：
//   - 账号不存在 → 创建为 `tenant_admin`，一次性口令**只打印这一次**；
//   - 账号已存在 → 只补授 `tenant_admin`，不重置口令（重新登录后生效）。
//
// 只在已安装的实例上工作：未安装时没有可落的库，建出来的账号重启即失忆
// （实测的 `--sqlite :memory:` 坑不能在这里再踩一遍），因此直接阻断。
//
// 退出码沿用 6.9.3：0 完成 / 2 阻断（未安装或账号写不进去）/ 3 命令没跑完。

import (
	"context"
	"flag"
	"fmt"
)

func adminCmd(args []string) (int, error) {
	fs := flag.NewFlagSet("admin", flag.ContinueOnError)
	username := fs.String("username", "", "要设为管理员的账号：不存在则创建（口令打印一次），存在则只补授 tenant_admin")
	tenant := fs.String("tenant", "default", "新账号归属的租户（已存在账号沿用原租户，此值被忽略）")
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	if *username == "" {
		return exitCmdFailed, fmt.Errorf("用法：aei admin --username <账号> [--tenant <租户>] [--data-dir <目录>]")
	}

	dir, err := absDataDir(*dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	// 安装现场优先：读 `aei.yaml` 恢复真实数据目录——和维护命令同一口径，
	// 避免「--data-dir 指到别处、建了个空实例的账号」这种只在重启后显形的错位。
	cfg, installed, err := readDeployConfig(dir)
	if err != nil {
		// 装过但读不出配置：按 serve 同一判据报 3，不静默降级。
		return exitCmdFailed, err
	}
	if !installed {
		fmt.Fprintln(fs.Output(), "aei admin：该目录下没有已安装的实例（缺 config/aei.yaml）。")
		fmt.Fprintln(fs.Output(), "  先执行 aei init 完成安装，再创建第二个管理员。")
		return exitError, nil
	}

	sys, err := newSystem(cfg.DataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	defer sys.Close()

	pwd, created, err := sys.AddIAMAdmin(context.Background(), *username, *tenant)
	if err != nil {
		fmt.Fprintln(fs.Output(), "aei admin：写账号失败："+err.Error())
		return exitError, err
	}
	if created {
		fmt.Printf("aei admin：已创建管理员账号 %s（租户 %s），一次性口令：\n  %s\n", *username, *tenant, pwd)
		fmt.Println("  口令只显示这一次；请立即登录并修改。")
	} else {
		fmt.Printf("aei admin：账号 %s 已存在，已补授 tenant_admin（重新登录后生效）。\n", *username)
	}
	return exitOK, nil
}
