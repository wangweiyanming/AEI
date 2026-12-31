package contract

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	cre "github.com/aei/aei/internal/interaction/creator/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// agmCode 取错误码字符串。
func agmCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

// detail 取错误详情里的一位（取不到返回空串）。
func detail(err error, key string) string {
	e, ok := perrors.As(err)
	if !ok || e.Details == nil {
		return ""
	}
	if v, ok := e.Details[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// TestAgentErrorCodesAreUniqueAndPrefixed 错误码唯一且带域前缀。
//
// 12 枚 = 契约 5 + 工程 7。工程码存在的理由见各码注释；这里只保证
// 「每一枚都能被点名」——合成一码之后，排障时只剩一句含糊的失败。
func TestAgentErrorCodesAreUniqueAndPrefixed(t *testing.T) {
	all := []error{
		ErrNotFound, ErrBadTransit, ErrInvalidChange, ErrDenied, ErrBadRequest,
		ErrConfirmRequired, ErrStaleVersion, ErrVersionNotFound,
		ErrJobNotFound, ErrPortUnavailable, ErrPurgeFailed, ErrCleanupPartial,
	}
	seen := map[string]bool{}
	for _, e := range all {
		code := agmCode(e)
		if code == "" {
			t.Fatalf("错误码为空：%v", e)
		}
		if !strings.HasPrefix(code, Domain+"-") {
			t.Errorf("错误码 %q 缺少域前缀 %s", code, Domain)
		}
		if seen[code] {
			t.Errorf("错误码重复：%s", code)
		}
		seen[code] = true
	}
	if len(seen) != 12 {
		t.Errorf("应有 12 枚错误码，实得 %d", len(seen))
	}
}

// TestAgentContractCardCodesMatch 契约卡五码与本契约对上号。
//
// 卡面写的是 `AGM-404-001` … `AGM-400-005`，逐一对。
// 这条测试的价值在于：中间三位来自错误类别、末三位来自序号，
// 两处各改一半是最容易发生的走样，而它不会让任何调用方报错，
// 只会让"按码查日志"的人查不到。
func TestAgentContractCardCodesMatch(t *testing.T) {
	want := map[string]error{
		"AGM-404-001": ErrNotFound,
		"AGM-409-002": ErrBadTransit,
		"AGM-422-003": ErrInvalidChange,
		"AGM-403-004": ErrDenied,
		"AGM-400-005": ErrBadRequest,
	}
	for code, e := range want {
		if got := agmCode(e); got != code {
			t.Errorf("期望 %s，实得 %s", code, got)
		}
	}
}

// TestAssemblyKeyCoversEveryVariant 装配键的四种写法都认得出来。
//
// 归一化是必需的：`modulesOrder`（camel）、`modules_order`（snake）、
// `Modules-Order`（kebab）在三种客户端里都常见，若只认其中一种，
// 另外两种就成了一条绕开 5.13 的装配变更通道。
func TestAssemblyKeyCoversEveryVariant(t *testing.T) {
	keys := []string{
		"modules", "modules_order", "modulesOrder", "Modules-Order", "MODULES ORDER",
		"components", "assembly", "assembly_log_ref", "snapshot_ref",
		"flow", "pipeline", "config_layers", "layers",
	}
	for _, k := range keys {
		if !IsAssemblyKey(k) {
			t.Errorf("键 %q 应被判为装配描述", k)
		}
	}
	// 合法的三个字段一个都不能误判——误判的后果是"改个描述都改不了"。
	for _, k := range []string{"name", "description", "config", "reason", "agent_id"} {
		if IsAssemblyKey(k) {
			t.Errorf("键 %q 不该被判为装配描述", k)
		}
	}
}

// TestPatchRejectsAssemblyKeys 补丁里出现装配描述即拒绝。
//
// **这条是包注释第三条边界的执行者**：`encoding/json` 默认静默丢弃未知字段，
// 所以 `{"modules":["llm"]}` 会被解析成一个完全合法的补丁——装配意图悄悄消失，
// 而调用方以为它改了装配。
func TestPatchRejectsAssemblyKeys(t *testing.T) {
	for _, body := range []string{
		`{"modules":["llm"]}`,
		`{"name":"x","components":["C01"]}`,
		`{"description":"d","assembly":{"a":1}}`,
		`{"modules_order":["llm"]}`,
	} {
		var p Patch
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("解析 %s 失败：%v", body, err)
		}
		if len(p.AssemblyKeys()) == 0 {
			t.Fatalf("%s 应抓到装配键", body)
		}
		err := p.Validate()
		if got := agmCode(err); got != "AGM-422-003" {
			t.Errorf("%s 期望 AGM-422-003，实得 %q（err=%v）", body, got, err)
		}
		if detail(err, "keys") == "" {
			t.Errorf("%s 的错误详情应点名被抓到的键", body)
		}
	}
}

// TestPatchAcceptsOnlyTheThreeLegalFields 三个合法字段各自能过、合起来也能过。
//
// `config` 的形状是 **旧C38 的四层结构**（`L1`—`L4`），不是任意 map：
// 一份"任意结构"的配置在本组件里没有任何东西能验证它，而下一个环节（旧C38）
// 又必须拒绝它——于是一个写错了层名的配置会在两个组件之间被丢来丢去。
func TestPatchAcceptsOnlyTheThreeLegalFields(t *testing.T) {
	var p Patch
	body := `{"name":"  客服   助手  ","description":"一句话说明"}`
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(p.AssemblyKeys()) != 0 {
		t.Fatalf("不该抓到装配键：%v", p.AssemblyKeys())
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("合法补丁不该被拒：%v", err)
	}
	if p.Name == nil || NormalizeName(*p.Name) != "客服 助手" {
		t.Fatalf("名称反序列化失败：%v", p.Name)
	}
	if p.Description == nil || *p.Description != "一句话说明" {
		t.Fatalf("描述丢失：%v", p.Description)
	}
}

// TestPatchEmptyIsRejected 空补丁拒绝——"什么都没改"不该被当成一次成功的修改。
func TestPatchEmptyIsRejected(t *testing.T) {
	var p Patch
	if err := json.Unmarshal([]byte(`{}`), &p); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if !p.Empty() {
		t.Fatal("空对象应判为空补丁")
	}
	if got := agmCode(p.Validate()); got != "AGM-400-005" {
		t.Errorf("期望 AGM-400-005，实得 %q", got)
	}
}

// TestPatchNameRejectsBlankAndOverlong 空名与超长名都拒绝。
//
// **超长不截断**（见 `NormalizeName` 注释）：截断会让"存下的名字"与
// "用户输入的名字"不是同一串，而判重恰好落在那串被改过的字上。
func TestPatchNameRejectsBlankAndOverlong(t *testing.T) {
	blank := "   "
	p := Patch{Name: &blank}
	if got := agmCode(p.Validate()); got != "AGM-400-005" {
		t.Errorf("空名期望 AGM-400-005，实得 %q", got)
	}

	long := strings.Repeat("名", MaxNameLength+1)
	p = Patch{Name: &long}
	if got := agmCode(p.Validate()); got != "AGM-400-005" {
		t.Errorf("超长名期望 AGM-400-005，实得 %q", got)
	}

	exact := strings.Repeat("名", MaxNameLength)
	p = Patch{Name: &exact}
	if err := p.Validate(); err != nil {
		t.Errorf("恰好等于上限的名字不该被拒：%v", err)
	}
}

// TestNormalizeNameCollapsesWhitespace 空白归一（含全角空格与制表符）。
func TestNormalizeNameCollapsesWhitespace(t *testing.T) {
	cases := map[string]string{
		"  a  b  ":      "a b",
		"a\tb":          "a b",
		"a\nb":          "a b",
		"a\u3000b":      "a b",
		"   ":           "",
		"":              "",
		"客服  助手":        "客服 助手",
		"客服 助手":         "客服 助手",
		"a     b     c": "a b c",
		"已归一化的名字":       "已归一化的名字",
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestNameKeyIgnoresCaseAndSpace 判重键大小写与空白都不敏感。
func TestNameKeyIgnoresCaseAndSpace(t *testing.T) {
	a := NameKey("u-1", "Ops  Bot")
	b := NameKey("U-1", " ops bot ")
	if a != b {
		t.Errorf("应判为同一个名字：%q vs %q", a, b)
	}
	c := NameKey("u-2", "ops bot")
	if a == c {
		t.Error("不同主体的同名不该撞在一起")
	}
}

// TestStartCreateRejectsAssemblyKeys 创建请求里出现装配描述即拒绝。
//
// **这是「只有对话式创建一种方式」的守门测试**：五个合法字段之外的装配类键
// 必须被看见并拒绝，而不是被 `encoding/json` 静默丢掉。
func TestStartCreateRejectsAssemblyKeys(t *testing.T) {
	var req StartCreateRequest
	body := `{"user_id":"u-1","intent":"帮我建一个客服助手","modules":["llm","expertise"]}`
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(req.AssemblyKeys()) != 1 || req.AssemblyKeys()[0] != "modules" {
		t.Fatalf("应抓到 modules，实得 %v", req.AssemblyKeys())
	}
	err := req.Validate()
	if got := agmCode(err); got != "AGM-400-005" {
		t.Errorf("期望 AGM-400-005，实得 %q", got)
	}
	if detail(err, "field") != "assembly" {
		t.Errorf("详情应点名 assembly，实得 %q", detail(err, "field"))
	}
}

// TestStartCreateRejectsMissingUser 主体必填；合法请求能过并保留意图。
func TestStartCreateRejectsMissingUser(t *testing.T) {
	var req StartCreateRequest
	if err := json.Unmarshal([]byte(`{"intent":"建个助手"}`), &req); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if got := agmCode(req.Validate()); got != "AGM-400-005" {
		t.Errorf("期望 AGM-400-005，实得 %q", got)
	}

	var ok StartCreateRequest
	if err := json.Unmarshal([]byte(`{"user_id":"u-1","locale":"zh-Hans","intent":"建个助手","tenant_id":"t-1"}`), &ok); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("合法请求不该被拒：%v", err)
	}
	if ok.Intent != "建个助手" || ok.Locale != "zh-Hans" || ok.TenantID != "t-1" {
		t.Errorf("字段丢失：%+v", ok)
	}
}

// TestFilterMatchesHonoursStatesFirst 显式 `States` 优先于 `ExcludeTerminal`。
//
// 写反的后果：一次"我要看已退役的那几个"的查询返回空列表——
// 因为排除终态那一步把它要的东西先筛掉了，而调用方拿不到任何提示。
func TestFilterMatchesHonoursStatesFirst(t *testing.T) {
	retired := AgentSummary{AgentID: "a-1", Name: "旧助手", State: cre.StateRetired, TenantID: "t-1"}
	active := AgentSummary{AgentID: "a-2", Name: "在用的", State: cre.StateActive, TenantID: "t-1"}
	other := AgentSummary{AgentID: "a-3", Name: "别家的", State: cre.StateActive, TenantID: "t-2"}

	f := Filter{UserID: "u-1", States: []cre.AgentState{cre.StateRetired}, ExcludeTerminal: true}
	if !f.Matches(retired) {
		t.Error("显式点名 retired 时应命中，即使同时设了 ExcludeTerminal")
	}
	if f.Matches(active) {
		t.Error("只点名 retired 时不该命中 active")
	}

	f = Filter{UserID: "u-1", ExcludeTerminal: true}
	if f.Matches(retired) {
		t.Error("ExcludeTerminal 时应排除 retired")
	}
	if !f.Matches(active) {
		t.Error("ExcludeTerminal 时 active 应命中")
	}

	f = Filter{UserID: "u-1", TenantID: "t-1"}
	if f.Matches(other) {
		t.Error("租户不符不该命中")
	}
	if !f.Matches(active) {
		t.Error("同租户应命中")
	}
}

// TestFilterMatchesKeywordIsCaseInsensitive 关键词大小写不敏感，且也匹配标识。
func TestFilterMatchesKeywordIsCaseInsensitive(t *testing.T) {
	s := AgentSummary{AgentID: "A-1", Name: "Ops Bot", State: cre.StateActive}
	for _, kw := range []string{"ops", "OPS", "Bot", "a-1", " A-1 "} {
		f := Filter{UserID: "u-1", Keyword: kw}
		if !f.Matches(s) {
			t.Errorf("关键词 %q 应命中", kw)
		}
	}
	f := Filter{UserID: "u-1", Keyword: "不存在的"}
	if f.Matches(s) {
		t.Error("无关关键词不该命中")
	}
}

// TestFilterEffectiveLimit 上限截断与默认值。
func TestFilterEffectiveLimit(t *testing.T) {
	cases := map[int]int{0: DefaultListLimit, -1: DefaultListLimit, 10: 10, MaxListLimit: MaxListLimit, MaxListLimit + 1: MaxListLimit}
	for in, want := range cases {
		if got := (Filter{Limit: in}).EffectiveLimit(); got != want {
			t.Errorf("Limit=%d 时实得 %d，期望 %d", in, got, want)
		}
	}
	if err := (Filter{UserID: "u"}).Validate(); err != nil {
		t.Errorf("合法过滤条件被拒：%v", err)
	}
	if got := agmCode((Filter{}).Validate()); got != "AGM-400-005" {
		t.Errorf("缺 user_id 期望 AGM-400-005，实得 %q", got)
	}
	if got := agmCode((Filter{UserID: "u", States: []cre.AgentState{"bogus"}}).Validate()); got != "AGM-400-005" {
		t.Errorf("非法状态期望 AGM-400-005，实得 %q", got)
	}
	if got := agmCode((Filter{UserID: "u", Limit: -2}).Validate()); got != "AGM-400-005" {
		t.Errorf("负 limit 期望 AGM-400-005，实得 %q", got)
	}
}

// TestConfirmTokenBindsAgentVersionAndPurge 令牌绑三样东西，任缺一即失配。
//
// **这是退役这道闸门的全部强度**：退役是终态，一旦令牌不绑版本，
// 一份昨天打开的详情页上的令牌就能退役一个今天刚升过版的实例；
// 不绑 `purge_data`，一次"我确认停用"就会被执行成"清库"。
func TestConfirmTokenBindsAgentVersionAndPurge(t *testing.T) {
	base := ConfirmToken("a-1", 3, false)
	if len(base) != 32 {
		t.Fatalf("令牌长度应为 32，实得 %d", len(base))
	}
	if base != ConfirmToken("a-1", 3, false) {
		t.Fatal("同输入应得同令牌")
	}
	diffs := []struct {
		name  string
		token string
	}{
		{"换实例", ConfirmToken("a-2", 3, false)},
		{"换版本", ConfirmToken("a-1", 4, false)},
		{"换清理意图", ConfirmToken("a-1", 3, true)},
	}
	for _, d := range diffs {
		if d.token == base {
			t.Errorf("%s 之后令牌不该相同", d.name)
		}
	}
	if ConfirmToken("a-1", 0, false) == base {
		t.Error("版本 0 与 3 的令牌不该相同")
	}
}

// TestActionForCoversEveryOp 六个入口各有动作，未知入口明确报否。
func TestActionForCoversEveryOp(t *testing.T) {
	want := map[string]string{
		OpStartCreate: "create",
		OpList:        "read",
		OpGet:         "read",
		OpUpdate:      "write",
		OpRetire:      "write",
		OpTransit:     "configure",
		OpVersion:     "configure",
	}
	for op, action := range want {
		got, ok := ActionFor(op)
		if !ok {
			t.Errorf("入口 %q 应能给出动作", op)
			continue
		}
		if string(got) != action {
			t.Errorf("入口 %q 期望 %s，实得 %s", op, action, got)
		}
	}
	if _, ok := ActionFor("bogus"); ok {
		t.Error("未知入口不该给出动作——静默给一个默认动作等于给了一条未判定的通路")
	}
	// C26 的六值里没有 delete：退役的删除许可由 C22 判（见 `IsolationAction`）。
	if a, _ := ActionFor(OpRetire); string(a) == "delete" {
		t.Error("退役的 C26 动作不该是 delete（六值里没有它）")
	}
}

// TestIsolationActionOnlyForPurge 只有清数据时才问 C22 的 delete。
func TestIsolationActionOnlyForPurge(t *testing.T) {
	if _, ok := IsolationAction(false); ok {
		t.Error("不清数据时不该产生隔离删除判定")
	}
	a, ok := IsolationAction(true)
	if !ok || string(a) != "delete" {
		t.Errorf("清数据时应判 delete，实得 %q（ok=%v）", a, ok)
	}
}

// TestResourceForTakesOwnerTenantFromInstance 归属只从实例取，不从请求取。
//
// **这是 C22 那条「资源缺失归属一律按无人认领拒绝」的入口**：
// 拿请求里的 `tenant_id`（声称）去填 `OwnerTenant`，等于让调用方
// 自己声明"这个 Agent 属于谁"，而 C22 会照这个声明放行。
func TestResourceForTakesOwnerTenantFromInstance(t *testing.T) {
	inst := cre.AgentInstance{AgentID: "a-1", TenantID: "t-fact", OwnerID: "u-1"}
	r := ResourceFor(inst)
	if r.OwnerTenant != "t-fact" {
		t.Errorf("归属应取自实例，实得 %q", r.OwnerTenant)
	}
	if r.ID != "a-1" || r.OwnerAgent != "a-1" {
		t.Errorf("资源标识不对：%+v", r)
	}
	if string(r.Type) != "agent" {
		t.Errorf("资源类型应为 agent，实得 %q", r.Type)
	}
	// 实例上没有租户时必须留空（C22 会据此拒绝），**不能**拿别处的值补齐。
	empty := ResourceFor(cre.AgentInstance{AgentID: "a-2"})
	if empty.OwnerTenant != "" {
		t.Errorf("实例无租户时应留空，实得 %q", empty.OwnerTenant)
	}
}

// TestAgentResourceHasOnePrefix 资源前缀只有一处定义。
func TestAgentResourceHasOnePrefix(t *testing.T) {
	if got := AgentResource("a-1"); got != "agent:a-1" {
		t.Errorf("实得 %q", got)
	}
}

// TestJobStateThreeValues 任务状态三值，终态判定正确。
//
// **没有 `cancelled`**：两个异步任务都不可安全中止，枚举里放一个永远走不到的值
// 会让人以为存在一条安全的中止路径。
func TestJobStateThreeValues(t *testing.T) {
	if len(JobStates) != 3 {
		t.Fatalf("应有 3 个任务状态，实得 %d", len(JobStates))
	}
	for _, s := range JobStates {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
		if s == "cancelled" {
			t.Error("不该存在 cancelled：本组件不提供取消入口")
		}
	}
	if JobRunning.Terminal() {
		t.Error("running 不是终态")
	}
	if !JobSucceeded.Terminal() || !JobFailed.Terminal() {
		t.Error("succeeded / failed 是终态")
	}
	if JobState("bogus").Valid() {
		t.Error("未知状态不该合法")
	}
}

// TestTransitRejectsDraftAndUnknownState `draft` 不是转换目标，未知状态也不收。
func TestTransitRejectsDraftAndUnknownState(t *testing.T) {
	base := TransitRequest{AgentID: "a-1", Reason: "r", Operator: "u-1", IdempotencyKey: "k"}

	bad := base
	bad.To = cre.StateDraft
	if got := agmCode(bad.Validate()); got != "AGM-409-002" {
		t.Errorf("到 draft 期望 AGM-409-002，实得 %q", got)
	}

	bad = base
	bad.To = "running"
	if got := agmCode(bad.Validate()); got != "AGM-409-002" {
		t.Errorf("未知状态期望 AGM-409-002，实得 %q", got)
	}

	bad = base
	bad.To = cre.StateActive
	bad.Reason = " "
	if got := agmCode(bad.Validate()); got != "AGM-422-003" {
		t.Errorf("缺原因期望 AGM-422-003，实得 %q", got)
	}

	bad = base
	bad.To = cre.StateActive
	bad.Operator = ""
	if got := agmCode(bad.Validate()); got != "AGM-400-005" {
		t.Errorf("缺操作者期望 AGM-400-005，实得 %q", got)
	}

	bad = base
	bad.To = cre.StateActive
	bad.IdempotencyKey = ""
	if got := agmCode(bad.Validate()); got != "AGM-400-005" {
		t.Errorf("缺幂等键期望 AGM-400-005，实得 %q", got)
	}

	ok := base
	ok.To = cre.StateActive
	if err := ok.Validate(); err != nil {
		t.Fatalf("合法转换不该被拒：%v", err)
	}
}

// TestRetireRequiresTokenAndIdempotency 退役三件必填：令牌、原因、幂等键。
func TestRetireRequiresTokenAndIdempotency(t *testing.T) {
	base := RetireRequest{AgentID: "a-1", ConfirmToken: "tok", Reason: "r", Operator: "u-1", IdempotencyKey: "k"}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法退役请求不该被拒：%v", err)
	}
	if base.PurgeData {
		t.Error("PurgeData 零值必须是 false——默认清库等于默认删除")
	}

	noToken := base
	noToken.ConfirmToken = " "
	if got := agmCode(noToken.Validate()); got != "AGM-400-006" {
		t.Errorf("缺令牌期望 AGM-400-006，实得 %q", got)
	}
	noReason := base
	noReason.Reason = ""
	if got := agmCode(noReason.Validate()); got != "AGM-422-003" {
		t.Errorf("缺原因期望 AGM-422-003，实得 %q", got)
	}
	noKey := base
	noKey.IdempotencyKey = ""
	if got := agmCode(noKey.Validate()); got != "AGM-400-005" {
		t.Errorf("缺幂等键期望 AGM-400-005，实得 %q", got)
	}
	noID := base
	noID.AgentID = ""
	if got := agmCode(noID.Validate()); got != "AGM-400-005" {
		t.Errorf("缺实例期望 AGM-400-005，实得 %q", got)
	}
}

// TestUpdateRequiresReasonAndOperator 修改的必填项逐条。
func TestUpdateRequiresReasonAndOperator(t *testing.T) {
	name := "新名字"
	base := UpdateRequest{AgentID: "a-1", Patch: Patch{Name: &name}, Reason: "改名", Operator: "u-1"}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法修改不该被拒：%v", err)
	}
	noReason := base
	noReason.Reason = ""
	if got := agmCode(noReason.Validate()); got != "AGM-422-003" {
		t.Errorf("缺原因期望 AGM-422-003，实得 %q", got)
	}
	noOp := base
	noOp.Operator = ""
	if got := agmCode(noOp.Validate()); got != "AGM-400-005" {
		t.Errorf("缺操作者期望 AGM-400-005，实得 %q", got)
	}
	noPatch := UpdateRequest{AgentID: "a-1", Reason: "r", Operator: "u-1"}
	if got := agmCode(noPatch.Validate()); got != "AGM-400-005" {
		t.Errorf("空补丁期望 AGM-400-005，实得 %q", got)
	}
	// 装配键要报到 422-003（而不是 400-005）：形状没错，是入口不对。
	withAssembly := base
	withAssembly.Patch = Patch{assemblyKeys: []string{"modules"}}
	if got := agmCode(withAssembly.Validate()); got != "AGM-422-003" {
		t.Errorf("装配键期望 AGM-422-003，实得 %q", got)
	}
}

// TestGetAndJobValidation 两个读入口的必填与空单拒绝。
func TestGetAndJobValidation(t *testing.T) {
	if got := agmCode((GetRequest{}).Validate()); got != "AGM-400-005" {
		t.Errorf("缺 agent_id 期望 AGM-400-005，实得 %q", got)
	}
	if err := (GetRequest{AgentID: "a-1", Actor: "u-1"}).Validate(); err != nil {
		t.Errorf("合法取详情被拒：%v", err)
	}
	if got := agmCode((GetRequest{AgentID: "a-1"}).Validate()); got != "AGM-400-005" {
		t.Errorf("缺操作者期望 AGM-400-005，实得 %q", got)
	}
	if got := agmCode((JobRequest{}).Validate()); got != "AGM-404-009" {
		t.Errorf("缺 job_id 期望 AGM-404-009，实得 %q", got)
	}
	if err := (JobRequest{JobID: "j-1"}).Validate(); err != nil {
		t.Errorf("合法进度查询被拒：%v", err)
	}
}

// TestItoaRoundTrip 令牌派生用的整数转字符串覆盖零、负数与多位数。
func TestItoaRoundTrip(t *testing.T) {
	cases := map[int]string{0: "0", 1: "1", 9: "9", 10: "10", 123: "123", -7: "-7", 1000000: "1000000"}
	for in, want := range cases {
		if got := itoa(in); got != want {
			t.Errorf("itoa(%d) = %q，期望 %q", in, got, want)
		}
	}
}

// TestSummaryCarriesBothSources 摘要的字段来源可分辨（C14 与本组件各占一半）。
//
// 这条不是形式检查：`Named` 为假而 `Name` 为空是「还没起名」，
// 与 `Name` 为空但 `Named` 为真是「起了个空名字」——后者不该存在，
// 而前者要在界面上显示成占位提示。省掉这一位，界面只能显示一个空白标题。
func TestSummaryCarriesBothSources(t *testing.T) {
	now := time.Now()
	s := AgentSummary{
		AgentID: "a-1", State: cre.StateActive, Version: 3,
		CreatedAt: now, UpdatedAt: now, Fingerprint: "fp", TenantID: "t-1", OwnerID: "u-1",
	}
	if s.Named {
		t.Error("零值 Named 应为 false（未起名）")
	}
	if s.Name != "" {
		t.Error("零值 Name 应为空")
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	// 状态序列化后必须是 4.7 的原样字面量（`active`），不能变成数字或别名。
	if !strings.Contains(string(b), `"state":"active"`) {
		t.Errorf("状态字面量不符：%s", b)
	}
	if !strings.Contains(string(b), `"agent_id":"a-1"`) {
		t.Errorf("缺少 agent_id：%s", b)
	}
}

// TestDetailFlattensSummary 详情在 JSON 里平铺摘要（`…summary` 的契约写法）。
func TestDetailFlattensSummary(t *testing.T) {
	d := AgentDetail{
		AgentSummary: AgentSummary{AgentID: "a-1", Name: "x", Named: true, State: cre.StateReady},
		ModulesOrder: []cre.Module{cre.ModuleLLM, cre.ModuleExpertise},
		Components:   []ComponentRef{{Code: "C01", Version: "1.0"}},
		SnapshotRef:  "snap-1",
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	for _, want := range []string{`"agent_id":"a-1"`, `"state":"ready"`, `"snapshot_ref":"snap-1"`, `"code":"C01"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("缺少 %s：%s", want, b)
		}
	}
	if strings.Contains(string(b), `"AgentSummary"`) {
		t.Errorf("摘要应平铺而不是嵌套：%s", b)
	}
}
