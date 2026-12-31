package boot

// 开发态替身台账。
//
// 单机形态下有一批端口没有真实实现：模型替身、分词器、演示连接……
// 它们让链路能跑起来，但**跑起来的东西可能是假的**。此前的做法
// 是逐处 `alerts.emit("warn", ...)`，结果是两个问题：
//
//  1. 只有部分替身发了告警（演示数据、`dev-lookup` 一条都没有）；
//  2. 告警是散句，部署方没法回答「我这套系统里现在有几处是替身、分别替的是谁」。
//
// 台账把这件事变成一个**可枚举**的事实：每个替身在装配点登记一行
// （键 / 替的是谁 / 假的后果 / 生产替换点），装配结束发**一条**汇总告警，
// `aei doctor` 出一行「开发态替身 N 处」并把清单摊开。
//
// 为什么在装配点登记而不是在一张静态表里列全：
// 静态表会和代码脱钩——某处替身被换成真实现之后，表里那一行没人删，
// 于是「台账说 N 处」这个数字从此不可信。登记在装配点，换实现时那一行
// 自然消失，数字跟着降；反过来，**新增替身却忘了登记**会当场露馅
// （判据断言：每个 `newDev*` 构造点在台账里都有对应键，见 devsubs_test.go）。
//
// 键是稳定标识（判据与 doctor 都用它），文案可以改、键不要改。

import (
	"sort"
	"strconv"
	"strings"
	"sync"
)

// DevSubstitute 是一处开发态替身的自述。
type DevSubstitute struct {
	// Key 稳定标识（形如 `c45.doc-index`）；改文案不改键。
	Key string
	// Component 替的是哪个组件（C\d\d 与一句话定位）。
	Component string
	// Consequence 替身在场时，**什么东西其实是假的**（一句话，写给排障的人）。
	Consequence string
	// ReplaceAt 生产替换点：换成什么、或换到哪一层。
	ReplaceAt string
}

// devSubMu 保护台账；装配期单线程写，读可能来自 doctor 的并发请求。
type devSubLedger struct {
	mu   sync.Mutex
	subs []DevSubstitute
	seen map[string]bool
}

// noteDevSub 登记一处替身（同一键重复登记只留第一条）。
func (s *System) noteDevSub(d DevSubstitute) {
	if s == nil || strings.TrimSpace(d.Key) == "" {
		return
	}
	s.devSubs.mu.Lock()
	defer s.devSubs.mu.Unlock()
	if s.devSubs.seen == nil {
		s.devSubs.seen = map[string]bool{}
	}
	if s.devSubs.seen[d.Key] {
		return
	}
	s.devSubs.seen[d.Key] = true
	s.devSubs.subs = append(s.devSubs.subs, d)
}

// DevSubstitutes 返回台账快照（按键排序，调用方可安全持有）。
func (s *System) DevSubstitutes() []DevSubstitute {
	if s == nil {
		return nil
	}
	s.devSubs.mu.Lock()
	defer s.devSubs.mu.Unlock()
	out := make([]DevSubstitute, len(s.devSubs.subs))
	copy(out, s.devSubs.subs)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// announceDevSubstitutes 发**一条**汇总告警。
//
// 逐处发 warn 的做法已经证明会被忽略：13 条 warn 的日志里，第 4 条之后
// 没人再读。汇总成一条并点名「哪里查全部」才有意义——清单的权威出处是
// `aei doctor` 的那一行与 HTTP 侧的管理台，不是日志。
func (s *System) announceDevSubstitutes() {
	subs := s.DevSubstitutes()
	if len(subs) == 0 {
		return
	}
	keys := make([]string, 0, len(subs))
	for _, d := range subs {
		keys = append(keys, d.Key)
	}
	s.alerts.emit("warn", "开发态替身在位 "+strconv.Itoa(len(subs))+" 处（"+strings.Join(keys, " / ")+
		"）：这些端口没有真实实现，跑通不等于做对；逐处的后果与替换点见 `aei doctor` 的「开发态替身」项")
}
