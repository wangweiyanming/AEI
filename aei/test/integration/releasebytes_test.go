package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReleaseArtifactsKeepTheirBytes 守住发布产物字节不变。
//
// 现象：Windows 上（core.autocrlf=true 是默认）`.sig` 验签失败，同一个包在
// Linux 上却是好的。原因是签名针对**字节**，而 git 认为 `.sig`（base64）与
// `SHA256SUMS.txt`（纯文本）都「像文本」，检出时把 LF 换成了 CRLF——89 字节
// 变成 90 字节，验签报「签名不匹配」，不会报「换行被换过」。
//
// 这条判据不停在「.gitattributes 里有这一行」：那只能证明有人写过。它真的
// 让 git 在 core.autocrlf=true 下把内容取一遍，然后与索引里的字节逐字节比——
// 这正是验签要做的事，也正是当初失败的那一步。
func TestReleaseArtifactsKeepTheirBytes(t *testing.T) {
	root := repoRoot(t)
	if !isGitWorkTree(t, root) {
		t.Skip("不在 git 工作树里（源码包场景）：换行转换这件事只能对仓库验")
	}

	// ① 规则本身：按**将来**会出现的路径问，不依赖当前恰好有哪一版产物。
	//    用不存在的版本号，是在验「规则覆盖」，不是验「这一版的文件在不在」。
	for _, p := range []string{
		"release-artifacts/0.0.0/SHA256SUMS.txt",
		"release-artifacts/0.0.0/SHA256SUMS.txt.sig",
		"release-artifacts/0.0.0/SHA256SUMS.txt.keyref",
		"release-artifacts/0.0.0/aei-0.0.0-linux-amd64.tar.gz",
		"release-artifacts/0.0.0/aei-0.0.0-windows-amd64.zip",
	} {
		if got := checkAttr(t, root, p); got != "unset" {
			t.Fatalf("%s 的 text 属性是 %q，期望 unset（-text）——"+
				"没有这条，autocrlf=true 的机器上检出时换行会被改掉，验签必失败", p, got)
		}
	}

	// ② 真的取一遍：已入库的每一个发布产物，经 autocrlf=true 检出后的字节
	//    必须与索引里那份完全一致。少一个字节都不行——签名不认「差不多」。
	files := tracked(t, root, "release-artifacts")
	if len(files) == 0 {
		t.Skip("release-artifacts 下没有入库文件：字节判据没有样本可验（规则判据已在 ① 跑过）")
	}
	for _, rel := range files {
		want := gitOut(t, root, nil, "cat-file", "blob", ":"+rel)
		got := checkoutBytes(t, root, rel)
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 经 core.autocrlf=true 检出后字节变了：索引 %d 字节 / 检出 %d 字节"+
				"（CRLF 数 %d）——验签会失败，而报错只会说「签名不匹配」",
				rel, len(want), len(got), bytes.Count(got, []byte("\r\n")))
		}
	}
}

// checkAttr 问 git：这个路径按当前属性规则会怎么处理 text。
func checkAttr(t *testing.T, root, path string) string {
	t.Helper()
	out := string(gitOut(t, root, nil, "check-attr", "text", "--", path))
	// 输出形如 `<path>: text: unset`
	i := strings.LastIndex(out, ": text: ")
	if i < 0 {
		t.Fatalf("check-attr 输出不像预期：%q", out)
	}
	return strings.TrimSpace(out[i+len(": text: "):])
}

// checkoutBytes 用 checkout-index 把文件按**检出形态**取到临时位置再读。
//
// 为什么不用工作区里那份：工作区可能已经是好的（属性加过之后重取过），
// 而缺陷发生在「别人 clone 出来」的那一刻。--temp 让 git 现场按当前
// core.autocrlf 生成一份，得到的正是别人 clone 时会拿到的东西。
func checkoutBytes(t *testing.T, root, path string) []byte {
	t.Helper()
	out := string(gitOut(t, root, []string{"-c", "core.autocrlf=true"},
		"checkout-index", "-f", "--temp", "--", path))
	// 输出形如 `.merge_file_XXXX\t<path>`
	fields := strings.SplitN(strings.TrimSpace(out), "\t", 2)
	if len(fields) != 2 {
		t.Fatalf("checkout-index 输出不像预期：%q", out)
	}
	tmp := filepath.Join(root, fields[0])
	defer func() { _ = os.Remove(tmp) }()
	b, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatalf("读取出内容失败（%s）：%v", tmp, err)
	}
	return b
}

// tracked 列出某个前缀下已入库的文件（相对仓库根，用正斜杠）。
func tracked(t *testing.T, root, prefix string) []string {
	t.Helper()
	out := strings.TrimSpace(string(gitOut(t, root, nil, "ls-files", "--", prefix)))
	if out == "" {
		return nil
	}
	lines := strings.Split(out, "\n")
	for i := range lines {
		lines[i] = strings.ReplaceAll(strings.TrimSpace(lines[i]), "\\", "/")
	}
	return lines
}

// gitOut 跑一条 git 命令并返回原始字节（**不转 CRLF**：判据比的就是字节）。
func gitOut(t *testing.T, dir string, cfg []string, args ...string) []byte {
	t.Helper()
	full := append(append([]string{}, cfg...), args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s 失败：%v（%s）", strings.Join(full, " "), err, stderr.String())
	}
	return out
}

// isGitWorkTree 判断这是不是一个 git 工作树（源码包、CI 的裸拷贝里没有 .git）。
func isGitWorkTree(t *testing.T, root string) bool {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = root
	return cmd.Run() == nil
}

// repoRoot 从当前包目录向上找带 .git 的那一级（模块根是 aei/，仓库根在它上面）。
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("取工作目录失败：%v", err)
	}
	for {
		if st, err := os.Stat(filepath.Join(dir, ".git")); err == nil && st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("向上找不到仓库根（.git）：跳过发布产物字节判据")
		}
		dir = parent
	}
}
