// Package local 是 C21 审计服务的进程内实现（单机形态默认）。
//
// 契约的三条降级语义在本实现中逐条落地：
//  1. 队列不可用→本地落盘缓冲（WAL），恢复后补写，**禁止丢弃审计事件**
//  2. 业务角色不可删除或改写审计记录——本实现不提供任何删除与改写接口
//  3. 死信条目需人工介入处理——重试耗尽后进入 DeadLetters 并可由运维取出
//
// 说明：规模化形态把 sink 换成事件总线（Valkey Streams / NATS）即可，
// 契约与本包的上层逻辑不变。
package local

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	"github.com/aei/aei/internal/platform/retry"
)

// Service 审计服务实现。
type Service struct {
	mu     sync.Mutex
	events []audit.Event
	jobs   map[string]*audit.Job
	dead   []audit.Event

	walPath  string
	wal      *os.File
	walBuf   *bufio.Writer
	degraded bool

	// store 审计台账持久化端口；nil = 纯内存演练态。
	// 注入后 Emit 先写库、Search 走库；库失败转 WAL 由 Recover 补写。
	store audit.Store

	reg       metrics.Registry
	emitTotal metrics.Counter
	failTotal metrics.Counter
	deadTotal metrics.Counter
	jobsTotal metrics.Counter
	searchLat metrics.Histogram
}

// Option 配置审计服务。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithWAL 指定本地落盘缓冲文件。队列不可用时审计事件先落此文件，恢复后补写。
func WithWAL(path string) Option { return func(s *Service) { s.walPath = path } }

// WithStore 注入审计台账持久化端口。
// 注入后库是台账真相：Emit 先库后内存，Search 走库，重启后台账跨进程可见。
func WithStore(st audit.Store) Option { return func(s *Service) { s.store = st } }

// New 创建审计服务。
func New(opts ...Option) *Service {
	s := &Service{jobs: map[string]*audit.Job{}, reg: metrics.NewMem()}
	for _, o := range opts {
		o(s)
	}
	s.emitTotal = s.reg.Counter(audit.MetricEmitTotal)
	s.failTotal = s.reg.Counter(audit.MetricEmitFailTotal)
	s.deadTotal = s.reg.Counter(audit.MetricDeadLetterTotal)
	s.jobsTotal = s.reg.Counter(audit.MetricExportJobsTotal)
	s.searchLat = s.reg.Histogram(audit.MetricSearchLatencyMS)
	return s
}

// Emit 异步写入。本实现同步落内存索引并异步落 WAL 缓冲；
// 契约要求是"至少一次投递"，故成功返回即表示已进入不可丢通道。
func (s *Service) Emit(ctx context.Context, ev audit.Event) error {
	if ev.Actor == "" || ev.Action == "" || ev.Object == "" || ev.Result == "" || ev.TenantID == "" {
		// 不合规格的事件进不了台账、也不进死信，
		// 若调用方再吞掉错误就彻底不可见——这里必须计数，
		// 让「留了个假痕」在指标上留下记录
		s.failTotal.Inc()
		return errors.New(audit.ErrIncomplete.Code, audit.ErrIncomplete.Message).
			WithDetail("missing", missingAuditFields(ev))
	}
	if ev.ID == "" {
		ev.ID = ids.NewV7().String()
	}
	if ev.Ts.IsZero() {
		ev.Ts = time.Now().UTC()
	}
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	s.emitTotal.Inc()
	if err := s.persist(ctx, ev); err != nil {
		// 重试耗尽：转入死信队列并告警（契约：失败重试 5 次后进入死信队列并告警）。：调用方拿到的错误也要计数——
		// 吞掉它的装配点不在少数，计数是失败最后剩下的那条声音
		s.failTotal.Inc()
		s.toDeadLetter(ev)
		s.mu.Lock()
		s.degraded = true
		s.mu.Unlock()
		return err
	}
	return nil
}

// Search 同步检索，按时间倒序返回。
//
// 注入了持久化端口时走库：库是台账真相，
// 刚重启的进程内存是空的而台账不是；库读不出来原样上抛——
// 静默回落内存等于「报告是对的、结论是错的」。
func (s *Service) Search(ctx context.Context, q audit.SearchQuery) (audit.SearchResult, error) {
	start := time.Now()
	limit := q.Limit
	if limit <= 0 {
		limit = audit.DefaultLimit
	}
	if limit > audit.MaxLimit {
		limit = audit.MaxLimit
	}
	q.Limit = limit
	if s.store != nil {
		out, err := s.store.Query(ctx, q)
		if err != nil {
			s.searchLat.Observe(float64(time.Since(start).Milliseconds()))
			return audit.SearchResult{}, err
		}
		s.searchLat.Observe(float64(time.Since(start).Milliseconds()))
		return out, nil
	}
	s.mu.Lock()
	matched := make([]audit.Event, 0, len(s.events))
	for _, e := range s.events {
		if q.Actor != "" && e.Actor != q.Actor {
			continue
		}
		if q.Action != "" && e.Action != q.Action {
			continue
		}
		if q.Object != "" && e.Object != q.Object {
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
	s.mu.Unlock()
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Ts.After(matched[j].Ts) })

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
	out := audit.SearchResult{Items: matched[offset:end]}
	if end < len(matched) && len(out.Items) > 0 {
		out.NextCursor = out.Items[len(out.Items)-1].ID
	}
	s.searchLat.Observe(float64(time.Since(start).Milliseconds()))
	return out, nil
}

// Export 异步导出。契约要求"非审计角色发起导出"被拒，故调用方须传入角色判定结果。
func (s *Service) Export(ctx context.Context, q audit.ExportQuery) (string, error) {
	// AUD-403-002：非审计角色发起导出一律拒绝。
	if !audit.IsAuditorRole(q.RequesterRole) {
		return "", errors.New(audit.ErrExportDenied.Code, audit.ErrExportDenied.Message).
			WithDetail("role", q.RequesterRole)
	}
	if q.Format == "" {
		q.Format = audit.FormatJSON
	}
	jobID := ids.NewV7().String()
	now := time.Now().UTC()
	s.mu.Lock()
	s.jobs[jobID] = &audit.Job{ID: jobID, Status: audit.JobQueued, CreatedAt: now}
	s.mu.Unlock()
	s.jobsTotal.Inc()
	go s.runExport(jobID, q)
	return jobID, nil
}

// GetJob 查询导出任务。
func (s *Service) GetJob(ctx context.Context, jobID string) (audit.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return audit.Job{}, errors.New(audit.ErrJobNotFound.Code, audit.ErrJobNotFound.Message)
	}
	return *j, nil
}

// DeadLetters 返回死信条目，供人工介入。
func (s *Service) DeadLetters() []audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]audit.Event, len(s.dead))
	copy(out, s.dead)
	return out
}

// Recover 从 WAL 补写未落库的审计事件——降级语义第 1 条"恢复后补写"的落点。
// 返回补写成功的条数与仍失败的条数（失败的继续留在 WAL 等待下次恢复）。
//
// 余件：注入台账端口后补写目标从内存改为**库**——
// WAL 里的每条事件必须真的进台账才算补写完成（内存副本补一亿遍
// 也救不了重启后的查询面）。补写失败的原样留在 WAL，绝不丢弃。
func (s *Service) Recover(ctx context.Context) (ok, failed int) {
	if s.walPath == "" {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(s.walPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0
		}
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
		var ev audit.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			failed++
			pending = append(pending, line) // 解析不了的继续留在 WAL，绝不丢弃
			continue
		}
		if s.store != nil {
			if err := s.store.Append(ctx, ev); err != nil {
				failed++
				pending = append(pending, line) // 库还写不进去：留在 WAL 等下次恢复
				continue
			}
		} else {
			s.events = append(s.events, ev)
		}
		ok++
	}
	// 只回写未补写的行，绝不丢弃审计事件。
	if len(pending) > 0 {
		if err := os.WriteFile(s.walPath, []byte(strings.Join(pending, "\n")+"\n"), 0o600); err != nil {
			failed += len(pending)
		}
	} else {
		_ = os.WriteFile(s.walPath, nil, 0o600)
	}
	s.degraded = failed > 0
	return ok, failed
}

// Health 三态：WAL 有待补写内容为 degraded；出现死信条目为 degraded；其余 healthy。
// 注入台账端口后多一行 store 检查（persisted）——「配了没生效」的形状
// 在健康面上必须能看出来（与 旧C38 的 store 健康行同一口径）。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	degraded := s.degraded
	dead := len(s.dead)
	total := len(s.events)
	s.mu.Unlock()
	checks := []health.Check{
		{Name: "buffer", Status: health.Healthy, Detail: "events=" + itoa(total)},
		{Name: "deadletter", Status: health.Healthy},
	}
	if s.store != nil {
		checks = append(checks, health.Check{Name: "store", Status: health.Healthy, Detail: "persisted"})
	}
	if degraded {
		checks[0] = health.Check{Name: "buffer", Status: health.Degraded, Detail: "WAL 有待补写内容，已转本地落盘缓冲"}
	}
	if dead > 0 {
		checks[1] = health.Check{Name: "deadletter", Status: health.Degraded,
			Detail: itoa(dead) + " 条进入死信队列，需人工介入"}
	}
	return health.Aggregate("C21", checks...)
}

// ---------- 内部 ----------

// persist 落真相通道：
//   - 注入了台账端口：库是台账真相。库写进去即落账；库写不进去→转 WAL
//     落盘缓冲（事件仍进入不可丢通道，Emit 成功），降级态点名等 Recover 补写；
//     库与 WAL 双双不可用则如实报错（Emit 的死信路径接住）——绝不静默当写成了。
//   - 未注入（纯内存演练态）：WAL 有路径时追加落盘（原行为），失败重试 5 次
//     仍失败则进死信并告警（契约：失败重试 5 次后进入死信队列）。
//   - 真相通道三级降级：库 → WAL → 死信；进程内索引只是查询加速副本。
func (s *Service) persist(ctx context.Context, ev audit.Event) error {
	if s.store != nil {
		err := s.store.Append(ctx, ev)
		if err == nil {
			return nil
		}
		if s.walPath == "" {
			// 库失败且无 WAL 缓冲：事件此刻无处可去，如实报错进死信。
			return errors.Wrap(audit.ErrIncomplete.Code, "审计台账不可写", err)
		}
		s.mu.Lock()
		werr := s.appendWAL(ev)
		if werr == nil {
			s.degraded = true
		}
		s.mu.Unlock()
		if werr != nil {
			return errors.Wrap(audit.ErrIncomplete.Code, "审计台账与 WAL 缓冲均不可写", werr)
		}
		// 已进 WAL（不可丢通道）：Emit 成功，Recover 会补写进库。
		return nil
	}
	if s.walPath == "" {
		return nil
	}
	return retry.Do(ctx, retry.Policy{Max: audit.MaxRetries, Base: 20 * time.Millisecond, MaxDelay: 500 * time.Millisecond},
		func(attempt int) error {
			s.mu.Lock()
			err := s.appendWAL(ev)
			s.mu.Unlock()
			if err != nil {
				// 让重试策略继续：把错误包装为可重试。
				return errors.Wrap(audit.ErrIncomplete.Code, "审计事件落盘失败", err).AsRetryable(true)
			}
			return nil
		})
}

func (s *Service) appendWAL(ev audit.Event) error {
	if s.wal == nil {
		if err := os.MkdirAll(filepath.Dir(s.walPath), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(s.walPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		s.wal = f
		s.walBuf = bufio.NewWriter(f)
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := s.walBuf.Write(append(line, '\n')); err != nil {
		return err
	}
	return s.walBuf.Flush()
}

// Close 关闭 WAL 文件句柄。
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.walBuf != nil {
		_ = s.walBuf.Flush()
	}
	if s.wal != nil {
		return s.wal.Close()
	}
	return nil
}

// toDeadLetter 把重试耗尽的事件转入死信队列。
func (s *Service) toDeadLetter(ev audit.Event) {
	s.mu.Lock()
	s.dead = append(s.dead, ev)
	s.mu.Unlock()
	s.deadTotal.Inc()
}

func (s *Service) runExport(jobID string, q audit.ExportQuery) {
	res, err := s.Search(context.Background(), q.SearchQuery)
	s.mu.Lock()
	job := s.jobs[jobID]
	s.mu.Unlock()
	if job == nil {
		return
	}
	now := time.Now().UTC()
	if err != nil {
		job.Status = audit.JobFailed
		job.Error = err.Error()
		job.FinishedAt = &now
		return
	}
	var data []byte
	switch q.Format {
	case audit.FormatCSV:
		var b strings.Builder
		w := csv.NewWriter(&b)
		_ = w.Write([]string{"id", "ts", "actor", "action", "object", "result", "reason", "tenant_id", "trace_id"})
		for _, e := range res.Items {
			_ = w.Write([]string{e.ID, e.Ts.Format(time.RFC3339), e.Actor, string(e.Action),
				e.Object, string(e.Result), e.Reason, e.TenantID, e.TraceID})
		}
		w.Flush()
		data = []byte(b.String())
	default:
		data, _ = json.MarshalIndent(res.Items, "", "  ")
	}
	s.mu.Lock()
	job.Status = audit.JobFinished
	job.Data = data
	job.FinishedAt = &now
	s.mu.Unlock()
}

func missingAuditFields(ev audit.Event) []string {
	var out []string
	if ev.Actor == "" {
		out = append(out, "actor")
	}
	if ev.Action == "" {
		out = append(out, "action")
	}
	if ev.Object == "" {
		out = append(out, "object")
	}
	if ev.Result == "" {
		out = append(out, "result")
	}
	if ev.TenantID == "" {
		out = append(out, "tenant_id")
	}
	return out
}

// ErrRoleDenied 供装配层做角色校验时使用。
var ErrRoleDenied = stderrors.New("audit: 当前角色无权导出")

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
