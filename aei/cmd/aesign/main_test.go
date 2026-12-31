package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestKeygenSignVerifyRoundtrip 工具全流程：生成 → 签 → 验，往返必须通。
func TestKeygenSignVerifyRoundtrip(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"keygen", "--out", dir}); err != nil {
		t.Fatalf("keygen 失败：%v", err)
	}
	key := filepath.Join(dir, "release.key")
	pub := filepath.Join(dir, "release.pub")
	for _, p := range []string{key, pub} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("keygen 应产出 %s：%v", p, err)
		}
	}
	target := filepath.Join(dir, "SHA256SUMS.txt")
	if err := os.WriteFile(target, []byte("deadbeef  aei-test.tar.gz\n"), 0o644); err != nil {
		t.Fatalf("铺底失败：%v", err)
	}
	if err := run([]string{"sign", "--key", key, "--file", target}); err != nil {
		t.Fatalf("sign 失败：%v", err)
	}
	if err := run([]string{"verify", "--pub", pub, "--file", target}); err != nil {
		t.Fatalf("验签应通过：%v", err)
	}

	// 篡改被签文件必拒
	if err := os.WriteFile(target, []byte("livebeef  aei-test.tar.gz\n"), 0o644); err != nil {
		t.Fatalf("篡改失败：%v", err)
	}
	if err := run([]string{"verify", "--pub", pub, "--file", target}); err == nil {
		t.Fatal("被签文件被篡改后验签必须失败")
	}

	// 换一把钥匙的公钥必拒（同文件重签前）
	if err := os.WriteFile(target, []byte("deadbeef  aei-test.tar.gz\n"), 0o644); err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	other := t.TempDir()
	if err := run([]string{"keygen", "--out", other}); err != nil {
		t.Fatalf("第二把 keygen 失败：%v", err)
	}
	if err := run([]string{"verify", "--pub", filepath.Join(other, "release.pub"), "--file", target}); err == nil {
		t.Fatal("拿别人的公钥验签必须失败")
	}
	// 原公钥重验应仍通过（自证前面那次失败不是文件问题）
	if err := run([]string{"verify", "--pub", pub, "--file", target}); err != nil {
		t.Fatalf("原公钥验签应通过：%v", err)
	}
}

// TestToolFileFormatsAreFrozen 三方共享的文件格式必须钉死：
// 私钥 hex(64B)、公钥 hex(32B)、签名 base64(64B)。
// 验签侧（安装器 impl）按这份格式解析，格式漂移就是静默拒签
func TestToolFileFormatsAreFrozen(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"keygen", "--out", dir}); err != nil {
		t.Fatalf("keygen 失败：%v", err)
	}
	keyHex, err := os.ReadFile(filepath.Join(dir, "release.key"))
	if err != nil {
		t.Fatal(err)
	}
	privBin, err := hex.DecodeString(strings.TrimSpace(string(keyHex)))
	if err != nil || len(privBin) != ed25519.PrivateKeySize {
		t.Fatalf("私钥文件应为单行 hex(%d 字节)，实得 %q", ed25519.PrivateKeySize, string(keyHex))
	}
	pubHex, err := os.ReadFile(filepath.Join(dir, "release.pub"))
	if err != nil {
		t.Fatal(err)
	}
	pubBin, err := hex.DecodeString(strings.TrimSpace(string(pubHex)))
	if err != nil || len(pubBin) != ed25519.PublicKeySize {
		t.Fatalf("公钥文件应为单行 hex(%d 字节)，实得 %q", ed25519.PublicKeySize, string(pubHex))
	}

	target := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(target, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"sign", "--key", filepath.Join(dir, "release.key"), "--file", target}); err != nil {
		t.Fatalf("sign 失败：%v", err)
	}
	sigRaw, err := os.ReadFile(target + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	sigBin, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigRaw)))
	if err != nil || len(sigBin) != ed25519.SignatureSize {
		t.Fatalf("签名文件应为单行 base64(%d 字节)，实得 %q", ed25519.SignatureSize, string(sigRaw))
	}
	// 公钥引用形态与文件内公钥一致
	priv := ed25519.PrivateKey(privBin)
	if hex.EncodeToString(pubBin) != hex.EncodeToString(priv.Public().(ed25519.PublicKey)) {
		t.Fatal("公钥文件应与私钥派生出的公钥一致")
	}
}

// TestVerifyRejectsGarbage 输入坏值必须 fail-closed 而不是 panic。
func TestVerifyRejectsGarbage(t *testing.T) {
	dir := t.TempDir()
	if err := run([]string{"keygen", "--out", dir}); err != nil {
		t.Fatalf("keygen 失败：%v", err)
	}
	pub := filepath.Join(dir, "release.pub")
	target := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "--pub", pub, "--file", target, "--sig", filepath.Join(dir, "nope.sig")}); err == nil {
		t.Fatal("签名文件缺失必须失败")
	}
	// 坏 base64 签名
	if err := os.WriteFile(target+".sig", []byte("!!!not-base64!!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "--pub", pub, "--file", target}); err == nil {
		t.Fatal("坏 base64 签名必须失败")
	}
	// 坏公钥文件
	if err := os.WriteFile(filepath.Join(dir, "bad.pub"), []byte("zz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"verify", "--pub", filepath.Join(dir, "bad.pub"), "--file", target}); err == nil {
		t.Fatal("坏公钥必须失败")
	}
}
