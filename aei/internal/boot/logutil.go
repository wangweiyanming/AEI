package boot

import "github.com/aei/aei/internal/platform/logx"

// bootLog 装配期日志。Logger 未装配（零值 System，如个别单测直接构造）
// 时静默丢弃——日志是观测面，不构成行为判据。
func (s *System) bootLog(level logx.Level, msg string, f logx.Fields) {
	if s.Logger == nil {
		return
	}
	switch level {
	case logx.Error:
		s.Logger.Error(msg, f)
	case logx.Warn:
		s.Logger.Warn(msg, f)
	default:
		s.Logger.Info(msg, f)
	}
}
