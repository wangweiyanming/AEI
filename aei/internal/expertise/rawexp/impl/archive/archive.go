// Package archive 是 C08 原始经验库的默认实现。
//
// 它只做四件事：把原始内容落到 C25、把元信息追加进主库、
// 把"改了什么、什么时候生效"之外的**每一次输入**都留痕、以及在主库写不进去时
// 把记录塞进 WAL 等恢复后补写。
//
// 最重要的一条：**绝不丢失专家原始输入**。写入失败不等于这次输入作废——
// 只要进了 WAL 就没丢，调用方可以正常继续；只有 WAL 也进不去才算真丢。
package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// 指标名（契约卡）：aei_<component>_<metric>。
var (
	metricAppend     = metrics.Name("raw", "append_total")
	metricSize       = metrics.Name("raw", "size_bytes")
	metricWALPending = metrics.Name("raw", "wal_pending")
)

// Service C08 服务。
type Service struct {
	content contract.ContentStore
	store   contract.Store
	wal     contract.WAL
	alerter contract.Alerter
	reg     metrics.Registry
	now     func() time.Time
	tenant  string

	tot     metrics.Counter
	size    metrics.Counter
	walpend metrics.Gauge

	mu       sync.Mutex
	jobs     map[string]contract.ExportJob
	lastFail string
	// degraded 已进 WAL、尚未进主库的记录（id → 内容指纹）。
	//
	// **这是「只增不改」在降级窗口里的唯一依据**：主库写不进去时记录只在 WAL，
	// 记录库查不到它，第二次同 id 换内容就会被当成一条新记录放行——一边改写
	// 原文、一边报成功。
	// 进了 WAL 就已经是"专家当时说的原话"，不存在"还没进主库所以可以改"。
	degraded map[string]string
}

// Option 装配选项。
type Option func(*Service)

// WithContentStore 装配原始内容存储（C25 投影）。
func WithContentStore(c contract.ContentStore) Option { return func(v *Service) { v.content = c } }

// WithStore 装配记录元信息存储（C23 投影）。
func WithStore(s contract.Store) Option { return func(v *Service) { v.store = s } }

// WithWAL 装配本地预写队列。
func WithWAL(w contract.WAL) Option { return func(v *Service) { v.wal = w } }

// WithAlerter 装配告警端口。
func WithAlerter(a contract.Alerter) Option { return func(v *Service) { v.alerter = a } }

// WithMetrics 装配指标注册中心。
func WithMetrics(r metrics.Registry) Option { return func(v *Service) { v.reg = r } }

// WithClock 注入时钟（测试用）。
func WithClock(now func() time.Time) Option { return func(v *Service) { v.now = now } }

// WithTenant 设置默认租户。
func WithTenant(t string) Option { return func(v *Service) { v.tenant = t } }

// New 构造原始经验库。
func New(opts ...Option) *Service {
	s := &Service{now: time.Now, jobs: map[string]contract.ExportJob{}, degraded: map[string]string{}}
	for _, o := range opts {
		o(s)
	}
	if s.reg != nil {
		s.tot = s.reg.Counter(metricAppend)
		s.size = s.reg.Counter(metricSize)
		s.walpend = s.reg.Gauge(metricWALPending)
	}
	return s
}

// ---------- 对外接口 ----------

// Append 追加一条原始经验。
//
// 顺序固定：**算指纹 → 判同一性 → 落内容 → 追加主库 → 落 WAL → 留痕**。
// 判同一性放在落内容之前，是因为"同 id 换内容"要在动任何存储之前就拒掉——
// 否则会先落一份新内容再报错，留下一份谁都不知道的孤儿对象。
func (s *Service) Append(ctx context.Context, req contract.AppendRequest) (string, error) {
	if err := req.Validate(); err != nil {
		s.note(err)
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, contract.AppendTimeout)
	defer cancel()

	hash := contentHash(req)
	id := strings.TrimSpace(req.RecordID)
	if id == "" {
		id = ids.NewV7().String()
	} else {
		// 只增不改落在代码里的那一处：同 id 换内容就是违约。
		// 同 id 同内容不算——那是 WAL 补写的幂等重放。
		old, exists, err := s.lookup(runCtx, id)
		if err != nil {
			s.note(err)
			return "", err
		}
		if exists {
			if old != hash {
				err := errors.Wrap(contract.ErrImmutable.Code,
					"记录 "+id+" 已存在且内容不同，原始经验不接受覆盖", nil)
				s.note(err)
				return "", err
			}
			// 幂等重放：已经在库里了，不再重复留痕、不再重复计数。
			s.note(nil)
			return id, nil
		}
	}

	rec := contract.Record{
		ID:          id,
		Domain:      strings.TrimSpace(req.Domain),
		Source:      req.Source,
		Author:      strings.TrimSpace(req.Author),
		CreatedAt:   req.CreatedAt.UTC(),
		Hash:        hash,
		Metadata:    req.Metadata,
		TenantID:    req.TenantID,
		TraceID:     req.TraceID,
		ContentType: req.ContentType,
	}
	if len(req.Content) > 0 {
		rec.Size = int64(len(req.Content))
		ref, err := s.putContent(runCtx, contentKey(id, hash, req.ContentType), req.Content, req.ContentType)
		if err != nil {
			s.note(err)
			return "", err
		}
		rec.SourceRef = ref
	} else {
		rec.SourceRef = strings.TrimSpace(req.ContentRef)
	}
	if strings.TrimSpace(req.Transcript) != "" {
		ref, err := s.putContent(runCtx, transcriptKey(id, hash), []byte(req.Transcript), "text/plain")
		if err != nil {
			s.note(err)
			return "", err
		}
		rec.TranscriptRef = ref
	}

	if err := s.appendWithRetry(runCtx, ctx, rec); err != nil {
		// **拒绝就是拒绝，不能转 WAL**：同 id 已存在是语义上的终局答案，
		// 把它当成"主库写不进去"塞进 WAL，就等于把「不允许覆盖」悄悄变成
		// 「这次覆盖成功了，只是晚了点」——那是这一约束的另一半。
		if isImmutable(err) {
			s.note(err)
			return "", err
		}
		// 主库写不进去不等于这条输入作废：只要进了 WAL 就没丢。
		if s.wal == nil {
			err := errors.Wrap(contract.ErrUnavailable.Code,
				"原始经验无法落盘且未装配本地预写日志："+id, err)
			s.note(err)
			return "", err
		}
		if e := s.wal.Enqueue(runCtx, rec); e != nil {
			wrapped := errors.Wrap(contract.ErrUnavailable.Code,
				"原始经验无法落盘，本地预写日志也不可用："+id, e)
			s.note(wrapped)
			return "", wrapped
		}
		rec.Degraded = true
		s.rememberDegraded(rec)
		s.warn("原始经验已落本地预写日志待补写：" + id)
	}
	s.countWAL()
	s.count(rec)
	s.note(nil)
	return id, nil
}

// appendWithRetry 追加主库，可重试错误重试至契约卡上限。
//
// **第一次写无条件做**。`runCtx` 的预算是 `AppendTimeout`，
// 它涵盖「落内容 + 写主库」两段——前一段把预算用光时，如果这里先判
// `runCtx.Err` 再写，主库那一段就**连一次都没发生过**。后果不是"慢一点"：
// 记录只被 WAL 收下，而读路径只看记录库（`recs` + `pending`，后者恰恰是
// `store.Append` 自己写的）——于是 `Append` 回了成功、紧接着 `Get` 报
// 「记录不存在」，用户重投也救不回来（同键会撞"内容不同"）。跳过这一写
// 省不下任何东西：这条记录照样要进 WAL。
//
// **调用方已经取消是另一回事**：那种情况下什么都不写，错误原样上抛，
// 让上层按「没归档」处理——留下一条谁也读不到的 pending 是新的幽灵。
func (s *Service) appendWithRetry(runCtx, caller context.Context, rec contract.Record) error {
	if s.store == nil {
		return errors.Wrap(contract.ErrUnavailable.Code, "记录存储未装配", nil)
	}
	if err := caller.Err(); err != nil {
		return err
	}
	var last error
	for i := 0; i <= contract.MaxAppendRetries; i++ {
		last = s.store.Append(runCtx, rec)
		if last == nil {
			return nil
		}
		if !errors.IsRetryable(last) {
			return last
		}
		// 能不能再来一次，在**重试之前**判：第一次写不做前置判断（见上）。
		if err := caller.Err(); err != nil {
			return err
		}
		if runCtx.Err() != nil {
			return last
		}
	}
	return last
}

// Get 取一条记录（含读回的转写文本）。
//
// **原始内容本体不在返回里**：那可能是几十 MB 的录音，只给 `SourceRef`
// 由消费方按需取（见 contract.Record.SourceRef 的注释）。
func (s *Service) Get(ctx context.Context, req contract.GetRequest) (contract.Record, error) {
	if err := req.Validate(); err != nil {
		s.note(err)
		return contract.Record{}, err
	}
	if s.store == nil {
		err := errors.Wrap(contract.ErrUnavailable.Code, "记录存储未装配", nil)
		s.note(err)
		return contract.Record{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, contract.GetTimeout)
	defer cancel()

	rec, err := s.store.Get(runCtx, strings.TrimSpace(req.ID))
	if err != nil {
		s.note(err)
		return contract.Record{}, err
	}
	if rec.TranscriptRef != "" && s.content != nil {
		b, err := s.content.Get(runCtx, rec.TranscriptRef)
		if err != nil {
			// 转写读不回来不能静默留空——那会让"这条有没有转写"说不清。
			wrapped := errors.Wrap(contract.ErrUnavailable.Code,
				"转写原文不可读："+rec.TranscriptRef, err)
			s.note(wrapped)
			return contract.Record{}, wrapped
		}
		rec.Transcript = string(b)
	}
	s.note(nil)
	return rec, nil
}

// Export 按筛选条件导出，返回任务标识。
//
// 导出产物是 NDJSON（一行一条记录），落在 C25 里：`export/<jobID>.ndjson`。
// 不直接把内容塞进返回值——复核看的是文件，不是内存里的一大坨 JSON。
func (s *Service) Export(ctx context.Context, req contract.ExportRequest) (string, error) {
	if err := req.Filter.Validate(); err != nil {
		s.note(err)
		return "", err
	}
	if s.store == nil || s.content == nil {
		err := errors.Wrap(contract.ErrUnavailable.Code, "记录存储或内容存储未装配", nil)
		s.note(err)
		return "", err
	}
	runCtx, cancel := context.WithTimeout(ctx, contract.GetTimeout)
	defer cancel()

	jobID := ids.NewV7().String()
	tenant := req.TenantID
	if tenant == "" {
		tenant = s.tenant
	}
	recs, err := s.store.List(runCtx, req.Filter, tenant, contract.MaxExportRecords)
	if err != nil {
		s.note(err)
		s.putJob(contract.ExportJob{ID: jobID, Status: contract.ExportFailed,
			Reason: "列出记录失败：" + err.Error()})
		return "", err
	}
	body, err := encodeNDJSON(recs)
	if err != nil {
		s.note(err)
		return "", err
	}
	ref, err := s.putContent(runCtx, "export/"+jobID+".ndjson", body, "application/x-ndjson")
	if err != nil {
		s.note(err)
		s.putJob(contract.ExportJob{ID: jobID, Status: contract.ExportFailed,
			Reason: "导出产物落盘失败：" + err.Error()})
		return "", err
	}
	s.putJob(contract.ExportJob{ID: jobID, Status: contract.ExportDone, Ref: ref, Count: len(recs)})
	s.note(nil)
	return jobID, nil
}

// ExportJob 查导出任务。
func (s *Service) ExportJob(ctx context.Context, jobID string) (contract.ExportJob, error) {
	s.mu.Lock()
	job, ok := s.jobs[strings.TrimSpace(jobID)]
	s.mu.Unlock()
	if !ok {
		err := errors.Wrap(contract.ErrNotFound.Code, "导出任务不存在："+jobID, nil)
		s.note(err)
		return contract.ExportJob{}, err
	}
	return job, nil
}

// Flush 把 WAL 中待补写的记录写回主库，返回成功条数。
//
// **补写失败的重新塞回 WAL，绝不丢**：清队列和写主库是两个动作，
// 只做前一个等于把待补写的记录扔掉——那正是"绝不丢失专家原始输入"要堵的口子。
func (s *Service) Flush(ctx context.Context) (int, error) {
	if s.wal == nil || s.store == nil {
		return 0, nil
	}
	pending, err := s.wal.Drain(ctx)
	if err != nil {
		return 0, errors.Wrap(contract.ErrUnavailable.Code, "读取待补写队列失败", err)
	}
	done := 0
	for _, rec := range pending {
		// 按原 id 重放：重放必须落在同一条记录上，否则一次输入会变成两条。
		// 补写这一趟只有一个 ctx（调用方就是在等它），两处传同一个。
		if err := s.appendWithRetry(ctx, ctx, rec); err != nil {
			if e := s.wal.Enqueue(ctx, rec); e != nil {
				s.warn("补写失败且无法重新入队：" + rec.ID)
				continue
			}
			continue
		}
		// 进了主库才销账：销早了等于重新开口子（同 id 换内容又能被放行）。
		s.forgetDegraded(rec.ID)
		done++
	}
	s.countWAL()
	// 补写成功是恢复，不是故障：只有"补不回去"才值得告警。
	if failed := len(pending) - done; failed > 0 {
		s.notify("warn", "本地预写日志仍有 "+itoa(failed)+" 条原始经验补写失败")
	} else if done > 0 {
		s.notify("info", "已从本地预写日志补写 "+itoa(done)+" 条原始经验")
	}
	return done, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	fail := s.lastFail
	s.mu.Unlock()
	if s.store == nil || s.content == nil {
		return report(health.Down, "记录存储或内容存储未装配，无法完成存档")
	}
	if s.wal == nil {
		// 没有 WAL 不等于不能用：主库正常时一切照旧；
		// 但主库一旦写不进去就没有兜底，只能明确降级。
		return health.Capability(contract.Component, "未装配本地预写日志：主库写入失败时无兜底")
	}
	if n := s.wal.Pending(); n > 0 {
		return report(health.Degraded, itoa(n)+" 条原始经验待补写")
	}
	if fail != "" {
		return report(health.Degraded, "最近一次存档失败："+fail)
	}
	return report(health.Healthy, "")
}

// ---------- 辅助 ----------

// contentHash 算本组件用于判定同一性的指纹。
//
// **两种来源，一个字段，语义必须说清**：
//   - 给了原文 → 原文字节的 SHA-256（可直接用于完整性核对）
//   - 只给了对象引用 → `sha256("ref:"+ref)`（内容不由本组件保管，
//     指纹只能钉住"引用本身"，完整性由内容自己的存储方负责）
//
// 不为了统一而去读回整个原文算 hash：那可能是几十 MB 的录音，
// 为一次指纹把整个对象拉进内存不划算。
func contentHash(req contract.AppendRequest) string {
	if len(req.Content) > 0 {
		sum := sha256.Sum256(req.Content)
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte("ref:" + strings.TrimSpace(req.ContentRef)))
	return hex.EncodeToString(sum[:])
}

// lookup 判 id 是否已存在，并给出它的内容指纹。
//
// **两处都要看**：记录库（已进主库的）与降级表（只在 WAL 的）。只查前者，
// 就等于承认"还没进主库的那条可以被改写"——而它已经进 WAL 了。
func (s *Service) lookup(ctx context.Context, id string) (string, bool, error) {
	if s.store != nil {
		hash, ok, err := s.store.Exists(ctx, id)
		if err != nil {
			return "", false, err
		}
		if ok {
			return hash, true, nil
		}
	}
	s.mu.Lock()
	hash, ok := s.degraded[id]
	s.mu.Unlock()
	return hash, ok, nil
}

// rememberDegraded 记下"这条在 WAL、还不在主库"。
func (s *Service) rememberDegraded(rec contract.Record) {
	s.mu.Lock()
	s.degraded[rec.ID] = rec.Hash
	s.mu.Unlock()
}

// forgetDegraded 补写成功后销账。
func (s *Service) forgetDegraded(id string) {
	s.mu.Lock()
	delete(s.degraded, id)
	s.mu.Unlock()
}

// isImmutable 判错误是不是"同 id 已存在"这一语义终局。
func isImmutable(err error) bool {
	if e, ok := errors.As(err); ok {
		return e.Code == contract.ErrImmutable.Code
	}
	return false
}

// putContent 落一段内容到 C25；未装配时明确报错而不是假装存过了。
func (s *Service) putContent(ctx context.Context, key string, body []byte, ctype string) (string, error) {
	if s.content == nil {
		return "", errors.Wrap(contract.ErrUnavailable.Code, "内容存储未装配，原始内容无法落盘", nil)
	}
	ref, err := s.content.Put(ctx, key, body, ctype)
	if err != nil {
		return "", errors.Wrap(contract.ErrUnavailable.Code, "原始内容落盘失败："+key, err)
	}
	return ref, nil
}

// contentKey 原始内容的对象键：`raw/<id>-<指纹前 12 位>.<ext>`。
//
// **指纹进键名是「只增不改」的结构性保证**：C25 的文件实现在
// key 已存在时是「先写临时文件再原子改名」，也就是**静默覆盖**，本组件不能
// 指望它替我们挡住覆盖。键里带上内容指纹之后，同 id 的另一份内容必然落在
// 另一个键上——原文件一个字节都不会被动到；同内容重放打的是同一个键、写的是
// 同一份字节，覆盖了也无差别。老记录不受影响：ref 一直存在记录行里。
func contentKey(id, hash, ctype string) string {
	ext := extOf(ctype)
	if ext == "" {
		ext = "bin"
	}
	return "raw/" + id + "-" + shortHash(hash) + "." + ext
}

// transcriptKey 转写文本的对象键，同一条 id+内容只该有一份转写。
func transcriptKey(id, hash string) string {
	return "raw/" + id + "-" + shortHash(hash) + ".transcript.txt"
}

// shortHash 取指纹前 12 位做键名后缀（碰撞概率对本组件而言可忽略：
// 同 id 同内容才算重放，同 id 不同内容一定有不同指纹）。
func shortHash(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	if hash == "" {
		return "nohash"
	}
	return hash
}

func extOf(ctype string) string {
	switch {
	case strings.Contains(ctype, "wav"), strings.Contains(ctype, "audio"):
		return "wav"
	case strings.Contains(ctype, "mp3"), strings.Contains(ctype, "mpeg"):
		return "mp3"
	case strings.Contains(ctype, "mp4"):
		return "mp4"
	case strings.Contains(ctype, "pdf"):
		return "pdf"
	case strings.Contains(ctype, "json"):
		return "json"
	case strings.Contains(ctype, "text"), strings.Contains(ctype, "plain"):
		return "txt"
	}
	return ""
}

func (s *Service) count(rec contract.Record) {
	if s.tot != nil {
		s.tot.Inc()
	}
	if s.size != nil {
		s.size.Add(float64(rec.Size))
	}
}

func (s *Service) countWAL() {
	if s.walpend == nil || s.wal == nil {
		return
	}
	s.walpend.Set(float64(s.wal.Pending()))
}

func (s *Service) putJob(j contract.ExportJob) {
	s.mu.Lock()
	s.jobs[j.ID] = j
	s.mu.Unlock()
}

func (s *Service) warn(msg string) { s.notify("warn", msg) }

func (s *Service) notify(level, msg string) {
	if s.alerter != nil {
		s.alerter.Alert(context.Background(), level, msg)
	}
}

// note 记录最近一次失败原因，供 Health 判断是否降级。
func (s *Service) note(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.lastFail = ""
		return
	}
	if e, ok := errors.As(err); ok {
		s.lastFail = string(e.Code) + " " + e.Message
		return
	}
	s.lastFail = err.Error()
}

// encodeNDJSON 逐条序列化；**不为了少写几行而 json.Marshal 整个切片**——
// 那样一旦某条出错就整批作废，而导出本来就是给人逐条看的。
func encodeNDJSON(recs []contract.Record) ([]byte, error) {
	out := make([]byte, 0, len(recs)*256)
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			return nil, errors.Wrap(contract.ErrBadInput.Code, "记录序列化失败："+r.ID, err)
		}
		out = append(out, b...)
		out = append(out, '\n')
	}
	return out, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func report(st health.Status, reason string) health.Report {
	return health.Report{
		Component: contract.Component,
		Status:    st,
		Reason:    reason,
		CheckedAt: time.Now().UTC(),
	}
}
