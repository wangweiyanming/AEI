// Package memstore 是 C08 的进程内记录存储（单机形态的实现）。
//
// 它把"只增不改"做成**结构本身的属性**：底层 map 只在 id 不存在时写入，
// 没有覆盖路径可走——这样"只增不改"不依赖调用方自律。
//
// 规模化形态换 C23 时只需替换 `contract.Store` 这一个实现，
// 上层的 WAL 补写、血缘留痕、导出语义完全不变。
package memstore

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/aei/aei/internal/expertise/rawexp/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// Memory 进程内记录存储。
type Memory struct {
	mu   sync.Mutex
	recs map[string]contract.Record
	// backing 跨进程存储端口。为 nil 时本类型退化为
	// 纯进程内存储——演练态（`:memory:` 库）与既有单测走这条路。
	backing Backing
	// appendEr 让后续 Append 直接失败（测试用：造「记录只在 WAL」的降级窗口）。
	//
	// 这个窗口是真会出现的（主库忙 / 库不可用），而它正是「只增不改」最容易
	// 失守的地方：记录还没进主库，第二次同 id 换内容时那次「先读后拒」读不到它。
	appendEr error
	// pending 已接受、**尚未落库**的记录。
	//
	// 落库失败时留一份在这里，`Degraded` 置真：**它读得到，但不算已落库**。
	// 为什么要有这一份：主库写不进去时记录进了 C08 的 WAL，archive 手里有它
	// （`degraded` 表记的是指纹），而读路径全在存储这一层——`Get` 查不到就报
	// `RAW-404-003 记录不存在`，门户于是把一条**已经收下的**专家输入回成 404，
	// 同键重投、库恢复后重投都还是 404。
	//
	// **它不推翻下面那条「先落库、后进内存」**：进 `recs` 的仍是"已落库"的那份，
	// pending 是另一张表，且 `Append` 照旧返回错误 ⇒ archive 照旧转 WAL。
	// 区别只在"读得到"——读得到与落了库是两件事，把前者当后者才是丢数据的路。
	pending map[string]contract.Record
}

// Backing 是记录库的跨进程存储端口。
//
// **定义在 impl 包内、不进契约面**：`contract.Store` 的四个方法一行不动，
// 装配层经 `WithBacking` 注入适配器，只增不改、稳定排序、limit 截断等
// 语义仍全部在本包重放——SQL 只负责存取，不把语义拆进方言各异的 SQL 里
//
// 两个方法都按**记录整体 JSON** 存取：C08 的记录行本身大小恒定（原始内容
// 走 C25，这里只有 ref 与 hash），不需要按列拆。
type Backing interface {
	// LoadRecords 按首写序读出全部记录；未迁移的库返回空集。
	LoadRecords(ctx context.Context) ([]contract.Record, error)
	// AppendRecord 追加一条记录；**只增不改**，id 已存在时返回
	// `RAW-403-002` 同款错误（同内容幂等重放由上层先判 hash，不到这里）。
	AppendRecord(ctx context.Context, r contract.Record) error
}

// Option 记录库的装配选项。
type Option func(*Memory)

// WithBacking 装配跨进程存储。传 nil 等同不装配。
func WithBacking(b Backing) Option { return func(m *Memory) { m.backing = b } }

// New 构造一个进程内存储；带 WithBacking 时由 Restore 载入既有记录。
func New(opts ...Option) *Memory {
	m := &Memory{recs: map[string]contract.Record{}, pending: map[string]contract.Record{}}
	for _, o := range opts {
		if o != nil {
			o(m)
		}
	}
	return m
}

// Restore 从 backing 载入既有记录（装配期调用一次）。
//
// **同 id 以先载入者为准**：库里出现重复行只可能来自人工改库，
// 这时宁可按首写序保留一条，也不覆盖成「最后一行赢」的不确定形态。
func (m *Memory) Restore(ctx context.Context) error {
	if m.backing == nil {
		return nil
	}
	recs, err := m.backing.LoadRecords(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range recs {
		if r.ID == "" {
			continue
		}
		if _, ok := m.recs[r.ID]; ok {
			continue
		}
		r.Transcript = ""
		m.recs[r.ID] = clone(r)
	}
	return nil
}

// Persisted 报告是否装配了跨进程存储（`aei doctor` 与测试用）。
func (m *Memory) Persisted() bool { return m.backing != nil }

// Append 追加一条记录；id 已存在即拒绝（只增不改）。
//
// **写穿顺序：先落库、后进内存**。反过来的话，落库失败时内存里已经多了
// 一条「看起来存住了」的记录，而 archive 会据此认为主库写成功、不再落
// WAL——那才是真的把专家输入丢了。落库失败即返回错误，由上层转 WAL。
//
// 在这一条上补了半步：落库失败时留一份 **pending** 副本，
// `Degraded=true`、读得到，但 `recs` 里仍然没有它，错误照旧返回。
// 「读得到」与「落了库」从此是两件事——它们本来就该是两件。
func (m *Memory) Append(ctx context.Context, r contract.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 判重在前：id 已存在是**语义上的终局答案**，与后端此刻健不健康无关。
	if old, ok := m.records(r.ID); ok {
		if old.Hash != r.Hash {
			return errImmutable(r.ID)
		}
		// 同 id 同内容 = 幂等重放（契约允许）。两种情形分得很开：
		//   ① 已经落库的那条：无事可做，直接成功；
		//   ② 只在 pending 的那条（补写重放）：**这次必须真的补写**，
		//      否则 `Flush` 永远补不上——它重放的就是这一条。
		if _, waiting := m.pending[r.ID]; !waiting {
			return nil
		}
		if err := m.persist(ctx, r); err != nil {
			m.markPending(r)
			return err
		}
		delete(m.pending, r.ID)
		m.recs[r.ID] = clone(r)
		return nil
	}
	if err := m.persist(ctx, r); err != nil {
		m.markPending(r)
		return err
	}
	delete(m.pending, r.ID)
	m.recs[r.ID] = clone(r)
	return nil
}

// persist 把一条记录写到跨进程存储；未装配或测试钩拦下时如实报错。
func (m *Memory) persist(ctx context.Context, r contract.Record) error {
	if m.appendEr != nil {
		return m.appendEr
	}
	if m.backing == nil {
		return nil
	}
	return m.backing.AppendRecord(ctx, r)
}

// markPending 记下「已接受、未落库」的那一份（调用方持锁）。
//
// 强制 `Degraded=true`：这个标志位的含义是「可能在 WAL 里」，由存储这一层
// 自己判定比让上层猜更可靠——是它在写的时候就知道没写成。
func (m *Memory) markPending(r contract.Record) {
	r = clone(r)
	r.Degraded = true
	m.pending[r.ID] = r
}

// records 按「已落库优先、pending 兜底」取一条（调用方持锁）。
func (m *Memory) records(id string) (contract.Record, bool) {
	if r, ok := m.recs[id]; ok {
		return r, true
	}
	r, ok := m.pending[id]
	return r, ok
}

// FailAppend 让后续 Append 失败（测试用：造「记录只在 WAL」的降级窗口）。
//
// 传 nil 复位。**它模拟的就是主库写不进去那一瞬**：新的追加失败、并且留下的
// 是一条 pending 副本（读得到、标 `Degraded`），旧的照常可读——这正是降级窗口
// 的真实形态。判据靠它把窗口**造出来**，不必反复跑撞（教训：确定性复现）。
func (m *Memory) FailAppend(e error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendEr = e
}

// Get 按 id 取一条记录。
//
// 落库失败的 pending 副本也读得到（`Degraded=true`）：C08 已经收下这条输入
// （它在 WAL 里），读路径就不该说"不存在"。把它报成 404 的后果不是"少看到一条"，
// 而是**用户的重试也救不回来**——同键重投走的是同一个 id。
func (m *Memory) Get(_ context.Context, id string) (contract.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records(id)
	if !ok {
		return contract.Record{}, errNotFound(id)
	}
	// 转写由 archive 读回填充，存储里不该存它（存两遍会有不一致的孤儿状态）。
	r.Transcript = ""
	return r, nil
}

// Exists 判定 id 是否已存在，并返回已存在记录的 hash。
//
// pending 也算已存在：判同一性看的是「这条 id 有没有被接受过」，
// 不是「落库了没有」——反过来的话，降级窗口里同 id 换内容会被放行。
func (m *Memory) Exists(_ context.Context, id string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records(id)
	if !ok {
		return "", false, nil
	}
	return r.Hash, true, nil
}

// List 按筛选条件列出记录（按 CreatedAt 升序、同刻按 id 升序，**顺序稳定**）。
//
// 排序稳定不是洁癖：两次导出同样条件的记录顺序不同，
// 会让"按时间复核"变成"每次看到的顺序都不一样"。
//
// pending 副本与已落库的走**同一条筛选、同一套排序、同一个截断**：
// 它们对调用方是同一类东西（C08 已收下的记录），差别只在 `Degraded` 那一位。
func (m *Memory) List(_ context.Context, f contract.ExportFilter, tenantID string,
	limit int) ([]contract.Record, error) {
	if limit <= 0 {
		limit = contract.MaxExportRecords
	}
	m.mu.Lock()
	out := make([]contract.Record, 0, len(m.recs)+len(m.pending))
	for _, r := range m.recs {
		if !match(r, f, tenantID) {
			continue
		}
		out = append(out, clone(r))
	}
	for id, r := range m.pending {
		// 已落库的那份优先：同一个 id 两处都有，只可能是一致的那一条。
		if _, ok := m.recs[id]; ok {
			continue
		}
		if !match(r, f, tenantID) {
			continue
		}
		out = append(out, clone(r))
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func match(r contract.Record, f contract.ExportFilter, tenantID string) bool {
	if tenantID != "" && r.TenantID != tenantID {
		return false
	}
	if f.Domain != "" && r.Domain != f.Domain {
		return false
	}
	if f.Source != "" && r.Source != f.Source {
		return false
	}
	if f.Author != "" && r.Author != f.Author {
		return false
	}
	if f.From != nil && r.CreatedAt.Before(*f.From) {
		return false
	}
	if f.To != nil && r.CreatedAt.After(*f.To) {
		return false
	}
	return true
}

// WAL 进程内预写队列。
//
// 单机形态下"本地预写日志"就是这个队列——**它承担的是"内容绝不能丢"这最后一跳**。
// 可经 `WithWALBacking` 接跨进程存储：队列内容落库之后，
// serve 重启时待补写的那几条还在，"进了 WAL 就没丢"才跨进程成立。
type WAL struct {
	mu      sync.Mutex
	items   []contract.Record
	backing WALBacking
	failEn  bool
	failDr  bool
}

// WALBacking 是预写队列的跨进程存储端口。
//
// 三个方法对应入队 / 载入 / 交出责任后清空：`Drain` 的语义是
// 「这批补写责任交给你了」，所以清空必须与取出同一次调用内完成，
// 否则重启后同一批记录会被补写两次（幂等重放能吸收，但计数会失真）。
type WALBacking interface {
	// LoadPending 按入队序读出全部待补写记录。
	LoadPending(ctx context.Context) ([]contract.Record, error)
	// EnqueuePending 追加一条待补写记录。
	EnqueuePending(ctx context.Context, r contract.Record) error
	// ClearPending 清空待补写队列（Drain 交出责任时调用）。
	ClearPending(ctx context.Context) error
}

// WALOption 预写队列的装配选项。
type WALOption func(*WAL)

// WithWALBacking 装配跨进程队列存储。传 nil 等同不装配。
func WithWALBacking(b WALBacking) WALOption { return func(w *WAL) { w.backing = b } }

// NewWAL 构造一个空的预写队列。
func NewWAL(opts ...WALOption) *WAL {
	w := &WAL{}
	for _, o := range opts {
		if o != nil {
			o(w)
		}
	}
	return w
}

// Restore 从 backing 载入尚未补写的记录（装配期调用一次）。
func (w *WAL) Restore(ctx context.Context) error {
	if w.backing == nil {
		return nil
	}
	items, err := w.backing.LoadPending(ctx)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.items = append(w.items, items...)
	return nil
}

// Enqueue 把记录放入待补写队列。
//
// 落库失败即返回错误：上层据此报 `RAW-503-005`（WAL 也不可用）。
// **不能"先记内存再异步落库"**——进程随后崩掉就是这条输入真丢了。
func (w *WAL) Enqueue(ctx context.Context, r contract.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failEn {
		return errWALUnavailable()
	}
	if w.backing != nil {
		if err := w.backing.EnqueuePending(ctx, r); err != nil {
			return err
		}
	}
	w.items = append(w.items, clone(r))
	return nil
}

// Pending 待补写条数。
func (w *WAL) Pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.items)
}

// Drain 取出全部待补写记录并清空队列。
//
// 顺序：**先清库、后清内存**。清库失败就把记录留在队列里原样返回错误——
// 宁可让调用方下次再补一次（补写按 id 幂等），也不能出现「内存里没了、
// 库里还挂着」的双份状态。
func (w *WAL) Drain(ctx context.Context) ([]contract.Record, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failDr {
		return nil, errWALUnavailable()
	}
	if w.backing != nil && len(w.items) > 0 {
		if err := w.backing.ClearPending(ctx); err != nil {
			return nil, err
		}
	}
	out := w.items
	w.items = nil
	return out, nil
}

// FailEnqueue 让后续 Enqueue 失败（测试用：模拟 WAL 也落不下的情形）。
func (w *WAL) FailEnqueue(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failEn = v
}

// FailDrain 让后续 Drain 失败（测试用）。
func (w *WAL) FailDrain(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failDr = v
}

// Content 进程内内容存储（C25 投影，单机形态）。
//
// 已存在的 key 不接受覆盖——**这比 C25 的文件实现更严**：那边的 Put 是
// 「写临时文件再原子改名」，同名文件会被直接换掉，不查重。
// 所以"原始内容绝不改写"不能指望内容存储替我们守：C08 的键里带内容指纹
// （见 archive.contentKey），另一份内容根本落不到同一个键上。
type Content struct {
	mu    sync.Mutex
	blobs map[string][]byte
	meta  map[string]string
	putEr error
	getEr error
	puts  int
}

// NewContent 构造一个空的进程内内容存储。
func NewContent() *Content {
	return &Content{blobs: map[string][]byte{}, meta: map[string]string{}}
}

// Put 写入一段内容并返回对象引用；已存在的 key 拒绝覆盖。
func (c *Content) Put(_ context.Context, key string, body []byte, contentType string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.putEr != nil {
		return "", c.putEr
	}
	if _, ok := c.blobs[key]; ok {
		return "", errImmutable(key)
	}
	c.blobs[key] = append([]byte(nil), body...)
	c.meta[key] = contentType
	c.puts++
	return "obj://raw/" + key, nil
}

// Get 按对象引用读回内容。
func (c *Content) Get(_ context.Context, ref string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getEr != nil {
		return nil, c.getEr
	}
	key := strings.TrimPrefix(ref, "obj://raw/")
	b, ok := c.blobs[key]
	if !ok {
		return nil, errContentMissing(ref)
	}
	return append([]byte(nil), b...), nil
}

// FailPut 让后续 Put 失败（测试用）。
func (c *Content) FailPut(e error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putEr = e
}

// FailGet 让后续 Get 失败（测试用）。
func (c *Content) FailGet(e error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getEr = e
}

// PutCount 已落盘次数（测试用：核对"有没有重复落同一份内容"）。
func (c *Content) PutCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.puts
}

func clone(r contract.Record) contract.Record {
	if len(r.Metadata) == 0 {
		return r
	}
	m := make(map[string]string, len(r.Metadata))
	for k, v := range r.Metadata {
		m[k] = v
	}
	r.Metadata = m
	return r
}

// 本包报的错一律用契约允许的错误码，不新增类别、不自建错误类型——
// 消费方靠 `errors.As` + `Code` 判分支，多一种类型就多一处漏判。
func errImmutable(id string) error {
	return aerrors.Wrap(contract.ErrImmutable.Code, "目标已存在，不接受覆盖："+id, nil)
}

func errNotFound(id string) error {
	return aerrors.Wrap(contract.ErrNotFound.Code, "记录不存在："+id, nil)
}

func errContentMissing(ref string) error {
	return aerrors.Wrap(contract.ErrNotFound.Code, "原始内容不存在："+ref, nil)
}

func errWALUnavailable() error {
	return aerrors.Wrap(contract.ErrUnavailable.Code, "本地预写日志不可用", nil)
}
