package adminconsole

import (
	"context"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// Metrics 实时态势：请求校验 → 会话 → 角色门槛 → 动作级授权 → 指标源。
//
// 指标源失败整体报 ADC-503-005，由界面展示「数据暂不可用」；
// 绝不展示假数据，也不拿旧值冒充实时值。回带的快照必须带采集时刻——
// 一个说不清「这是什么时候的数据」的快照，与假数据只有一步之遥。
func (s *Service) Metrics(ctx context.Context, req contract.MetricsRequest) (contract.Snapshot, error) {
	start := s.now()
	defer func() {
		s.meter.Histogram(contract.MetricViewLatencyMS).Observe(float64(s.now().Sub(start).Milliseconds()))
	}()
	if err := req.Validate(); err != nil {
		return contract.Snapshot{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.Snapshot{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.Snapshot{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:metrics"); err != nil {
		return contract.Snapshot{}, err
	}
	if s.metricsSrc == nil {
		return contract.Snapshot{}, missing("metrics")
	}
	snap, err := s.metricsSrc.Collect(ctx, req.EffectiveWindow(), req.EffectiveGranularity())
	if err != nil {
		return contract.Snapshot{}, contract.ErrMetricsUnavailable.Clone().WithDetail("port", "metrics")
	}
	if snap.CollectedAt.IsZero() {
		return contract.Snapshot{}, contract.ErrMetricsUnavailable.Clone().
			WithDetail("why", "指标源回带的快照没有采集时刻")
	}
	snap.Window = req.EffectiveWindow()
	snap.Granularity = req.EffectiveGranularity()
	return snap, nil
}
