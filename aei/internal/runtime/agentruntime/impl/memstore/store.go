// Package memstore 提供 C17 执行快照的**单机本地落点**。
//
// 为什么单机形态默认落本地而不是 C23 / C25：单机形态的硬约束是零外部依赖
// （7.4），而"复盘材料"不该成为第一条外部依赖。规模化形态由装配层把
// `contract.SnapshotStore` 换成 C23（关系型）或 C25（对象存储）的适配器，
// 本组件一行不动。
//
// **淘汰留记录**：快照会被淘汰是正常运维，但"这一份曾经存在过、被谁按哪条
// 策略删的"必须查得出来。没有这条记录的后果不是丢数据，而是"快照怎么没了"
// 变成一个谁都不认账的问题——而下一次有人要复盘时，他只能猜。
package memstore

import (
	"context"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// Store 进程内的执行快照存储。
//
// 与运行态同一个寿命（进程退出即丢）：单机形态下"跑到哪一步了"本来就只在
// 内存里，快照单方面落盘反而会造成一种错觉——重启之后 run 没了、快照还在，
// 那时回放出来的是一段**已经无人能续上**的轨迹。
type Store struct {
	mu    sync.Mutex
	byRun map[string][]contract.ExecutionSnapshot
	byID  map[string]contract.ExecutionSnapshot
	// evicts 淘汰记录（按发生顺序）。
	evicts []contract.Eviction
	// tick 写入计数（**淘汰的次序判据**）。
	//
	// 为什么不拿 `snap.At` 单独判：同一毫秒内落的两份快照时间一模一样，
	// 只按时间排会让"谁更新"取决于 map 遍历顺序——那时"哪一次被淘汰"
	// 每次都不同，复现问题时对不上账。tick 记的是"谁后写进来的"，
	// 这才是"最近"的本意。
	tick     int64
	lastTick map[string]int64
	now      func() time.Time
}

// Option 构造选项。
type Option func(*Store)

// WithClock 注入时钟（测试用）。
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// New 构造本地存储。
func New(opts ...Option) *Store {
	s := &Store{
		byRun:    make(map[string][]contract.ExecutionSnapshot),
		byID:     make(map[string]contract.ExecutionSnapshot),
		lastTick: make(map[string]int64),
		now:      time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Save 写入一份快照。
//
// 同一标识重复写入按覆盖处理（同一份快照重截一次得到的是同一份），
// 但**同一 run 的份数有上限**：超了就把最早的删掉并留一条记录——
// 不设上限的话，一个被反复截取的 run 会把整台实例的材料堆满。
func (s *Store) Save(ctx context.Context, snap contract.ExecutionSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.byRun[snap.RunID]
	if _, dup := s.byID[snap.SnapshotID]; !dup && len(list) >= contract.MaxSnapshotsPerRun {
		old := list[0]
		list = list[1:]
		delete(s.byID, old.SnapshotID)
		s.evicts = append(s.evicts, contract.Eviction{
			RunID: snap.RunID, Snapshots: 1, At: s.now().UTC(),
			Reason: "同一 run 的快照超过上限（" + strconv.Itoa(contract.MaxSnapshotsPerRun) + " 份），淘汰最早一份",
		})
	}
	replaced := false
	for i := range list {
		if list[i].SnapshotID == snap.SnapshotID {
			list[i] = snap
			replaced = true
			break
		}
	}
	if !replaced {
		list = append(list, snap)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Seq < list[j].Seq })
	s.byRun[snap.RunID] = list
	s.byID[snap.SnapshotID] = snap
	s.tick++
	s.lastTick[snap.RunID] = s.tick
	return nil
}

// Get 按标识取回。
func (s *Store) Get(ctx context.Context, snapshotID string) (contract.ExecutionSnapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, ok := s.byID[snapshotID]
	return snap, ok, nil
}

// List 按序号升序取回该 run 的全部快照。
func (s *Store) List(ctx context.Context, runID string) ([]contract.ExecutionSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.byRun[runID]
	out := make([]contract.ExecutionSnapshot, len(src))
	copy(out, src)
	return out, nil
}

// Trim 只保留最近 keep 次执行的快照，其余整份淘汰并留记录。
//
// **只动本存储**：决策链（C19）一条都不碰。链是审计事实，快照是调试材料，
// 两者的寿命本来就不该一样长（批次 G 第 5 项）——"为了腾地方把链删了"
// 是这条规则唯一禁止的事。
func (s *Store) Trim(ctx context.Context, keep int) ([]contract.Eviction, error) {
	if keep < 0 {
		keep = 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	type runInfo struct {
		id   string
		at   time.Time
		tick int64
	}
	runs := make([]runInfo, 0, len(s.byRun))
	for id, list := range s.byRun {
		last := time.Time{}
		for _, x := range list {
			if x.At.After(last) {
				last = x.At
			}
		}
		runs = append(runs, runInfo{id: id, at: last, tick: s.lastTick[id]})
	}
	// 最近的在前面：先按快照时刻、再按写入次序（同一毫秒内落的两份时间相同，
	// 只有写入次序能分出谁更新），最后按标识兜底——三级判据合起来，
	// 同样的输入永远得到同一个保留集合。
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].at.Equal(runs[j].at) {
			return runs[i].at.After(runs[j].at)
		}
		if runs[i].tick != runs[j].tick {
			return runs[i].tick > runs[j].tick
		}
		return runs[i].id < runs[j].id
	})

	var out []contract.Eviction
	for i, r := range runs {
		if i < keep {
			continue
		}
		list := s.byRun[r.id]
		for _, x := range list {
			delete(s.byID, x.SnapshotID)
		}
		delete(s.byRun, r.id)
		delete(s.lastTick, r.id)
		e := contract.Eviction{
			RunID: r.id, Snapshots: len(list), At: s.now().UTC(),
			Reason: "保留最近 " + strconv.Itoa(keep) + " 次执行的快照，超出的整份淘汰",
		}
		s.evicts = append(s.evicts, e)
		out = append(out, e)
	}
	return out, nil
}

// Evictions 取回淘汰记录（按发生顺序）。
func (s *Store) Evictions(ctx context.Context) ([]contract.Eviction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contract.Eviction, len(s.evicts))
	copy(out, s.evicts)
	return out, nil
}

// 编译期断言。
var _ contract.SnapshotStore = (*Store)(nil)
