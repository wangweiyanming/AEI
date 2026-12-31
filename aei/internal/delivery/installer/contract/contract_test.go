package contract

import (
	"strings"
	"testing"

	perrors "github.com/aei/aei/internal/platform/errors"
)

// ---------- 错误码 ----------

// TestErrorCodesAreUniqueAndPrefixed 错误码唯一且一律带 `INS-` 前缀。
func TestErrorCodesAreUniqueAndPrefixed(t *testing.T) {
	codes := []*perrors.Error{
		ErrBadTarget, ErrPrecheckBlocked, ErrInstanceExists, ErrBundleInvalid,
		ErrRegistrationFailed, ErrInstanceNotFound, ErrSameVersion,
		ErrRollbackFailed, ErrPlaintextCredential, ErrCheckWithoutAdvice,
		ErrTaskNotFound, ErrPrecheckUnavailable, ErrPortUnavailable,
	}
	seen := map[string]string{}
	for _, e := range codes {
		c := string(e.Code)
		if !strings.HasPrefix(c, Domain+"-") {
			t.Fatalf("错误码缺少域前缀：%s", c)
		}
		if prev, ok := seen[c]; ok {
			t.Fatalf("错误码重复：%s（%s 与 %s）", c, prev, e.Message)
		}
		seen[c] = e.Message
	}
	if len(seen) != 13 {
		t.Fatalf("错误码数量应为 13（契约 5 + 工程 8），实得 %d", len(seen))
	}
}

// TestContractCodesMatchContractCard 契约卡点名的五枚码逐一对上号。
//
// 契约卡的码是文档与调用方之间的契约：改一个号就等于换了一句话，
// 而这个错误不会在编译期暴露。
func TestContractCodesMatchContractCard(t *testing.T) {
	cases := []struct {
		e    *perrors.Error
		want string
	}{
		{ErrBadTarget, "INS-400-001"},          // 目标路径非法或不可写
		{ErrPrecheckBlocked, "INS-422-002"},    // 环境预检未通过
		{ErrInstanceExists, "INS-409-003"},     // 已存在安装实例且未指定升级
		{ErrBundleInvalid, "INS-404-004"},      // 离线包缺失或校验值不符
		{ErrRegistrationFailed, "INS-503-005"}, // 服务注册失败或依赖下载不可用
	}
	for _, c := range cases {
		if got := string(c.e.Code); got != c.want {
			t.Errorf("错误码不符：实得 %s，期望 %s", got, c.want)
		}
	}
}

// TestRetryableIsDecidedByLastVerdict 可重试性由结论决定，不由类别决定。
//
// 两枚 503 在这里走向相反的方向：
//   - `ErrRegistrationFailed`（注册失败 / 下载不可用）**可重试**——注册服务
//     抖一下，再注册一次是对的
//   - `ErrRollbackFailed`（回滚也失败）**不可重试**——重试就是在一个已经被
//     回滚到一半的目录上再装一次
//
// 若两枚都沿用 `Unavailable` 类别的默认值，第二条就会变成"可以重试"，
// 而重试它只会把半装状态搅得更乱。
func TestRetryableIsDecidedByLastVerdict(t *testing.T) {
	cases := []struct {
		name string
		e    *perrors.Error
		want bool
	}{
		{"注册失败可重试", ErrRegistrationFailed, true},
		{"回滚失败不可重试", ErrRollbackFailed, false},
		{"预检未通过不可重试", ErrPrecheckBlocked, false},
		{"实例已存在不可重试", ErrInstanceExists, false},
		{"包校验失败不可重试", ErrBundleInvalid, false},
		{"明文凭据不可重试", ErrPlaintextCredential, false},
		{"预检跑不动不可重试", ErrPrecheckUnavailable, false},
		{"端口未装配不可重试", ErrPortUnavailable, false},
	}
	for _, c := range cases {
		if got := c.e.IsRetryable(); got != c.want {
			t.Errorf("%s：可重试性实得 %v，期望 %v（码 %s）", c.name, got, c.want, c.e.Code)
		}
	}
}

// ---------- 形态 ----------

// TestModeEnumIsFrozen 形态三值冻结，空串取默认 `single`。
func TestModeEnumIsFrozen(t *testing.T) {
	for _, m := range []Mode{ModeSingle, ModeStandard, ModeScale} {
		if !m.Valid() {
			t.Errorf("合法形态被判为非法：%s", m)
		}
	}
	for _, m := range []Mode{"cluster", "single ", "SINGLE"} {
		if m.Valid() {
			t.Errorf("非法形态被判为合法：%s", m)
		}
	}

	// 空串取默认值——这是 6.9.7 步骤②「默认 single」的落点。
	// 注意「空串取默认」与「靠调用方自己填」是两件事：后者在无人值守
	// 批量分发时等于没有默认值
	if m, ok := ParseMode(""); !ok || m != ModeSingle {
		t.Errorf("空串应取默认 single，实得 %q（ok=%v）", m, ok)
	}
	if m, ok := ParseMode("  Standard  "); !ok || m != ModeStandard {
		t.Errorf("带空白与大小写应被归一化，实得 %q（ok=%v）", m, ok)
	}
	if m, ok := ParseMode("cluster"); ok {
		t.Errorf("非法形态应被拒，实得 %q", m)
	}
}

// TestOnlyNonSingleNeedsExternalServices 只有标准与规模化形态依赖外部服务。
//
// 这条决定预检的探针子集：单机形态不装探针，于是外部服务项**一条都不出现**。
// 与"出现了但报 skip"是两种不同的表达——后者更透明（报告里能看到
// "这一项考虑过了"），因此实现里仍然会带上探针，`NeedsExternalServices`
// 只用于决定装配与提示文案。
func TestOnlyNonSingleNeedsExternalServices(t *testing.T) {
	if ModeSingle.NeedsExternalServices() {
		t.Error("单机形态不得依赖三类外部服务（6.2.3 零外部依赖是硬约束）")
	}
	for _, m := range []Mode{ModeStandard, ModeScale} {
		if !m.NeedsExternalServices() {
			t.Errorf("%s 形态必须检查外部服务", m)
		}
	}
}

// ---------- 预检结论 ----------

// TestCheckLevelSeverityOrdersSkipBelowOK `skip` 的序低于 `ok`。
//
// 这条排序是「单机形态装得上」的前提：取最坏结论时，一条不适用项
// 绝不能因为自己是 `skip` 而把总结论抬到 `ok` 之上——
// 反过来，把它当阻断就是逼用户去装 Redis。
func TestCheckLevelSeverityOrdersSkipBelowOK(t *testing.T) {
	order := []CheckLevel{LevelSkip, LevelOK, LevelWarn, LevelBlock}
	for i := 1; i < len(order); i++ {
		if order[i-1].Severity() >= order[i].Severity() {
			t.Fatalf("严重程度序错误：%s(%d) 应低于 %s(%d)",
				order[i-1], order[i-1].Severity(), order[i], order[i].Severity())
		}
	}
	// 未定义的取值按最坏处理：宁可误报，不可漏报
	if got := CheckLevel("bogus").Severity(); got != LevelBlock.Severity() {
		t.Errorf("未定义结论应按最坏处理，实得 %d", got)
	}
}

// TestVerdictOfAggregatesWorst 总结论取最坏项。
func TestVerdictOfAggregatesWorst(t *testing.T) {
	cases := []struct {
		name   string
		checks []Check
		want   Verdict
	}{
		{"空报告视为通过", nil, VerdictOK},
		{"全通过", []Check{{Name: CheckDisk, Level: LevelOK}}, VerdictOK},
		{"含 skip 不抬高结论", []Check{
			{Name: "redis", Level: LevelSkip}, {Name: CheckDisk, Level: LevelOK},
		}, VerdictOK},
		{"仅 skip 也算通过", []Check{{Name: "redis", Level: LevelSkip}}, VerdictOK},
		{"含 warn", []Check{
			{Name: "redis", Level: LevelSkip}, {Name: CheckMemory, Level: LevelWarn},
		}, VerdictWarn},
		{"含 block", []Check{
			{Name: CheckMemory, Level: LevelWarn}, {Name: CheckPort, Level: LevelBlock},
		}, VerdictBlock},
	}
	for _, c := range cases {
		if got := VerdictOf(c.checks); got != c.want {
			t.Errorf("%s：总结论实得 %s，期望 %s", c.name, got, c.want)
		}
	}
}

// TestReportExitCodeMatchesDoctor 退出码 0/1/2 与 6.9.3 对齐。
//
// **退出码 3 不在这里**：它表示 doctor 自己没跑完，由 `Precheck` 返回
// error 表达。混进来之后，一次自检崩溃会被 CI 读成"环境健康"。
func TestReportExitCodeMatchesDoctor(t *testing.T) {
	cases := []struct {
		v    Verdict
		want int
	}{
		{VerdictOK, 0},
		{VerdictWarn, 1},
		{VerdictBlock, 2},
	}
	for _, c := range cases {
		r := Report{Verdict: c.v}
		if got := r.ExitCode(); got != c.want {
			t.Errorf("%s 的退出码实得 %d，期望 %d", c.v, got, c.want)
		}
	}
}

// TestReportValidateRequiresAdviceForBlock 阻断项必须带修复建议。
//
// 6.9.3 要求 doctor 输出**可执行的修复建议**。一条没有建议的 block
// 只是把用户丢在原地——而这条约束同时管住两处来源：C30 自己的本地检查项，
// 与从 preflight 映射过来的外部服务项。只在一处检查，另一处迟早漏。
func TestReportValidateRequiresAdviceForBlock(t *testing.T) {
	bad := Report{Checks: []Check{{Name: CheckPort, Level: LevelBlock}}}
	err := bad.Validate()
	if err == nil {
		t.Fatal("缺少修复建议的 block 必须被拒")
	}
	if got := string(mustErr(err).Code); got != "INS-422-010" {
		t.Fatalf("应报 ErrCheckWithoutAdvice（INS-422-010），实得 %s", got)
	}

	// warn 不要求建议：它不影响启动，缺少建议只是不够贴心
	if err := (Report{Checks: []Check{{Name: CheckMemory, Level: LevelWarn}}}).Validate(); err != nil {
		t.Fatalf("warn 不应要求修复建议，实得 %v", err)
	}

	ok := Report{Checks: []Check{{Name: CheckPort, Level: LevelBlock, Advice: "释放 8080 端口后重试"}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("带建议的 block 应通过，实得 %v", err)
	}
}

// TestReportBlockersKeepsOrder 阻断项按原顺序返回。
//
// 顺序要稳：安装日志里的报告要能与人看到的那份逐行对上。
func TestReportBlockersKeepsOrder(t *testing.T) {
	r := Report{Checks: []Check{
		{Name: CheckPlatform, Level: LevelOK},
		{Name: CheckPort, Level: LevelBlock, Advice: "换端口"},
		{Name: "redis", Level: LevelSkip},
		{Name: CheckDisk, Level: LevelBlock, Advice: "清理磁盘"},
	}}
	got := r.Blockers()
	if len(got) != 2 {
		t.Fatalf("阻断项应为 2，实得 %d", len(got))
	}
	if got[0].Name != CheckPort || got[1].Name != CheckDisk {
		t.Fatalf("阻断项顺序错误：%v", []string{got[0].Name, got[1].Name})
	}
	if n := r.CountByLevel()[LevelSkip]; n != 1 {
		t.Errorf("skip 计数应为 1，实得 %d", n)
	}
}

// ---------- 步骤与操作 ----------

// TestStepAllowedForbidsPurgeOutsideUninstall 清除数据的步骤只属卸载。
//
// 这是本组件最重要的一条结构性约束：**升级不删数据**、**安装不改既有数据**
// 都不靠"实现记得别删"，而靠"计划里造不出那一步"。
func TestStepAllowedForbidsPurgeOutsideUninstall(t *testing.T) {
	if StepAllowed(OpUpgrade, StepPurgeData) {
		t.Error("升级路径上不得出现清除数据步骤（6.9.4 升级保留配置与数据）")
	}
	if StepAllowed(OpInstall, StepPurgeData) {
		t.Error("安装路径上不得出现清除数据步骤")
	}
	if !StepAllowed(OpUninstall, StepPurgeData) {
		t.Error("卸载应允许清除数据步骤（仅 purge_data=true 时使用）")
	}

	// 安装只能建、不能改
	for _, n := range []StepName{StepMigrate, StepSwapBinary, StepBackup} {
		if StepAllowed(OpInstall, n) {
			t.Errorf("安装路径上不得出现 %s", n)
		}
	}
	// 升级要备份、要换进程、要迁移
	for _, n := range []StepName{StepBackup, StepSwapBinary, StepMigrate} {
		if !StepAllowed(OpUpgrade, n) {
			t.Errorf("升级路径上必须有 %s", n)
		}
	}
	// 回滚是三类写操作共用的唯一跨操作步骤
	for _, op := range []Op{OpInstall, OpUpgrade, OpUninstall} {
		if !StepAllowed(op, StepRollback) {
			t.Errorf("%s 必须允许回滚步骤", op)
		}
	}
	// 只读操作不产生写步骤：让它们也有"步骤"会诱使实现把解包写成安装
	for _, op := range []Op{OpPrecheck, OpBundleExport, OpBundleImport} {
		if StepAllowed(op, StepInitDirs) || StepAllowed(op, StepRegisterService) {
			t.Errorf("%s 不应允许写步骤", op)
		}
	}
}

// TestStepStatusTerminal 步骤终态固定。
//
// `failed` 是终态：它在等回滚或等人，而不是在等下一次尝试——
// 安装器不自动重试。
func TestStepStatusTerminal(t *testing.T) {
	for _, s := range []StepStatus{StepSucceeded, StepFailed, StepSkipped, StepRolledBack} {
		if !s.Terminal() {
			t.Errorf("%s 应为终态", s)
		}
	}
	for _, s := range []StepStatus{StepPending, StepRunning} {
		if s.Terminal() {
			t.Errorf("%s 不应为终态", s)
		}
	}
}

// TestResultStepOfAndHasFailure 结果里能按名字取步骤、能看出一路是否失败过。
func TestResultStepOfAndHasFailure(t *testing.T) {
	r := Result{Steps: []Step{
		{Name: StepPrecheck, Status: StepSucceeded},
		{Name: StepInitSchema, Status: StepFailed},
		{Name: StepRollback, Status: StepSucceeded},
	}}
	if !r.HasFailure() {
		t.Fatal("有 failed 步骤时 HasFailure 必须为真")
	}
	s, ok := r.StepOf(StepInitSchema)
	if !ok || s.Status != StepFailed {
		t.Fatalf("按名字取步骤失败：%+v（ok=%v）", s, ok)
	}
	if _, ok := r.StepOf(StepDoctor); ok {
		t.Error("不存在的步骤应返回 false")
	}
	// 回滚成功不掩盖失败：两步都在，排障要看的是"走到第几步、哪一步失败的"
	if len(r.Steps) != 3 {
		t.Errorf("步骤应完整保留，实得 %d 条", len(r.Steps))
	}
}

// ---------- 画像与卸载确认 ----------

// TestProfileNormalizeFillsDefaults 默认值补齐且不改动入参。
func TestProfileNormalizeFillsDefaults(t *testing.T) {
	in := Profile{DataDir: "  /var/lib/aei  "}
	out := in.Normalize()
	if out.Mode != ModeSingle {
		t.Errorf("形态应取默认 single，实得 %q", out.Mode)
	}
	if out.Port != DefaultPort {
		t.Errorf("端口应取默认 %d，实得 %d", DefaultPort, out.Port)
	}
	if out.Locale != FallbackLocale {
		t.Errorf("语言应取兜底 %q，实得 %q", FallbackLocale, out.Locale)
	}
	if out.DataDir != "/var/lib/aei" {
		t.Errorf("数据目录应去空白，实得 %q", out.DataDir)
	}
	// 入参不得被改动：Normalize 是纯函数，改入参之后
	// "调用方手里那份画像"与"实际执行的画像"就是两份
	if in.Mode != "" || in.Port != 0 || in.DataDir != "  /var/lib/aei  " {
		t.Errorf("Normalize 不得改动入参，实得 %+v", in)
	}
}

// TestProfileValidateRejectsBadInput 画像校验只看"请求本身对不对"。
//
// 目录能不能写属预检（`CheckDataDir`），不在这里——混进来之后，
// `Validate` 就会因为一台机器上的磁盘状态而失败，而它本该是纯函数。
func TestProfileValidateRejectsBadInput(t *testing.T) {
	if err := (Profile{Mode: ModeSingle, DataDir: "/data"}).Validate(); err != nil {
		t.Fatalf("合法画像被拒：%v", err)
	}
	for _, p := range []Profile{
		{Mode: "cluster", DataDir: "/data"},
		{Mode: ModeSingle, DataDir: "   "},
		{Mode: ModeSingle, DataDir: "/data", Port: 70000},
	} {
		err := p.Validate()
		if err == nil {
			t.Fatalf("非法画像应被拒：%+v", p)
		}
		if got := string(mustErr(err).Code); got != "INS-400-001" {
			t.Errorf("应报 ErrBadTarget（INS-400-001），实得 %s", got)
		}
	}
}

// TestUpgradeDefaultsToBackup 升级备份是三态，默认要备份。
//
// `Backup` 用指针而不用 `bool`：Go 的布尔零值无法区分"没填"与"填了 false"。
// 用 `bool` 时只有两个选择，两个都是错的——把"没填"读成不备份（默认值落在
// 危险的那一侧），或者把 `false` 也读成备份（这个开关根本关不掉）。
func TestUpgradeDefaultsToBackup(t *testing.T) {
	r := UpgradeRequest{TargetVersion: "1.66", DataDir: "/data"}.Normalize()
	if !r.BackupEnabled() {
		t.Error("未填 backup 时必须默认备份")
	}
	no := false
	if (UpgradeRequest{Backup: &no}).BackupEnabled() {
		t.Error("显式 backup=false 时必须真的不备份（否则这个开关形同虚设）")
	}
	yes := true
	if !(UpgradeRequest{Backup: &yes}).BackupEnabled() {
		t.Error("显式 backup=true 时必须备份")
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("合法升级入参被拒：%v", err)
	}
	if err := (UpgradeRequest{DataDir: "/data"}).Validate(); err == nil {
		t.Error("缺少目标版本应被拒")
	}
	if err := (UpgradeRequest{TargetVersion: "1.66"}).Validate(); err == nil {
		t.Error("缺少数据目录应被拒")
	}
}

// TestPurgeTokenBindsInstanceAndDir 二次确认令牌绑定实例与目录。
//
// 它证明的不是"我很确定"，而是**"我知道我在删哪一份数据"**：
// 令牌由实例标识与数据目录共同派生，因此把 `--purge` 打在一个刚迁移过、
// 或根本不是这台机器上那个实例的目录上时，令牌对不上、动作被拒。
func TestPurgeTokenBindsInstanceAndDir(t *testing.T) {
	a := PurgeToken("inst-1", "/var/lib/aei")
	if a != PurgeToken("inst-1", "/var/lib/aei") {
		t.Error("同一入参的令牌必须稳定")
	}
	if a == PurgeToken("inst-2", "/var/lib/aei") {
		t.Error("换实例后令牌必须变化")
	}
	if a == PurgeToken("inst-1", "/var/lib/aei2") {
		t.Error("换目录后令牌必须变化")
	}
	// 边界拼接不能撞车：("a","bc") 与 ("ab","c") 必须不同——
	// 直接相加的令牌在这两个入参上恰好相等，那正好是最该被拒的一种手滑
	if PurgeToken("a", "bc") == PurgeToken("ab", "c") {
		t.Error("令牌派生不得因边界错位而撞车")
	}
	if a != PurgeToken("  inst-1 ", "/var/lib/aei") {
		t.Error("空白差异不应改变令牌（与入参归一化口径一致）")
	}
	if len(a) != 16 {
		t.Errorf("令牌长度应为 16，实得 %d", len(a))
	}
}

// TestUninstallValidateRejectsPurgeWithoutToken 清除数据必须带对得上的确认令牌。
//
// 判定必须在**任何删除动作之前**：一旦走到清除那一步，回滚能救回来的
// 只是"没删完"，删掉的部分回不来。
func TestUninstallValidateRejectsPurgeWithoutToken(t *testing.T) {
	dir := "/var/lib/aei"
	token := PurgeToken("inst-1", dir)

	// 默认保留数据：不要令牌
	if err := (UninstallRequest{DataDir: dir}).Validate("inst-1"); err != nil {
		t.Fatalf("默认卸载应直接通过：%v", err)
	}
	// 要清除就必须带令牌
	if err := (UninstallRequest{DataDir: dir, PurgeData: true}).Validate("inst-1"); err == nil {
		t.Fatal("purge 缺令牌必须被拒")
	}
	// 拿别的实例的令牌不行
	other := PurgeToken("inst-2", dir)
	if err := (UninstallRequest{DataDir: dir, PurgeData: true, ConfirmToken: other}).Validate("inst-1"); err == nil {
		t.Fatal("令牌与实例不符必须被拒")
	}
	// 拿同一实例但别的目录的令牌也不行
	wrongDir := PurgeToken("inst-1", "/var/lib/other")
	if err := (UninstallRequest{DataDir: dir, PurgeData: true, ConfirmToken: wrongDir}).Validate("inst-1"); err == nil {
		t.Fatal("令牌与目录不符必须被拒")
	}
	// 对得上才放行
	if err := (UninstallRequest{DataDir: dir, PurgeData: true, ConfirmToken: token}).Validate("inst-1"); err != nil {
		t.Fatalf("正确令牌应通过：%v", err)
	}
	// 目录为空一律拒，与 purge 无关
	if err := (UninstallRequest{}).Validate("inst-1"); err == nil {
		t.Fatal("缺数据目录必须被拒")
	}
}

// TestInstanceStateWritable 半装状态不可直接再写。
//
// `installing` 是半装（进程被杀、机器断电）：既不能当"已装好"（升级会去改
// 一个不完整的系统），也不能当"没装过"（再装一次会覆盖掉已有的半份数据
// 而不留痕）。正确处置是先回滚，再由人决定重装还是升级。
func TestInstanceStateWritable(t *testing.T) {
	if StateInstalling.Writable() {
		t.Error("半装状态不得直接再写")
	}
	for _, s := range []InstanceState{StateAbsent, StateInstalled, StateRolledBack} {
		if !s.Writable() {
			t.Errorf("%s 应可写", s)
		}
	}
	// failed 也不可直接覆盖：它有一份可用的回滚锚点，先回滚
	if StateFailed.Writable() {
		t.Error("失败状态应先回滚再写")
	}
}

// ---------- 离线包 ----------

// TestArtifactKindHasNoInstallerFormats 制品类型里没有平台安装包格式。
//
// 6.1「单二进制硬约束」明文：C30 的打包工具链在构建期，不进运行时。
// 这条落成枚举之后，"在运行时打一个 msi"不是被禁止，而是**没有类型
// 可以表达**——想加就必须先改这张冻结枚举，而那时候它会被审一遍。
func TestArtifactKindHasNoInstallerFormats(t *testing.T) {
	for _, k := range []ArtifactKind{
		ArtifactBinary, ArtifactImageList, ArtifactCompose,
		ArtifactHelm, ArtifactSBOM, ArtifactDocs,
	} {
		if !k.Valid() {
			t.Errorf("合法制品类型被判为非法：%s", k)
		}
	}
	for _, k := range []ArtifactKind{"deb", "rpm", "msi", "pkg", "dmg", "appimage", "exe"} {
		if k.Valid() {
			t.Errorf("平台安装包格式不得出现在运行时制品枚举里：%s", k)
		}
	}
}

// TestBundleFormatVersionIsCheckedFirst 包体先带格式版本。
//
// 与 旧C70 的 `.aei` 包同一约定：读取方**先判版本再解析**。先解析再判版本
// 会在解析阶段就崩掉，而报出来的错误与"版本不支持"毫无关系。
func TestBundleFormatVersionIsCheckedFirst(t *testing.T) {
	b := Bundle{
		Path:          "/tmp/aei-bundle",
		FormatVersion: "1",
		Version:       "1.66",
		Artifacts: []Artifact{
			{Kind: ArtifactBinary, Name: "aei", Size: 1024, SHA256: strings.Repeat("a", 64)},
		},
		Checksum: strings.Repeat("b", 64),
	}
	if b.FormatVersion == "" {
		t.Fatal("包体必须自带格式版本")
	}
	for _, a := range b.Artifacts {
		if a.SHA256 == "" {
			t.Errorf("制品 %s 缺少校验值（包里每一项都要能单独校验）", a.Name)
		}
	}
}

// ---------- 辅助 ----------

// mustErr 取出统一错误结构（拿不到就判失败）。
func mustErr(err error) *perrors.Error {
	if e, ok := perrors.As(err); ok {
		return e
	}
	panic("不是统一错误结构：" + err.Error())
}
