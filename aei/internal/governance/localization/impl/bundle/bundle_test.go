package bundle

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	contract "github.com/aei/aei/internal/governance/localization/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// openMini 打开 testdata/mini 这套确定性的迷你资源包。
func openMini(t *testing.T) *Service {
	t.Helper()
	s, err := Open(os.DirFS("testdata/mini"), nil)
	if err != nil {
		t.Fatalf("加载 mini 资源包失败：%v", err)
	}
	return s
}

// codeOf 取出契约错误码。
func codeOf(t *testing.T, err error) string {
	t.Helper()
	e, ok := aerrors.As(err)
	if !ok {
		t.Fatalf("期望 AEI 契约错误，实际 %v", err)
	}
	return string(e.Code)
}

func TestTSimpleHit(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	got, err := s.T(ctx, contract.TRequest{Key: "common.ok", Locale: "en"})
	if err != nil {
		t.Fatalf("取词失败：%v", err)
	}
	if got.Text != "OK" || !got.Hit || got.FallbackUsed {
		t.Fatalf("命中结果不符：%#v", got)
	}
	if got.Locale != "en" {
		t.Errorf("Locale 应为 en，实际 %s", got.Locale)
	}
}

// TestTFallsBackToDefault 验证缺词回退：**绝不返回空串或键名**。
func TestTFallsBackToDefault(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	// only.zh 只在简体中文里有；英文包里没有。
	got, err := s.T(ctx, contract.TRequest{Key: "only.zh", Locale: "en"})
	if err != nil {
		t.Fatalf("应回退而不是报错：%v", err)
	}
	if got.Text == "" || got.Text == "only.zh" {
		t.Fatalf("缺词时绝不能返回空串或键名，实得 %q", got.Text)
	}
	if got.Hit {
		t.Error("回退时 Hit 必须为 false——否则缺词就永远看不见了")
	}
	if !got.FallbackUsed {
		t.Error("回退时 FallbackUsed 必须为 true")
	}
	if got.Locale != contract.DefaultLocale {
		t.Errorf("应回退到 %s，实际 %s", contract.DefaultLocale, got.Locale)
	}
}

// TestTNotFoundEverywhere 验证回退链全空时报错（而不是返回键名）。
func TestTNotFoundEverywhere(t *testing.T) {
	s := openMini(t)
	_, err := s.T(context.Background(), contract.TRequest{Key: "no.such.key", Locale: "en"})
	if got := codeOf(t, err); got != string(contract.ErrBundleNotFound.Code) {
		t.Fatalf("应报 %s，实际 %s", contract.ErrBundleNotFound.Code, got)
	}
	// 缺词应被记下来（要被看见的债）。
	miss := s.MissingKeys()
	if len(miss) != 1 || miss[0] != "no.such.key" {
		t.Errorf("缺词记账不符：%v", miss)
	}
}

// TestTPluralSelection 验证 CLDR 复数：英语 1 与 2 取不同档，中文只有一档。
func TestTPluralSelection(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	one, err := s.T(ctx, contract.TRequest{Key: "agent.count", Locale: "en", Args: map[string]any{"count": 1}})
	if err != nil {
		t.Fatalf("取词失败：%v", err)
	}
	if one.Text != "1 Agent" {
		t.Errorf("英语 count=1 应走 one 档，实际 %q", one.Text)
	}
	many, err := s.T(ctx, contract.TRequest{Key: "agent.count", Locale: "en", Args: map[string]any{"count": 5}})
	if err != nil {
		t.Fatalf("取词失败：%v", err)
	}
	if many.Text != "5 Agents" {
		t.Errorf("英语 count=5 应走 other 档，实际 %q", many.Text)
	}
	zh, err := s.T(ctx, contract.TRequest{Key: "agent.count", Locale: "zh-Hans", Args: map[string]any{"count": 5}})
	if err != nil {
		t.Fatalf("取词失败：%v", err)
	}
	if zh.Text != "5 个 Agent" {
		t.Errorf("中文应始终走 other 档，实际 %q", zh.Text)
	}
}

// TestTPlaceholderMismatch 验证占位符与 args 不匹配报 I18N-400-003。
//
// 这是**刻意的严格**：缺参数时把 `{name}` 原样显示给用户，
// 是"看起来能跑但明显没做完"，不如立刻报错让人去修。
func TestTPlaceholderMismatch(t *testing.T) {
	s := openMini(t)
	_, err := s.T(context.Background(), contract.TRequest{Key: "greeting", Locale: "en"})
	if got := codeOf(t, err); got != string(contract.ErrBadLocale.Code) {
		t.Fatalf("缺占位符参数应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	ok, err := s.T(context.Background(), contract.TRequest{Key: "greeting", Locale: "en", Args: map[string]any{"name": "Ada"}})
	if err != nil {
		t.Fatalf("提供参数后应成功：%v", err)
	}
	if ok.Text != "Hello, Ada" {
		t.Errorf("占位符替换不符：%q", ok.Text)
	}
	// 多传参数不算错——模板演进时调用方可能还没来得及清理。
	if _, err := s.T(context.Background(), contract.TRequest{
		Key: "greeting", Locale: "en", Args: map[string]any{"name": "Ada", "extra": 1},
	}); err != nil {
		t.Errorf("多余参数不应报错：%v", err)
	}
}

func TestTRejectsBadInput(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	if got := codeOf(t, mustErr(s.T(ctx, contract.TRequest{Key: ""}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("空键应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErr(s.T(ctx, contract.TRequest{Key: "common.ok", Locale: "not a locale"}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("非法 locale 应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErr(s.T(ctx, contract.TRequest{Key: strings.Repeat("k", contract.MaxKeyLength+1)}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("超长键应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
}

// mustErr 丢弃结果只留错误，便于在断言里内联使用。
func mustErr(_ contract.TResult, err error) error { return err }

// TestResolvePriority 验证协商优先级：用户偏好 > 租户默认 > Accept-Language > 系统默认。
func TestResolvePriority(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	cases := []struct {
		name string
		req  contract.ResolveRequest
		want string
	}{
		{"用户偏好最高", contract.ResolveRequest{
			UserPref: "en", TenantDefault: "zh-Hans", AcceptLanguage: "zh-Hans",
		}, "en"},
		{"用户偏好非法时退到租户默认", contract.ResolveRequest{
			UserPref: "xx-YY", TenantDefault: "en",
		}, "en"},
		{"都没有时看 Accept-Language", contract.ResolveRequest{
			AcceptLanguage: "en-US,en;q=0.9,zh;q=0.8",
		}, "en"},
		{"Accept-Language 的 q 值生效", contract.ResolveRequest{
			AcceptLanguage: "en;q=0.3,zh-Hans;q=0.9",
		}, "zh-Hans"},
		{"主语言映射到默认", contract.ResolveRequest{AcceptLanguage: "zh"}, "zh-Hans"},
		{"全空落到系统默认", contract.ResolveRequest{}, contract.DefaultLocale},
		{"无法匹配时也回系统默认", contract.ResolveRequest{AcceptLanguage: "de-DE"}, contract.DefaultLocale},
	}
	for _, c := range cases {
		got, err := s.Resolve(ctx, c.req)
		if err != nil {
			t.Errorf("%s：不应返回错误：%v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s：期望 %s，实际 %s", c.name, c.want, got)
		}
	}
}

func TestListLocales(t *testing.T) {
	s := openMini(t)
	metas, err := s.ListLocales(context.Background())
	if err != nil {
		t.Fatalf("列举语言失败：%v", err)
	}
	if len(metas) != 2 {
		t.Fatalf("应有 2 门语言，实际 %d", len(metas))
	}
	byCode := map[string]contract.LocaleMeta{}
	for _, m := range metas {
		byCode[m.Code] = m
	}
	if m := byCode["zh-Hans"]; m.Coverage != 1.0 || m.Status != contract.StatusActive {
		t.Errorf("默认语言覆盖度应为 1、状态 active，实际 %#v", m)
	}
	// en 缺 only.zh 一条，覆盖度应为实测值而不是 manifest 里手写的 1.0。
	en := byCode["en"]
	if en.Coverage >= 1.0 {
		t.Errorf("en 缺词，覆盖度应小于 1，实际 %.3f", en.Coverage)
	}
	if en.Name != "English" {
		t.Errorf("名称应取自 manifest，实际 %q", en.Name)
	}
}

// TestReload 验证热重载：checksum 正确时生效，错误时沿用上一版。
func TestReload(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	sum, err := BundleChecksum(os.DirFS("testdata/mini"), "zh-Hans")
	if err != nil {
		t.Fatalf("计算 checksum 失败：%v", err)
	}
	info, err := s.Reload(ctx, contract.ReloadRequest{BundleRef: "zh-Hans", Checksum: sum})
	if err != nil {
		t.Fatalf("重载应成功：%v", err)
	}
	if info.Locale != "zh-Hans" || info.Entries == 0 {
		t.Fatalf("重载结果不符：%#v", info)
	}

	// checksum 不符：拒绝并**沿用上一版**——界面不得因此不可用。
	_, err = s.Reload(ctx, contract.ReloadRequest{BundleRef: "zh-Hans", Checksum: "deadbeef"})
	if got := codeOf(t, err); got != string(contract.ErrBundleInvalid.Code) {
		t.Fatalf("checksum 不符应报 %s，实际 %s", contract.ErrBundleInvalid.Code, got)
	}
	if _, err := s.T(ctx, contract.TRequest{Key: "common.ok", Locale: "zh-Hans"}); err != nil {
		t.Fatalf("checksum 失败后旧版本应仍可用：%v", err)
	}
}

func TestReloadRejectsBadRef(t *testing.T) {
	s := openMini(t)
	if got := codeOf(t, mustErrReload(s.Reload(context.Background(), contract.ReloadRequest{}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("空 bundle_ref 应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	if got := codeOf(t, mustErrReload(s.Reload(context.Background(), contract.ReloadRequest{BundleRef: "zh-Hans"}))); got != string(contract.ErrBundleInvalid.Code) {
		t.Errorf("缺 checksum 应报 %s，实际 %s", contract.ErrBundleInvalid.Code, got)
	}
}

func mustErrReload(_ contract.BundleInfo, err error) error { return err }

// TestOpenRejectsBadBundles 覆盖四类结构校验失败。
//
// 加载阶段就拒绝，而不是等到取词时才炸——6.13.1 要求"启动时载入并做结构校验"。
func TestOpenRejectsBadBundles(t *testing.T) {
	cases := map[string]string{
		"bad-manifest": "缺 default_locale",
		"bad-entry":    "词条值是数字而非字符串/复数对象",
		"bad-plural":   "复数对象缺 other 类别",
		"bad-key":      "键含大写字母",
	}
	for dir, why := range cases {
		if _, err := Open(os.DirFS("testdata/"+dir), nil); err == nil {
			t.Errorf("%s（%s）应加载失败", dir, why)
			continue
		} else if got := codeOf(t, err); got != string(contract.ErrBundleInvalid.Code) {
			t.Errorf("%s 应报 %s，实际 %s", dir, contract.ErrBundleInvalid.Code, got)
		}
	}
}

// TestHealth 验证三态。
//
// 两个资源包分别对应两种状态：
//   - aligned：各语言键完全对齐 → healthy
//   - mini：en 少一条 only.zh → **开局就是 degraded**（缺词是真实存在的债，
//     不该等到运行期才发现；这也正是 Health 该说话的地方）
func TestHealth(t *testing.T) {
	s, err := Open(os.DirFS("testdata/aligned"), nil)
	if err != nil {
		t.Fatalf("加载 aligned 失败：%v", err)
	}
	if rep := s.Health(); rep.Status != health.Healthy {
		t.Fatalf("键对齐时应为 healthy，实际 %s（%s）", rep.Status, rep.Reason)
	}

	// mini 的 en 缺词 → degraded，且运行期新增缺词仍是 degraded。
	m := openMini(t)
	if rep := m.Health(); rep.Status != health.Degraded {
		t.Fatalf("存在缺词应为 degraded，实际 %s", rep.Status)
	}
	_, _ = m.T(context.Background(), contract.TRequest{Key: "missing.key"})
	if rep := m.Health(); rep.Status != health.Degraded {
		t.Fatalf("新增缺词后仍应为 degraded，实际 %s", rep.Status)
	}
}

// TestHealthDownWhenDefaultMissing 验证默认语言包缺失时判 down。
//
// down 的判据只有一条：系统**没法说话了**。缺词是 degraded，缺默认语言是 down。
func TestHealthDownWhenDefaultMissing(t *testing.T) {
	s := openMini(t)
	// 直接摘掉默认语言包，模拟"加载后又被破坏"的极端情形。
	s.mu.Lock()
	delete(s.bundles, contract.DefaultLocale)
	s.mu.Unlock()
	if rep := s.Health(); rep.Status != health.Down {
		t.Fatalf("默认语言包缺失应判 down，实际 %s", rep.Status)
	}
}

// TestConcurrentT 是取词路径的并发安全验证（配合 -race 跑）。
//
// 取词在界面渲染的热路径上，必然被并发调用；缺词记账若在读锁下写 map 就是数据竞争。
func TestConcurrentT(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := s.T(ctx, contract.TRequest{Key: "common.ok", Locale: "en"}); err != nil {
					t.Errorf("并发取词失败：%v", err)
					return
				}
				// 混入缺词，压一压记账路径。
				_, _ = s.T(ctx, contract.TRequest{Key: "miss.key", Locale: "en"})
			}
		}(i)
	}
	wg.Wait()
	if miss := s.MissingKeys(); len(miss) != 1 {
		t.Errorf("并发下缺词应只记一条，实际 %v", miss)
	}
}

var _ = errors.New
var _ = time.Second
