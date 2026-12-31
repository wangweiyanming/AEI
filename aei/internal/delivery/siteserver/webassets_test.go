package siteserver

import (
	"io/fs"
	"strings"
	"testing"
)

// 内嵌的前端产物必须是「当前 Lite 源码建出来的那一份」。
//
// 针用界面词条键：新界面必须带齐四页 + 管理台四页用到的键，而已删页面的
// 词条必须不在产物里（词表已随页面裁剪）。漏了 `make console`/复制 dist
// 或旧产物残留，这条必红。
func TestEmbeddedConsoleCarriesLitePages(t *testing.T) {
	js, err := consoleBundle()
	if err != nil {
		t.Fatalf("读内嵌前端产物失败：%v", err)
	}

	want := []string{
		// 三链路四页：创建 Agent / 经验录入 / 经验萃取 / 工作台问答
		"portal.nav.create",
		"portal.nav.experience",
		"portal.nav.distill",
		"wbp.nav.ask",
		"portal.create.intro",
		"portal.create.waiting",
		"portal.create.unknown_outcome",
		"wbp.ask.question",
		// 管理台：健康 / Agent 管理 / 服务配置 / 存储
		"admin.nav.health",
		"admin.nav.agents",
		"admin.nav.services",
		"admin.nav.storage",
		"admin.shell.eyebrow",
		"admin.shell.desc.services",
		"admin.health.state.healthy",
		"admin.health.intro",
		"admin.pools.title",
		"admin.pools.voice_hint",
		"admin.services.reason_hint",
		// 通用错误处理与状态词
		"HTTP-0-TIMEOUT",
		"HTTP-0-CANCELLED",
		"portal.state.active",
		"wbp.state.succeeded",
	}
	for _, key := range want {
		if !strings.Contains(js, key) {
			t.Errorf("内嵌产物里没有 %q：前端改了但没重新构建内嵌（make console / 复制 dist）", key)
		}
	}

	// 已删除页面的词条不该再随包出门（词表已裁剪，残留说明用了旧产物或旧词表）。
	gone := []string{
		"admin.sensors.col_signing",
		"admin.nav.audit",
		"admin.nav.params",
		"portal.doc.search_approx",
		"portal.portability",
		"wbp.nav.tasks",
		"portal.create.skip_one",
		"admin.models.infer_params",
		"admin.nav.models",
		"admin.models.provider_kind",
		"admin.models.providers_title",
	}
	for _, key := range gone {
		if strings.Contains(js, key) {
			t.Errorf("内嵌产物仍带 %q：这是已删除页面的词条（旧产物或旧词表残留）", key)
		}
	}
}

// consoleBundle 拼出内嵌的全部 JS（多 chunk 时逐个都看）。
func consoleBundle() (string, error) {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".js") {
			return nil
		}
		data, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		b.Write(data)
		return nil
	})
	return b.String(), err
}
