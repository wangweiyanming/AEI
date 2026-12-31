package main

// `aei apikey`：IAM(C26) API 密钥的 CLI 入口。
//
// 为什么需要它：密钥签发此前没有任何入口——契约方法存在，但 HTTP 路由与
// CLI 都没有接它；程序客户端的接入凭据只能靠测试代码签发。密钥随库留存（migrations/0005_iam_api_keys），签发与吊销是**写路径**：
// 必须趁 serve 关闭时跑（抢 SQLite 库），与 `aei admin` 同一纪律。
//
// 语义：
//   - issue：为主体签发密钥（scope 逗号分隔，TTL 形如 720h；缺省 90 天）。
//     Secret 只打印这一次，库与内存都只存 sha256 摘要。
//   - list：列出全部密钥（含已吊销与已过期——「有哪些」与「还能不能用」
//     是两问，后者是校验的事）。
//   - revoke：吊销一把密钥（终态，落库后重启不复活）。
//
// 退出码沿用 6.9.3：0 完成 / 2 阻断 / 3 命令没跑完。

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aei/aei/internal/boot"
	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
)

func apikeyCmd(args []string) (int, error) {
	if len(args) == 0 {
		usageAPIKey()
		return exitCmdFailed, fmt.Errorf("aei apikey 需要子命令：issue / list / revoke")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "issue":
		return apikeyIssue(rest)
	case "list":
		return apikeyList(rest)
	case "revoke":
		return apikeyRevoke(rest)
	default:
		usageAPIKey()
		return exitCmdFailed, fmt.Errorf("未知子命令 %q（可用：issue / list / revoke）", sub)
	}
}

func usageAPIKey() {
	fmt.Fprintln(os.Stderr, "用法：")
	fmt.Fprintln(os.Stderr, "  aei apikey issue  --subject <账号> --scope read,write [--ttl 720h] [--data-dir <目录>]")
	fmt.Fprintln(os.Stderr, "  aei apikey list   [--data-dir <目录>]")
	fmt.Fprintln(os.Stderr, "  aei apikey revoke --key <KeyID> [--data-dir <目录>]")
	fmt.Fprintln(os.Stderr, "写路径：必须趁 serve 关闭时执行（抢库）。scope 可选：invoke / read / write / admin / dispatch。")
}

// apiKeySystem 子命令共用的装配样板：目录对齐安装现场、装维护态整机。
//
// 返回 installed=false 表示该目录没有已安装实例——调用方按阻断（2）报出，
// 不静默降级成内存实例：那会签发出「打印了成功、重启即失」的密钥。
func apiKeySystem(dataDir string) (*boot.System, bool, error) {
	dir, err := absDataDir(dataDir)
	if err != nil {
		return nil, false, err
	}
	cfg, installed, err := readDeployConfig(dir)
	if err != nil {
		return nil, false, err
	}
	if !installed {
		return nil, false, nil
	}
	sys, err := newSystem(cfg.DataDir)
	if err != nil {
		return nil, true, err
	}
	return sys, true, nil
}

func apikeyIssue(args []string) (int, error) {
	fs := flag.NewFlagSet("apikey issue", flag.ContinueOnError)
	subject := fs.String("subject", "", "密钥代表的账号（须已存在）")
	scopesStr := fs.String("scope", "invoke", "作用域，逗号分隔（invoke / read / write / admin / dispatch）")
	ttl := fs.Duration("ttl", 0, "有效期（如 720h）；缺省 90 天")
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	if *subject == "" {
		usageAPIKey()
		return exitCmdFailed, fmt.Errorf("issue 需要 --subject")
	}
	// scope 逐个校验：拼错的 scope 会签出一把「什么权限都不代表」的密钥，
	// 而接入方看到的是签发成功。
	var scopes []iamcontract.Scope
	for _, raw := range strings.Split(*scopesStr, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		switch iamcontract.Scope(raw) {
		case iamcontract.ScopeInvoke, iamcontract.ScopeRead, iamcontract.ScopeWrite,
			iamcontract.ScopeAdmin, iamcontract.ScopeDispatch:
			scopes = append(scopes, iamcontract.Scope(raw))
		default:
			return exitCmdFailed, fmt.Errorf("未知 scope %q（可选：invoke / read / write / admin / dispatch）", raw)
		}
	}
	if len(scopes) == 0 {
		return exitCmdFailed, fmt.Errorf("至少要给一个 scope")
	}

	sys, installed, err := apiKeySystem(*dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	if !installed {
		fmt.Fprintln(fs.Output(), "aei apikey：该目录下没有已安装的实例（缺 config/aei.yaml）。")
		fmt.Fprintln(fs.Output(), "  先执行 aei init 完成安装；未安装时签发的密钥重启即失。")
		return exitError, nil
	}
	defer sys.Close()

	ctx := context.Background()
	if !sys.IAM.HasAccount(*subject) {
		return exitError, fmt.Errorf("账号 %s 不存在：先在控制台注册，再为它签发密钥（密钥代表谁要说得清）", *subject)
	}
	key, err := sys.IAM.IssueAPIKey(ctx, iamcontract.APIKeyRequest{Subject: *subject, Scopes: scopes, TTL: *ttl})
	if err != nil {
		fmt.Fprintln(fs.Output(), "aei apikey issue：签发失败："+err.Error())
		return exitError, err
	}
	fmt.Printf("aei apikey：已为主体 %s 签发密钥（作用域 %s，有效期至 %s）\n",
		*subject, strings.Join(scopeNames(scopes), ","), key.ExpiresAt.Format(time.RFC3339))
	fmt.Printf("  KeyID：  %s\n  Secret：%s\n", key.KeyID, key.Secret)
	fmt.Println("  Secret 只显示这一次；库与内存只存 sha256 摘要，丢失只能吊销重签。")
	return exitOK, nil
}

func apikeyList(args []string) (int, error) {
	fs := flag.NewFlagSet("apikey list", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	sys, installed, err := apiKeySystem(*dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	if !installed {
		fmt.Fprintln(fs.Output(), "aei apikey：该目录下没有已安装的实例（缺 config/aei.yaml）。")
		return exitError, nil
	}
	defer sys.Close()

	keys := sys.IAM.ListAPIKeys()
	if len(keys) == 0 {
		fmt.Println("aei apikey：没有已签发的密钥。")
		return exitOK, nil
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].ExpiresAt.Before(keys[j].ExpiresAt) })
	for _, k := range keys {
		status := "有效"
		if k.Revoked {
			status = "已吊销"
		} else if time.Now().After(k.ExpiresAt) {
			status = "已过期"
		}
		fmt.Printf("  %s  主体=%s  作用域=%s  至=%s  %s\n",
			k.KeyID, k.Subject, strings.Join(scopeNames(k.Scopes), ","),
			k.ExpiresAt.Format(time.RFC3339), status)
	}
	fmt.Printf("共 %d 把。\n", len(keys))
	return exitOK, nil
}

func apikeyRevoke(args []string) (int, error) {
	fs := flag.NewFlagSet("apikey revoke", flag.ContinueOnError)
	key := fs.String("key", "", "要吊销的 KeyID")
	dataDir := fs.String("data-dir", "", "数据目录（默认 var/lib/aei）")
	if err := fs.Parse(args); err != nil {
		return exitCmdFailed, err
	}
	if *key == "" {
		usageAPIKey()
		return exitCmdFailed, fmt.Errorf("revoke 需要 --key")
	}
	sys, installed, err := apiKeySystem(*dataDir)
	if err != nil {
		return exitCmdFailed, err
	}
	if !installed {
		fmt.Fprintln(fs.Output(), "aei apikey：该目录下没有已安装的实例（缺 config/aei.yaml）。")
		return exitError, nil
	}
	defer sys.Close()

	if err := sys.IAM.Revoke(context.Background(), *key); err != nil {
		fmt.Fprintln(fs.Output(), "aei apikey revoke：吊销失败："+err.Error())
		return exitError, err
	}
	fmt.Printf("aei apikey：已吊销 %s（落库，重启不复活）。\n", *key)
	return exitOK, nil
}

func scopeNames(scopes []iamcontract.Scope) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		out = append(out, string(s))
	}
	return out
}
