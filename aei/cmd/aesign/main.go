// aesign 是构建期的发布签名工具（Ed25519 detached）。
//
// 它**不进发行包**：6.1 明文 C30 的打包工具链在构建期、不进运行时；
// `package.py --sign-key` 在打包后调用它给校验清单追加签名。
//
// 「本仓库没有也不该有证书与密钥」：keygen 的输出必须落在
// **仓库外**的目录，只有拿得到私钥的构建环境才能产生带签名的发布物。
// 验签侧（安装器的 Ed25519Verifier、同事的机器）只需要公钥——
// 公钥引用形态 `ed25519:<hex>` 与安装器 impl 是同一份约定。
//
// 文件形态（三方共享的稳定格式，改任何一条都是破坏性变更）：
//   - release.key 单行 hex 私钥（Ed25519 64 字节 = 128 个 hex 字符）
//   - release.pub 单行 hex 公钥（Ed25519 32 字节 = 64 个 hex 字符）
//   - <file>.sig 单行 base64 签名值
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// keyRefPrefix 与安装器 impl（internal/delivery/installer/impl/installer）
// 的 keyRefPrefix 是同一份约定：`ed25519:<hex 公钥>`。
const keyRefPrefix = "ed25519:"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "aesign: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return fmt.Errorf("缺少子命令")
	}
	switch args[0] {
	case "keygen":
		return cmdKeygen(args[1:])
	case "sign":
		return cmdSign(args[1:])
	case "verify":
		return cmdVerify(args[1:])
	default:
		usage()
		return fmt.Errorf("未知子命令 %q", args[0])
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `用法：
  aesign keygen --out <dir>            生成密钥对（release.key / release.pub，落在 <dir>）
  aesign sign --key <release.key> --file <f>    签名，落 <f>.sig，stdout 给出公钥引用
  aesign verify --pub <release.pub> --file <f> [--sig <f>.sig]    验签
`)
}

func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "", "密钥输出目录（必须在仓库外）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*out) == "" {
		return fmt.Errorf("--out 不能为空")
	}
	if err := os.MkdirAll(*out, 0o750); err != nil {
		return err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	keyPath := filepath.Join(*out, "release.key")
	if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(priv)+"\n"), 0o600); err != nil {
		return err
	}
	pubPath := filepath.Join(*out, "release.pub")
	if err := os.WriteFile(pubPath, []byte(hex.EncodeToString(pub)+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("私钥：%s（保密）\n公钥：%s（随发布物公开）\n公钥引用：%s%s\n",
		keyPath, pubPath, keyRefPrefix, hex.EncodeToString(pub))
	return nil
}

func cmdSign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	key := fs.String("key", "", "私钥文件（keygen 的 release.key）")
	file := fs.String("file", "", "被签文件")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*key) == "" || strings.TrimSpace(*file) == "" {
		return fmt.Errorf("--key 与 --file 都不能为空")
	}
	priv, pub, err := readKey(*key)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(priv, body)
	sigPath := *file + ".sig"
	if err := os.WriteFile(sigPath, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
		return err
	}
	fmt.Printf("签名：%s\n公钥引用：%s%s\n", sigPath, keyRefPrefix, hex.EncodeToString(pub))
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	pubPath := fs.String("pub", "", "公钥文件（keygen 的 release.pub）")
	file := fs.String("file", "", "被验文件")
	sig := fs.String("sig", "", "签名文件（默认 <file>.sig）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*pubPath) == "" || strings.TrimSpace(*file) == "" {
		return fmt.Errorf("--pub 与 --file 都不能为空")
	}
	sigPath := *sig
	if strings.TrimSpace(sigPath) == "" {
		sigPath = *file + ".sig"
	}
	pub, err := readPub(*pubPath)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(sigPath)
	if err != nil {
		return err
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return fmt.Errorf("签名文件不是合法 base64：%w", err)
	}
	if !ed25519.Verify(pub, body, sigBytes) {
		return fmt.Errorf("签名校验未通过（文件或签名被改动）")
	}
	fmt.Printf("签名校验通过：%s\n", *file)
	return nil
}

// readKey 读私钥文件并顺带派生公钥。
func readKey(path string) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	hexStr := strings.TrimSpace(string(raw))
	// 只取首行：文件末尾的空行不该让签名失败
	if i := strings.IndexAny(hexStr, "\r\n"); i >= 0 {
		hexStr = strings.TrimSpace(hexStr[:i])
	}
	bin, err := hex.DecodeString(hexStr)
	if err != nil {
		return nil, nil, fmt.Errorf("私钥文件不是合法 hex：%w", err)
	}
	if len(bin) != ed25519.PrivateKeySize {
		return nil, nil, fmt.Errorf("私钥长度 %d 不是 Ed25519 的 %d 字节", len(bin), ed25519.PrivateKeySize)
	}
	priv := ed25519.PrivateKey(bin)
	return priv, priv.Public().(ed25519.PublicKey), nil
}

// readPub 读公钥文件。
func readPub(path string) (ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	hexStr := strings.TrimSpace(string(raw))
	if i := strings.IndexAny(hexStr, "\r\n"); i >= 0 {
		hexStr = strings.TrimSpace(hexStr[:i])
	}
	bin, err := hex.DecodeString(hexStr)
	if err != nil {
		return nil, fmt.Errorf("公钥文件不是合法 hex：%w", err)
	}
	if len(bin) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("公钥长度 %d 不是 Ed25519 的 %d 字节", len(bin), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(bin), nil
}
