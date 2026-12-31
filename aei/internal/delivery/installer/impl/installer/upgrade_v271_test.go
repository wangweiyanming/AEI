package installer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// 升级代际判据：旧 1.0 之前实例的拒绝路径。
//
// 两件事各自要能变红：
//   - 跨代实例必须**在任何写入之前**被诚实拒绝
//   - 升级 / 安装必须把二进制真正落到实例内（以前只写一个 version 标记）
//
// 夹具刻意用「直接铺台账 + 铺 version 标记」造老实例，不跑 install：
// 跑 install 会写当前版本，反而造不出 0.9 形态。
const (
	v271Current = "2.68.0"
	v271Target  = "2.71.0"
	v271Binary  = "/usr/local/bin/aei"
	v271OldBody = "binary-body-2.71"
	v271NewBody = "binary-body-2.71-NEW"
)

func legacyEnv(t *testing.T, recVersion, marker string) *insEnv {
	t.Helper()
	e := newInsEnv(t)
	e.store.recs = append(e.store.recs, contract.Record{
		InstanceID:  "inst-legacy",
		Mode:        contract.ModeSingle,
		Version:     recVersion,
		DataDir:     e.dataDir,
		State:       contract.StateInstalled,
		InstalledAt: time.Unix(1600000000, 0).UTC(),
	})
	if marker != "" {
		e.storage.files[filepath.Join(e.dataDir, versionFile)] = []byte(marker + "\n")
	}
	return e
}

func v271Upgrade(e *insEnv, to string) (contract.Result, error) {
	return e.svc.Upgrade(context.Background(), contract.UpgradeRequest{TargetVersion: to, DataDir: e.dataDir})
}

func v271Detail(err error, key string) string {
	v, _ := insDetail(err, key)
	return fmt.Sprint(v)
}

// ---------- A：跨代识别与诚实拒绝 ----------

func TestV271LegacyRecordRejectedBeforeAnyWrite(t *testing.T) {
	e := legacyEnv(t, "0.9", "")
	res, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	for _, k := range []string{"reason", "evidence", "current_version", "floor_version", "advice"} {
		if _, ok := insDetail(err, k); !ok {
			t.Errorf("跨代拒绝必须点名 %s，实得 %v", k, err)
		}
	}
	if !strings.Contains(v271Detail(err, "advice"), "重装") {
		t.Errorf("跨代拒绝必须给重装指引，实得 %q", v271Detail(err, "advice"))
	}
	if got := v271Detail(err, "floor_version"); got != floorVersion {
		t.Errorf("地板版本应点名 %s，实得 %q", floorVersion, got)
	}
	if got := v271Detail(err, "reason"); got != "legacy-version" {
		t.Errorf("拒因应为 legacy-version，实得 %q", got)
	}
	if e.storage.wrote() {
		t.Errorf("跨代拒绝前不得有任何写入，实得 %v", e.storage.ops)
	}
	if e.backups.backups != 0 || e.schema.calls != 0 {
		t.Errorf("跨代拒绝前不得备份或迁移（备份 %d / 迁移 %d）", e.backups.backups, e.schema.calls)
	}
	if len(e.store.recs) != 1 {
		t.Errorf("跨代拒绝不得追加台账，实得 %d 条", len(e.store.recs))
	}
	if len(res.Steps) != 0 {
		t.Errorf("跨代拒绝不得产生步骤，实得 %v", stepNames(res))
	}
}

func TestV271LegacyMarkerRejectedEvenWhenRecordIsCurrent(t *testing.T) {
	e := legacyEnv(t, v271Current, "0.9")
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "evidence"); got != "version 标记" {
		t.Errorf("拒因证据应点名 version 标记，实得 %q", got)
	}
}

func TestV271LegacyRecordRejectedEvenWhenMarkerIsCurrent(t *testing.T) {
	e := legacyEnv(t, "0.9", v271Current)
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "evidence"); got != "install_records" {
		t.Errorf("拒因证据应点名台账，实得 %q", got)
	}
}

// TestV271GenerationBoundaryIsNumericNotLexicographic 是字典序陷阱的专门判据：
// "0.9" 与 "0.10" 的字典序与数值序相反。
func TestV271GenerationBoundaryIsNumericNotLexicographic(t *testing.T) {
	reject := []string{"0.9", "0.9.0", "0.8.9", "v0.9", "0.10", "dev", "", "2.x"}
	for _, v := range reject {
		e := legacyEnv(t, v, "")
		_, err := v271Upgrade(e, v271Target)
		if err == nil || insCode(err) != "INS-422-014" {
			t.Errorf("版本 %q 应判跨代并拒绝，实得 %v", v, err)
		}
	}
	allow := []string{"1.0", "1.0.0", "1.0.1", "1.66", v271Current, "2.100.0", "3.0.0", "v2.68.0"}
	for _, v := range allow {
		e := legacyEnv(t, v, "")
		if _, err := v271Upgrade(e, v271Target); err != nil {
			t.Errorf("版本 %q 应可升级，实得 %v", v, err)
		}
	}
}

func TestV271ParseReleaseTable(t *testing.T) {
	cases := []struct {
		raw   string
		ok    bool
		below bool
		major int
		minor int
	}{
		{"0.9", true, true, 0, 9},
		{"0.10", true, true, 0, 10},
		{"2.100", true, false, 2, 100},
		{"v2.68.0-rc1", true, false, 2, 68},
		{"1.0", true, false, 1, 0},
		{"1.0.0", true, false, 1, 0},
		{"3.0.0", true, false, 3, 0},
		{"dev", false, false, 0, 0},
		{"2.x", false, false, 0, 0},
		{"", false, false, 0, 0},
	}
	for _, c := range cases {
		v, ok := parseRelease(c.raw)
		if ok != c.ok || v.major != c.major || v.minor != c.minor {
			t.Errorf("parseRelease(%q) = %+v,%v，期望 ok=%v major=%d minor=%d", c.raw, v, ok, c.ok, c.major, c.minor)
		}
		if ok && v.belowFloor() != c.below {
			t.Errorf("parseRelease(%q).belowFloor() = %v，期望 %v", c.raw, v.belowFloor(), c.below)
		}
	}
}

func TestV271TargetBelowFloorRejected(t *testing.T) {
	e := legacyEnv(t, v271Current, "")
	_, err := v271Upgrade(e, "0.9")
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "reason"); got != "target-below-floor" {
		t.Errorf("拒因应为 target-below-floor，实得 %q", got)
	}
}

func TestV271UnparsableTargetIsBadRequest(t *testing.T) {
	e := legacyEnv(t, v271Current, "")
	_, err := v271Upgrade(e, "dev")
	insFail(t, err, "INS-400-001")
}

func TestV271UnparsableRecordIsRejected(t *testing.T) {
	e := legacyEnv(t, "dev", "")
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "reason"); got != "version-unparsable" {
		t.Errorf("拒因应为 version-unparsable，实得 %q", got)
	}
}

func TestV271MarkerStatUnreadableIsRejected(t *testing.T) {
	e := legacyEnv(t, v271Current, v271Current)
	e.storage.failStat[filepath.Join(e.dataDir, versionFile)] = errors.New("stat failed")
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "reason"); got != "version-marker-unreadable" {
		t.Errorf("标记取不到状态必须按不可信拒绝，实得 %q", got)
	}
}

func TestV271MarkerUnreadableIsRejected(t *testing.T) {
	e := legacyEnv(t, v271Current, v271Current)
	e.storage.failRead[filepath.Join(e.dataDir, versionFile)] = errors.New("marker read failed")
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "reason"); got != "version-marker-unreadable" {
		t.Errorf("读不了的标记必须按不可信拒绝，实得 %q", got)
	}
}

func TestV271MissingMarkerIsNotEvidence(t *testing.T) {
	// 1.0+ 首次升级时 install 不写 version 文件；缺标记是正常形态。
	e := legacyEnv(t, v271Current, "")
	if _, err := v271Upgrade(e, v271Target); err != nil {
		t.Fatalf("缺 version 标记不应误判跨代：%v", err)
	}
}

// ---------- B：二进制真的落进实例 ----------

func TestV271InstallPlacesBinaryInsideInstance(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("安装后实例内二进制应与源逐字节一致，实得 %q", got)
	}
	if len(e.reg.specs) != 1 || e.reg.specs[0].Binary != dst {
		t.Fatalf("服务定义必须指向实例内二进制 %s，实得 %+v", dst, e.reg.specs)
	}
	if strings.Contains(e.reg.specs[0].Binary, "usr/local") {
		t.Errorf("服务定义不得指向解压包路径：%q", e.reg.specs[0].Binary)
	}
}

func TestV271UpgradeReplacesBinaryAndKeepsPrevious(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte(v271NewBody)
	no := false
	res, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: v271Target, DataDir: e.dataDir, Backup: &no,
	})
	if err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	if got := string(e.storage.files[dst]); got != v271NewBody {
		t.Errorf("升级后实例内二进制必须是新版，实得 %q", got)
	}
	if got := string(e.storage.files[dst+".previous"]); got != v271OldBody {
		t.Errorf("--no-backup 时旧二进制必须留在 .previous 供回滚，实得 %q", got)
	}
	if got := string(e.storage.files[filepath.Join(e.dataDir, versionFile)]); got != v271Target+"\n" {
		t.Errorf("版本标记应写目标版本，实得 %q", got)
	}
	sw, ok := res.StepOf(contract.StepSwapBinary)
	if !ok || sw.Status != contract.StepSucceeded {
		t.Fatalf("换二进制步骤应成功，实得 %+v", sw)
	}
	if !strings.Contains(sw.Detail, "二进制已原地替换") {
		t.Errorf("步骤详情必须如实说明已替换，实得 %q", sw.Detail)
	}
	if strings.Contains(sw.Detail, "二进制本体由包管理器") {
		t.Errorf("步骤详情不得再声称不换二进制：%q", sw.Detail)
	}
	if len(e.reg.specs) < 2 || e.reg.specs[len(e.reg.specs)-1].Binary != dst {
		t.Errorf("升级后服务定义必须指向实例内二进制，实得 %+v", e.reg.specs)
	}
}

func TestV271UpgradeWithBackupDropsPrevious(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte(v271NewBody)
	if _, err := v271Upgrade(e, v271Target); err != nil {
		t.Fatalf("升级应成功：%v", err)
	}
	prev := installedBinaryPath(e.dataDir, v271Binary) + ".previous"
	if _, exists, _ := e.storage.Stat(context.Background(), prev); exists {
		t.Error("有备份时旧副本应清掉（备份目录里已有一份）")
	}
}

func TestV271MissingBinarySourceFailsUpgrade(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	delete(e.storage.files, v271Binary)
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-404-004")
	if got := string(e.storage.files[filepath.Join(e.dataDir, versionFile)]); got == v271Target+"\n" {
		t.Error("源二进制读不到时不得写版本标记报成功")
	}
}

func TestV271EmptyBinarySourceFailsUpgrade(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte{}
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-404-004")
}

func TestV271BinaryWriteMismatchFailsUpgrade(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte(v271NewBody)
	e.storage.mutateWrite[installedBinaryPath(e.dataDir, v271Binary)+".new"] = []byte("corrupted")
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-404-004")
	dst := installedBinaryPath(e.dataDir, v271Binary)
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("写回不一致时不得替换正式二进制，实得 %q", got)
	}
}

func TestV271RollbackRestoresBinaryAndVersionMarker(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte(v271NewBody)
	e.schema.err = errors.New("migration boom")
	_, err := v271Upgrade(e, v271Target)
	if err == nil {
		t.Fatal("迁移失败时升级必须失败")
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("回滚后二进制必须退回升级前版本，实得 %q", got)
	}
	if got := string(e.storage.files[filepath.Join(e.dataDir, versionFile)]); got != v271Current+"\n" {
		t.Errorf("回滚后 version 标记必须一起退回，实得 %q", got)
	}
}

func TestV271RollbackWithoutBackupStillRestoresBinary(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	e.storage.files[v271Binary] = []byte(v271NewBody)
	e.schema.err = errors.New("migration boom")
	no := false
	_, err := e.svc.Upgrade(context.Background(), contract.UpgradeRequest{
		TargetVersion: v271Target, DataDir: e.dataDir, Backup: &no,
	})
	if err == nil {
		t.Fatal("迁移失败时升级必须失败")
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("无备份时二进制仍须退回（不能依赖 backups.Restore），实得 %q", got)
	}
}

// TestV271PlaceBinaryFailurePutsOldBackImmediately 直接打 placeBinary 的失败路径：
// 不走 upgrade 的回滚兜底，才能验出「替换失败就地放回」这一层保护本身。
func TestV271PlaceBinaryFailurePutsOldBackImmediately(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	e.storage.files[v271Binary] = []byte(v271NewBody)
	e.storage.failRename[dst+".new"] = errors.New("rename blocked")
	_, _, _, err := e.svc.placeBinary(context.Background(), e.dataDir)
	if err == nil {
		t.Fatal("原子替换失败时 placeBinary 必须返回错误")
	}
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("placeBinary 失败必须就地放回旧二进制，实得 %q", got)
	}
}

func TestV271SwapFailurePutsOldBinaryBack(t *testing.T) {
	e := newInsEnv(t)
	if _, err := e.install(); err != nil {
		t.Fatalf("前置安装失败：%v", err)
	}
	dst := installedBinaryPath(e.dataDir, v271Binary)
	// 让**原子替换**这一步失败（临时文件已写好、旧文件已让位）：
	// 这是唯一能验出「失败后把旧二进制放回原位」的形态。
	e.storage.files[v271Binary] = []byte(v271NewBody)
	e.storage.failRename[dst+".new"] = errors.New("rename blocked")
	_, err := v271Upgrade(e, v271Target)
	if err == nil {
		t.Fatal("替换失败时升级必须失败")
	}
	if got := string(e.storage.files[dst]); got != v271OldBody {
		t.Errorf("替换失败不得把实例留在没有二进制的状态，实得 %q", got)
	}
}

// TestV275LegacyMarkerBeatsSameVersion —— 台账写的是目标版本、`version` 标记
// 仍是 0.9 时，必须先报「跨代须重装」（INS-422-014），不能报「已经是最新版」。
//
// 这是修的那处顺序缺陷的判据。旧顺序把「同版本」检查放在代际闸之前，
// 于是「手工改过台账」或「跨目录拷过实例」的现场会拿到 INS-409-007——
// 一个「无须升级」的结论，而真相是这台实例**根本不能升级**。
// 两条都是 fail-closed、都零写入，所以不会坏数据；错的是结论。
func TestV275LegacyMarkerBeatsSameVersion(t *testing.T) {
	e := legacyEnv(t, v271Target, "0.9.0")
	res, err := v271Upgrade(e, v271Target)

	insFail(t, err, "INS-422-014")
	if code := insCode(err); code == "INS-409-007" {
		t.Fatalf("台账=目标版本但标记显旧，必须报跨代（422-014），不得报同版本（409-007）：实得 %s", code)
	}
	if res.OK {
		t.Fatal("拒绝升级时不得报 ok=true")
	}
	// 零写入：备份 / 迁移 / 换二进制一个都不许开始。
	for _, s := range res.Steps {
		switch s.Name {
		case contract.StepBackup, contract.StepSwapBinary, contract.StepMigrate:
			t.Fatalf("跨代拒绝必须发生在任何写入之前，但走到了 %s（%s）", s.Name, s.Status)
		}
	}
	if ev := v271Detail(err, "evidence"); !strings.Contains(ev, "version 标记") {
		t.Fatalf("拒绝理由要点名证据来源（version 标记），实得 %q", ev)
	}
}

// TestV275SameVersionStillConflictsWhenGenerationIsFine —— 反向：代际没问题时，
// 同版本仍是 409。上一条不能靠「永远报 422」通过。
func TestV275SameVersionStillConflictsWhenGenerationIsFine(t *testing.T) {
	e := legacyEnv(t, v271Target, v271Target)
	if _, err := v271Upgrade(e, v271Target); err == nil {
		t.Fatal("同版本升级必须报错")
	} else if code := insCode(err); code != "INS-409-007" {
		t.Fatalf("代际没问题时同版本应报 409-007，实得 %s", code)
	}
}
