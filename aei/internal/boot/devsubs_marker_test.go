package boot

// 判据：开发态替身的**静态门禁**——扫代码里的 `dev*` 记号，验
// 「没有任何一处替身忘了登记」。
//
// 为什么需要它：台账判据只验一个方向——**登记过的都在**。它验不了
// 另一个方向：**代码里新长出来的替身有没有登记**。判据说到底是在比对
// `devSubKeysWithoutDemo` 与 `DevSubstitutes`，两份都是"已经被写下来的东西"，
// 一份新的 `newDevXxx` 两边都不在，于是它一路隐身。当时就把这条盲区
// 记在案（"靠 `newDev*` 构造点的横向扫描，本版没做成静态门禁"），补上。
//
// 上线首跑的结果不是"零发现"，而是**三处**：`c19.checkpoints` /
// `c41.embedder` / `c28.dev-loopback`。三处都在场很久了——一个长得像
// "内部实现细节"（断点 map），一个已经在健康面说了半句（degraded），
// 一个就在发 warn。它们证明的正是这条门禁的价值：
// **散落在日志与健康面的句子不构成清单**，只有一处一处点名的台账才是。
//
// 判据设计上的两个约束（教训 22：误报会耗光信誉）：
//  1. 只扫**类型与函数定义**，不扫常量与调用点——常量名（`devSkillParse`）
//     和局部变量名遍地都是，扫进来就变成噪音；
//  2. 每一处扫到的记号都必须**有定性**：要么写清它替的是谁（台账键），
//     要么写清它为什么不是替身。红的时候直接点名缺哪一处，不要求人去猜。
//
// 已知盲区（写在这里，不假装它不存在）：`c51.dev-tools` 的替身是
// `RegisterBuiltin` 的闭包，没有类型记号可扫，它的键仍由
// `devSubKeysWithoutDemo` 钉住；名字里不带 `dev` 的替身靠定性表里手工补行来覆盖
// 两条都在 `TestDevMarkerLedgerKeysAreReal` 里有对账。

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// devMarker 是一处 `dev*` 记号的定性。
type devMarker struct {
	// Symbol 类型名或函数名（不带括号）。
	Symbol string
	// Key 它替的是谁（台账键）。空表示它不是替身，Why 必填。
	Key string
	// Why 不是替身时的理由（Key 为空时才看）。
	Why string
}

// devMarkers 是全部 dev 记号的定性表。
//
// 新增一处 `dev*` 类型/函数而没在这张表里定性 ⇒ `TestEveryDevSymbolIsClassified` 红。
// 表里指向一个已经删掉的符号 ⇒ 同一条红（表不能腐烂成一份历史清单）。
var devMarkers = []devMarker{
	// ---- 真替身：台账里有键 ----
	{Symbol: "devProvider", Key: "c01.dev-provider"},
	{Symbol: "devProviderSpecs", Key: "c01.dev-provider"},
	{Symbol: "devDistiller", Key: "c01.dev-provider"},
	{Symbol: "devTokenizer", Key: "c03.tokenizer"},

	// ---- 不是替身：写清理由 ----
	{Symbol: "devSubLedger", Why: "台账自身（这份清单的存储），不实现任何组件端口"},
	{Symbol: "devFlowOnce", Why: "降级告警的去重表（同一入口+Agent 只报一次），是告警基础设施"},
	{Symbol: "devMemoryIndex", Why: "派生数据：记忆检索索引（C18），不需要第二份持久化真相"},
	{Symbol: "newDevMemoryIndex", Why: "同上：派生数据，构造器"},
}

// devUnscannableKeys 是"没有类型记号可扫、只能靠键表钉住"的台账键。
// Lite 版没有此类盲区。
var devUnscannableKeys = map[string]string{}

// devDeclRe 抓类型与函数定义的**名字**。方法（`func (x *T) M(`）不在此列：
// 方法名是 `M`，它是不是替身由接收者类型决定，类型自己会被扫到。
var devDeclRe = regexp.MustCompile(`^(?:type|func)\s+([A-Za-z_][A-Za-z0-9_]*)`)

// devPrefixRe 只认 `dev` / `newDev` 后面紧跟**大写**的记号。
// 这条边界不是洁癖：`deviceCapability` / `deviceGuard` / `devicePayload` 全是
// 设备通道的正常类型，用宽松匹配会把它们一起扫进来，然后逼人写一堆
// "这不是替身"的废话——误报耗光信誉，判据就没人看了。
var devPrefixRe = regexp.MustCompile(`^(?:new)?dev[A-Z]`)

// scanDeclarations 扫包内全部非测试源文件，返回「类型/函数名 → 所在文件」。
func scanDeclarations(t *testing.T) map[string]string {
	t.Helper()
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读包目录失败：%v", err)
	}
	out := map[string]string{}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, rerr := os.ReadFile(name)
		if rerr != nil {
			t.Fatalf("读 %s 失败：%v", name, rerr)
		}
		for _, line := range strings.Split(string(b), "\n") {
			m := devDeclRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			out[m[1]] = name
		}
	}
	return out
}

// TestEveryDevSymbolIsClassified 是这条门禁的正向判据：
// 代码里每一个 `dev*` 记号，要么在台账里替着谁，要么说清它为什么不是替身。
func TestEveryDevSymbolIsClassified(t *testing.T) {
	decls := scanDeclarations(t)
	found := map[string]string{}
	for sym, file := range decls {
		if devPrefixRe.MatchString(sym) {
			found[sym] = file
		}
	}
	if len(found) == 0 {
		t.Fatal("一个 dev* 记号都没扫到：扫描规则坏了（这会让下面所有断言空过）")
	}
	declared := map[string]bool{}
	for _, m := range devMarkers {
		declared[m.Symbol] = true
		// 定性必须**说得出口**：有键的指到具体组件，没键的写理由
		if m.Key == "" && strings.TrimSpace(m.Why) == "" {
			t.Errorf("记号 %s 既没有台账键也没有理由：这不是定性，是占位", m.Symbol)
		}
	}
	// 方向一：扫到的必须都定过性（这就是"第 N+1 处忘了登记"的拦截点）
	for sym, file := range found {
		if !declared[sym] {
			t.Errorf("%s 定义了 dev 记号 %s，但 devMarkers 里没有它的定性——"+
				"它是替身就去 noteDevSub 登记并在表里补一行，不是就写清理由", file, sym)
		}
	}
	// 方向二：表里不能指向已经不存在的符号（换实现之后表要跟着删，
	// 否则它会腐烂成一份"历史替身清单"，读的人以为那些还在）
	for sym := range declared {
		if _, ok := decls[sym]; !ok {
			t.Errorf("devMarkers 里的 %s 在代码里已经不存在了：那处替身被换掉了吗？"+
				"换掉了就把这一行删掉，别让表变成历史记录", sym)
		}
	}
}

// TestDevMarkerLedgerKeysAreReal 把定性表和**运行期台账**对账。
//
// 静态表只管"记号有没有说明"，这份管"说明指向的键是否真的存在"：
//   - 表里的每个键都必须出现在装配后的台账里（写了个不存在的键 = 假定性）；
//   - 台账里的每个键都必须有人认领（`devUnscannableKeys` 里的是记在案的盲区）。
func TestDevMarkerLedgerKeysAreReal(t *testing.T) {
	sys, err := New(Config{DataDir: t.TempDir(), SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	t.Cleanup(sys.Close)

	live := map[string]bool{}
	for _, d := range sys.DevSubstitutes() {
		live[d.Key] = true
	}
	claimed := map[string]bool{}
	for _, m := range devMarkers {
		if m.Key == "" {
			continue
		}
		claimed[m.Key] = true
		if !live[m.Key] {
			t.Errorf("定性表把 %s 指到台账键 %s，但这个键在装配后不存在"+
				"（替身换掉了，还是键写错了？）", m.Symbol, m.Key)
		}
	}
	for k := range live {
		if claimed[k] {
			continue
		}
		if _, ok := devUnscannableKeys[k]; ok {
			continue
		}
		t.Errorf("台账键 %s 没有任何记号认领，也不在盲区清单里："+
			"要么在 devMarkers 里指向它，要么在 devUnscannableKeys 里说明为什么扫不到", k)
	}
}
