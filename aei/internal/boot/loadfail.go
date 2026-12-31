package boot

// 坏行跳过计数。
//
// 八处持久化适配器的 Load 都做了「坏行跳过」的容错。但「跳过」此前是纯静默的：37 个 continue 零告警
// 零计数，与设计 C27 卡「降级与失败行为」行的
// 口径冲突——那里对中断的要求是「保留待清理清单**并告警**」，静默
// 从来不在选项里。两层语义由此分清并钉死：
//   - 「读不出台账」（Load 整体报错）→ 装配失败 BOOT-503-000（既有
//     口径，恢复失败即装配失败）；
//   - 「读得出但解不开的单行」→ 容错跳过，但每跳一次必须进
//     `aei_<组件>_load_fail_total`——坏行不拖垮启动，坏行也绝不隐形。
//
// 计数器来自装配层的 metrics Registry（/metrics 可见、测试可断言）；
// 直构形态（测试里 `{db: raw}`）没有计数器，note 静默通过——容错
// 路径不因观测面缺席而失效，反过来观测面也不给容错加闸。

import (
	"github.com/aei/aei/internal/platform/metrics"
)

// loadFailCounter 坏行跳过计数器（nil 安全）。
type loadFailCounter struct {
	c metrics.Counter
}

// newLoadFailCounter 从注册中心取 aei_<component>_load_fail_total。
//
// 组件段沿用各契约卡指标族的前缀（旧C36 是 sign、其余同组件名），
// 不另起炉灶——指标面板按组件族聚合时不会多出一支。
func newLoadFailCounter(reg metrics.Registry, component string) loadFailCounter {
	if reg == nil {
		return loadFailCounter{}
	}
	return loadFailCounter{c: reg.Counter(metrics.Name(component, "load_fail_total"))}
}

// note 记一次坏行跳过。nil 安全：没有注册中心时静默通过。
func (l loadFailCounter) note() {
	if l.c != nil {
		l.c.Inc()
	}
}
