package bundle

// 本文件补齐"失败路径与边界分支"的空白，不对应新的功能。
//
// 为什么不塞进 bundle_test.go / format_test.go：那两个文件讲的是**行为**（取词、协商、重载、
// 格式化各自在正常路径上应当怎样），本文件讲的是**校验**（坏输入必须被拒绝、坏资源必须被拦下）。
// 两者混在一起会让"这段测试在证明什么"变得难以判读。
//
// 覆盖面之所以重要：C29 属 L0，门禁要求 >= 90%。而这些分支恰恰是"资源包被人改坏了"
// 时唯一能兜住的代码——它们不被测到，等于 6.13.1 要求的"启动时载入并做结构校验"
// 只写在纸上。

import (
	"context"
	stderrors "errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	contract "github.com/aei/aei/internal/governance/localization/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// errorDetail 取出契约错误里某个 details 键的字符串形态。
func errorDetail(err error, key string) (string, bool) {
	e, ok := aerrors.As(err)
	if !ok || e.Details == nil {
		return "", false
	}
	v, ok := e.Details[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// ---------------------------------------------------------------- FS 帮手

// miniMap 把 testdata/mini 整包读进内存 FS，便于逐项改造后验证校验逻辑。
//
// 为什么复制而不是直接改 testdata：内存 FS 让"改坏一份资源再断言被拒"变成
// 一次函数调用，不必为每个变体落一份 testdata 目录，也不会让磁盘上出现
// 一堆"故意坏掉"的资源包被别的测试误用。
func miniMap(t *testing.T) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	const root = "testdata/mini"
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = &fstest.MapFile{Data: b}
		return nil
	})
	if err != nil {
		t.Fatalf("读取 mini 资源包失败：%v", err)
	}
	return out
}

// swapFS 是可在测试中途替换内容的 FS，用来模拟"服务已经跑起来，资源文件随后被改坏"。
//
// 这是热重载唯一无法用静态 testdata 测到的场景：Open 必须成功（否则服务根本起不来），
// 而 Reload 必须失败。二者面对的是同一份目录的不同时刻。
type swapFS struct {
	mu sync.RWMutex
	m  fstest.MapFS
}

func (f *swapFS) Open(name string) (fs.File, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.m.Open(name)
}

func (f *swapFS) set(name string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[name] = &fstest.MapFile{Data: data}
}

func (f *swapFS) del(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.m, name)
}

// oneFile 构造只有一个文件的 FS，用于单独测某个校验函数。
func oneFile(name, body string) fstest.MapFS {
	return fstest.MapFS{name: &fstest.MapFile{Data: []byte(body)}}
}

// ---------------------------------------------------------------- 参数渲染

// namedThing 实现 fmt.Stringer，用来验证 formatArg 走 Stringer 分支。
type namedThing struct{ Name string }

func (n namedThing) String() string { return "thing:" + n.Name }

// TestFormatArgAllBranches 逐类型验证参数渲染。
//
// 为什么要逐类型过一遍：Args 是 `map[string]any`，调用方什么类型都可能塞进来
// （从 JSON 解码得到的是 float64，从业务结构体拿到的可能是 int64）。
// 少一个 case 不会编译失败，只会在某个界面上把 "1234" 显示成 "%!d(int64=1234)"。
func TestFormatArgAllBranches(t *testing.T) {
	boom := stderrors.New("boom")
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"nil 渲染成空串", nil, ""},
		{"字符串原样", "文本", "文本"},
		{"true", true, "true"},
		{"false", false, "false"},
		{"int", int(-1), "-1"},
		{"int8", int8(-8), "-8"},
		{"int16", int16(-16), "-16"},
		{"int32", int32(-32), "-32"},
		{"int64", int64(-64), "-64"},
		{"uint", uint(11), "11"},
		{"uint64", uint64(64), "64"},
		{"float32", float32(1.5), "1.5"},
		{"float64 整数不带小数点", float64(2), "2"},
		{"Stringer", namedThing{Name: "a"}, "thing:a"},
		{"error", boom, "boom"},
		{"其余退回 Sprint", struct{ A int }{A: 7}, "{7}"},
	}
	for _, c := range cases {
		if got := formatArg(c.in, "en"); got != c.want {
			t.Errorf("%s：formatArg(%#v)=%q，期望 %q", c.name, c.in, got, c.want)
		}
	}
}

// TestArgAsFloatBranches 验证整型/浮点都能当作复数计数量。
func TestArgAsFloatBranches(t *testing.T) {
	cases := []struct {
		in   any
		want float64
	}{
		{int(1), 1}, {int8(2), 2}, {int16(3), 3}, {int32(4), 4}, {int64(5), 5},
		{uint(6), 6}, {uint32(7), 7}, {uint64(8), 8},
		{float32(9.5), 9.5}, {float64(10.5), 10.5},
	}
	for _, c := range cases {
		got, ok := argAsFloat(c.in)
		if !ok || got != c.want {
			t.Errorf("argAsFloat(%#v)=(%v,%v)，期望 (%v,true)", c.in, got, ok, c.want)
		}
	}
	// 非数值（含字符串 "1"）不算计数量：字符串形态的 count 说明调用方把
	// 数字当成了展示文本，此时按文本处理，不要偷偷参与复数选择。
	for _, bad := range []any{nil, "1", true, struct{}{}} {
		if _, ok := argAsFloat(bad); ok {
			t.Errorf("argAsFloat(%#v) 应为 false", bad)
		}
	}
}

// TestAsFloatRejectsNonFinite 验证 NaN / Inf 被拒。
//
// 为什么必须拒：两者参与复数选择会得到无意义结果，参与金额格式化会输出 "NaN"，
// 而 "NaN" 一旦进了对账报表就是事故。
func TestAsFloatRejectsNonFinite(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, ok := asFloat(v); ok {
			t.Errorf("asFloat(%v) 应为 false", v)
		}
	}
	if v, ok := asFloat(float64(3.25)); !ok || v != 3.25 {
		t.Errorf("正常浮点应通过，实际 (%v,%v)", v, ok)
	}
	if _, ok := asFloat("3.25"); ok {
		t.Error("字符串不应被 asFloat 接受（应由 formatNumber 的字符串分支处理）")
	}
}

// TestAsTimeBranches 验证时间入参的三种形态。
func TestAsTimeBranches(t *testing.T) {
	now := time.Date(2026, 10, 27, 9, 30, 0, 0, time.UTC)
	if v, ok := asTime(now); !ok || !v.Equal(now) {
		t.Errorf("time.Time 应通过，实际 (%v,%v)", v, ok)
	}
	if v, ok := asTime(&now); !ok || !v.Equal(now) {
		t.Errorf("*time.Time 应通过，实际 (%v,%v)", v, ok)
	}
	var nilTime *time.Time
	if _, ok := asTime(nilTime); ok {
		t.Error("nil *time.Time 应为 false（否则解引用会 panic）")
	}
	if _, ok := asTime("2026-10-27"); ok {
		t.Error("字符串不应被 asTime 接受")
	}
}

// ---------------------------------------------------------------- 复数选档

// TestPickTemplateFallsBackToOther 验证"该语言缺这一档时退到 other"。
func TestPickTemplateFallsBackToOther(t *testing.T) {
	// 俄语 3 走 few，但词条只写了 one / other。
	e := Entry{plural: map[string]string{"one": "{count} файл", "other": "{count} файлов"}}
	got, err := render(renderRequest{
		entry: e, locale: "ru", args: map[string]any{"count": 3},
		countVal: 3, hasCount: true,
	})
	if err != nil {
		t.Fatalf("缺档应退到 other 而不是报错：%v", err)
	}
	if got != "3 файлов" {
		t.Errorf("应取 other 档，实际 %q", got)
	}
}

// TestPickTemplateErrorsWithoutOther 验证连 other 都没有时明确报错。
//
// other 是 CLDR 规定所有语言的兜底档；缺了它，某些数值下该词条必然无文本可用。
// 正常情况下加载阶段就会拒绝（UnmarshalJSON 校验），这里是第二道闸。
func TestPickTemplateErrorsWithoutOther(t *testing.T) {
	e := Entry{plural: map[string]string{"one": "x"}}
	_, err := render(renderRequest{entry: e, locale: "ru", countVal: 3, hasCount: true})
	if got := codeOf(t, err); got != string(contract.ErrBundleNotFound.Code) {
		t.Errorf("缺 other 应报 %s，实际 %s", contract.ErrBundleNotFound.Code, got)
	}
}

// TestPickTemplateWithoutCountUsesTwoForm 验证没给 count 时按 n=2 选档。
//
// 契约的 Schema 没有独立计数字段，count 只能从 args 里取。调用方忘了传时，
// 给出"复数那档"比崩掉界面更合适——所以这里取 2（阿拉伯语的 two 档）。
func TestPickTemplateWithoutCountUsesTwoForm(t *testing.T) {
	e := Entry{plural: map[string]string{"one": "one", "two": "two", "other": "other"}}
	got, err := render(renderRequest{entry: e, locale: "ar"})
	if err != nil {
		t.Fatalf("未给 count 不应报错：%v", err)
	}
	if got != "two" {
		t.Errorf("未给 count 应按 n=2 选档，实际 %q", got)
	}
}

// ---------------------------------------------------------------- T 的边界

// TestTArgsLimit 验证参数个数上限。
func TestTArgsLimit(t *testing.T) {
	s := openMini(t)
	args := make(map[string]any, contract.MaxArgs+1)
	for i := 0; i <= contract.MaxArgs; i++ {
		args["k"+itoa(i)] = i
	}
	_, err := s.T(context.Background(), contract.TRequest{Key: "common.ok", Args: args})
	if got := codeOf(t, err); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("args 超限应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
}

// TestTRejectsInvalidFallback 验证回退语言非法时立刻报错而不是悄悄忽略。
func TestTRejectsInvalidFallback(t *testing.T) {
	s := openMini(t)
	_, err := s.T(context.Background(), contract.TRequest{Key: "common.ok", Fallback: "not a locale"})
	if got := codeOf(t, err); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("非法 fallback 应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
}

// TestTNilArgsWithPlaceholder 验证"模板要参数但一个都没给"的报错细节。
func TestTNilArgsWithPlaceholder(t *testing.T) {
	s := openMini(t)
	_, err := s.T(context.Background(), contract.TRequest{Key: "greeting", Locale: "zh-Hans"})
	if got := codeOf(t, err); got != string(contract.ErrBadLocale.Code) {
		t.Fatalf("缺参数应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}
	e, ok := errorDetail(err, "missing")
	if !ok || !strings.Contains(e, "name") {
		t.Errorf("错误详情应指出缺哪个占位符，实际 %q（存在=%v）", e, ok)
	}
}

// TestTTreatsNonNumericCountAsText 验证非数值 count 不参与复数选档。
func TestTTreatsNonNumericCountAsText(t *testing.T) {
	s := openMini(t)
	res, err := s.T(context.Background(), contract.TRequest{
		Key: "agent.count", Locale: "zh-Hans", Args: map[string]any{"count": "两"},
	})
	if err != nil {
		t.Fatalf("取词失败：%v", err)
	}
	if !strings.Contains(res.Text, "两") {
		t.Errorf("count 应原样作为文本渲染，实际 %q", res.Text)
	}
}

// ---------------------------------------------------------------- 清单与资源校验

// TestReadManifestRejectsBadShapes 覆盖清单的每一类结构缺陷。
//
// 这些分支存在的理由只有一条：清单写错时，服务必须在启动阶段就拒绝，
// 而不是带着一门"看起来加载了"的语言跑起来，把问题推到某个界面的空白处。
func TestReadManifestRejectsBadShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // 期望错误信息里出现的关键词
	}{
		{"缺 version", `{"default_locale":"zh-Hans","locales":[{"code":"zh-Hans"}]}`, "version"},
		{"缺 default_locale", `{"version":"1","locales":[{"code":"zh-Hans"}]}`, "default_locale"},
		{"default_locale 非法", `{"version":"1","default_locale":"en_US","locales":[{"code":"en_US"}]}`, "BCP 47"},
		{"未登记任何语言", `{"version":"1","default_locale":"zh-Hans","locales":[]}`, "未登记"},
		{"登记项 locale 非法", `{"version":"1","default_locale":"zh-Hans","locales":[{"code":"zh-Hans"},{"code":"1234"}]}`, "不是合法"},
		{"重复登记（大小写不同也算重复）", `{"version":"1","default_locale":"zh-Hans","locales":[{"code":"zh-Hans"},{"code":"ZH-hans"}]}`, "重复"},
		{"default 不在 locales 中", `{"version":"1","default_locale":"ja","locales":[{"code":"zh-Hans"}]}`, "未出现"},
		{"JSON 语法错", `{"version":}`, "解析"},
	}
	for _, c := range cases {
		_, err := readManifest(oneFile(manifestFile, c.body))
		if err == nil {
			t.Errorf("%s：应被拒绝却通过了", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：错误信息应包含 %q，实际 %q", c.name, c.want, err.Error())
		}
	}
}

// TestReadManifestMissingFile 验证清单缺失时的错误。
func TestReadManifestMissingFile(t *testing.T) {
	if _, err := readManifest(fstest.MapFS{}); err == nil {
		t.Fatal("缺 manifest.json 应报错")
	} else if !strings.Contains(err.Error(), "读取") {
		t.Errorf("错误信息应指明读取失败，实际 %q", err)
	}
}

// TestReadDomainRejectsBadShapes 覆盖域文件的每一类缺陷。
func TestReadDomainRejectsBadShapes(t *testing.T) {
	const f = "zh-Hans/ui.json"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"缺 entries", `{"domain":"ui"}`, "entries"},
		{"空键", `{"domain":"ui","entries":{"":"x"}}`, "空键"},
		{"纯空白键", `{"domain":"ui","entries":{"   ":"x"}}`, "空键"},
		{"超长键", `{"domain":"ui","entries":{"` + strings.Repeat("a", contract.MaxKeyLength+1) + `":"x"}}`, "超长"},
		{"大写字母键", `{"domain":"ui","entries":{"Common.Ok":"x"}}`, "分级键"},
		{"连字符键", `{"domain":"ui","entries":{"common-ok":"x"}}`, "分级键"},
		{"连续点键", `{"domain":"ui","entries":{"a..b":"x"}}`, "分级键"},
		{"点开头键", `{"domain":"ui","entries":{".a":"x"}}`, "分级键"},
		{"点结尾键", `{"domain":"ui","entries":{"a.":"x"}}`, "分级键"},
	}
	for _, c := range cases {
		_, err := readDomain(oneFile(f, c.body), "zh-Hans", domainUI)
		if err == nil {
			t.Errorf("%s：应被拒绝却通过了", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：错误信息应包含 %q，实际 %q", c.name, c.want, err.Error())
		}
	}
	if _, err := readDomain(fstest.MapFS{}, "zh-Hans", domainUI); err == nil {
		t.Error("缺域文件应报错")
	}
}

// TestReadFormatsDefaults 验证格式配置缺失时的保守默认。
//
// 为什么给默认而不是拒绝：formats 决定的是"数字怎么摆"，不是"有没有词可用"。
// 因为少配一个 group_size 就把整门语言拒掉，代价远大于收益。
func TestReadFormatsDefaults(t *testing.T) {
	got, err := readFormats(oneFile("zh-Hans/formats.json", `{}`), "zh-Hans")
	if err != nil {
		t.Fatalf("空配置不应报错：%v", err)
	}
	if got.Number.GroupSize != 3 {
		t.Errorf("group_size 缺省应为 3，实际 %d", got.Number.GroupSize)
	}
	if got.Currency.Digits != 2 {
		t.Errorf("digits 缺省应为 2，实际 %d", got.Currency.Digits)
	}

	// 显式 0 是合法值（某些货币确实不带小数），不能被默认值覆盖。
	got, err = readFormats(oneFile("zh-Hans/formats.json",
		`{"number":{"group_size":4},"currency":{"digits":0}}`), "zh-Hans")
	if err != nil {
		t.Fatalf("readFormats 失败：%v", err)
	}
	if got.Number.GroupSize != 4 || got.Currency.Digits != 0 {
		t.Errorf("显式配置应被保留，实际 %#v", got)
	}

	if _, err := readFormats(fstest.MapFS{}, "zh-Hans"); err == nil {
		t.Error("缺 formats.json 应报错")
	}
}

// TestEntryJSONRoundTrip 验证词条的两种形态可往返。
func TestEntryJSONRoundTrip(t *testing.T) {
	var simple Entry
	if err := simple.UnmarshalJSON([]byte(`"确定"`)); err != nil {
		t.Fatalf("解析简单词条失败：%v", err)
	}
	if simple.IsPlural() || simple.Simple() != "确定" || simple.Plural() != nil {
		t.Errorf("简单词条形态不符：%#v", simple)
	}
	b, err := simple.MarshalJSON()
	if err != nil || string(b) != `"确定"` {
		t.Errorf("回写简单词条应为 JSON 字符串，实际 %s（err=%v）", b, err)
	}

	var plural Entry
	if err := plural.UnmarshalJSON([]byte(`{"one":"{count} 个","other":"{count} 个"}`)); err != nil {
		t.Fatalf("解析复数词条失败：%v", err)
	}
	if !plural.IsPlural() || plural.Simple() != "" || len(plural.Plural()) != 2 {
		t.Errorf("复数词条形态不符：%#v", plural)
	}
	b, err = plural.MarshalJSON()
	if err != nil || !strings.Contains(string(b), `"other"`) {
		t.Errorf("回写复数词条应为 JSON 对象，实际 %s（err=%v）", b, err)
	}
}

// TestIsKeyShapeTable 直接盯住分级键的判定边界。
func TestIsKeyShapeTable(t *testing.T) {
	cases := []struct {
		key  string
		want bool
	}{
		{"a", true},
		{"common.ok", true},
		{"agent.count", true},
		{"a_b.c1", true},
		{"", false},
		{"A", false},
		{"a-b", false},
		{".a", false},
		{"a.", false},
		{"a..b", false},
		{"中文", false},
	}
	for _, c := range cases {
		if got := isKeyShape(c.key); got != c.want {
			t.Errorf("isKeyShape(%q)=%v，期望 %v", c.key, got, c.want)
		}
	}
}

// TestBundleChecksumMissingDomainFile 验证指纹计算对缺文件的敏感。
//
// checksum 是"资源被换过没有"的唯一判据；缺文件时若返回空串而不是错误，
// 重载就会退化成"永远校验通过"，热重载的安全性归零。
func TestBundleChecksumMissingDomainFile(t *testing.T) {
	f := miniMap(t)
	delete(f, "en/notify.json")
	if _, err := BundleChecksum(f, "en"); err == nil {
		t.Fatal("缺域文件计算 checksum 应报错")
	}
	// 大小写不同的 locale 写法应算出同一个指纹（规范化后同名目录）。
	sum1, err := BundleChecksum(miniMap(t), "en")
	if err != nil {
		t.Fatalf("计算失败：%v", err)
	}
	sum2, err := BundleChecksum(miniMap(t), "EN")
	if err != nil {
		t.Fatalf("计算失败：%v", err)
	}
	if sum1 != sum2 {
		t.Errorf("同一语言不同写法应算出同一指纹：%s vs %s", sum1, sum2)
	}
}

// ---------------------------------------------------------------- 热重载的失败路径

// TestReloadKeepsPreviousOnBrokenBundle 验证"资源被改坏时沿用上一版"。
//
// 这是契约卡降级语义第 2 条的落地：语言包损坏 → 沿用上一版并告警，
// 界面不得因此不可用。checksum 通过而内容坏掉，是最容易被忽略的一种损坏
// （发布新语言包时漏了一个逗号）；此时服务必须保住旧版本。
func TestReloadKeepsPreviousOnBrokenBundle(t *testing.T) {
	f := &swapFS{m: miniMap(t)}
	s, err := Open(f, nil)
	if err != nil {
		t.Fatalf("首次加载失败：%v", err)
	}
	ctx := context.Background()
	before, err := s.T(ctx, contract.TRequest{Key: "greeting", Locale: "en", Args: map[string]any{"name": "Ada"}})
	if err != nil {
		t.Fatalf("重载前取词失败：%v", err)
	}

	// 把英文界面文件改成坏 JSON——checksum 会跟着变，所以先算再重载，
	// 这样才正好落在"校验通过、内容坏掉"这条路径上。
	f.set("en/ui.json", []byte("{ 这不是合法 JSON"))
	sum, err := BundleChecksum(f, "en")
	if err != nil {
		t.Fatalf("计算 checksum 失败：%v", err)
	}
	_, err = s.Reload(ctx, contract.ReloadRequest{BundleRef: "en", Checksum: sum})
	if got := codeOf(t, err); got != string(contract.ErrBundleInvalid.Code) {
		t.Fatalf("坏包重载应报 %s，实际 %s", contract.ErrBundleInvalid.Code, got)
	}

	after, err := s.T(ctx, contract.TRequest{Key: "greeting", Locale: "en", Args: map[string]any{"name": "Ada"}})
	if err != nil {
		t.Fatalf("重载失败后旧版本应仍可用：%v", err)
	}
	if after.Text != before.Text {
		t.Errorf("重载失败不得改变现有文本：%q -> %q", before.Text, after.Text)
	}
	if s.manifest.Version != "1" {
		t.Errorf("重载失败应回滚清单，实际版本 %q", s.manifest.Version)
	}
}

// TestReloadFailsWhenManifestBroken 验证清单坏掉时重载被拒。
func TestReloadFailsWhenManifestBroken(t *testing.T) {
	f := &swapFS{m: miniMap(t)}
	s, err := Open(f, nil)
	if err != nil {
		t.Fatalf("首次加载失败：%v", err)
	}
	sum, err := BundleChecksum(f, "en")
	if err != nil {
		t.Fatalf("计算 checksum 失败：%v", err)
	}
	f.del(manifestFile)
	if _, err := s.Reload(context.Background(), contract.ReloadRequest{BundleRef: "en", Checksum: sum}); err == nil {
		t.Fatal("清单缺失时重载应报错")
	} else if got := codeOf(t, err); got != string(contract.ErrBundleInvalid.Code) {
		t.Errorf("应报 %s，实际 %s", contract.ErrBundleInvalid.Code, got)
	}
}

// TestReloadRefusesDefaultDowngrade 验证默认语言包不可降级为 beta（I18N-409-004）。
//
// 默认语言是所有缺词的最终兜底；把它降级，缺词就无处可退。
func TestReloadRefusesDefaultDowngrade(t *testing.T) {
	f := miniMap(t)
	f[manifestFile] = &fstest.MapFile{Data: []byte(`{
  "version": "2",
  "default_locale": "zh-Hans",
  "locales": [
    {"code": "zh-Hans", "name": "简体中文", "status": "beta", "coverage": 1.0},
    {"code": "en", "name": "English", "status": "active", "coverage": 1.0}
  ]
}`)}
	s, err := Open(f, nil)
	if err != nil {
		t.Fatalf("加载失败：%v", err)
	}
	sum, err := BundleChecksum(f, "zh-Hans")
	if err != nil {
		t.Fatalf("计算 checksum 失败：%v", err)
	}
	_, err = s.Reload(context.Background(), contract.ReloadRequest{BundleRef: "zh-Hans", Checksum: sum})
	if got := codeOf(t, err); got != string(contract.ErrDefaultLocked.Code) {
		t.Errorf("默认语言降级应报 %s，实际 %s", contract.ErrDefaultLocked.Code, got)
	}
	// 非默认语言降级是允许的——beta 就是给"翻译还没做完"用的。
	if _, err := s.Reload(context.Background(), contract.ReloadRequest{BundleRef: "en", Checksum: sum0(t, f, "en")}); err != nil {
		t.Errorf("非默认语言重载不应受默认锁约束：%v", err)
	}
}

// sum0 是 sum 的小帮手，让断言行内不必先算后判。
func sum0(t *testing.T, f fs.FS, locale string) string {
	t.Helper()
	s, err := BundleChecksum(f, locale)
	if err != nil {
		t.Fatalf("计算 %s 的 checksum 失败：%v", locale, err)
	}
	return s
}

// ---------------------------------------------------------------- 快照与健康

// TestEntriesAndFormatsOf 验证快照接口的命中与未命中。
func TestEntriesAndFormatsOf(t *testing.T) {
	s := openMini(t)
	entries := s.Entries("zh-hans") // 故意用小写：应被规范化后命中
	if len(entries) == 0 {
		t.Fatal("已加载语言应返回词条快照")
	}
	if _, ok := entries["common.ok"]; !ok {
		t.Error("快照应包含 common.ok")
	}
	if s.Entries("de") != nil {
		t.Error("未加载语言应返回 nil")
	}

	f, ok := s.FormatsOf("zh-Hans")
	if !ok {
		t.Fatal("已加载语言应返回格式配置")
	}
	if f.Number.GroupSize != 3 {
		t.Errorf("格式配置不符：%#v", f)
	}
	if _, ok := s.FormatsOf("de"); ok {
		t.Error("未加载语言应返回 false")
	}
}

// TestMissingKeysLockedBranches 验证"相对默认语言缺词"的两条异常分支。
func TestMissingKeysLockedBranches(t *testing.T) {
	s := openMini(t)
	// 未加载的语言：它缺的就是默认语言的全部键。
	all := s.missingKeysLocked("de")
	def := s.Entries("zh-Hans")
	if len(all) != len(def) {
		t.Errorf("未加载语言应缺全部 %d 个键，实际 %d", len(def), len(all))
	}
	// 缺词清单必须有序，否则每次重载返回的顺序都在变，无法比对。
	for i := 1; i < len(all); i++ {
		if all[i-1] > all[i] {
			t.Fatalf("缺词清单未排序：%v", all)
			break
		}
	}

	// 默认语言自身都未加载：无从比较，返回 nil 而不是把整张表当成"全缺"。
	empty := &Service{manifest: Manifest{DefaultLocale: "zh-Hans", Version: "1"},
		bundles: map[string]*localeBundle{}}
	if got := empty.missingKeysLocked("en"); got != nil {
		t.Errorf("默认语言未加载时应返回 nil，实际 %v", got)
	}
}

// TestItoaNegative 覆盖手工整型转字符串的负数分支。
func TestItoaNegative(t *testing.T) {
	cases := map[int]string{0: "0", 7: "7", 42: "42", -1: "-1", -123: "-123", 1000: "1000"}
	for in, want := range cases {
		if got := itoa(in); got != want {
			t.Errorf("itoa(%d)=%q，期望 %q", in, got, want)
		}
	}
}

// ---------------------------------------------------------------- 格式化的边界

// TestFormatNumberExtraBranches 覆盖数值形态之外的入参与货币摆放。
func TestFormatNumberExtraBranches(t *testing.T) {
	s := openMini(t)
	ctx := context.Background()

	// 十进制字符串：允许前后空格，金额推荐走这条路（不经浮点）。
	got, err := s.Format(ctx, contract.FormatRequest{Value: " -1234.50 ", Kind: contract.FormatNumber, Locale: "en"})
	if err != nil {
		t.Fatalf("十进制字符串应被接受：%v", err)
	}
	if got != "-1,234.50" {
		t.Errorf("应为 -1,234.50，实际 %q", got)
	}

	// 非数值类型（bool）：明确报错，别把 true 格式化成 "true" 混进金额栏。
	if got := codeOf(t, mustErrFormat(s.Format(ctx, contract.FormatRequest{
		Value: true, Kind: contract.FormatNumber, Locale: "en",
	}))); got != string(contract.ErrBadLocale.Code) {
		t.Errorf("非数值应报 %s，实际 %s", contract.ErrBadLocale.Code, got)
	}

	// 未加载的 locale：Format 不做回退（回退是 T 的职责），格式退到保守默认。
	got, err = s.Format(ctx, contract.FormatRequest{Value: 1234, Kind: contract.FormatNumber, Locale: "de"})
	if err != nil {
		t.Fatalf("Format 失败：%v", err)
	}
	if got != "1,234" {
		t.Errorf("未加载 locale 应退到保守默认（逗号千分位），实际 %q", got)
	}
}

// TestFormatCurrencyPositions 覆盖符号放前/放后 × 有无空格四种组合。
//
// 这四种组合在真实语言里都存在（法语 "12,50 €"、日语 "¥1,234"），
// 只测一种就等于只支持一种。
func TestFormatCurrencyPositions(t *testing.T) {
	variants := []struct {
		name     string
		currency string
		want     string
	}{
		{"符号在前不留空格", `{"code":"CNY","symbol":"¥","position":"before","space":false,"digits":2}`, "¥12.50"},
		{"符号在前留空格", `{"code":"CNY","symbol":"¥","position":"before","space":true,"digits":2}`, "¥ 12.50"},
		{"符号在后不留空格", `{"code":"EUR","symbol":"€","position":"after","space":false,"digits":2}`, "12.50€"},
		{"符号在后留空格", `{"code":"EUR","symbol":"€","position":"after","space":true,"digits":2}`, "12.50 €"},
	}
	for _, v := range variants {
		f := miniMap(t)
		f["zh-Hans/formats.json"] = &fstest.MapFile{Data: []byte(
			`{"timezone":"Asia/Shanghai","number":{"group":",","decimal":".","group_size":3},` +
				`"currency":` + v.currency + `}`)}
		s, err := Open(f, nil)
		if err != nil {
			t.Fatalf("%s：加载失败：%v", v.name, err)
		}
		got, err := s.Format(context.Background(), contract.FormatRequest{
			Value: "12.50", Kind: contract.FormatCurrency, Locale: "zh-Hans",
		})
		if err != nil {
			t.Errorf("%s：格式化失败：%v", v.name, err)
			continue
		}
		if got != v.want {
			t.Errorf("%s：期望 %q，实际 %q", v.name, v.want, got)
		}
	}
}

// TestFormatZoneEdgeCases 验证时区呈现的负偏移、半小时偏移与无 IANA 名。
func TestFormatZoneEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		iana   string
		offset int
		locale string
		want   string
	}{
		{"西八区（负偏移不出现双负号）", "America/Los_Angeles", -8 * 3600, "en", "UTC-8 (America/Los_Angeles)"},
		{"半小时偏移（印度）", "Asia/Kolkata", 5*3600 + 1800, "en", "UTC+5:30 (Asia/Kolkata)"},
		{"中文标签", "Asia/Shanghai", 8 * 3600, "zh-Hans", "协调世界时+8 (Asia/Shanghai)"},
		{"繁体同样用中文标签", "", 9 * 3600, "zh-Hant", "协调世界时+9"},
		{"无 IANA 名时不留空括号", "", 0, "en", "UTC+0"},
	}
	for _, c := range cases {
		if got := formatZone(c.iana, c.offset, c.locale); got != c.want {
			t.Errorf("%s：期望 %q，实际 %q", c.name, c.want, got)
		}
	}
}
