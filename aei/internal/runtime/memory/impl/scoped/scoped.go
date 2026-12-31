// Package scoped 是 C18 记忆组件的默认实现（按 scope 严格隔离）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **任一 Agent 不可读取其他 Agent 的记忆**——隔离是硬约束，
//     判定归 C22（未注入时按 Scope.Same 严格比对），**判定失败即拒绝（fail-closed）**，
//     且拒绝时按"不存在"返回，避免泄露存在性
//  2. **检索经 旧C42 时必须显式传 agent_id 与 user_id**——本实现把 scope 原样交给
//     索引端口，绝不依赖索引侧自行推断
//  3. **写入后必须立即可被检索**——存储与索引都写成功后才返回
//  4. **用户一键清除必须彻底**——存储与索引都物理删除；
//     索引删不干净即 `IndexPurged=false` + `Residual>0` 并告警，**绝不假装清干净**
//
// 单机形态用内存 + 本地索引；规模化形态换成 PostgreSQL + pgvector 即可，契约不变。
package scoped

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
)

// Service 记忆组件实现。
type Service struct {
	mu sync.RWMutex

	// entries[entryID] = 一条记忆。
	entries map[string]*mem.Entry
	// order 保持写入顺序，保证同等分数下检索结果稳定。
	order []string

	index    mem.IndexStore
	masker   mem.Masker
	isolator mem.Isolator
	auditor  mem.Auditor
	alerter  mem.Alerter
	store    mem.Store // 台账持久化端口（余件）；nil 即纯内存

	// storeDown 模拟结构化存储不可用。
	storeDown bool
	// indexDown 模拟向量库不可用。
	indexDown bool

	// pending 本地补写队列：写入失败转这里，之后由重放驱动重跑（绝不丢数据）。
	pending []pendingItem
	// queuePath 队列落盘文件（空＝纯内存，进程退出即丢——演练态/未注入）。
	//
	// 落盘理由见 pending.go 首段：队列存在的唯一理由是「库写不进去」，
	// 队列自己也放进库等于没有队列。审计 C21 的 WAL 是同一条理由的先例。
	queuePath string
	// queueDown 最近一次队列落盘失败（健康面必须说得出「重启会丢」）。
	queueDown bool

	reg      metrics.Registry
	writeTot metrics.Counter
	readTot  metrics.Counter
	denied   metrics.Counter
	purgeTot metrics.Counter
}

type pendingItem struct {
	Scope mem.Scope `json:"scope"`
	Entry mem.Entry `json:"entry"`
	// Err 最近一次失败原因（可观测；重放成功即连同条目一起消失）。
	Err string `json:"reason,omitempty"`
	// At 入队时刻。
	At time.Time `json:"at"`
	// Attempts 重放尝试次数。
	Attempts int `json:"attempts,omitempty"`
}

// Option 配置记忆组件。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithIndexStore 注入索引端口（旧C41 + 旧C42 侧）。
func WithIndexStore(i mem.IndexStore) Option { return func(s *Service) { s.index = i } }

// WithMasker 注入 C28 脱敏端口（写入前过一遍）。
func WithMasker(m mem.Masker) Option { return func(s *Service) { s.masker = m } }

// WithIsolator 注入 C22 判定器。**判定归 C22，本组件只调用。**
func WithIsolator(f mem.Isolator) Option { return func(s *Service) { s.isolator = f } }

// WithAuditor 注入 C21 留痕回调。
func WithAuditor(f mem.Auditor) Option { return func(s *Service) { s.auditor = f } }

// WithAlerter 注入 旧C65 告警回调（清除残留必须告警）。
func WithAlerter(f mem.Alerter) Option { return func(s *Service) { s.alerter = f } }

// WithStore 注入记忆台账持久化端口。
// 注入后写路径先库后内存（库写不进去转本地补写队列并报 MEM-503-004，
// 契约语义）；删除路径先库后内存（库删不进去即失败——内存删了库
// 没删等于重启后复活）；启动时须调 Load 按写入序重建。
func WithStore(st mem.Store) Option { return func(s *Service) { s.store = st } }

// WithPendingFile 指定本地补写队列的落盘文件。
//
// 不注入即纯内存队列：进程退出时队列一起消失，调用方拿到的
// MEM-503-004 背后那条记忆永远不会落地——演练态可接受，serve 不可。
// boot 装配 `<data_dir>/memory.pending.wal`。
func WithPendingFile(path string) Option { return func(s *Service) { s.queuePath = path } }

// New 构造记忆组件。
func New(opts ...Option) *Service {
	s := &Service{entries: map[string]*mem.Entry{}}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.writeTot = s.reg.Counter(mem.MetricWriteTotal)
	s.readTot = s.reg.Counter(mem.MetricRetrieveTotal)
	s.denied = s.reg.Counter(mem.MetricDeniedTotal)
	s.purgeTot = s.reg.Counter(mem.MetricPurgeTotal)
	return s
}

// SetStoreDown 切换结构化存储不可用（故障注入）。
func (s *Service) SetStoreDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeDown = down
}

// SetIndexDown 切换向量库不可用（故障注入）。
func (s *Service) SetIndexDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexDown = down
}

// Pending 返回本地补写队列长度（可观测）。
func (s *Service) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// Write 写入一条记忆——**写入后必须立即可被检索**。
func (s *Service) Write(ctx context.Context, scope mem.Scope, entry mem.Entry) (mem.Entry, error) {
	if err := scope.Validate(); err != nil {
		s.audit("write", scope, "rejected", err.Error())
		return mem.Entry{}, err
	}
	content := entry.Content
	if strings.TrimSpace(content) == "" {
		s.audit("write", scope, "rejected", "内容为空")
		return mem.Entry{}, errors.Wrap(mem.ErrBadContent.Code, "内容为空", nil)
	}
	if utf8.RuneCountInString(content) > mem.MaxContentRunes {
		s.audit("write", scope, "rejected", "内容超长")
		return mem.Entry{}, errors.Wrap(mem.ErrBadContent.Code, "内容超出长度上限", nil).
			WithDetail("max_runes", mem.MaxContentRunes).
			WithDetail("actual_runes", utf8.RuneCountInString(content))
	}

	// 写入前过 C28 脱敏——**绝不把未脱敏内容落盘**。
	if s.masker != nil {
		masked, err := s.masker.Mask(ctx, content)
		if err != nil {
			s.audit("write", scope, "rejected", "脱敏失败："+err.Error())
			return mem.Entry{}, errors.Wrap(mem.ErrUnavailable.Code, "写入前脱敏失败", err)
		}
		content = masked
	}

	// 条目形态先定下来再进失败分支：**入队的必须是最终形态**（EntryID
	// 已分配、内容已脱敏）——重放驱动拿着入队时的原样入参去补写，
	// 会把「没脱敏的内容」或「没有主键的条目」落进台账。
	out := mem.Entry{
		EntryID:   entry.EntryID,
		Scope:     scope,
		Content:   content,
		Metadata:  copyMeta(entry.Metadata),
		CreatedAt: time.Now().UTC(),
		SourceRef: entry.SourceRef,
	}
	if out.EntryID == "" {
		out.EntryID = ids.NewV7().String()
	}

	s.mu.Lock()
	down := s.storeDown
	s.mu.Unlock()
	if down {
		// 写入失败：**转本地补写队列后重试**，绝不丢数据。
		if err := s.enqueue(scope, out, "结构化存储不可用"); err != nil {
			s.alert("补写队列不可落盘（重启即丢）：" + err.Error())
		}
		s.audit("write", scope, "queued", "结构化存储不可用，已转本地补写队列")
		return mem.Entry{}, errors.Wrap(mem.ErrUnavailable.Code, "结构化存储不可用", nil)
	}

	// 先库后内存：库写不进去**转本地补写队列并
	// 报错**（契约语义「写入失败转本地补写队列后重试」——记忆是运行
	// 数据，区别于治理态的管理写失败即失败），绝不静默只写内存——
	// 那会把「重启即丢」包装成这次成功。
	if s.store != nil {
		if err := s.store.UpsertEntry(ctx, out); err != nil {
			if qerr := s.enqueue(scope, out, "记忆台账写入失败："+err.Error()); qerr != nil {
				s.alert("补写队列不可落盘（重启即丢）：" + qerr.Error())
			}
			s.audit("write", scope, "queued", "台账写入失败，已转本地补写队列："+err.Error())
			return mem.Entry{}, errors.Wrap(mem.ErrUnavailable.Code, "记忆台账写入失败，已转本地补写队列", err)
		}
	}

	// 先落存储，再写索引；索引写失败不得留下"存了但检索不到"的状态。
	s.mu.Lock()
	if _, exists := s.entries[out.EntryID]; exists {
		// 覆盖写：保持原位置。
		s.entries[out.EntryID] = &out
	} else {
		s.entries[out.EntryID] = &out
		s.order = append(s.order, out.EntryID)
	}
	index := s.index
	indexDown := s.indexDown
	store := s.store
	s.mu.Unlock()

	// 回滚三件套：索引写失败时把内存与台账一起撤掉（只撤内存不撤
	// 台账，重启 Load 会带回一条「内存从来没有过」的条目——
	// 台账回滚失败要告警，那是「两处不一致」的残影，必须看得见）。
	rollback := func(reason string) {
		s.mu.Lock()
		delete(s.entries, out.EntryID)
		s.order = removeID(s.order, out.EntryID)
		s.mu.Unlock()
		if store != nil {
			if _, err := store.DeleteEntries(ctx, []string{out.EntryID}); err != nil {
				s.alert("写入回滚不彻底（台账残留 " + out.EntryID + "）：" + err.Error())
			}
		}
		if err := s.enqueue(scope, out, reason); err != nil {
			s.alert("补写队列不可落盘（重启即丢）：" + err.Error())
		}
	}

	if index != nil {
		if indexDown {
			// 补偿：撤掉刚落的记录，保持"写入即可检索"这一不变式。
			rollback("向量库不可用")
			s.audit("write", scope, "failed", "向量库不可用，已回滚并转补写队列")
			return mem.Entry{}, errors.Wrap(mem.ErrUnavailable.Code, "向量库不可用", nil)
		}
		if err := index.Upsert(ctx, out); err != nil {
			rollback(err.Error())
			s.audit("write", scope, "failed", "索引写入失败，已回滚并转补写队列")
			return mem.Entry{}, errors.Wrap(mem.ErrUnavailable.Code, "向量库不可用", err)
		}
	}

	// 这次写成功了，队列里同 entry_id 的旧条目必须撤掉：重放是
	// UpsertEntry 按主键覆盖，旧内容重放会把刚写进去的新内容盖回去
	//（「重试成功」变成「旧值复活」）。
	if err := s.dropPendingEntry(out.EntryID); err != nil {
		s.alert("补写队列收口失败（旧条目可能覆盖本次写入）：" + err.Error())
	}

	s.writeTot.Inc()
	s.audit("write", scope, "ok", out.EntryID)
	return out, nil
}

// Retrieve 检索——隔离维度由 scope 给出，**判定归 C22**。
func (s *Service) Retrieve(ctx context.Context, scope mem.Scope, opts mem.RetrieveOptions) ([]mem.Entry, error) {
	if err := scope.Validate(); err != nil {
		s.denied.Inc()
		s.audit("retrieve", scope, "denied", err.Error())
		return nil, err
	}
	if strings.TrimSpace(opts.Query) == "" {
		return nil, errors.Wrap(mem.ErrBadContent.Code, "query 必填且非空", nil)
	}
	if !mem.IsValidMode(opts.Mode) {
		return nil, errors.Wrap(mem.ErrBadContent.Code, "mode 非法："+string(opts.Mode), nil)
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = mem.DefaultTopK
	}

	s.mu.Lock()
	index := s.index
	indexDown := s.indexDown
	s.mu.Unlock()

	s.readTot.Inc()

	// 向量 / 混合模式走索引；**scope 原样传入，绝不依赖索引侧推断主体**。
	if index != nil && (opts.Mode == mem.ModeVector || opts.Mode == mem.ModeHybrid) {
		if indexDown {
			return nil, errors.Wrap(mem.ErrUnavailable.Code, "向量库不可用", nil)
		}
		hits, err := index.Search(ctx, scope, opts)
		if err != nil {
			return nil, errors.Wrap(mem.ErrUnavailable.Code, "检索失败", err)
		}
		// 索引结果仍要过一遍隔离判定——**绝不信任下游已经判过**。
		out := make([]mem.Entry, 0, len(hits))
		for _, h := range hits {
			if !s.allow(scope, h.Scope) {
				s.denied.Inc()
				continue
			}
			out = append(out, h)
		}
		if topK > 0 && len(out) > topK {
			out = out[:topK]
		}
		s.audit("retrieve", scope, "ok", "")
		return out, nil
	}

	// 关键词模式：本地扫描，同样严格按 scope 过滤。
	s.mu.RLock()
	defer s.mu.RUnlock()
	q := strings.ToLower(strings.TrimSpace(opts.Query))
	out := make([]mem.Entry, 0, topK)
	for _, id := range s.order {
		e := s.entries[id]
		if e == nil {
			continue
		}
		if !s.allowLocked(scope, e.Scope) {
			s.denied.Inc()
			continue
		}
		if !matchFilters(*e, opts.Filters) {
			continue
		}
		if !strings.Contains(strings.ToLower(e.Content), q) {
			continue
		}
		out = append(out, *e)
		if len(out) >= topK {
			break
		}
	}
	s.audit("retrieve", scope, "ok", "")
	return out, nil
}

// ClearSession 清理某会话（含索引）。
//
// 校验只看主体维度：调用方给的 scope 只是"谁在清"，不要求它本身是会话作用域
// （会话标识由 sessionID 单独给出），故不复用 Scope.Validate 的 kind 约束。
func (s *Service) ClearSession(ctx context.Context, scope mem.Scope, sessionID string) (int, error) {
	if scope.AgentID == "" {
		return 0, errors.Wrap(mem.ErrDenied.Code, "scope.agent_id 必填（隔离维度缺失）", nil)
	}
	if scope.UserID == "" {
		return 0, errors.Wrap(mem.ErrDenied.Code, "scope.user_id 必填（隔离维度缺失）", nil)
	}
	if sessionID == "" {
		return 0, errors.Wrap(mem.ErrBadContent.Code, "session_id 必填", nil)
	}

	// 先库后内存：库删不进去即失败、内存不动
	// ——内存删了库没删等于重启后复活，「物理删除必须彻底」的判据打
	// 在台账直查上（内存看不见库，只有直查钉得住）。
	matched, err := s.deleteIDsLocked(func(e *mem.Entry) bool {
		return e.Scope.Same(scope) && e.Scope.SessionID == sessionID
	})
	if err != nil {
		return 0, err
	}
	removed := len(matched)
	// 队列里同会话的待补写条目一并撤掉：不撤的话重放会把刚清掉的
	// 会话记忆写回台账——「清理」在跨进程口径下不成立。
	if err := s.dropPendingWhere(func(e mem.Entry) bool {
		return e.Scope.Same(scope) && e.Scope.SessionID == sessionID
	}); err != nil {
		s.alert("补写队列清理失败（被清会话可能借重放复活）：" + err.Error())
	}

	index := s.index
	if index != nil && removed > 0 {
		target := scope
		target.Kind = mem.KindSession
		target.SessionID = sessionID
		if _, err := index.Delete(ctx, target); err != nil {
			s.alert("会话索引清理失败，存在残留：" + err.Error())
			return removed, errors.Wrap(mem.ErrUnavailable.Code, "会话索引清理失败", err)
		}
	}
	s.purgeTot.Add(float64(removed))
	s.audit("clear_session", scope, "ok", sessionID)
	return removed, nil
}

// Forget 用户一键清除——**含索引，物理删除而非标记**。
func (s *Service) Forget(ctx context.Context, scope mem.Scope) (mem.ForgetResult, error) {
	if err := scope.Validate(); err != nil {
		s.audit("forget", scope, "rejected", err.Error())
		return mem.ForgetResult{}, err
	}

	// 先库后内存：库删不进去即失败、内存不动
	// （重启后复活比清除失败危险得多）。
	matched, err := s.deleteIDsLocked(func(e *mem.Entry) bool {
		return e.Scope.Same(scope)
	})
	if err != nil {
		return mem.ForgetResult{}, err
	}
	purged := len(matched)
	// 队列里同一主体的待补写条目一并撤掉：**「一键清除必须彻底」要
	// 覆盖还没写成功的那些**——留着它们，重放会在清除之后把记忆
	// 写回台账，用户看到的「已清除」在重启后变成「又在」。
	if err := s.dropPendingWhere(func(e mem.Entry) bool {
		return e.Scope.Same(scope)
	}); err != nil {
		s.alert("补写队列清理失败（已清除的记忆可能借重放复活）：" + err.Error())
	}
	index := s.index

	res := mem.ForgetResult{Purged: purged, IndexPurged: true}
	if index != nil {
		n, err := index.Delete(ctx, scope)
		if err != nil {
			// 存储清了、索引没清干净——**绝不假装清干净**。
			res.IndexPurged = false
			res.Residual = -1 // 未知残留量
			s.alert("清除未彻底：索引清理失败（" + err.Error() + "）")
			s.audit("forget", scope, "residual", err.Error())
			s.purgeTot.Add(float64(purged))
			return res, errors.Wrap(mem.ErrUnavailable.Code, "索引清理失败，清除未彻底", err)
		}
		if n < purged {
			// 索引里比存储里少：说明有条目没被索引过，属正常；多出来才是残留。
			res.Residual = 0
		}
	}
	s.purgeTot.Add(float64(purged))
	s.audit("forget", scope, "ok", "")
	return res, nil
}

// PurgeAgent 按实例整删：boot 的清理钩子走这里——
// 该实例名下的**全部**记忆条目与索引物理删除，返回真实删除条数。
//
// 与 Forget 的分工：Forget 是**用户一键清除**（必须全量 scope，判隔离）；
// 本方法是**实例退役清库**（只有 AgentID 一个维度，不给绕过隔离的口子——
// 调用方是 C22 清理钩子，判定在 Purge 的入口已经做过了）。
func (s *Service) PurgeAgent(ctx context.Context, agentID string) (int, error) {
	if strings.TrimSpace(agentID) == "" {
		return 0, errors.Wrap(mem.ErrDenied.Code, "agent_id 必填", nil)
	}
	// 先库后内存：库删不进去即失败、内存不动。
	matched, err := s.deleteIDsLocked(func(e *mem.Entry) bool {
		return e.Scope.AgentID == agentID
	})
	if err != nil {
		return 0, err
	}
	purged := len(matched)
	// 队列里该实例的待补写条目一并撤掉（与 Forget 同一条理由：实例
	// 退役后重放把记忆写回来，等于清理没做过）。
	if err := s.dropPendingWhere(func(e mem.Entry) bool {
		return e.Scope.AgentID == agentID
	}); err != nil {
		s.alert("补写队列清理失败（已退役实例的记忆可能借重放复活）：" + err.Error())
	}
	index := s.index
	if index != nil {
		if _, err := index.Delete(ctx, mem.Scope{AgentID: agentID}); err != nil {
			// 存储清了、索引没清——**绝不假装清干净**（与 Forget 同一口径）。
			s.alert("实例清理未彻底：索引清理失败（" + err.Error() + "）")
			s.purgeTot.Add(float64(purged))
			return purged, errors.Wrap(mem.ErrUnavailable.Code, "索引清理失败，清除未彻底", err)
		}
	}
	s.purgeTot.Add(float64(purged))
	s.audit("purge_agent", mem.Scope{AgentID: agentID}, "ok", itoaSc(purged))
	return purged, nil
}

func itoaSc(n int) string { return strconv.Itoa(n) }

// deleteIDsLocked 按 pred 匹配条目并**先库后内存**删除：匹配语义只在
// 内存单点（Scope.Same 及其变体），库只按主键列表删——两处各管各的，
// 谁也不复制谁的逻辑。库删失败即失败、内存不动（调用方原样重试幂等）。
// 命名里的 Locked 指「匹配与内存删除在锁内完成」，库调用在锁外。
func (s *Service) deleteIDsLocked(pred func(*mem.Entry) bool) ([]string, error) {
	s.mu.Lock()
	var matched []string
	for _, id := range append([]string(nil), s.order...) {
		e := s.entries[id]
		if e == nil || !pred(e) {
			continue
		}
		matched = append(matched, id)
	}
	store := s.store
	if len(matched) == 0 {
		s.mu.Unlock()
		return nil, nil
	}
	if store != nil {
		s.mu.Unlock()
		if _, err := store.DeleteEntries(context.Background(), matched); err != nil {
			return nil, errors.Wrap(mem.ErrUnavailable.Code, "记忆台账删除失败（内存未动，原样重试即可）", err)
		}
		s.mu.Lock()
		// 锁外窗口内可能又有写入：只删匹配时收集到的 id，别的条目
		// 谁也不动（重试会拿到新一轮匹配）。
		for _, id := range matched {
			delete(s.entries, id) // **物理删除，不是打标记**
			s.order = removeID(s.order, id)
		}
		s.mu.Unlock()
		return matched, nil
	}
	for _, id := range matched {
		delete(s.entries, id) // **物理删除，不是打标记**
		s.order = removeID(s.order, id)
	}
	s.mu.Unlock()
	return matched, nil
}

// Load 从台账重建记忆集（启动装配时调用；先于任何检索）。
//
// 恢复失败即装配失败——半截记忆集比空集更危险：检索面按「漏掉的
// 条目查不到」静默失真，调用方无从知道记忆少了一半。隔离判定不靠
// 库：重建后所有检索照常过 allowLocked（Scope.Same / C22），台账
// 里的行永远过不了隔离这一关。未注入端口时无事可做。
//
// **同时恢复本地补写队列**：前进程「还没写成功」的条目
// 必须在这个进程里继续重试，否则调用方拿到的 MEM-503-004 背后那条
// 记忆永远不会落地（契约「写入失败转本地补写队列后重试」在跨进程
// 口径下不成立）。队列文件读不出来**不拒起**——判据是「台账不可
// 用时拒起」；队列读不出来只损失待补写的重试机会，健康面标 degraded
// 并告警，如实说出来。
// Load 恢复台账与补写队列，并**按恢复出的条目重建检索索引**。
//
// 重建这一步为什么必须有：条目本体早就落库了，但检索走的是
// `IndexStore`，而它只在本进程内——重启后 `entries` 里条条都在、索引里条条都
// 没有，于是「记忆还在、却检索不到」。索引是**派生数据**，正确的修法是从权威
// 条目重建，而不是把索引也存一份（那是第二份真相，只会多一处会分叉的地方）。
func (s *Service) Load(ctx context.Context) error {
	if err := s.loadLocked(ctx); err != nil {
		return err
	}
	return s.rebuildIndex(ctx)
}

// rebuildIndex 把已恢复的条目逐条写回索引。
//
// 顺序按 `order`（首次写入序）：索引侧的稳定排序依赖它，重放顺序变了，
// 同分条目的先后就会和重启前不一致。
//
// 索引写失败**如实上抛**：装配层会因此拒起。这不是苛刻——"起来了但检索全空"
// 正是这条缺陷原本的形状，把它包装成启动成功等于让缺陷继续隐身。
func (s *Service) rebuildIndex(ctx context.Context) error {
	s.mu.Lock()
	index, down := s.index, s.indexDown
	entries := make([]mem.Entry, 0, len(s.order))
	for _, id := range s.order {
		if e, ok := s.entries[id]; ok {
			entries = append(entries, *e)
		}
	}
	s.mu.Unlock()
	if index == nil || len(entries) == 0 {
		return nil
	}
	if down {
		return errors.Wrap(mem.ErrUnavailable.Code, "索引不可用，无法按台账重建检索索引", nil)
	}
	for _, e := range entries {
		if err := index.Upsert(ctx, e); err != nil {
			return errors.Wrap(mem.ErrUnavailable.Code,
				"按台账重建检索索引失败（"+e.EntryID+"）", err)
		}
	}
	return nil
}

func (s *Service) loadLocked(ctx context.Context) error {
	// 先恢复队列（与 store 是否注入无关：没有 store 时队列留在内存里，
	// 健康面照样说得出「有 N 条补不进去」）。
	if s.queuePath != "" {
		items, bad, err := readQueueFile(s.queuePath)
		if err != nil {
			s.mu.Lock()
			s.queueDown = true
			s.mu.Unlock()
			s.alert("补写队列读出失败（待补写条目本轮不可重试）：" + err.Error())
		} else {
			s.mu.Lock()
			for _, it := range items {
				s.pending = append(s.pending, it)
			}
			s.queueDown = bad > 0
			s.mu.Unlock()
			if bad > 0 {
				s.alert("补写队列存在坏行（已跳过 " + itoa(bad) + " 行）：" + s.queuePath)
			}
		}
	}
	if s.store == nil {
		return nil
	}
	entries, err := s.store.LoadEntries(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if e.EntryID == "" || e.Scope.AgentID == "" || e.Scope.UserID == "" {
			continue // 坏行跳过：少一条记忆不是拒起的理由
		}
		if _, exists := s.entries[e.EntryID]; exists {
			continue // 同 ID 重复行：内存已有的胜出
		}
		cp := e
		cp.Metadata = copyMeta(e.Metadata)
		s.entries[e.EntryID] = &cp
		s.order = append(s.order, e.EntryID)
	}
	// 台账里已经有**比队列条目更新**的同 ID 条目：队列那条是被后来
	// 成功写入覆盖掉的旧账，重放会把旧内容盖回去。严格晚于（After）
	// 才算覆盖——等时刻说不清谁新谁旧（Windows 上两次 time.Now 可能
	// 同 tick），重放一次按主键覆盖即可，不丢内容。
	s.pending = dropSupersededLocked(s.pending, s.entries)
	if err := s.rewriteQueueLocked(); err != nil {
		s.queueDown = true
	}
	return nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	// store 行必须说出持久化状态（与治理态六件同口径）：memory-only
	// 是「配了没生效」的形状——重启后记忆整路消失。
	storeDetail := "可写"
	if s.store != nil {
		storeDetail += ",persisted"
	}
	checks := []health.Check{{
		Name: "store",
		Status: func() health.Status {
			if s.storeDown {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.storeDown {
				return "结构化存储不可用（写入转本地补写队列）"
			}
			return storeDetail
		}(),
	}}
	checks = append(checks, health.Check{
		Name: "index",
		Status: func() health.Status {
			if s.index == nil {
				return health.Degraded
			}
			if s.indexDown {
				return health.Down
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.index == nil {
				return "索引未装配：仅关键词检索可用"
			}
			if s.indexDown {
				return "向量库不可用"
			}
			return "可用"
		}(),
	})
	checks = append(checks, health.Check{
		Name: "pending_queue",
		Status: func() health.Status {
			// 队列落盘失败是「重启即丢」的形状：有积压也要报 Down，
			// 不能因为 pending 数看得见就当成正常积压。
			if s.queueDown {
				return health.Down
			}
			if len(s.pending) > 0 {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			detail := "待补写 " + itoa(len(s.pending)) + " 条"
			if s.queuePath != "" {
				detail += ",persisted"
			}
			if s.queueDown {
				detail += "（队列落盘失败，重启会丢）"
			}
			return detail
		}(),
	})
	return health.Aggregate(mem.Component, checks...)
}

// ---------- 内部实现 ----------

// allow 隔离判定入口：**判定归 C22**；未注入时按 Scope.Same 严格比对（fail-closed）。
func (s *Service) allow(want, got mem.Scope) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allowLocked(want, got)
}

func (s *Service) allowLocked(want, got mem.Scope) bool {
	if s.isolator != nil {
		return s.isolator(context.Background(), want, got)
	}
	return want.Same(got)
}

// enqueue 把一条没写成功的记忆放进本地补写队列：内存一份（本进程
// 重放用）、落盘一份（跨进程重放用）。落盘失败**不影响入队本身**，
// 但必须上报——那是「重启即丢」的形状，不能静默。
func (s *Service) enqueue(scope mem.Scope, e mem.Entry, reason string) error {
	item := pendingItem{Scope: scope, Entry: e, Err: reason, At: time.Now().UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = append(s.pending, item)
	if s.queuePath == "" {
		return nil
	}
	if err := appendQueueLine(s.queuePath, item); err != nil {
		s.queueDown = true
		return err
	}
	s.queueDown = false
	return nil
}

func (s *Service) audit(action string, scope mem.Scope, result, detail string) {
	if s.auditor == nil {
		return
	}
	s.auditor(context.Background(), mem.AuditEvent{
		Action: action, AgentID: scope.AgentID, UserID: scope.UserID,
		Result: result, Detail: detail, At: time.Now().UTC(),
	})
}

func (s *Service) alert(reason string) {
	if s.alerter == nil {
		return
	}
	s.alerter(context.Background(), mem.Alert{Level: "error", Reason: reason, At: time.Now().UTC()})
}

func matchFilters(e mem.Entry, f mem.Filters) bool {
	if len(f.Kinds) > 0 {
		ok := false
		for _, k := range f.Kinds {
			if k == e.Scope.Kind {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if !f.Since.IsZero() && e.CreatedAt.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && e.CreatedAt.After(f.Until) {
		return false
	}
	for k, v := range f.Metadata {
		if e.Metadata == nil || e.Metadata[k] != v {
			return false
		}
	}
	return true
}

func copyMeta(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func removeID(list []string, id string) []string {
	out := list[:0]
	for _, x := range list {
		if x != id {
			out = append(out, x)
		}
	}
	return out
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
