// Package jsonrepair 是 C05 输出解析器的默认实现（JSON 提取 + 一次修正重试）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **不受正文中仿 JSON 文本误导**——先按优先级找候选（整体 → 围栏代码块 →
//     括号配对），若扫出多个互不嵌套的候选结构，**判定为受干扰并报 OUT-422-003
//     交人工介入**，绝不随便挑一个当答案
//  2. **不得返回半成品数据**——解析失败或修复无效时 `Data` 恒为 nil
//  3. **修正重试最多 1 次**——硬上限 `MaxRepairHard`，传更大的值也会被夹住，
//     因为重试要再调一次模型，成本会放大
//
// 骨架阶段只支持 JSON 族（json_schema / function_call）；新增 YAML 等类型须同步更新契约卡。
package jsonrepair

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	out "github.com/aei/aei/internal/llm/parser/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 输出解析器实现。
type Service struct {
	mu sync.Mutex

	repairer out.Repairer

	reg       metrics.Registry
	parseTot  metrics.Counter
	repairTot metrics.Counter
	failTot   metrics.Counter

	// lastFail 最近一次失败原因，供健康态回带。
	lastFail string
}

// Option 配置解析器。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithRepairer 注入修正端口（C01 侧）。
func WithRepairer(r out.Repairer) Option { return func(s *Service) { s.repairer = r } }

// New 构造解析器。
func New(opts ...Option) *Service {
	s := &Service{}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.parseTot = s.reg.Counter(out.MetricParseTotal)
	s.repairTot = s.reg.Counter(out.MetricRepairTotal)
	s.failTot = s.reg.Counter(out.MetricFailTotal)
	return s
}

// Parse 解析原始输出；失败时按 maxRepair 自动修正（**硬上限 1 次**）。
func (s *Service) Parse(ctx context.Context, raw string, schema out.Schema, maxRepair int) (out.Parsed, error) {
	if err := schema.Validate(); err != nil {
		return out.Parsed{}, err
	}
	if strings.TrimSpace(raw) == "" {
		return out.Parsed{}, errors.Wrap(out.ErrParseFailed.Code, "raw 为空，无内容可解析", nil)
	}
	if maxRepair < 0 {
		maxRepair = 0
	}
	if maxRepair > out.MaxRepairHard {
		maxRepair = out.MaxRepairHard // **不得超过硬上限**
	}

	s.parseTot.Inc()
	p, err := s.parseOnce(raw, schema)
	if err == nil {
		return p, nil
	}
	// 受干扰（歧义）不重试——让模型再猜一次也还是歧义，直接交人工。
	if p.Ambiguous {
		s.failTot.Inc()
		s.setLastFail(p.Error)
		return p, err
	}
	for i := 0; i < maxRepair; i++ {
		fixed, rerr := s.repairOnce(ctx, raw, schema, p.Error)
		if rerr != nil {
			break
		}
		p2, perr := s.parseOnce(fixed, schema)
		if perr == nil {
			p2.RepairsUsed = i + 1
			return p2, nil
		}
		p = p2
	}
	s.failTot.Inc()
	s.setLastFail(p.Error)
	p.OK = false
	p.Data = nil // **绝不返回半成品数据**
	return p, errors.Wrap(out.ErrParseFailed.Code, "解析失败且修复无效："+p.Error, nil)
}

// Repair 显式触发一次修正（内部会再解析一次）。
func (s *Service) Repair(ctx context.Context, raw string, schema out.Schema, parseErr error) (out.Parsed, error) {
	if err := schema.Validate(); err != nil {
		return out.Parsed{}, err
	}
	reason := ""
	if parseErr != nil {
		reason = parseErr.Error()
	}
	fixed, err := s.repairOnce(ctx, raw, schema, reason)
	if err != nil {
		s.failTot.Inc()
		s.setLastFail(err.Error())
		return out.Parsed{OK: false, Error: err.Error()}, err
	}
	p, perr := s.parseOnce(fixed, schema)
	if perr != nil {
		s.failTot.Inc()
		s.setLastFail(p.Error)
		p.Data = nil
		return p, errors.Wrap(out.ErrParseFailed.Code, "修复后仍解析失败："+p.Error, perr)
	}
	p.RepairsUsed = 1
	return p, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := []health.Check{{
		Name: "repairer",
		Status: func() health.Status {
			if s.repairer == nil {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.repairer == nil {
				return "修正端口未装配：只能解析，不能修正"
			}
			return "已装配"
		}(),
	}}
	checks = append(checks, health.Check{
		Name: "last_parse",
		Status: func() health.Status {
			if s.lastFail != "" {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.lastFail != "" {
				return "最近一次失败：" + s.lastFail
			}
			return "无失败"
		}(),
	})
	return health.Aggregate(out.Component, checks...)
}

// ---------- 内部实现 ----------

func (s *Service) setLastFail(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFail = reason
}

func (s *Service) repairOnce(ctx context.Context, raw string, schema out.Schema, reason string) (string, error) {
	s.mu.Lock()
	r := s.repairer
	s.mu.Unlock()
	if r == nil {
		return "", errors.Wrap(out.ErrParseFailed.Code, "修正端口未装配，无法修正", nil)
	}
	s.repairTot.Inc()
	fixed, err := r.Repair(ctx, out.RepairRequest{Raw: raw, Schema: schema, Error: reason})
	if err != nil {
		return "", errors.Wrap(out.ErrParseFailed.Code, "修正失败", err)
	}
	return fixed, nil
}

// parseOnce 单次解析：找候选 → 判歧义 → 解码 → 校验必需字段。
func (s *Service) parseOnce(raw string, schema out.Schema) (out.Parsed, error) {
	cands := candidates(raw)
	if len(cands) == 0 {
		return out.Parsed{OK: false, Error: "未找到可解析的 JSON 结构"},
			errors.Wrap(out.ErrParseFailed.Code, "未找到可解析的 JSON 结构", nil)
	}
	if len(cands) > 1 {
		// **受仿结构文本干扰**：多个互不嵌套的候选，挑哪个都可能是错的。
		return out.Parsed{OK: false, Ambiguous: true,
				Error: "发现 " + itoa(len(cands)) + " 个互不嵌套的 JSON 结构，无法判定哪一个是结果"},
			errors.Wrap(out.ErrAmbiguous.Code,
				"受内容中仿 JSON 文本干扰（"+itoa(len(cands))+" 个候选），需人工介入", nil)
	}

	var data map[string]any
	if err := json.Unmarshal([]byte(cands[0]), &data); err != nil {
		return out.Parsed{OK: false, Error: "JSON 解析失败：" + err.Error()},
			errors.Wrap(out.ErrParseFailed.Code, "JSON 解析失败", err)
	}
	if schema.Type == out.SchemaFunctionCall {
		// 函数调用定义：结果必须带函数名。
		if _, ok := data["name"]; !ok {
			data["name"] = schema.Function.Name
		}
	}
	if missing := missingRequired(data, schema.Required); len(missing) > 0 {
		return out.Parsed{OK: false,
				Error: "缺少必需字段：" + strings.Join(missing, ",")},
			errors.Wrap(out.ErrParseFailed.Code, "缺少必需字段："+strings.Join(missing, ","), nil)
	}
	return out.Parsed{OK: true, Data: data}, nil
}

// candidates 按优先级提取候选 JSON 片段，只保留**互不嵌套**的顶层结构。
//
// 优先级：① 整段就是 JSON ② ``` 围栏代码块 ③ 括号配对扫出的顶层结构。
// 任一优先级命中即返回，不再往下找——避免把正文里的示例 JSON 也当成结果。
func candidates(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		var probe any
		if err := json.Unmarshal([]byte(trimmed), &probe); err == nil {
			if _, ok := probe.(map[string]any); ok {
				return []string{trimmed}
			}
		}
	}
	if fenced := fencedBlocks(raw); len(fenced) > 0 {
		var out []string
		for _, f := range fenced {
			var probe map[string]any
			if err := json.Unmarshal([]byte(f), &probe); err == nil {
				out = append(out, f)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return topLevelObjects(raw)
}

// fencedBlocks 提取 ```json ... ``` 围栏里的内容。
func fencedBlocks(raw string) []string {
	var out []string
	rest := raw
	for {
		start := strings.Index(rest, "```")
		if start < 0 {
			break
		}
		rest = rest[start+3:]
		// 跳过语言标记（到行尾）。
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		end := strings.Index(rest, "```")
		if end < 0 {
			break
		}
		out = append(out, strings.TrimSpace(rest[:end]))
		rest = rest[end+3:]
	}
	return out
}

// topLevelObjects 用括号配对扫出所有顶层对象（忽略字符串内的括号）。
func topLevelObjects(raw string) []string {
	var out []string
	depth := 0
	start := -1
	inStr := false
	esc := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					out = append(out, raw[start:i+1])
					start = -1
				}
			}
		}
	}
	return out
}

func missingRequired(data map[string]any, required []string) []string {
	var missing []string
	for _, k := range required {
		if v, ok := data[k]; !ok || v == nil {
			missing = append(missing, k)
		}
	}
	return missing
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
