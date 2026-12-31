// Package logx 提供结构化日志的最小实现。
//
// 两条约束来自设计文档：
//   - C21 审计服务要求日志含主体、对象、时间、结果与原因，故日志一律结构化
//   - C28 脱敏服务要求"敏感字段在日志中 100% 被处理"，故本包预留脱敏钩子，
//     由装配层注入 C28 的 Mask；未注入钩子时敏感字段一律按最严处理（打码）
//
// 本包属平台层，不依赖任何组件契约（因此不直接 import C28）。
package logx

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Level 日志级别。
type Level string

const (
	Debug Level = "debug"
	Info  Level = "info"
	Warn  Level = "warn"
	Error Level = "error"
)

func (l Level) rank() int {
	switch l {
	case Debug:
		return 0
	case Info:
		return 1
	case Warn:
		return 2
	case Error:
		return 3
	}
	return 1
}

// Fields 是结构化的附加字段。
type Fields map[string]any

// MaskHook 是脱敏钩子：输入待输出的字段，返回可安全输出的字段。
type MaskHook func(Fields) Fields

// Logger 结构化日志器。
type Logger struct {
	mu      sync.Mutex
	w       io.Writer
	comp    string
	level   Level
	fields  Fields
	hook    MaskHook
	onError func(error)
}

// Option 配置日志器。
type Option func(*Logger)

// WithLevel 设置最低输出级别。
func WithLevel(l Level) Option { return func(g *Logger) { g.level = l } }

// WithFields 附加固定字段（如 tenant_id、agent_id）。
func WithFields(f Fields) Option { return func(g *Logger) { g.fields = merge(g.fields, f) } }

// WithMaskHook 注入脱敏钩子（由装配层接 C28 的 Mask）。
func WithMaskHook(h MaskHook) Option { return func(g *Logger) { g.hook = h } }

// New 创建日志器，默认输出到 stdout、级别 info。
func New(component string, w io.Writer, opts ...Option) *Logger {
	if w == nil {
		w = os.Stdout
	}
	g := &Logger{w: w, comp: component, level: Info, fields: Fields{}}
	for _, o := range opts {
		o(g)
	}
	return g
}

// With 派生一个带附加字段的日志器。
// 字段 map 必须先复制再合并：merge 是就地写入，直接在 g.fields 上合并
// 会把派生字段污染回父日志器（与 errors.WithDetail 的就地修改同一类坑）。
func (g *Logger) With(f Fields) *Logger {
	fields := merge(Fields{}, g.fields)
	fields = merge(fields, f)
	return &Logger{w: g.w, comp: g.comp, level: g.level, hook: g.hook, onError: g.onError, fields: fields}
}

func (g *Logger) log(l Level, msg string, f Fields) {
	if l.rank() < g.level.rank() {
		return
	}
	rec := Fields{
		"ts":        time.Now().UTC().Format(time.RFC3339Nano),
		"level":     string(l),
		"component": g.comp,
		"msg":       msg,
	}
	rec = merge(rec, g.fields)
	rec = merge(rec, f)
	if g.hook != nil {
		rec = g.hook(rec)
	} else {
		rec = defaultMask(rec)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := json.NewEncoder(g.w).Encode(rec); err != nil && g.onError != nil {
		g.onError(err)
	}
}

func (g *Logger) Debug(msg string, f ...Fields) { g.log(Debug, msg, join(f)) }
func (g *Logger) Info(msg string, f ...Fields)  { g.log(Info, msg, join(f)) }
func (g *Logger) Warn(msg string, f ...Fields)  { g.log(Warn, msg, join(f)) }
func (g *Logger) Error(msg string, f ...Fields) { g.log(Error, msg, join(f)) }

func join(fs []Fields) Fields {
	if len(fs) == 0 {
		return nil
	}
	out := Fields{}
	for _, f := range fs {
		out = merge(out, f)
	}
	return out
}

func merge(dst, src Fields) Fields {
	if dst == nil {
		dst = Fields{}
	}
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// sensitiveKeys 与 errors.Response 同源：绝不让凭据与敏感字段进入日志。
var sensitiveKeys = []string{
	"password", "secret", "token", "api_key", "authorization",
	"private_key", "credential", "access_key", "cookie",
}

// defaultMask 是未注入 C28 时的兜底：命中特征即整体打码。
// 依据 C28 降级语义：规则加载失败按 full 最严策略处理，绝不失效为"不脱敏"。
func defaultMask(f Fields) Fields {
	for k := range f {
		lk := strings.ToLower(k)
		for _, s := range sensitiveKeys {
			if strings.Contains(lk, s) {
				f[k] = "[redacted]"
				break
			}
		}
	}
	return f
}
