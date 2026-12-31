// Package boot：模块参数目录与生效值解析（Lite）。
//
// Lite 只剩一个功能模块参数（Expertise 评测窗口）；文档 / 输入 / 执行三模块
// 已整体删除，对应参数目录项随之一并移除。旧C38 配置版本库已删除，
// 参数读口一律回落契约默认值。
package boot

import (
	"context"
	"strconv"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	ev "github.com/aei/aei/internal/expertise/evaluator/contract"
)

// paramEvaluatorTimeout 专家评测（C10）的整体超时。
const paramEvaluatorTimeout = "expertise.evaluator.timeout_seconds"

// paramSpecs 返回参数目录（Lite 只保留 expertise 一项）。
func paramSpecs() []adc.ParamSpec {
	return []adc.ParamSpec{
		{
			Module: "expertise", Path: paramEvaluatorTimeout,
			LabelKey: "admin.param.expertise_eval_timeout", ReaderKey: "admin.param.reader.expertise",
			Kind: adc.ParamInt, Default: strconv.Itoa(int(ev.DefaultTimeout / time.Second)),
			Min: ev.TimeoutMin.Seconds(), Max: ev.TimeoutMax.Seconds(),
		},
	}
}

// Params 是模块参数的读口。零值不可用，一律由 `Params{sys: s}` 构造。
type Params struct{ sys *System }

// ParamSpecs 实现 C32 的目录来源。
func (p Params) ParamSpecs(context.Context) ([]adc.ParamSpec, error) { return paramSpecs(), nil }

// EvaluatorTimeout C10 评测的整体窗口（默认值）。
func (p Params) EvaluatorTimeout(ctx context.Context) time.Duration {
	return ev.DefaultTimeout
}
