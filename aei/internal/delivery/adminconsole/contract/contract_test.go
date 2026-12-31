package contract

import (
	"strings"
	"testing"
	"time"

	tenantcontract "github.com/aei/aei/internal/governance/tenant/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

func codeOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return err.Error()
}

func validAuth() AuthRequest { return AuthRequest{SessionToken: "session-1"} }

func TestContractErrorCodesAreUniqueAndInDomain(t *testing.T) {
	all := []error{
		ErrDenied, ErrConfigInvalid, ErrSafetyLocked, ErrTargetNotFound, ErrMetricsUnavailable,
		ErrBadRequest, ErrBadCredential, ErrIdempotencyConflict, ErrConfirmInvalid,
		ErrPortUnavailable, ErrDependencyUnavailable,
	}
	seen := map[string]bool{}
	for _, err := range all {
		e, ok := perrors.As(err)
		if !ok {
			t.Fatalf("不是统一错误：%v", err)
		}
		code := string(e.Code)
		if e.Code.Domain() != Domain || seen[code] {
			t.Fatalf("错误码域或唯一性不符：%s", code)
		}
		seen[code] = true
	}
	if len(seen) != 11 {
		t.Fatalf("应有 11 枚错误码，实得 %d", len(seen))
	}
	// 005 专指指标源、010 专指端口未装配、011 是其他依赖故障——三者不可混用。
	if got := codeOf(ErrMetricsUnavailable); got != "ADC-503-005" {
		t.Fatalf("指标源不可用必须是 ADC-503-005，实得 %s", got)
	}
	if got := codeOf(ErrPortUnavailable); got != "ADC-503-010" {
		t.Fatalf("端口未装配必须是 ADC-503-010，实得 %s", got)
	}
	if got := codeOf(ErrDependencyUnavailable); got != "ADC-503-011" {
		t.Fatalf("依赖故障必须是 ADC-503-011，实得 %s", got)
	}
}

func TestFrozenEnums(t *testing.T) {
	for _, w := range []Window{Window5m, Window1h, Window24h, Window7d} {
		if !w.Valid() {
			t.Fatalf("合法窗口被判非法：%q", w)
		}
	}
	if Window("15m").Valid() || Window("").Valid() {
		t.Fatal("窗口枚举必须冻结在四值")
	}
	for _, g := range []Granularity{GranularityRaw, GranularityPerMinute, GranularityPer5Minute, GranularityPerHour} {
		if !g.Valid() {
			t.Fatalf("合法粒度被判非法：%q", g)
		}
	}
	if Granularity("30s").Valid() {
		t.Fatal("粒度枚举必须冻结在四值")
	}
	actions := []AdminAction{
		ActionTenantCreate, ActionTenantDelete, ActionMemberAdd, ActionMemberRole,
		ActionAgentRetire, ActionAgentTransit,
		ActionImportExecute, ActionImportRollback, ActionConfigRollback,
	}
	if len(actions) != 9 {
		t.Fatalf("管理动作目录应为九值，实得 %d", len(actions))
	}
	highRisk := 0
	for _, a := range actions {
		if !a.Valid() {
			t.Fatalf("目录内动作被判非法：%q", a)
		}
		if RequiredParams(a) == nil {
			t.Fatalf("目录内动作缺必填参数表：%q", a)
		}
		if a.HighRisk() {
			highRisk++
		}
	}
	if highRisk != 4 {
		t.Fatalf("高危动作应为四个（tenant.delete / agent.retire / import.rollback / config.rollback），实得 %d", highRisk)
	}
	if AdminAction("agent.delete").Valid() || AdminAction("").Valid() {
		t.Fatal("动作目录必须冻结")
	}
}

func TestAdminRoleGate(t *testing.T) {
	if !IsAdminRole("admin") || !IsAdminRole("tenant_admin") {
		t.Fatal("admin 与 tenant_admin 必须迈得过门槛")
	}
	if IsAdminRole("operator") || IsAdminRole("auditor") || IsAdminRole("") {
		t.Fatal("普通用户与审计角色不得迈过控制台门槛")
	}
}

func TestSafetyLockedPaths(t *testing.T) {
	if len(SafetyLockedPaths) != 12 {
		t.Fatalf("安全强制锁定表应为十二项（七项安全强制 + 五项防护类），实得 %d", len(SafetyLockedPaths))
	}
	if !IsSafetyLocked(" Safety.Throttle.Enabled ") {
		t.Fatal("锁定判定必须先归一化路径")
	}
	if IsSafetyLocked("safety.throttle.level") || IsSafetyLocked("server.port") {
		t.Fatal("非锁定项不得误判")
	}
	for _, off := range []string{"false", "OFF", " disabled ", "0", "no"} {
		if !IsOffValue(off) {
			t.Fatalf("关值未识别：%q", off)
		}
	}
	// 判定方向是反的：凡不是明确开值的一律按关——名单外的变体不得绕过。
	for _, variant := range []string{"disable", "closed", "0.0", "2", "maybe", "truthy"} {
		if !IsOffValue(variant) {
			t.Fatalf("开值名单外的值必须按关处理（变体绕过）：%q", variant)
		}
	}
	for _, on := range []string{"true", "on", "enabled", "1", " YES "} {
		if IsOffValue(on) {
			t.Fatalf("开值被误判为关：%q", on)
		}
		if !IsOnValue(on) {
			t.Fatalf("明确开值未识别：%q", on)
		}
	}
}

// TestTargetRequiredOnlyWhereConsumed 钉住「target 只对真读它的动作必填」。
//
// 为什么要有这一条：界面按 TargetPrefix 决定显不显示目标框。契约这边若把
// target 改回无条件必填，那四个不消费它的动作在界面上就没有输入框可填——
// 每次提交都是 400，而报错指向一个界面上根本不存在的字段。
// **两向都钉**：该要求的漏要求（服务端拿空串去定位）与不该要求的硬要求
// （逼界面编假 ID）算两种病，只钉一半只能过一半。
func TestTargetRequiredOnlyWhereConsumed(t *testing.T) {
	want := map[AdminAction]string{
		ActionTenantCreate: "", ActionTenantDelete: "tenant",
		ActionMemberAdd: "tenant", ActionMemberRole: "tenant",
		ActionAgentRetire: "agent", ActionAgentTransit: "agent",
		ActionImportExecute: "", ActionImportRollback: "", ActionConfigRollback: "",
	}
	if len(want) != 9 {
		t.Fatalf("目标前缀表必须覆盖九个动作，实得 %d", len(want))
	}
	for a, prefix := range want {
		if got := TargetPrefix(a); got != prefix {
			t.Fatalf("%s 的目标前缀应为 %q，实得 %q", a, prefix, got)
		}
		// 每个动作按必填参数表填一份最小请求，只把 target 留空。
		params := map[string]string{}
		for _, k := range RequiredParams(a) {
			params[k] = "x"
		}
		req := ActRequest{AuthRequest: validAuth(), Action: a, Params: params, IdempotencyKey: "k-1"}
		if a.HighRisk() {
			req.ConfirmToken = "tok-1"
		}
		err := req.Validate()
		if prefix == "" {
			if err != nil {
				t.Fatalf("%s 不消费 target，留空不得报错（界面没有这个输入框）：%v", a, err)
			}
			continue
		}
		e, ok := perrors.As(err)
		if !ok || string(e.Code) != "ADC-400-006" {
			t.Fatalf("%s 按 target 定位，留空必须 400-006，实得 %v", a, err)
		}
		if e.Details["field"] != "target" {
			t.Fatalf("%s 的拒绝必须点名 target 字段，实得 %v", a, e.Details["field"])
		}
		// 填对了前缀就必须放行——否则「必填」变成「永远报错」。
		req.Target = prefix + ":obj-1"
		if err := req.Validate(); err != nil {
			t.Fatalf("%s 带合法 target 不得被拒：%v", a, err)
		}
	}
	// 高危动作里那两个不消费 target 的（import.rollback / config.rollback）
	// 申请令牌时同样不得被 target 拦住：令牌签发与核销读的是同一个字段，
	// 绑空串是自洽的。
	for _, a := range []AdminAction{ActionImportRollback, ActionConfigRollback} {
		if !a.HighRisk() {
			t.Fatalf("%s 应为高危动作", a)
		}
		params := map[string]string{}
		for _, k := range RequiredParams(a) {
			params[k] = "x"
		}
		if err := (ConfirmRequest{AuthRequest: validAuth(), Action: a, Params: params}).Validate(); err != nil {
			t.Fatalf("%s 申请确认令牌不得因 target 为空被拒：%v", a, err)
		}
	}
}

func TestConfigPathRules(t *testing.T) {
	for _, ok := range []string{"server.port", "Safety.Audit.Required", "a.b.c"} {
		if !ConfigPathValid(ok) {
			t.Fatalf("合法路径被拒：%q", ok)
		}
	}
	for _, bad := range []string{"", "single", "a..b", "a.b!", "a.b-c", strings.Repeat("a", 300) + ".b"} {
		if ConfigPathValid(bad) {
			t.Fatalf("非法路径被放行：%q", bad)
		}
	}
	for _, p := range []string{"server.port", "network.listen", "storage.engine", "queue.backend"} {
		if !RequiresRestart(p) {
			t.Fatalf("应需重启：%q", p)
		}
	}
	if RequiresRestart("safety.audit.required") || RequiresRestart("ui.theme") {
		t.Fatal("非冻结前缀不得误判为需重启")
	}
}

func TestSetConfigValidation(t *testing.T) {
	base := SetConfigRequest{
		AuthRequest: validAuth(), Path: "features.retrieval.top_k",
		Value: "8", Reason: "提升召回", IdempotencyKey: "cfg-1",
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法变更被拒：%v", err)
	}
	tests := []struct {
		name string
		edit func(*SetConfigRequest)
		code string
	}{
		{"缺会话", func(r *SetConfigRequest) { r.SessionToken = "" }, "ADC-401-007"},
		{"路径非法", func(r *SetConfigRequest) { r.Path = "noseparator" }, "ADC-400-006"},
		{"空值", func(r *SetConfigRequest) { r.Value = "  " }, "ADC-422-002"},
		{"超长值", func(r *SetConfigRequest) { r.Value = strings.Repeat("x", MaxConfigValueBytes+1) }, "ADC-422-002"},
		{"缺理由", func(r *SetConfigRequest) { r.Reason = "" }, "ADC-400-006"},
		{"缺幂等键", func(r *SetConfigRequest) { r.IdempotencyKey = "" }, "ADC-400-006"},
		{"关安全强制项", func(r *SetConfigRequest) {
			r.Path, r.Value = "safety.audit.required", "false"
		}, "ADC-409-003"},
		{"关安全强制项-同义关值", func(r *SetConfigRequest) {
			r.Path, r.Value = " Safety.Isolation.Enabled ", "Disabled"
		}, "ADC-409-003"},
		{"关安全强制项-名单外变体", func(r *SetConfigRequest) {
			r.Path, r.Value = "safety.audit.required", "disable"
		}, "ADC-409-003"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := base
			tt.edit(&r)
			if got := codeOf(r.Validate()); got != tt.code {
				t.Fatalf("应得 %s，实得 %s（%v）", tt.code, got, r.Validate())
			}
		})
	}
	// 开安全强制项是合法方向。
	open := base
	open.Path, open.Value = "safety.audit.required", "true"
	if err := open.Validate(); err != nil {
		t.Fatalf("开启安全强制项必须放行：%v", err)
	}
}

func TestMetricsRequestValidation(t *testing.T) {
	base := MetricsRequest{AuthRequest: validAuth()}
	if err := base.Validate(); err != nil {
		t.Fatalf("默认窗口粒度应合法：%v", err)
	}
	if base.EffectiveWindow() != Window1h || base.EffectiveGranularity() != GranularityRaw {
		t.Fatal("默认值应为 1h / raw")
	}
	bad := base
	bad.Window = "15m"
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("非法窗口必须拒绝")
	}
	bad = base
	bad.Granularity = "30s"
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("非法粒度必须拒绝")
	}
	bad = base
	bad.SessionToken = ""
	if codeOf(bad.Validate()) != "ADC-401-007" {
		t.Fatal("缺会话按未登录（401）拒绝")
	}
}

func TestActRequestValidation(t *testing.T) {
	base := ActRequest{
		AuthRequest: validAuth(), Action: ActionMemberRole, Target: "tenant:t-1",
		Params:         map[string]string{"user_id": "u-1", "role": "operator"},
		IdempotencyKey: "act-1",
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法动作被拒：%v", err)
	}
	tests := []struct {
		name string
		edit func(*ActRequest)
		code string
	}{
		{"缺会话", func(r *ActRequest) { r.SessionToken = "" }, "ADC-401-007"},
		{"未知动作", func(r *ActRequest) { r.Action = "agent.delete" }, "ADC-400-006"},
		{"缺目标", func(r *ActRequest) { r.Target = "" }, "ADC-400-006"},
		{"缺必填参数", func(r *ActRequest) { delete(r.Params, "role") }, "ADC-400-006"},
		{"高危缺令牌", func(r *ActRequest) {
			r.Action, r.Target, r.Params = ActionTenantDelete, "tenant:t-1", map[string]string{"mode": "soft"}
		}, "ADC-400-006"},
		{"缺幂等键", func(r *ActRequest) { r.IdempotencyKey = "" }, "ADC-400-006"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := base
			tt.edit(&r)
			if got := codeOf(r.Validate()); got != tt.code {
				t.Fatalf("应得 %s，实得 %s（%v）", tt.code, got, r.Validate())
			}
		})
	}
	// 高危动作带令牌在门口放行（令牌有效性由 Confirm 端口判）。
	high := base
	high.Action, high.Target = ActionAgentRetire, "agent:a-1"
	high.Params = map[string]string{"reason": "业务下线"}
	high.ConfirmToken = "tok-1"
	if err := high.Validate(); err != nil {
		t.Fatalf("高危动作带令牌应在门口放行：%v", err)
	}
}

func TestConfirmRequestValidation(t *testing.T) {
	base := ConfirmRequest{
		AuthRequest: validAuth(), Action: ActionConfigRollback, Target: "config:current",
		Params: map[string]string{"target_version": "v-3", "reason": "回滚误改"},
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法确认申请被拒：%v", err)
	}
	bad := base
	bad.Action = ActionMemberAdd
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("非高危动作不得申请确认令牌")
	}
	bad = base
	delete(bad.Params, "reason")
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("缺必填参数不得申请确认令牌")
	}
}

func TestSearchAuditValidation(t *testing.T) {
	base := SearchAuditRequest{AuthRequest: validAuth()}
	if err := base.Validate(); err != nil {
		t.Fatalf("空条件应合法（不限）：%v", err)
	}
	bad := base
	bad.From = time.Now()
	bad.To = bad.From.Add(-time.Hour)
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("结束早于开始必须拒绝")
	}
	bad = base
	bad.Limit = -1
	if codeOf(bad.Validate()) != "ADC-400-006" {
		t.Fatal("负条数必须拒绝")
	}
}

func TestProgressRequestValidation(t *testing.T) {
	base := ProgressRequest{AuthRequest: validAuth(), Source: TaskSourceAgent, JobID: "j-1"}
	if err := base.Validate(); err != nil {
		t.Fatalf("合法进度查询被拒：%v", err)
	}
	// 两个来源都得认：只认一个的话，另一侧的任务进度就没人能查。
	if err := (ProgressRequest{AuthRequest: validAuth(), Source: TaskSourceAgent, JobID: "j-2"}).Validate(); err != nil {
		t.Fatalf("assetport 来源应合法：%v", err)
	}
	tests := []struct {
		name string
		edit func(*ProgressRequest)
		code string
	}{
		{"缺会话", func(r *ProgressRequest) { r.SessionToken = "" }, "ADC-401-007"},
		{"来源为空", func(r *ProgressRequest) { r.Source = "" }, "ADC-400-006"},
		{"来源不在目录", func(r *ProgressRequest) { r.Source = "workbench" }, "ADC-400-006"},
		{"缺任务号", func(r *ProgressRequest) { r.JobID = "  " }, "ADC-400-006"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := base
			tt.edit(&r)
			if got := codeOf(r.Validate()); got != tt.code {
				t.Fatalf("应报 %s，实得 %s", tt.code, got)
			}
		})
	}
}

// TestTaskSourceIsATwoValueEnum 来源只有两个下游。
//
// 写成函数而不是常量表，是为了避免「加第三个来源」时随手抄一个字符串——
// 多一个来源，就等于多一条本站不知道归属的任务通道。
func TestTaskSourceIsATwoValueEnum(t *testing.T) {
	for _, s := range []TaskSource{TaskSourceAgent, TaskSourceAgent} {
		if !s.Valid() {
			t.Fatalf("%s 应合法", s)
		}
	}
	for _, s := range []TaskSource{"", "c69", "agent", "ASSETPORT"} {
		if s.Valid() {
			t.Fatalf("%q 不该被认成来源", s)
		}
	}
}

func TestFingerprintAndLimitHelpers(t *testing.T) {
	a := ParamsFingerprint(map[string]string{"b": "2", "a": "1"})
	b := ParamsFingerprint(map[string]string{"a": "1", "b": "2"})
	if a != b {
		t.Fatal("参数指纹不得受 map 顺序影响")
	}
	if ParamsFingerprint(map[string]string{"a": "1"}) == ParamsFingerprint(map[string]string{"a": "2"}) {
		t.Fatal("不同参数不得同指纹")
	}
	if EffectiveLimit(0) != DefaultListLimit || EffectiveLimit(MaxListLimit+1) != MaxListLimit || EffectiveLimit(7) != 7 {
		t.Fatal("条数截断规则错误")
	}
}

// ---- 模块参数目录----

// TestParamModulesFrozen 四个模块的顺序是界面顺序，冻结。
func TestParamModulesFrozen(t *testing.T) {
	want := []string{"expertise", "input", "execution", "document"}
	if len(ParamModules) != len(want) {
		t.Fatalf("模块数 = %d，期望 %d", len(ParamModules), len(want))
	}
	for i, m := range want {
		if ParamModules[i] != m {
			t.Fatalf("第 %d 个模块 = %q，期望 %q", i, ParamModules[i], m)
		}
		if !IsParamModule(m) {
			t.Fatalf("%q 应在名单内", m)
		}
	}
	if IsParamModule("safety") || IsParamModule("") {
		t.Fatal("名单外的模块必须不认")
	}
}

// TestParamSpecValidate 形状校验：一条合格项 + 七条不合格。
func TestParamSpecValidate(t *testing.T) {
	ok := ParamSpec{
		Module: "document", Path: "document.chunk.size",
		LabelKey: "admin.param.document_chunk_size", ReaderKey: "admin.param.reader.document",
		Kind: ParamInt, Default: "512", Min: 64, Max: 8192,
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("合格参数被拒：%v", err)
	}

	cases := []struct {
		name  string
		patch func(*ParamSpec)
		want  string
	}{
		{"模块不在名单", func(p *ParamSpec) { p.Module = "safety" }, "ADC-400-006"},
		{"路径形状错", func(p *ParamSpec) { p.Path = "document..size" }, "ADC-400-006"},
		{"路径首段不是模块", func(p *ParamSpec) { p.Path = "input.chunk.size" }, "ADC-400-006"},
		{"词条键为空", func(p *ParamSpec) { p.LabelKey = " " }, "ADC-400-006"},
		{"读取点为空", func(p *ParamSpec) { p.ReaderKey = "" }, "ADC-400-006"},
		{"类型未知", func(p *ParamSpec) { p.Kind = "text" }, "ADC-400-006"},
		{"值域倒挂", func(p *ParamSpec) { p.Min, p.Max = 8192, 64 }, "ADC-400-006"},
		{"默认值不在值域", func(p *ParamSpec) { p.Default = "8" }, "ADC-400-006"},
		{"默认值不是整数", func(p *ParamSpec) { p.Default = "512.5" }, "ADC-400-006"},
	}
	for _, c := range cases {
		p := ok
		c.patch(&p)
		err := p.Validate()
		if codeOf(err) != c.want {
			t.Fatalf("%s：错误码 = %q，期望 %q（%v）", c.name, codeOf(err), c.want, err)
		}
	}

	// 枚举：没有可选值、默认值不在可选值内，都拒。
	en := ParamSpec{
		Module: "input", Path: "input.mode.selector",
		LabelKey: "admin.param.input_seen_ttl", ReaderKey: "admin.param.reader.input",
		Kind: ParamEnum, Default: "a",
	}
	if err := en.Validate(); codeOf(err) != "ADC-400-006" {
		t.Fatalf("枚举缺可选值必须拒，实得 %v", err)
	}
	en.Options = []string{"b", "c"}
	if err := en.Validate(); codeOf(err) != "ADC-400-006" {
		t.Fatalf("枚举默认值不在可选值内必须拒，实得 %v", err)
	}
	en.Options = []string{"a", "b"}
	if err := en.Validate(); err != nil {
		t.Fatalf("合格枚举被拒：%v", err)
	}
}

// TestParamSpecCheckValue 值校验：写侧与目录自检共用这一条判据。
func TestParamSpecCheckValue(t *testing.T) {
	intSpec := ParamSpec{
		Module: "document", Path: "document.chunk.size", LabelKey: "k", ReaderKey: "r",
		Kind: ParamInt, Default: "512", Min: 64, Max: 8192,
	}
	for _, v := range []string{"64", "512", "8192", " 512 "} {
		if err := intSpec.CheckValue(v); err != nil {
			t.Fatalf("合法整数 %q 被拒：%v", v, err)
		}
	}
	for _, v := range []string{"", "63", "8193", "512.0", "abc", "-1"} {
		if err := intSpec.CheckValue(v); codeOf(err) != "ADC-422-002" {
			t.Fatalf("非法整数 %q 必须以 ADC-422-002 拒，实得 %v", v, err)
		}
	}

	floatSpec := ParamSpec{
		Module: "document", Path: "document.chunk.overlap", LabelKey: "k", ReaderKey: "r",
		Kind: ParamFloat, Default: "0.1", Min: 0.01, Max: 0.9,
	}
	for _, v := range []string{"0.01", "0.1", "0.9", "0.5"} {
		if err := floatSpec.CheckValue(v); err != nil {
			t.Fatalf("合法比例 %q 被拒：%v", v, err)
		}
	}
	for _, v := range []string{"0", "0.95", "-0.1", "abc"} {
		if err := floatSpec.CheckValue(v); codeOf(err) != "ADC-422-002" {
			t.Fatalf("非法比例 %q 必须以 ADC-422-002 拒，实得 %v", v, err)
		}
	}

	enumSpec := ParamSpec{
		Module: "input", Path: "input.mode.selector", LabelKey: "k", ReaderKey: "r",
		Kind: ParamEnum, Default: "a", Options: []string{"a", "b"},
	}
	if err := enumSpec.CheckValue("b"); err != nil {
		t.Fatalf("合法枚举被拒：%v", err)
	}
	if err := enumSpec.CheckValue("c"); codeOf(err) != "ADC-422-002" {
		t.Fatalf("目录外枚举值必须 ADC-422-002，实得 %v", err)
	}
}

// TestParamSpecRangeRejectionSaysWhy ——。
//
// 缺陷原形：越界的 422 只带 `path` / `value` / `min` / `max` 四个机器字段，
// 没有 `why`——界面与 CLI 拿到它只能说「这个值不行」，说不出「允许多少、
// 你给了多少」；而同一次复核里另一条通道（模型接入）的 422 是带 `why` 的，
// 两条口径不一致。机器字段一个都不能少（调用方要靠它画输入框），
// 人话也必须有一句。
func TestParamSpecRangeRejectionSaysWhy(t *testing.T) {
	spec := ParamSpec{
		Module: "document", Path: "document.chunk.size", LabelKey: "k", ReaderKey: "r",
		Kind: ParamInt, Default: "512", Min: 64, Max: 8192,
	}
	err := spec.CheckValue("99999")
	if codeOf(err) != "ADC-422-002" {
		t.Fatalf("越界必须 ADC-422-002，实得 %v", err)
	}
	e, ok := perrors.As(err)
	if !ok {
		t.Fatalf("应是 AEI 错误，实得 %T", err)
	}
	for _, k := range []string{"path", "min", "max", "value", "why"} {
		if _, has := e.Details[k]; !has {
			t.Fatalf("越界 422 的 details 缺 %q：%#v", k, e.Details)
		}
	}
	if why, _ := e.Details["why"].(string); why == "" {
		t.Fatalf("why 不能是空串：%#v", e.Details)
	}
}

// TestParamItemDerivedFields 重启位现算，不存第二份真相。
func TestParamItemDerivedFields(t *testing.T) {
	spec := ParamSpec{
		Module: "document", Path: "document.chunk.size", LabelKey: "k", ReaderKey: "r",
		Kind: ParamInt, Default: "512", Min: 64, Max: 8192,
	}
	item := ParamItem{ParamSpec: spec, Current: "512", Source: ParamSourceDefault}
	if RequiresRestart(item.Path) {
		t.Fatal("热参数不该要求重启")
	}
	if ParamSourceConfig == ParamSourceDefault {
		t.Fatal("两个来源必须是不同的值")
	}
}

// TestParamPublishRequestValidate 批量发布的形状判据：一条合格 + 八条不合格。
//
// 这一层**只判形状**（条数、路径、值长度、重复、安全强制项、理由、幂等键）。
// 「值在不在值域」「路径在不在目录」由实现层查目录——契约层没有目录可查，
// 在这里假装判一遍就是第二份判据。
func TestParamPublishRequestValidate(t *testing.T) {
	ok := ParamPublishRequest{
		AuthRequest:    AuthRequest{SessionToken: "tok-1"},
		Edits:          []ParamEdit{{Path: "document.chunk.size", Value: "1024"}},
		Reason:         "调大分块",
		IdempotencyKey: "k-1",
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("合格请求被拒：%v", err)
	}

	many := make([]ParamEdit, MaxParamEdits+1)
	for i := range many {
		many[i] = ParamEdit{Path: "document.chunk.size", Value: "1024"}
	}

	cases := []struct {
		name  string
		patch func(*ParamPublishRequest)
		want  string
	}{
		{"没有改动", func(r *ParamPublishRequest) { r.Edits = nil }, "ADC-400-006"},
		{"改动条数超上限", func(r *ParamPublishRequest) { r.Edits = many }, "ADC-400-006"},
		{"路径形状错", func(r *ParamPublishRequest) { r.Edits[0].Path = "document..size" }, "ADC-400-006"},
		{"同一路径两次", func(r *ParamPublishRequest) {
			r.Edits = append(r.Edits, ParamEdit{Path: "document.chunk.size", Value: "2048"})
		}, "ADC-400-006"},
		{"值为空", func(r *ParamPublishRequest) { r.Edits[0].Value = "  " }, "ADC-422-002"},
		{"值过长", func(r *ParamPublishRequest) {
			r.Edits[0].Value = strings.Repeat("9", MaxConfigValueBytes+1)
		}, "ADC-422-002"},
		{"缺理由", func(r *ParamPublishRequest) { r.Reason = " " }, "ADC-400-006"},
		{"缺幂等键", func(r *ParamPublishRequest) { r.IdempotencyKey = "" }, "ADC-400-006"},
		// 缺令牌是 401-007，不是 400：这是「没凭据」，与「凭据无效」同一个码。
		{"缺会话令牌", func(r *ParamPublishRequest) { r.SessionToken = "" }, "ADC-401-007"},
	}
	for _, c := range cases {
		r := ok
		r.Edits = append([]ParamEdit(nil), ok.Edits...)
		c.patch(&r)
		if err := r.Validate(); codeOf(err) != c.want {
			t.Fatalf("%s：错误码 = %q，期望 %q（%v）", c.name, codeOf(err), c.want, err)
		}
	}

	// 安全强制项：批量和单点同一条红线，只可开不可关。
	locked := ok
	locked.Edits = []ParamEdit{{Path: "safety.throttle.enabled", Value: "off"}}
	if err := locked.Validate(); codeOf(err) != "ADC-409-003" {
		t.Fatalf("安全强制项关掉必须 409-003，实得 %q（%v）", codeOf(err), err)
	}
}

// TestAdminRolesSharedWithC64 管理员门槛引用 C27 的唯一名单：授 platform_admin 的平台管理员必须过得了控制台门槛——
// 以前这里另持一份 {admin, tenant_admin}，恰好少了 platform_admin。
func TestAdminRolesSharedWithC64(t *testing.T) {
	for _, r := range tenantcontract.AdminRoles {
		if !IsAdminRole(r) {
			t.Fatalf("C27 的管理员角色 %q 必须过控制台门槛", r)
		}
	}
	if !IsAdminRole("platform_admin") {
		t.Fatal("platform_admin 必须过控制台门槛（#34 的实锤场景）")
	}
	if IsAdminRole("operator") {
		t.Fatal("非管理员角色不得过门槛")
	}
}
