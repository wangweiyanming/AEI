package contract

// 允许的状态转换。
//
// 为什么要把这张表写进契约而不是塞在实现里：`Run` / `Resume` / `Abort` 三个入口
// 都要判"能不能转"，判据分散到三处必然分叉——届时同一条流程在不同入口下
// 会给出不同的状态，而"这次执行到底算成功还是算中止"只能有一个答案。
var transitions = map[RunState][]RunState{
	StateQueued:    {StateRunning, StateAborted},
	StateRunning:   {StatePaused, StateSucceeded, StateFailed, StateAborted},
	StatePaused:    {StateRunning, StateAborted},
	StateSucceeded: {},
	StateFailed:    {},
	StateAborted:   {},
}

// CanTransit 是否允许从 from 转到 to。
//
// **终态不可再转**：一次执行的结果必须是最终答案。
// 允许"失败之后再来一次"会让"这次执行到底是哪一次"变成需要额外解释的事，
// 而那件该被解释的事（为什么失败）应该在轨迹里，不在状态里。
func CanTransit(from, to RunState) bool {
	if !IsValidRunState(from) || !IsValidRunState(to) {
		return false
	}
	for _, x := range transitions[from] {
		if x == to {
			return true
		}
	}
	return false
}

// AllowedNext 列出 from 允许的下一状态（供错误信息点名"能转到哪"）。
func AllowedNext(from RunState) []RunState {
	out := append([]RunState(nil), transitions[from]...)
	return out
}
