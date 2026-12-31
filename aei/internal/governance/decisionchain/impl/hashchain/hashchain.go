// Package hashchain 是 C19 的哈希链实现。
//
// 三条契约语义在此落地：
//  1. **任何情况下不静默丢弃决策事件**——存储不可用转本地 WAL，恢复后自动补写
//  2. 记录不可篡改——每条记录带 prev_hash，形成哈希链；Verify 逐条重算
//  3. 补写失败告警——WAL 待补写量进入指标 aei_decisionchain_wal_pending，健康态转 degraded
//
// 说明：规模化形态把 sink 换成 C23 的 PostgreSQL 实现即可，链结构与校验逻辑不变。
package hashchain

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/canonical"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// Recorder 哈希链决策链记录器。
type Recorder struct {
	mu      sync.Mutex
	events  []dc.DecisionEvent
	byTrace map[string][]string // traceID -> record ids
	index   map[string]int      // recordID -> events 下标

	// appendMu 写者串行锁：链位预留与落库的
	// **次序**就是这个锁保的——两条同 trace 的事件谁先预留谁先落库，
	// 重启后 Load 按行序重建链才对得上 prev。此前这件事由 mu 顺带保，
	// 代价是库 IO 期间 mu 一直被占着，Query/Verify/Health 全部排队。
	// 收窄后 mu 只盖链位预留与内存插入两小段（纯内存操作），
	// 库往返发生在 mu 外；写者之间仍然串行——**落库次序就是链序**，
	// 并行落库换不来什么，颠倒的行序却会在下一次重启时把链撞断。
	appendMu sync.Mutex

	walPath    string
	wal        *os.File
	walBuf     *bufio.Writer
	walPending int
	degraded   bool
	// storeUnavailable 模拟存储不可用，用于验证"绝不静默丢弃"。
	storeUnavailable bool

	// store 决策链持久化端口；nil = 纯内存演练态。
	// 注入后库是台账真相：Record 先库后索引，Query 走库，重启后
	// Load 按链序重建内存索引与哈希链。
	store dc.Store

	// Auditor 可选：把写入结果计入 C21 审计（运行期交互，非编译期依赖）。
	Auditor func(ctx context.Context, kind string, ev dc.DecisionEvent) error

	// Alerter 可选：WAL 重写失败等本地故障的告警落点。
	Alerter func(level, message string)

	reg            metrics.Registry
	recTotal       metrics.Counter
	recLat         metrics.Histogram
	walPend        metrics.Gauge
	verifyFail     metrics.Counter
	walRewriteFail metrics.Counter
	// auditFail 审计留痕写失败次数。
	// 此前 `_ = x.Auditor(...)` 把失败整个吞掉——链照写、审计空，
	// 而「留痕失败」这件事本身没有任何观测点。
	auditFail metrics.Counter
}

// Option 配置记录器。
type Option func(*Recorder)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(x *Recorder) { x.reg = r } }

// WithWAL 指定本地预写日志文件路径。
func WithWAL(path string) Option { return func(x *Recorder) { x.walPath = path } }

// WithStore 注入决策链持久化端口。
// 注入后库是台账真相：Record 先库后索引，Query 走库绝不静默回落内存，
// 启动时须调 Load 按链序重建内存态。
func WithStore(st dc.Store) Option { return func(x *Recorder) { x.store = st } }

// Load 从台账按链序重建内存索引与哈希链（启动装配时调用；先于任何写操作）。
//
// 恢复失败即装配失败——半截链史比空链更危险：Verify 在残链上照样逐条
// 走，而调用方无从知道走的是半条链（缺证据长得跟没发生过一模一样）。
// 未注入端口时无事可做。
func (x *Recorder) Load(ctx context.Context) error {
	if x.store == nil {
		return nil
	}
	evs, err := x.store.Load(ctx)
	if err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.events = append([]dc.DecisionEvent(nil), evs...)
	x.index = make(map[string]int, len(evs))
	x.byTrace = make(map[string][]string, len(evs))
	for i, ev := range x.events {
		x.index[ev.ID] = i
		x.byTrace[ev.TraceID] = append(x.byTrace[ev.TraceID], ev.ID)
	}
	return nil
}

// New 创建记录器。
func New(opts ...Option) *Recorder {
	x := &Recorder{
		byTrace: map[string][]string{},
		index:   map[string]int{},
		reg:     metrics.NewMem(),
	}
	for _, o := range opts {
		o(x)
	}
	x.recTotal = x.reg.Counter(dc.MetricRecordTotal)
	x.recLat = x.reg.Histogram(dc.MetricRecordLatencyMS)
	x.walPend = x.reg.Gauge(dc.MetricWALPending)
	x.verifyFail = x.reg.Counter(dc.MetricVerifyFailed)
	x.walRewriteFail = x.reg.Counter(dc.MetricWALRewriteFailTotal)
	x.auditFail = x.reg.Counter(dc.MetricAuditFailTotal)
	return x
}

// SetStoreUnavailable 模拟存储不可用（契约测试与故障注入用）。
func (x *Recorder) SetStoreUnavailable(v bool) {
	x.mu.Lock()
	x.storeUnavailable = v
	x.mu.Unlock()
}

// Record 写入一条决策事件。返回 RecordID。
// 存储不可用时转 WAL 并返回成功（绝不静默丢弃），同时把健康态标记为 degraded。
func (x *Recorder) Record(ctx context.Context, ev dc.DecisionEvent) (string, error) {
	if ev.TraceID == "" || ev.AgentID == "" || ev.Step == "" || ev.Actor == "" {
		return "", aerrors.New(dc.ErrMissingField.Code, dc.ErrMissingField.Message).
			WithDetail("missing", missingDecisionFields(ev))
	}
	for _, r := range ev.Refs {
		if err := r.Validate(); err != nil {
			return "", aerrors.New(dc.ErrBadPayload.Code, "refs 中的 locator 非法："+err.Error())
		}
	}
	if ev.Ts.IsZero() {
		ev.Ts = time.Now().UTC()
	}
	// payload 必须是可序列化的纯数据：先用 encoding/json 做一次校验，
	// 否则不可序列化的值会被规范化过程静默置空，导致写入一条"看起来合法"的假记录。
	if ev.Payload != nil {
		if _, err := json.Marshal(ev.Payload); err != nil {
			return "", aerrors.Wrap(dc.ErrBadPayload.Code, "payload 结构非法", err)
		}
	}
	raw, err := canonical.Bytes(ev.Payload)
	if err != nil {
		return "", aerrors.Wrap(dc.ErrBadPayload.Code, "payload 结构非法", err)
	}
	if len(raw) > dc.MaxPayloadKB*1024 {
		return "", aerrors.New(dc.ErrBadPayload.Code, "payload 超过 64KB").
			WithDetail("bytes", len(raw))
	}

	start := time.Now()
	id := ids.NewV7().String()
	ev.ID = id
	// 写者串行：预留→落库→入索引必须作为一个整体按到达次序发生
	x.appendMu.Lock()
	defer x.appendMu.Unlock()
	x.mu.Lock()
	if x.storeUnavailable {
		// 降级：写本地预写日志，绝不丢弃。罕见路径的文件 IO 仍走 mu
		//（WAL 句柄与 Flush / Close 的互斥口径不变）；本批收窄的是
		// 主路径的库 IO，不是故障路径。
		werr := x.appendWAL(ev)
		if werr != nil {
			x.mu.Unlock()
			return "", aerrors.Wrap(dc.ErrStoreUnavailable.Code, "预写日志失败，决策事件无法保留", werr)
		}
		x.walPending++
		x.degraded = true
		x.walPend.Set(float64(x.walPending))
		x.mu.Unlock()
		x.recTotal.Inc()
		x.recLat.Observe(float64(time.Since(start).Milliseconds()))
		x.audit(ctx, "degraded_wal", ev)
		return id, nil
	}
	prev := ""
	if ids2, ok := x.byTrace[ev.TraceID]; ok && len(ids2) > 0 {
		if i, ok := x.index[ids2[len(ids2)-1]]; ok {
			prev = x.events[i].Hash
		}
	}
	ev.PrevHash = prev
	ev.Hash = hashEvent(prev, ev)
	x.mu.Unlock()
	// 先库后索引：库是台账真相，内存只是查询
	// 加速副本。库写不进去转 WAL（事件已进不可丢通道，调用仍算成功）；
	// 库与 WAL 双双不可用则如实报错——绝不静默当写成了。
	// 库往返发生在 mu 外：write 端由 appendMu 串行，
	// 读端（Query / Verify / Health）不再被一次库往返挡住。
	if x.store != nil {
		if err := x.store.Append(ctx, ev); err != nil {
			// 转本地 WAL：事件不丢。罕见路径的文件 IO 走 mu（与
			// Flush / Close 的 WAL 句柄互斥口径不变）。
			x.mu.Lock()
			werr := x.appendWAL(ev)
			if werr != nil {
				x.mu.Unlock()
				return "", aerrors.Wrap(dc.ErrStoreUnavailable.Code, "预写日志失败，决策事件无法保留", werr)
			}
			x.walPending++
			x.degraded = true
			x.walPend.Set(float64(x.walPending))
			x.mu.Unlock()
			x.recTotal.Inc()
			x.recLat.Observe(float64(time.Since(start).Milliseconds()))
			x.audit(ctx, "degraded_wal", ev)
			return id, nil
		}
	}
	x.mu.Lock()
	x.events = append(x.events, ev)
	x.index[id] = len(x.events) - 1
	x.byTrace[ev.TraceID] = append(x.byTrace[ev.TraceID], id)
	x.mu.Unlock()

	x.recTotal.Inc()
	x.recLat.Observe(float64(time.Since(start).Milliseconds()))
	x.audit(ctx, "recorded", ev)
	return id, nil
}

// Query 检索决策链。
//
// 注入台账端口后走库、库错原样上抛，**绝不静默回落内存**——库与内存
// 索引出现分歧时，「报告对结论错」正是 C19 要防的形状（与 C21 同口径）。
func (x *Recorder) Query(ctx context.Context, q dc.Query) (dc.QueryResult, error) {
	if x.store != nil {
		return x.store.Query(ctx, q)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = dc.DefaultLimit
	}
	if limit > dc.MaxLimit {
		limit = dc.MaxLimit
	}
	x.mu.Lock()
	var matched []dc.DecisionEvent
	if q.TraceID != "" {
		for _, id := range x.byTrace[q.TraceID] {
			if i, ok := x.index[id]; ok {
				matched = append(matched, x.events[i])
			}
		}
	} else {
		for _, e := range x.events {
			if q.AgentID != "" && e.AgentID != q.AgentID {
				continue
			}
			if q.Step != "" && e.Step != q.Step {
				continue
			}
			if q.TenantID != "" && e.TenantID != q.TenantID {
				continue
			}
			if !q.From.IsZero() && e.Ts.Before(q.From) {
				continue
			}
			if !q.To.IsZero() && e.Ts.After(q.To) {
				continue
			}
			matched = append(matched, e)
		}
	}
	x.mu.Unlock()
	offset := 0
	if q.Cursor != "" {
		for i, e := range matched {
			if e.ID == q.Cursor {
				offset = i + 1
				break
			}
		}
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	out := dc.QueryResult{Items: matched[offset:end]}
	if end < len(matched) && len(out.Items) > 0 {
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	return out, nil
}

// Verify 逐条重算哈希链，检出篡改点。
func (x *Recorder) Verify(ctx context.Context, traceID string) (dc.VerifyResult, error) {
	x.mu.Lock()
	idsList := append([]string(nil), x.byTrace[traceID]...)
	x.mu.Unlock()
	if len(idsList) == 0 {
		return dc.VerifyResult{Intact: true, Hash: ""}, nil
	}
	prev := ""
	last := ""
	for _, id := range idsList {
		x.mu.Lock()
		i, ok := x.index[id]
		var ev dc.DecisionEvent
		if ok {
			ev = x.events[i]
		}
		x.mu.Unlock()
		if !ok {
			x.verifyFail.Inc()
			return dc.VerifyResult{Intact: false, BrokenAt: id}, nil
		}
		if ev.PrevHash != prev {
			x.verifyFail.Inc()
			return dc.VerifyResult{Intact: false, Hash: last, BrokenAt: id}, nil
		}
		want := hashEvent(prev, ev)
		if want != ev.Hash {
			x.verifyFail.Inc()
			return dc.VerifyResult{Intact: false, Hash: ev.Hash, BrokenAt: id}, nil
		}
		prev = ev.Hash
		last = ev.Hash
	}
	return dc.VerifyResult{Intact: true, Hash: last}, nil
}

// Flush 把 WAL 中未补写的事件回放到链上——降级语义"恢复后自动补写"的落点。
// 返回补写条数与仍失败的条数（失败的继续留在 WAL，绝不丢弃）。
//
// 余件：注入台账端口后补写目标从内存改为**库**——
// WAL 里的每条事件必须真的进台账才算补写完成（内存副本补一亿遍也
// 救不了重启后的查询面）。补写时按当前链尾**重新定链**（prev/hash
// 重算）：降级期间后续事件已把链推进，WAL 里那条的链位是过期快照，
// 原样补进去会把链接断。补写失败的原样留在 WAL，绝不丢弃。
func (x *Recorder) Flush(ctx context.Context) (ok, failed int) {
	if x.walPath == "" {
		return 0, 0
	}
	// 与 Record 的落库互斥：WAL 事件按当前链尾重新定链时
	// 读到的链尾必须稳定——Record 的落库若与 Flush 的补写交错，
	// 行序不再等于链序，下一次重启就会把链撞断。
	x.appendMu.Lock()
	defer x.appendMu.Unlock()
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.storeUnavailable {
		failed = x.walPending
		return 0, failed
	}
	f, err := os.Open(x.walPath)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	var pending []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev dc.DecisionEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			failed++
			pending = append(pending, line)
			continue
		}
		prev := ""
		if list, ok2 := x.byTrace[ev.TraceID]; ok2 && len(list) > 0 {
			if i, ok3 := x.index[list[len(list)-1]]; ok3 {
				prev = x.events[i].Hash
			}
		}
		ev.PrevHash = prev
		ev.Hash = hashEvent(prev, ev)
		if ev.ID == "" {
			ev.ID = ids.NewV7().String()
		}
		if x.store != nil {
			if err := x.store.Append(ctx, ev); err != nil {
				failed++
				pending = append(pending, line) // 库还写不进去：留在 WAL 等下次恢复
				continue
			}
		}
		x.events = append(x.events, ev)
		x.index[ev.ID] = len(x.events) - 1
		x.byTrace[ev.TraceID] = append(x.byTrace[ev.TraceID], ev.ID)
		ok++
	}
	// WAL 收尾重写：成功补写的从 WAL 抹掉，失败的原样保留。
	// 重写失败绝不静默。失败时待补写量按磁盘实情计：
	// 成功写入台账的 ok 条也还在盘上（ok+failed），健康面继续
	// degraded，告警点名路径与原始写错。
	var werr error
	if len(pending) > 0 {
		werr = os.WriteFile(x.walPath, []byte(strings.Join(pending, "\n")+"\n"), 0o600)
	} else {
		werr = os.WriteFile(x.walPath, nil, 0o600)
	}
	if werr != nil {
		x.walRewriteFail.Inc()
		x.walPending = failed + ok
		if x.Alerter != nil {
			x.Alerter("error", "决策链 WAL 重写失败（"+x.walPath+"）："+werr.Error()+
				"：待补写事件保留在 WAL，下次恢复会重放，请检查磁盘")
		}
	} else {
		x.walPending = len(pending)
	}
	x.degraded = x.walPending > 0
	x.walPend.Set(float64(x.walPending))
	return ok, failed
}

// Health 三态：WAL 有待补写为 degraded；其余 healthy。
func (x *Recorder) Health() health.Report {
	x.mu.Lock()
	pending := x.walPending
	total := len(x.events)
	unavailable := x.storeUnavailable
	persisted := x.store != nil
	x.mu.Unlock()
	// store 行必须说出持久化状态（与 C21/C27 同口径）：memory-only 是
	// 「配了没生效」的形状——注入失败不会报错，只会让重启丢链史。
	storeDetail := "events=" + itoa(total)
	if persisted {
		storeDetail += ",persisted"
	}
	checks := []health.Check{
		{Name: "store", Status: health.Healthy, Detail: storeDetail},
		{Name: "wal", Status: health.Healthy},
	}
	if unavailable {
		// 契约：存储不可用→写入本地预写日志并标记 degraded（组件整体仍可工作，故不是 down）。
		checks[0] = health.Check{Name: "store", Status: health.Degraded, Detail: "存储不可用，已转本地预写日志"}
	}
	if pending > 0 {
		checks[1] = health.Check{Name: "wal", Status: health.Degraded,
			Detail: itoa(pending) + " 条待补写"}
	}
	return health.Aggregate("C19", checks...)
}

// Close 关闭 WAL 句柄。
func (x *Recorder) Close() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.walBuf != nil {
		_ = x.walBuf.Flush()
	}
	if x.wal != nil {
		return x.wal.Close()
	}
	return nil
}

func (x *Recorder) appendWAL(ev dc.DecisionEvent) error {
	if x.wal == nil {
		if err := os.MkdirAll(filepath.Dir(x.walPath), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(x.walPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		x.wal = f
		x.walBuf = bufio.NewWriter(f)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := x.walBuf.Write(append(line, '\n')); err != nil {
		return err
	}
	return x.walBuf.Flush()
}

// audit 把写入结果计入 C21 审计。**失败要留痕，不许静默**。
//
// 语义边界没变：审计写失败**不回滚**已写入的链事件——决策链记录的是
// 「事实发生过」，因为下游观察者离线就否认事实，比缺一条审计更糟。
// 但失败必须有观测点：计数 + 告警，否则 C21 那段证据链空着也没人知道。
func (x *Recorder) audit(ctx context.Context, kind string, ev dc.DecisionEvent) {
	if x.Auditor == nil {
		return
	}
	if err := x.Auditor(ctx, kind, ev); err != nil {
		x.auditFail.Inc()
		if x.Alerter != nil {
			x.Alerter("warn", "决策链审计留痕失败（kind="+kind+"，trace="+ev.TraceID+
				"）："+err.Error()+"：链事件已写入，审计证据缺失，请检查 C21 落点")
		}
	}
}

// hashEvent 计算链上摘要。使用规范序列化，保证跨实现一致。
func hashEvent(prev string, ev dc.DecisionEvent) string {
	body := canonical.String(map[string]any{
		"trace_id":    ev.TraceID,
		"agent_id":    ev.AgentID,
		"step":        string(ev.Step),
		"actor":       ev.Actor,
		"payload":     ev.Payload,
		"ts":          ev.Ts.UTC().Format(time.RFC3339Nano),
		"fingerprint": ev.ConfigFingerprint,
	})
	h := sha256.Sum256([]byte(prev + "|" + body))
	return hex.EncodeToString(h[:])
}

func missingDecisionFields(ev dc.DecisionEvent) []string {
	var out []string
	if ev.TraceID == "" {
		out = append(out, "trace_id")
	}
	if ev.AgentID == "" {
		out = append(out, "agent_id")
	}
	if ev.Step == "" {
		out = append(out, "step")
	}
	if ev.Actor == "" {
		out = append(out, "actor")
	}
	return out
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
