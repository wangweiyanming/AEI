package installer

import "testing"

// 判据：④ 跨代闸与「同版本」检查的**边界**。
//
// 把顺序改了（跨代闸先于同版本检查），但当时留下一个形状没人钉：
// **台账写的已是目标版本、`<data_dir>/version` 标记还停在 0.9**。
// 手工改过台账、或把新目录连同旧标记一起拷过来，都会造出这个形状。
//
// 为什么必须单独一条判据：`TestV271LegacyMarkerRejectedEvenWhenRecordIsCurrent`
// 用的是 `2.68.0 → 2.71.0`，`rec != target`，**压根走不到同版本分支**——
// 它证明不了「两道闸谁先」，只证明了「标记显旧会被拒」。
//
// 顺序反了会怎样：先命中同版本检查 ⇒ 回 `INS-409-007`「已经是最新版」。
// 于是操作者得到一个「无须升级」的结论，而真相是这台实例**根本不能升级**
// （须导出重装）。两条都 fail-closed、都零写入，不会坏数据；但错误的结论
// 会让人把一台跨代实例继续当新代用下去。
func TestV280LegacyMarkerWinsOverSameVersionShortcut(t *testing.T) {
	// 台账 = 目标版本，标记 = 跨代版本。
	e := legacyEnv(t, v271Target, "0.9")
	res, err := v271Upgrade(e, v271Target)

	insFail(t, err, "INS-422-014")
	if got := v271Detail(err, "evidence"); got != "version 标记" {
		t.Fatalf("拒因证据应点名 version 标记，实得 %q", got)
	}
	// 反向确认：**不得**是「已经是最新版」——那正是本判据要拦的错结论。
	if got := insCode(err); got == "INS-409-007" {
		t.Fatalf("台账=目标+标记显旧时不得回同版本（%s），否则操作者会以为无须升级", got)
	}
	// 零写入的保证照旧：拒绝发生在任何步骤之前。
	if e.storage.wrote() {
		t.Errorf("跨代拒绝前不得有任何写入，实得 %v", e.storage.ops)
	}
	if len(res.Steps) != 0 {
		t.Errorf("跨代拒绝不得产生步骤，实得 %v", stepNames(res))
	}
	if e.schema.calls != 0 || e.backups.backups != 0 {
		t.Errorf("跨代拒绝前不得迁移或备份（迁移 %d / 备份 %d）", e.schema.calls, e.backups.backups)
	}
}

// TestV280SameVersionStillRejected 反向钉住：**同代**实例重复升级仍必须
// 回 `INS-409-007`。上一条把闸往前挪了，这条保证挪过头没有把
// 「同版本不是成功」这条既有语义吃掉。
func TestV280SameVersionStillRejected(t *testing.T) {
	e := legacyEnv(t, v271Target, v271Target)
	_, err := v271Upgrade(e, v271Target)
	insFail(t, err, "INS-409-007")
}

// TestV280UpgradeWithoutMarkerStillRuns 标记不存在是 1.0+ 首次升级的
// 正常形态（install 不写 version 文件），不得被跨代闸误拦。
func TestV280UpgradeWithoutMarkerStillRuns(t *testing.T) {
	e := legacyEnv(t, v271Current, "")
	if _, err := v271Upgrade(e, v271Target); err != nil {
		t.Fatalf("同代实例（无标记）应可升级，实得 %v", err)
	}
	if !e.storage.wrote() {
		t.Fatal("升级必须真的写下去（否则本条判据是空跑）")
	}
}
