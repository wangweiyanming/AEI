// C29 多语言与本地化服务契约测试。
//
// 依据 5.19：C29 的接口是 T / Resolve / ListLocales / Reload / Format，
// 全部同步调用；本套用例针对**契约**而非某个实现——换一个资源来源
// （本地目录、对象存储拉取、内嵌副本）都应原样通过。
//
// 用例跑的是**仓库里真实的语言资源包**（i18n/），不是替身：
// 资源本身也是交付物，"代码通过、资源不通"是最常见的漏网之鱼。
package contract

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	aei18n "github.com/aei/aei/i18n"
	localization "github.com/aei/aei/internal/governance/localization/contract"
	bundle "github.com/aei/aei/internal/governance/localization/impl/bundle"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// i18nImpl 是 C29 的一个实现及其来源说明。
type i18nImpl struct {
	name string
	fsys fs.FS
}

// i18nImpls 列出待测实现。
//
// 同一份契约跑两个**资源来源**：磁盘目录与内嵌副本。
// 后者不是"另一个实现"，但它走的是另一条加载路径（embed.FS vs os.DirFS），
// 而安装包恰恰依赖它——不测就等于把"装完之后界面说不出话"留给用户去发现。
func i18nImpls(t *testing.T) []i18nImpl {
	t.Helper()
	dir := filepath.Join(repoRoot(t), "i18n")
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		t.Fatalf("找不到语言资源目录 %s：%v", dir, err)
	}
	return []i18nImpl{
		{name: "disk", fsys: os.DirFS(dir)},
		{name: "embedded", fsys: aei18n.FS},
	}
}

// TestContractI18n 跑 C29 契约套件。
func TestContractI18n(t *testing.T) {
	for _, impl := range i18nImpls(t) {
		impl := impl
		t.Run(impl.name, func(t *testing.T) {
			svc, err := bundle.Open(impl.fsys, nil)
			if err != nil {
				t.Fatalf("加载语言资源失败：%v", err)
			}
			runI18nContract(t, svc, impl.fsys)
		})
	}
}

// runI18nContract 是与实现无关的契约用例集。
func runI18nContract(t *testing.T, svc *bundle.Service, fsys fs.FS) {
	t.Helper()
	ctx := context.Background()

	// ---- 契约：Resolve 协商优先级 ----
	got, err := svc.Resolve(ctx, localization.ResolveRequest{
		UserPref: "en", TenantDefault: "zh-Hant", AcceptLanguage: "zh-Hans",
	})
	if err != nil {
		t.Fatalf("Resolve 不应报错：%v", err)
	}
	if got != "en" {
		t.Errorf("用户偏好应最高优先，实得 %s", got)
	}

	// ---- 契约：ListLocales 覆盖首期三语言 ----
	metas, err := svc.ListLocales(ctx)
	if err != nil {
		t.Fatalf("ListLocales 失败：%v", err)
	}
	codes := make([]string, 0, len(metas))
	for _, m := range metas {
		codes = append(codes, m.Code)
		if m.Name == "" {
			t.Errorf("%s 缺名称", m.Code)
		}
		if m.Coverage < 0 || m.Coverage > 1 {
			t.Errorf("%s 覆盖度越界：%v", m.Code, m.Coverage)
		}
	}
	sort.Strings(codes)
	for _, want := range []string{"en", "zh-Hans", "zh-Hant"} {
		if !containsStr(codes, want) {
			t.Errorf("首期必须内置 %s，实得 %v", want, codes)
		}
	}

	// ---- 契约：T 在三种语言下都能取到词，且**互不相同** ----
	// "互不相同"是关键：三份语言包若内容相同，说明翻译没做，而测试会照样绿。
	texts := map[string]string{}
	for _, loc := range []string{"zh-Hans", "zh-Hant", "en"} {
		r, err := svc.T(ctx, localization.TRequest{Key: "expertise.package.title", Locale: loc})
		if err != nil {
			t.Fatalf("%s 取词失败：%v", loc, err)
		}
		if !r.Hit || r.FallbackUsed {
			t.Errorf("%s 应直接命中，实得 hit=%v fallback=%v（%s）", loc, r.Hit, r.FallbackUsed, r.Text)
		}
		if r.Text == "" {
			t.Errorf("%s 返回空文本——契约禁止", loc)
		}
		texts[loc] = r.Text
	}
	if texts["zh-Hans"] == texts["zh-Hant"] {
		t.Errorf("简体与繁体的该词条完全相同（%q），疑为机械复制", texts["zh-Hans"])
	}
	if texts["en"] == texts["zh-Hans"] {
		t.Errorf("英文与简中完全相同（%q），疑为占位", texts["en"])
	}

	// ---- 契约：缺词回退默认语言并留痕，绝不返回空串或键名 ----
	// 用一个确定不存在的键走回退链，验证最终报错而不是返回键名。
	if _, err := svc.T(ctx, localization.TRequest{Key: "definitely.not.a.key", Locale: "en"}); err == nil {
		t.Error("回退链全空时必须报错，而不是返回键名或空串")
	} else if code := errCode(t, err); code != string(localization.ErrBundleNotFound.Code) {
		t.Errorf("应报 %s，实得 %s", localization.ErrBundleNotFound.Code, code)
	}

	// ---- 契约：复数按 CLDR，不做"加 s" ----
	enOne, err := svc.T(ctx, localization.TRequest{
		Key: "agent.count", Locale: "en", Args: map[string]any{"count": 1},
	})
	if err != nil {
		t.Fatalf("复数取词失败：%v", err)
	}
	enMany, err := svc.T(ctx, localization.TRequest{
		Key: "agent.count", Locale: "en", Args: map[string]any{"count": 3},
	})
	if err != nil {
		t.Fatalf("复数取词失败：%v", err)
	}
	if enOne.Text == enMany.Text {
		t.Errorf("英语 1 与 3 应取不同复数档，实得同一句 %q", enOne.Text)
	}
	zhMany, err := svc.T(ctx, localization.TRequest{
		Key: "agent.count", Locale: "zh-Hans", Args: map[string]any{"count": 3},
	})
	if err != nil {
		t.Fatalf("复数取词失败：%v", err)
	}
	if !strings.Contains(zhMany.Text, "3") {
		t.Errorf("中文复数文本应含计数，实得 %q", zhMany.Text)
	}

	// ---- 契约：Format 四类都能用，且金额不受浮点误差污染 ----
	at := time.Date(2026, 10, 27, 15, 4, 5, 0, time.UTC)
	for _, kind := range []localization.FormatKind{
		localization.FormatDate, localization.FormatTimezone,
	} {
		out, err := svc.Format(ctx, localization.FormatRequest{Value: at, Kind: kind, Locale: "zh-Hans"})
		if err != nil {
			t.Errorf("%s 格式化失败：%v", kind, err)
		}
		if out == "" {
			t.Errorf("%s 返回空", kind)
		}
	}
	for _, kind := range []localization.FormatKind{
		localization.FormatNumber, localization.FormatCurrency,
	} {
		out, err := svc.Format(ctx, localization.FormatRequest{Value: 1234567.891, Kind: kind, Locale: "en"})
		if err != nil {
			t.Errorf("%s 格式化失败：%v", kind, err)
		}
		if !strings.Contains(out, ",") {
			t.Errorf("%s 应含千分位，实得 %q", kind, out)
		}
	}
	// 金额走十进制字符串，避免 0.1+0.2 那类表示误差。
	money, err := svc.Format(ctx, localization.FormatRequest{
		Value: "1234.50", Kind: localization.FormatCurrency, Locale: "zh-Hans",
	})
	if err != nil {
		t.Fatalf("金额格式化失败：%v", err)
	}
	if money != "¥1,234.50" {
		t.Errorf("金额应为 ¥1,234.50，实得 %q", money)
	}

	// ---- 契约：Reload 校验 checksum，不符时沿用上一版 ----
	for _, loc := range []string{"zh-Hans", "zh-Hant", "en"} {
		sum, err := bundle.BundleChecksum(fsys, loc)
		if err != nil {
			t.Fatalf("计算 %s checksum 失败：%v", loc, err)
		}
		if _, err := svc.Reload(ctx, localization.ReloadRequest{BundleRef: loc, Checksum: sum}); err != nil {
			t.Errorf("%s 重载应成功：%v", loc, err)
		}
	}
	if _, err := svc.Reload(ctx, localization.ReloadRequest{
		BundleRef: "zh-Hans", Checksum: "0000000000000000000000000000000000000000000000000000000000000000",
	}); err == nil {
		t.Error("checksum 不符必须拒绝重载")
	} else if code := errCode(t, err); code != string(localization.ErrBundleInvalid.Code) {
		t.Errorf("应报 %s，实得 %s", localization.ErrBundleInvalid.Code, code)
	}
	// 拒绝之后旧版本必须仍然可用——界面不得因一次失败的重载而失语。
	if _, err := svc.T(ctx, localization.TRequest{Key: "common.ok", Locale: "zh-Hans"}); err != nil {
		t.Errorf("重载失败后旧版本应仍可用：%v", err)
	}

	// ---- 契约：健康态 ----
	rep := svc.Health()
	if rep.Status == health.Down {
		t.Errorf("资源完整时不应为 down：%s", rep.Reason)
	}
	if len(rep.Checks) == 0 {
		t.Error("健康报告应至少包含一项检查")
	}
}

// errCode 取出契约错误码，非 AEI 错误直接失败。
func errCode(t *testing.T, err error) string {
	t.Helper()
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望 AEI 契约错误，实际 %v", err)
	}
	return string(e.Code)
}

// containsStr 判断切片是否包含某值。
func containsStr(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
