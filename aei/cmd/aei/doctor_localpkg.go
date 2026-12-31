package main

// `aei doctor` 的本地经验包一行。
//
// 为什么这一行必须存在：本地包是**部署方放进来的东西**，它坏在哪、被谁挡了、
// 有没有加载，只有这一个地方能一次答全。没有它，唯一的线索是装配日志里那句
// "有 N 个文件未被加载"——数得出来，但说不清是哪一个。
//
// 三种状态刻意分开：
//   - 目录不存在 / 空：`OK`（空态是合法的，出厂就是这样）
//   - 有跳过：`WARN`（系统照常跑，但放进去的包没生效，必须看见）
//   - 装配层不可用：`ERROR`（判不了与"没有"是两件事）

import (
	"fmt"
	"strings"

	"github.com/aei/aei/internal/boot"
	"github.com/aei/aei/internal/platform/preflight"
)

func fromLocalPackages(sys *boot.System) preflight.Result {
	const name = "本地经验包（C11 · ModeLocal）"

	if sys == nil {
		return preflight.Result{
			Kind: "localpkg", Name: name, Status: preflight.StatusError,
			Detail: "装配层不可用：判不了本地包有没有被加载",
		}
	}
	rep := sys.LocalPackages()
	dir := rep.Dir
	if dir == "" {
		dir = "（未配置）"
	}

	if len(rep.Skipped) == 0 {
		if len(rep.Loaded) == 0 {
			return preflight.Result{
				Kind: "localpkg", Name: name, Status: preflight.StatusOK,
				Detail: "0 个：目录 " + dir + " 下没有可加载的包（空态合法）",
			}
		}
		return preflight.Result{
			Kind: "localpkg", Name: name, Status: preflight.StatusOK,
			Detail: fmt.Sprintf("%d 个已加载：%s", len(rep.Loaded), localPkgDigest(rep.Loaded)),
		}
	}

	// 有跳过：逐条点名（文件 + 原因）。这一行是排障入口，省掉原因等于省掉它的用处。
	lines := make([]string, 0, len(rep.Skipped))
	for _, sk := range rep.Skipped {
		lines = append(lines, sk.File+"："+sk.Reason)
	}
	return preflight.Result{
		Kind: "localpkg", Name: name, Status: preflight.StatusWarn,
		Detail: fmt.Sprintf("%d 个已加载、%d 个未加载（目录 %s）：%s",
			len(rep.Loaded), len(rep.Skipped), dir, strings.Join(lines, "；")),
		Advice: "本地包只读且不得覆盖系统库同名包：改内容后重新 serve 即生效；" +
			"要覆盖同名系统包请走 C11 的 Publish（受治理、留痕）",
	}
}

// localPkgDigest 把已加载的包压成一行：`域/名@版本 sha256前12位[归档,已签名]`。
//
// 带摘要是因为「记了」这件事必须能看见：摘要只留在报告里，等于只有代码知道。
// 归档形态多一个标记——**签名过没过**是部署方唯一想从这一行确认的事，
// 让它自己去翻 `aei doctor --json` 等于这一行没做完。
func localPkgDigest(loaded []boot.LocalPkgEntry) string {
	parts := make([]string, 0, len(loaded))
	for _, e := range loaded {
		sum := e.SHA256
		if len(sum) > 12 {
			sum = sum[:12]
		}
		mark := ""
		if e.Format == "zip" {
			mark = "[归档]"
			if e.Signed {
				mark = "[归档,已签名]"
			}
		}
		parts = append(parts, e.Ref.String()+" "+sum+mark)
	}
	return strings.Join(parts, "、")
}
