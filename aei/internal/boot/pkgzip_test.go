package boot_test

// 判据：本地经验包认**归档形态**，带签名就验。
//
// 台账原话是「本地包只认 `*.json`（无 zip 解包、无签名校验）」，复测口径是
// 「放一个 zip 包进 packages/ → 不被加载」。四条判据：
//
//  1. `.zip` 里带一份 `package.json` ⇒ 真的被加载，内容能经 C11 取回；
//     报告要分得出「内容摘要」与「归档摘要」——重新打包（换了压缩级别、mtime）
//     内容没变，摘要就该没变，否则「这个包是不是上次那一份」永远判不出来。
//  2. 归档里带 `package.sig`（Ed25519 detached）⇒ 验签通过才算加载，且报告
//     说得清是**谁的公钥**签的。内容被改过 ⇒ 跳过并点名，不静默。
//  3. 归档里的成员名越界（`../x`）⇒ 跳过。本仓**从不落盘解压**，这条守的是
//     「以后有人图省事改成先解压再读」时的那道闸。
//  4. 结构不对（没有 `package.json`、有两份）⇒ 跳过并说清是哪一种。
//
// 走真装配（`boot.New` 扫目录）+ 真 C11 调用（`PkgRepo.Fetch`），与
// `pkgload_test.go` 同一口径：直调 loader 测的是函数，装配测的是通道。

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
)

// zipMember 归档里的一个成员。
type zipMember struct {
	Name string
	Body []byte
}

// writePkgZip 把成员打成归档并写进 `packages/<rel>`，返回写出的字节。
func writePkgZip(t *testing.T, dataDir, rel string, members []zipMember) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, m := range members {
		w, err := zw.Create(m.Name)
		if err != nil {
			t.Fatalf("建归档成员 %s 失败：%v", m.Name, err)
		}
		if _, err := w.Write(m.Body); err != nil {
			t.Fatalf("写归档成员 %s 失败：%v", m.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("收尾归档失败：%v", err)
	}
	p := filepath.Join(dataDir, "packages", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("建包目录失败：%v", err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("写归档失败：%v", err)
	}
	return buf.Bytes()
}

// signPkg 用一把临时密钥对内容签名，返回 `package.sig` 的正文与公钥引用。
func signPkg(t *testing.T, content []byte) ([]byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成签名密钥失败：%v", err)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, content))
	body, err := json.Marshal(map[string]string{
		"signature": sig,
		"key_ref":   "ed25519:" + hex.EncodeToString(pub),
	})
	if err != nil {
		t.Fatalf("编码签名失败：%v", err)
	}
	return body, "ed25519:" + hex.EncodeToString(pub)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestLocalPkgZipIsLoaded 判据 1：归档包真的被加载，摘要分得清内容与归档。
func TestLocalPkgZipIsLoaded(t *testing.T) {
	dir := localPkgDir(t)
	content := []byte(localPkgJSON("zipped", "1.0"))
	archive := writePkgZip(t, dir, "finance/zipped@1.0.zip", []zipMember{
		{Name: "zipped/package.json", Body: content},
		{Name: "zipped/README.md", Body: []byte("# 包内说明\n")},
	})
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 1 {
		t.Fatalf("归档包没被加载：%+v", rep)
	}
	got := rep.Loaded[0]
	if got.Format != "zip" {
		t.Errorf("报告里形态应写 zip，实得 %q", got.Format)
	}
	if got.SHA256 != sha256Hex(content) {
		t.Errorf("内容摘要不对：%s vs %s", got.SHA256, sha256Hex(content))
	}
	if got.ArchiveSHA256 != sha256Hex(archive) {
		t.Errorf("归档摘要不对：%s vs %s", got.ArchiveSHA256, sha256Hex(archive))
	}
	if got.Signed {
		t.Error("没带签名的归档被标成已签名")
	}

	p, err := sys.L2.PkgRepo.Fetch(context.Background(), "finance/zipped@1.0", pkg.ModeLocal)
	if err != nil {
		t.Fatalf("按引用取归档包失败：%v", err)
	}
	if p.Prompts["judge"] != "请判断：{{input}}" {
		t.Fatalf("归档里的内容没被完整读到：%+v", p.Prompts)
	}
}

// TestLocalPkgZipSignatureIsVerified 判据 2：带签名就验，验过才加载。
func TestLocalPkgZipSignatureIsVerified(t *testing.T) {
	dir := localPkgDir(t)
	content := []byte(localPkgJSON("signed", "1.0"))
	sig, keyRef := signPkg(t, content)
	writePkgZip(t, dir, "good.zip", []zipMember{
		{Name: "package.json", Body: content},
		{Name: "package.sig", Body: sig},
	})
	// 拿另一份内容配同一份签名：签名是对 `signed@1.0` 那份字节签的，
	// 换成 `tampered@1.0` 就必须对不上——**包名故意不同**，这样即便不验签，
	// 两份也不会撞"同目录重复"，红的地方才只可能是签名这一件事。
	tampered := []byte(localPkgJSON("tampered", "1.0"))
	writePkgZip(t, dir, "bad.zip", []zipMember{
		{Name: "package.json", Body: tampered},
		{Name: "package.sig", Body: sig},
	})

	sys := newSystemWithPkgs(t, dir)
	rep := sys.LocalPackages()

	if len(rep.Loaded) != 1 {
		t.Fatalf("应只加载验签通过的那一个，实得 %+v", rep.Loaded)
	}
	if !rep.Loaded[0].Signed || rep.Loaded[0].KeyRef != keyRef {
		t.Fatalf("报告没说清是谁签的：%+v", rep.Loaded[0])
	}
	if len(rep.Skipped) != 1 {
		t.Fatalf("被改过的那份应记一条跳过，实得 %+v", rep.Skipped)
	}
	if !strings.Contains(rep.Skipped[0].Reason, "签名") {
		t.Errorf("跳过原因没说是签名问题：%s", rep.Skipped[0].Reason)
	}
}

// TestLocalPkgZipRejectsEscapingMember 判据 3：成员名越界就拒，且绝不落盘。
func TestLocalPkgZipRejectsEscapingMember(t *testing.T) {
	dir := localPkgDir(t)
	writePkgZip(t, dir, "evil.zip", []zipMember{
		{Name: "package.json", Body: []byte(localPkgJSON("evil", "1.0"))},
		{Name: "../escaped.json", Body: []byte(`{"name":"escaped"}`)},
	})
	sys := newSystemWithPkgs(t, dir)

	rep := sys.LocalPackages()
	if len(rep.Loaded) != 0 {
		t.Fatalf("越界成员的归档被加载了：%+v", rep.Loaded)
	}
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0].Reason, "越界") {
		t.Fatalf("跳过原因没点名越界成员：%+v", rep.Skipped)
	}
	// 一个字都不许落盘：包目录外面不该出现任何东西。
	if _, err := os.Stat(filepath.Join(dir, "escaped.json")); err == nil {
		t.Fatal("归档成员被写到包目录外面了")
	}
}

// TestLocalPkgZipWithoutManifestIsSkipped 判据 4：结构不对就说清是哪一种。
func TestLocalPkgZipWithoutManifestIsSkipped(t *testing.T) {
	dir := localPkgDir(t)
	writePkgZip(t, dir, "empty.zip", []zipMember{
		{Name: "README.md", Body: []byte("# 没有清单\n")},
	})
	writePkgZip(t, dir, "two.zip", []zipMember{
		{Name: "a/package.json", Body: []byte(localPkgJSON("a", "1.0"))},
		{Name: "b/package.json", Body: []byte(localPkgJSON("b", "1.0"))},
	})

	sys := newSystemWithPkgs(t, dir)
	rep := sys.LocalPackages()
	if len(rep.Loaded) != 0 {
		t.Fatalf("结构不对的归档被加载了：%+v", rep.Loaded)
	}
	if len(rep.Skipped) != 2 {
		t.Fatalf("两个坏包应各记一条跳过，实得 %+v", rep.Skipped)
	}
	// 逐条点名：缺清单说"没有"，多份说"几份"——两种错法对应两种改法。
	reasons := map[string]string{}
	for _, sk := range rep.Skipped {
		reasons[sk.File] = sk.Reason
	}
	if !strings.Contains(reasons["empty.zip"], "没有") {
		t.Errorf("缺清单的原因不对：%s", reasons["empty.zip"])
	}
	if !strings.Contains(reasons["two.zip"], "份") {
		t.Errorf("多份清单的原因没说清是「多份」：%s", reasons["two.zip"])
	}
}
