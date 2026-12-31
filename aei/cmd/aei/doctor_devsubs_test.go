package main

// doctor 的「开发态替身」项名判据。
//
// 这一行曾经是一串手写常量：`开发态替身（C01/C03/旧C7/C11/旧C19/旧C25/旧C45/旧C51/C18/旧C54）`。
// 后来登记点增加了旧C28（能力契约）与旧C41（向量化端），项名没跟上——同一行里
// 项名说十处、详情里列十二处。用户第一眼就会怀疑清单是错的，而真正错的是项名。
//
// 判据的形状是「项名必须能从台账算出来」，不是「项名等于某个字符串」：
// 后者只是把同一个错换个地方再写一遍。

import (
	"strings"
	"testing"

	"github.com/aei/aei/internal/boot"
	"github.com/aei/aei/internal/platform/preflight"
)

func TestDevSubNameDerivedFromLedger(t *testing.T) {
	subs := []boot.DevSubstitute{
		{Key: "c41.embedder", Component: "C41 向量化端"},
		{Key: "c28.dev-capability", Component: "C28 的能力契约"},
		{Key: "c01.dev-provider", Component: "C01 模型网关"},
		{Key: "c19.dev-demo", Component: "C19/C20 演示连接"},
		// 同键重复：台账在 noteDevSub 已去重，这里再兜一层——
		// 项名里出现两次 旧C28 会让「几处」与「几个组件」混起来。
		{Key: "c28.dev-capability"},
	}
	got := devSubNameOf(subs)
	want := "开发态替身（C01/C19/C28/C41）"
	if got != want {
		t.Fatalf("项名应由台账键推导：want %q got %q", want, got)
	}
}

func TestDevSubNameSortsByComponentNumber(t *testing.T) {
	// 按组件编号排，不按字符串排：字符串序会把 C19 / C25 排到 C03 前面，
	// 而这一行的用途就是让人从上到下数一遍。
	subs := []boot.DevSubstitute{
		{Key: "c18.x"}, {Key: "c03.x"}, {Key: "c25.x"}, {Key: "c19.x"}, {Key: "c7.x"},
	}
	got := devSubNameOf(subs)
	want := "开发态替身（C03/C7/C18/C19/C25）"
	if got != want {
		t.Fatalf("应按编号排序：want %q got %q", want, got)
	}
}

func TestDevSubNameWithoutLedger(t *testing.T) {
	// 没有台账就没有「哪几个组件」可言，硬报一个集合是另一种假话。
	for _, subs := range [][]boot.DevSubstitute{nil, {}, {{Key: ""}}} {
		if got := devSubNameOf(subs); got != devSubName {
			t.Fatalf("空台账应只回项名，实得 %q", got)
		}
	}
}

// TestDevSubResultNameComesFromLedger 钉的是**唯一的构造出口**。
//
// 只测 helper 是不够的：把调用点退回成一个手写常量，helper 的测试照样全绿
// （第一版就是这样，反证时没红）。所以这里从 devSubResult 走一遍，
// 三个状态各来一次——想退回手写项名，就得改这个函数，改了就红。
func TestDevSubResultNameComesFromLedger(t *testing.T) {
	subs := []boot.DevSubstitute{
		{Key: "c28.dev-capability"}, {Key: "c41.embedder"},
	}
	for _, st := range []preflight.Status{preflight.StatusOK, preflight.StatusWarn} {
		r := devSubResult(subs, st, "detail")
		if r.Name != "开发态替身（C28/C41）" {
			t.Fatalf("状态 %v：项名必须由台账推导，实得 %q", st, r.Name)
		}
		if r.Kind != "devsub" {
			t.Fatalf("Kind 写错：%q", r.Kind)
		}
	}
	// 装配层不可用（subs nil）：项名里不出现组件清单。
	r := devSubResult(nil, preflight.StatusError, "detail")
	if r.Name != devSubName {
		t.Fatalf("无台账时的项名应只是 %q，实得 %q", devSubName, r.Name)
	}
	// Advice 只在 warning 时给：error 行挂一句「这不是缺陷」的建议会自相矛盾。
	if r.Advice != "" {
		t.Fatalf("error 行不该带建议语，实得 %q", r.Advice)
	}
	if w := devSubResult(subs, preflight.StatusWarn, "detail"); w.Advice != devSubAdvice {
		t.Fatalf("warning 行必须带建议语")
	}
}

func TestDevSubNameKeepsUnknownPrefixes(t *testing.T) {
	// 键前缀不是 Cnn 的时候不猜顺序，但也不能把它丢掉——
	// 丢掉等于项名又说少了一处，正是这次要修的那类错。
	subs := []boot.DevSubstitute{{Key: "x9.weird"}, {Key: "c01.x"}}
	got := devSubNameOf(subs)
	if !strings.Contains(got, "X9") || !strings.Contains(got, "C01") {
		t.Fatalf("非 Cnn 前缀应保留在项名里，实得 %q", got)
	}
	if strings.Index(got, "C01") > strings.Index(got, "X9") {
		t.Fatalf("Cnn 应排在未知前缀之前，实得 %q", got)
	}
}

// TestDevSubFromAssemblyLayerNilIsError —— 装配层拿不到时这一项要报错，不是报「0 处」。
//
// 这条守住的是判据本身的可信度：`0 处：所有端口都是真实实现` 与
// `判不了` 是两件事，把后者说成前者，等于告诉部署方「这里没问题」。
func TestDevSubFromAssemblyLayerNilIsError(t *testing.T) {
	r := fromDevSubstitutes(nil)
	if r.Status != preflight.StatusError {
		t.Fatalf("装配层不可用必须报 Error（不能报成 0 处替身），实得 %v", r.Status)
	}
	if r.Name != devSubName {
		t.Fatalf("判不了的时候项名里不该出现组件清单，实得 %q", r.Name)
	}
	if !strings.Contains(r.Detail, "装配层") {
		t.Fatalf("详请应点名装配层，实得 %q", r.Detail)
	}
}
