package userportal

import (
	"testing"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
)

// TestRefSafeDomain 领域名洗成包 ref 的一段后必须能被 C11 ParseRef 接受。
//
// 现场（2026-12-21 真机）：未命名助手的显示名「未命名 · 12/21 14:11」被
// 预填成 domain，拼出的 ref 因含 `/` 被切成三段，萃取直接 PKG-400-005。
// 真人不会按机器语法起名，清洗放在拼 ref 这一层，归属校验仍用原始 domain。
func TestRefSafeDomain(t *testing.T) {
	cases := []struct {
		name   string
		domain string
		want   string
	}{
		{"合法领域名原样", "设备运维", "设备运维"},
		{"含斜杠的未命名助手名", "未命名 · 12/21 14:11", "未命名 · 12-21 14:11"},
		{"含 @ ", "A@B", "A-B"},
		{"首尾空格", "  设备运维  ", "设备运维"},
		{"斜杠与 @ 混合", "a/b@c", "a-b-c"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := refSafeDomain(c.domain); got != c.want {
				t.Fatalf("refSafeDomain(%q) = %q，期望 %q", c.domain, got, c.want)
			}
		})
	}
}

// TestDistillTargetIsParseable 拼出的目标 ref 必须能被 ParseRef 解析回
// domain + name 两段——这是清洗的最终目的，防止以后改拼法又漏掉分隔符。
func TestDistillTargetIsParseable(t *testing.T) {
	s := &Service{distillPackage: "experience"}
	for _, domain := range []string{"设备运维", "未命名 · 12/21 14:11", "a/b@c", "P1P2验收助手"} {
		target := s.distillTarget(domain)
		ref, err := pkg.ParseRef(target)
		if err != nil {
			t.Fatalf("domain %q 拼出 %q 无法解析：%v", domain, target, err)
		}
		if ref.Name != "experience" {
			t.Fatalf("domain %q 拼出名 %q，期望 experience", domain, ref.Name)
		}
		if ref.Domain != refSafeDomain(domain) {
			t.Fatalf("domain %q 解析回 %q，期望清洗值 %q", domain, ref.Domain, refSafeDomain(domain))
		}
	}
}

// TestDistillTargetNoPackage 包名未配置（部署没开萃取）时回空，不拼半个引用。
func TestDistillTargetNoPackage(t *testing.T) {
	s := &Service{}
	if got := s.distillTarget("设备运维"); got != "" {
		t.Fatalf("未配置包名应回空，实得 %q", got)
	}
}
