package main

// doctor 的「本地经验包」摘要行。
//
// 摘要要能回答一件事：**我放进去的那个归档，签名过没过**。让部署方去翻
// `--json` 才好判断，这一行就没做完。

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/boot"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
)

func TestLocalPkgDigestMarksArchiveAndSignature(t *testing.T) {
	loaded := []boot.LocalPkgEntry{
		{Ref: pkg.PackageRef{Domain: "finance", Name: "plain", Version: "1.0"},
			Format: "json", SHA256: "aaaaaaaaaaaaaaaaaaaa"},
		{Ref: pkg.PackageRef{Domain: "finance", Name: "packed", Version: "1.0"},
			Format: "zip", SHA256: "bbbbbbbbbbbbbbbbbbbb"},
		{Ref: pkg.PackageRef{Domain: "finance", Name: "signed", Version: "1.0"},
			Format: "zip", SHA256: "cccccccccccccccccccc", Signed: true},
	}
	got := localPkgDigest(loaded)
	for _, want := range []string{
		"finance/plain@1.0 aaaaaaaaaaaa",          // 单文件：不加标记（多说一句都是噪音）
		"finance/packed@1.0 bbbbbbbbbbbb[归档]",     // 归档但没签名
		"finance/signed@1.0 cccccccccccc[归档,已签名]", // 归档且验过
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("摘要里缺 %q：%s", want, got)
		}
	}
}
