package main

// 开发态替身的自检项。
//
// 单机形态下有一批端口没有真实实现（文档索引、血缘台账、内置工具、技能执行
// 端口……）。它们不是缺陷，是**部署事实**：框架自带的是链路，不是能力本体。
// 缺陷是这些替身此前只在日志里零散留过几行 warn，于是部署方没法回答一个
// 最基本的问题——「我这套系统里现在有几处是替身，分别替的是谁」。
//
// 这一项把台账摊开：healthy 只在**一处都没有**时出现（真接了全部能力），
// 其余一律 warning，因为「跑通了」与「做对了」在替身在场时不是一回事。
// 不报 error：替身在场不影响启动，也不是故障——把它做成 error，doctor 的
// 退出码从此永远非 0，整套自检就没人看了。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/boot"
	"github.com/aei/aei/internal/platform/preflight"
)

// devSubAdvice 是替身清单那一行的建议语。
//
// 它必须说清三件事：① 这些是**可辨识**的占位而不是缺陷；② 真要做到不留替身
// 要换哪些东西；③ 逐处后果在哪看。少一句，读的人就会要么以为系统坏了、
// 要么以为「反正大家都这样」。
const devSubAdvice = "开发态替身是单机形态的**事实**而非缺陷：它们让链路跑得通，" +
	"但「跑通」不代表「做对」。逐处的后果与生产替换点见下面清单；" +
	"真要做到零替身，需要接各组件的能力本体（向量库 / 外部模型 / 各技能实现）。"

// devSubName 是这一行的项名（不含括号里的组件清单）。
//
// **括号里的组件清单必须从台账自己算出来**：此前它是一串手写常量，
// 后来登记点加了两处（旧C28 的能力契约、旧C41 的向量化端），项名没跟上——于是
// 「项名说十处、详情里是十二处」，读的人第一眼就会怀疑清单本身是错的。
//
// 手写清单与代码脱钩这件事，`boot/devsubs.go` 头注释里已经论证过一遍
// （「静态表会和代码脱钩——某处替身换成真实现之后，表里那一行没人删」），
// 这里只是同一个道理换了个位置：**清单是数据的投影，不是第二份数据**。
const devSubName = "开发态替身"

// devSubNameOf 按台账键的前缀（`c01.dev-provider` → `C01`）拼出项名。
//
// 没有数据时不加括号：那时说不出「哪几个组件」，硬报一个集合是另一种假话。
// 排序按组件编号而不是字符串——否则 旧C19 会排到 C03 前面。
func devSubNameOf(subs []boot.DevSubstitute) string {
	seen := make(map[string]bool, len(subs))
	ids := make([]string, 0, len(subs))
	for _, d := range subs {
		id := strings.TrimSpace(d.Key)
		if i := strings.IndexByte(id, '.'); i > 0 {
			id = id[:i]
		}
		id = strings.ToUpper(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return devSubName
	}
	sort.Slice(ids, func(i, j int) bool {
		ni, nj := compNum(ids[i]), compNum(ids[j])
		if ni != nj {
			return ni < nj
		}
		return ids[i] < ids[j]
	})
	return devSubName + "（" + strings.Join(ids, "/") + "）"
}

// compNum 取 `Cnn` 里的编号；不是这个形状的排到最后（不猜它的顺序）。
func compNum(id string) int {
	if len(id) < 2 || id[0] != 'C' {
		return 1 << 30
	}
	n, err := strconv.Atoi(id[1:])
	if err != nil {
		return 1 << 30
	}
	return n
}

// fromDevSubstitutes 读装配层台账（纯读取，不改任何东西）。
// devSubResult 是这一项**唯一**的构造出口。
//
// 收敛成一处是为了让判据钉得住：项名、Kind、Advice 都只能在这里成形，
// 想「退回一个手写项名」就必须改这个函数——而 `TestDevSubResultNameComesFromLedger`
// 正盯着它。上一版三个分支各写一份 preflight.Result，判据只能钉住其中一支，
// 另外两支改坏了也看不见。
func devSubResult(subs []boot.DevSubstitute, status preflight.Status, detail string) preflight.Result {
	r := preflight.Result{
		Kind: "devsub", Name: devSubNameOf(subs), Status: status, Detail: detail,
	}
	if status == preflight.StatusWarn {
		r.Advice = devSubAdvice
	}
	return r
}

// fromDevSubstitutes 读装配层台账（纯读取，不改任何东西）。
func fromDevSubstitutes(sys *boot.System) preflight.Result {
	// 装配层不可用时拿不到台账（subs 为 nil）：此时项名里没有组件清单，
	// 因为「哪几个组件」这件事本身判不了。
	if sys == nil {
		return devSubResult(nil, preflight.StatusError, "装配层不可用：判不了这台机器上有几处替身")
	}
	subs := sys.DevSubstitutes()
	if len(subs) == 0 {
		return devSubResult(subs, preflight.StatusOK, "0 处：所有端口都是真实实现")
	}

	lines := make([]string, 0, len(subs))
	for _, d := range subs {
		// 一行一处：键 · 替的是谁 · 什么是假的
		lines = append(lines, fmt.Sprintf("%s（%s）：%s", d.Key, d.Component, d.Consequence))
	}
	return devSubResult(subs, preflight.StatusWarn,
		fmt.Sprintf("%d 处替身在位：%s", len(subs), strings.Join(lines, "；")))
}
