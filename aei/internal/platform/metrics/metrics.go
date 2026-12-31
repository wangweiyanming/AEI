// Package metrics 定义指标命名与采集接口。
//
// 依据 5.14 全局约定：指标名统一 `aei_<component>_<metric>`，如 aei_ruleengine_check_total；
// 与 6.8.2 的关键指标对齐。组件契约卡中的「健康与指标」字段列出的指标名即由此拼接。
//
// 本包只提供无依赖的内存实现（单机形态够用，且便于契约测试断言）；
// 规模化形态下由同一 Registry 接口换成 OpenTelemetry 导出实现。
package metrics

import (
	"strings"
	"sync"
)

// Name 拼装指标名：aei_<component>_<metric>。
func Name(component, metric string) string {
	component = strings.Trim(component, "_")
	metric = strings.Trim(metric, "_")
	if component == "" {
		return "aei_" + metric
	}
	return "aei_" + component + "_" + metric
}

// Counter 单调递增计数。
type Counter interface {
	Inc()
	Add(delta float64)
	Value() float64
}

// Gauge 可增可减的瞬时值。
type Gauge interface {
	Set(v float64)
	Add(delta float64)
	Value() float64
}

// Histogram 观测分布；内存实现保留 count/sum/min/max/last，供契约测试断言。
type Histogram interface {
	Observe(v float64)
	Count() int64
	Sum() float64
	Max() float64
	Last() float64
}

// Registry 是指标注册中心。组件在构造时声明自己要用的指标。
type Registry interface {
	Counter(name string) Counter
	Gauge(name string) Gauge
	Histogram(name string) Histogram
	Snapshot() map[string]float64
}

// ---------- 内存实现 ----------

// num 是计数器与瞬时值的底层存储。
//
// **自带锁，不依赖调用方串行化**：指标打点发生在业务热路径上
// （例如 C29 的取词会在界面渲染时被并发调用），
// 让每个调用方自己加锁既不现实也容易漏。Mem 的锁只保护注册表本身，
// 保护不了这里的值——早期版本正是因此存在数据竞争。
type num struct {
	mu sync.Mutex
	v  float64
}

func (n *num) Inc() { n.Add(1) }
func (n *num) Set(v float64) {
	n.mu.Lock()
	n.v = v
	n.mu.Unlock()
}
func (n *num) Value() float64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.v
}
func (n *num) Add(d float64) {
	n.mu.Lock()
	n.v += d
	n.mu.Unlock()
}

type hist struct {
	mu    sync.Mutex
	count int64
	sum   float64
	max   float64
	last  float64
}

func (h *hist) Observe(v float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.count++
	h.sum += v
	if h.count == 1 || v > h.max {
		h.max = v
	}
	h.last = v
}
func (h *hist) Count() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}
func (h *hist) Sum() float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sum
}
func (h *hist) Max() float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.max
}
func (h *hist) Last() float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// Mem 是线程安全的内存 Registry。
type Mem struct {
	mu      sync.Mutex
	metrics map[string]any
}

// NewMem 创建内存 Registry。
func NewMem() *Mem { return &Mem{metrics: map[string]any{}} }

func (m *Mem) Counter(name string) Counter {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.metrics[name].(*num); ok {
		return v
	}
	v := &num{}
	m.metrics[name] = v
	return v
}

func (m *Mem) Gauge(name string) Gauge {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.metrics[name].(*num); ok {
		return v
	}
	v := &num{}
	m.metrics[name] = v
	return v
}

func (m *Mem) Histogram(name string) Histogram {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.metrics[name].(*hist); ok {
		return v
	}
	v := &hist{}
	m.metrics[name] = v
	return v
}

// Snapshot 导出当前所有指标值，供 /metrics 与测试断言。
func (m *Mem) Snapshot() map[string]float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]float64, len(m.metrics)*2)
	for name, v := range m.metrics {
		switch t := v.(type) {
		case *num:
			out[name] = t.Value()
		case *hist:
			out[name] = float64(t.Count())
			out[name+"_sum"] = t.Sum()
			out[name+"_max"] = t.Max()
		}
	}
	return out
}
