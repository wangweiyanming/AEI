// Package memstore 是 **C16 开放接口网关**的进程内存储实现（开发态与单机形态）。
//
// 存三样东西：任务台账、事件台账、订阅台账；外加按 Agent／任务的二级索引。
//
// **只存状态，不存执行内容**：任务的 `result` 由执行层（C17）给出，
// C16 的台账记的是「这次调用送到哪儿去了、送到没有」。
// 在这里再存一份执行结果快照，等于给「执行结果」造了第二个权威。
//
// 生产替换点：接 C23（`internal/storage/rdbms`）。
package memstore

import (
	"context"
	"sync"

	"github.com/aei/aei/internal/interaction/gateway/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// Store 进程内存储。
type Store struct {
	mu sync.RWMutex

	tasks  map[string]contract.TaskRecord
	events map[string]contract.EventRecord
	subs   map[string]contract.Subscription

	// 二级索引：列表入口按创建时间倒序返回。
	agentTasks map[string][]string
	// eventOrder 全部事件的写入顺序。
	//
	// 为什么不能只按 task_id 索引：`ListEvents` 是一张**台账**，
	// 「这个 Agent 最近推了哪些事件」「哪些还没送出去」都要列得出来。
	// 只按任务索引的话，不传 `task_id` 就一律返回空——
	// 工程入口就成了「只有已经知道答案的人才查得到」
	eventOrder    []string
	taskEvents    map[string][]string
	agentSubs     map[string][]string
	subByCallback map[string]string

	closed bool

	// 故障注入。
	failReads  int
	failWrites int
	failErr    error
}

// New 建立一份空存储。
func New() *Store {
	return &Store{
		tasks:         map[string]contract.TaskRecord{},
		events:        map[string]contract.EventRecord{},
		subs:          map[string]contract.Subscription{},
		agentTasks:    map[string][]string{},
		taskEvents:    map[string][]string{},
		eventOrder:    []string{},
		agentSubs:     map[string][]string{},
		subByCallback: map[string]string{},
	}
}

// FailTimes 注入「读写皆失败」的故障（**整个存储不可用**）。
//
// n < 0 表示持续失败。
func (s *Store) FailTimes(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failReads = n
	s.failWrites = n
	s.failErr = err
}

// FailWrites 只注入「写失败」的故障。
//
// 与 `FailTimes` 分工：整个存储不可用时，连「这个任务在不在」都答不上来，
// 走不到「台账读得出来但写不进去」那条路径——而后者恰恰是
// 「调用成功了但没记下来」这一类故障的真实形状
func (s *Store) FailWrites(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failWrites = n
	s.failErr = err
}

// ClearFault 清除故障注入。
func (s *Store) ClearFault() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failReads = 0
	s.failWrites = 0
	s.failErr = nil
}

// Close 关闭存储（关闭后的写一律报 `OAG-503-016`）。
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// Open 重新打开（供测试复用同一份存储）。
func (s *Store) Open() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = false
}

func (s *Store) readErr() error {
	if s.failReads == 0 {
		return nil
	}
	if s.failReads > 0 {
		s.failReads--
	}
	return s.failErr
}

func (s *Store) writeErr() error {
	if s.closed {
		return errors.Wrap(contract.ErrStoreUnavailable.Code, "网关台账存储已关闭", nil)
	}
	if s.failWrites == 0 {
		return nil
	}
	if s.failWrites > 0 {
		s.failWrites--
	}
	return s.failErr
}

// ---------- 任务 ----------

// PutTask 写入（或覆盖）一条任务台账。
func (s *Store) PutTask(_ context.Context, rec contract.TaskRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if _, exists := s.tasks[rec.TaskID]; !exists {
		s.agentTasks[rec.AgentID] = append(s.agentTasks[rec.AgentID], rec.TaskID)
	}
	s.tasks[rec.TaskID] = rec
	return nil
}

// GetTask 按任务标识读一条台账。
func (s *Store) GetTask(_ context.Context, taskID string) (contract.TaskRecord, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.TaskRecord{}, false, err
	}
	rec, ok := s.tasks[taskID]
	return rec, ok, nil
}

// ListTasks 列出任务台账（**创建倒序**）。
func (s *Store) ListTasks(_ context.Context, req contract.ListEventsRequest) ([]contract.TaskRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	limit := contract.LimitOr(req.Limit)
	out := make([]contract.TaskRecord, 0, limit)
	for _, id := range reverse(collect(s.agentTasks[req.AgentID], s.taskEvents[req.TaskID])) {
		rec, ok := s.tasks[id]
		if !ok {
			continue
		}
		if req.TenantID != "" && rec.TenantID != req.TenantID {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// PutEvent 写入（或覆盖）一条事件台账。
func (s *Store) PutEvent(_ context.Context, rec contract.EventRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if _, exists := s.events[rec.EventID]; !exists {
		s.taskEvents[rec.TaskID] = append(s.taskEvents[rec.TaskID], rec.EventID)
		s.eventOrder = append(s.eventOrder, rec.EventID)
	}
	s.events[rec.EventID] = rec
	return nil
}

// GetEvent 按事件标识读一条台账。
func (s *Store) GetEvent(_ context.Context, eventID string) (contract.EventRecord, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.EventRecord{}, false, err
	}
	rec, ok := s.events[eventID]
	return rec, ok, nil
}

// ListEvents 列出事件台账（**创建倒序**）。
func (s *Store) ListEvents(_ context.Context, req contract.ListEventsRequest) ([]contract.EventRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	limit := contract.LimitOr(req.Limit)
	out := make([]contract.EventRecord, 0, limit)
	// 给了 `task_id` 就只列这个任务的（任务视图用）；没给就列整张台账
	pool := s.eventOrder
	if req.TaskID != "" {
		pool = s.taskEvents[req.TaskID]
	}
	for _, id := range reverse(pool) {
		rec, ok := s.events[id]
		if !ok {
			continue
		}
		if req.TenantID != "" && rec.TenantID != req.TenantID {
			continue
		}
		if req.AgentID != "" && rec.AgentID != req.AgentID {
			continue
		}
		if req.State != "" && rec.State != req.State {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// DropEvent 删除一条事件台账（**只由保留期清理调用**）。
//
// 任务台账与订阅台账一律不删：前者是「这次调用发生过」的唯一凭据，
// 后者是「这个地址曾经收过什么」的唯一凭据
func (s *Store) DropEvent(_ context.Context, eventID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	delete(s.events, eventID)
	return nil
}

// ---------- 订阅 ----------

// PutSubscription 写入（或覆盖）一条订阅台账。
func (s *Store) PutSubscription(_ context.Context, rec contract.Subscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeErr(); err != nil {
		return err
	}
	if prev, exists := s.subs[rec.SubscriptionID]; exists {
		delete(s.subByCallback, prev.CallbackURL)
	}
	if _, exists := s.subs[rec.SubscriptionID]; !exists {
		s.agentSubs[rec.AgentID] = append(s.agentSubs[rec.AgentID], rec.SubscriptionID)
	}
	s.subs[rec.SubscriptionID] = rec
	if rec.Status == contract.SubActive {
		s.subByCallback[rec.CallbackURL] = rec.SubscriptionID
	}
	return nil
}

// GetSubscription 按订阅标识读一条台账。
func (s *Store) GetSubscription(_ context.Context, subID string) (contract.Subscription, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.Subscription{}, false, err
	}
	rec, ok := s.subs[subID]
	return rec, ok, nil
}

// ListSubscriptions 列出订阅台账（**创建倒序**）。
func (s *Store) ListSubscriptions(_ context.Context, req contract.ListSubscriptionsRequest) ([]contract.Subscription, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return nil, err
	}
	limit := contract.LimitOr(req.Limit)
	out := make([]contract.Subscription, 0, limit)
	for _, id := range reverse(s.agentSubs[req.AgentID]) {
		rec, ok := s.subs[id]
		if !ok {
			continue
		}
		if req.TenantID != "" && rec.TenantID != req.TenantID {
			continue
		}
		if req.Status != "" && rec.Status != req.Status {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// FindSubByCallback 按 Agent + 回调地址查一条订阅。
func (s *Store) FindSubByCallback(_ context.Context, agentID, callbackURL string) (contract.Subscription, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.readErr(); err != nil {
		return contract.Subscription{}, false, err
	}
	for _, id := range s.agentSubs[agentID] {
		rec, ok := s.subs[id]
		// **只认生效中的订阅**：已吊销的仍然留在台账里（要能查「这个地址
		// 曾经收过什么」），但它不该再被命中——命中之后，
		// 一次吊销过的地址会在下次 `Subscribe` 时被当成「已经登记过」，
		// 于是用户看到一条从没生效过的订阅
		if ok && rec.Status == contract.SubActive && rec.CallbackURL == callbackURL {
			return rec, true, nil
		}
	}
	return contract.Subscription{}, false, nil
}

// ---------- 测试辅助 ----------

// TaskCount 当前任务台账条数。
func (s *Store) TaskCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.tasks)
}

// EventCount 当前事件台账条数。
func (s *Store) EventCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.events)
}

// SubscriptionCount 当前订阅台账条数。
func (s *Store) SubscriptionCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs)
}

// Reset 清空全部数据（保留故障注入设置）。
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = map[string]contract.TaskRecord{}
	s.events = map[string]contract.EventRecord{}
	s.subs = map[string]contract.Subscription{}
	s.agentTasks = map[string][]string{}
	s.taskEvents = map[string][]string{}
	s.eventOrder = []string{}
	s.agentSubs = map[string][]string{}
	s.subByCallback = map[string]string{}
}

// collect 把两个索引合并成一个（**按创建顺序去重**）。
func collect(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := map[string]bool{}
	for _, x := range append(append([]string{}, a...), b...) {
		if seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
	}
	return out
}

// reverse 返回倒序副本（**不改入参**）。
func reverse(in []string) []string {
	out := make([]string, 0, len(in))
	for i := len(in) - 1; i >= 0; i-- {
		out = append(out, in[i])
	}
	return out
}

// 编译期断言：本实现满足契约端口。
var _ contract.Store = (*Store)(nil)
