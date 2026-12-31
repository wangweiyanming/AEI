// C18 本地补写队列的落盘与重放。
//
// 缺陷形状：写入失败转本地补写队列后，「重试」只活在进程内——进程退出
// 队列一起消失，调用方拿到的 `MEM-503-004` 背后那条记忆永远不会落地。
// 契约写的「写入失败转本地补写队列后重试」在跨进程口径下从未成立
//
// **落点选本地 jsonl 文件而不是库表**：队列存在的唯一理由是「库写不
// 进去」——把队列也塞进同一张库，库不可用时队列同样写不进去，补写能力
// 等于零。审计（C21）的 WAL 是同一条理由的既有先例（audit.wal）。
//
// 文件语义：
//   - **追加一行 = 入队一条**（只在失败路径发生，频率天然低）
//   - **整份重写 = 收口**（重放成功、或被清除/被新写覆盖后重写剩余行），
//     写临时文件再 rename：半截文件比丢队列更坏——被截断的尾行会让那条
//     记忆在重启后静默消失，而 rename 之前旧文件始终完整
//   - 同一 `entry_id` 多行：**后者胜**（台账按主键 Upsert，旧内容重放会
//     把新内容盖回去）
//
// 重放与删除不交错：`Replay` 整趟持有 s.mu——`Forget` / `ClearSession` /
// `PurgeAgent` 在重放期间排队等待。少一段锁就等于给「清除之后重放把
// 记忆写回来」留一条窗口，而那条窗口的后果是用户明明清过、重启后记忆
// 又在。代价是重放期间写路径等一次库调用（降级态，队列非空才会有重放）。
// **故持久化适配器不得回调本组件**（否则自锁）。
package scoped

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	mem "github.com/aei/aei/internal/runtime/memory/contract"
)

// appendQueueLine 追加一行到队列文件（入队路径）。
//
// 用 O_APPEND 单次写一行：入队是失败路径，开销可忽略；不持长句柄是
// 为了不让 Service 多一个「必须 Close 否则丢尾部」的生命周期负担
// （审计 WAL 持句柄是因为它在热路径上，这里不在）。
func appendQueueLine(path string, it pendingItem) error {
	line, err := json.Marshal(it)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	// 入队即承诺「重启后还会重试」：不 Sync 的话断电丢的是最后那几行，
	// 恰恰是最该保住的那几行。
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// writeQueueFile 整份重写队列（临时文件 + rename，绝不原地截断）。
func writeQueueFile(path string, items []pendingItem) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, it := range items {
		line, mErr := json.Marshal(it)
		if mErr != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return mErr
		}
		if _, wErr := w.Write(append(line, '\n')); wErr != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return wErr
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// readQueueFile 读出队列文件；返回可用条目与坏行数。
//
// 坏行跳过不静默：条数是健康面上的告警依据（解析不了的行重放不了，
// 但也不能让整条队列因为一行坏账而不可用）。文件不存在＝空队列。
func readQueueFile(path string) ([]pendingItem, int, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()
	var out []pendingItem
	bad := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var it pendingItem
		if err := json.Unmarshal(line, &it); err != nil {
			bad++
			continue
		}
		if it.Entry.EntryID == "" || it.Scope.AgentID == "" || it.Scope.UserID == "" {
			bad++
			continue
		}
		if it.Entry.Scope.AgentID == "" {
			// 老行/手工行可能只写了队列级的 Scope：以队列级为准补齐，
			// 条目自身的 Scope 决定隔离判定，不能空着。
			it.Entry.Scope = it.Scope
		}
		out = append(out, it)
	}
	if err := sc.Err(); err != nil {
		return nil, bad, err
	}
	return out, bad, nil
}

// rewriteQueueLocked 把内存队列整份落盘（调用方已持锁）。
func (s *Service) rewriteQueueLocked() error {
	if s.queuePath == "" {
		return nil
	}
	snapshot := make([]pendingItem, len(s.pending))
	copy(snapshot, s.pending)
	if err := writeQueueFile(s.queuePath, snapshot); err != nil {
		s.queueDown = true
		return err
	}
	s.queueDown = false
	return nil
}

// dropPendingEntry 撤掉队列里某个 entry_id 的全部条目（本次写成功了，
// 队列里的旧账不得再重放）。调用方不持锁。
func (s *Service) dropPendingEntry(entryID string) error {
	return s.dropPendingWhere(func(e mem.Entry) bool { return e.EntryID == entryID })
}

// dropPendingWhere 撤掉队列里匹配的条目（清除/退役路径与写成功收口共用）。
func (s *Service) dropPendingWhere(pred func(mem.Entry) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropPendingWhereLocked(pred)
}

func (s *Service) dropPendingWhereLocked(pred func(mem.Entry) bool) error {
	if len(s.pending) == 0 {
		return nil
	}
	kept := make([]pendingItem, 0, len(s.pending))
	dropped := false
	for _, it := range s.pending {
		if pred(it.Entry) {
			dropped = true
			continue
		}
		kept = append(kept, it)
	}
	if !dropped {
		return nil
	}
	s.pending = kept
	return s.rewriteQueueLocked()
}

// dropSupersededLocked 丢掉被台账更新版本覆盖的队列条目（调用方持锁）。
//
// 判据是**严格晚于**：等时刻说不清谁新谁旧（Windows 上两次 time.Now
// 可能落在同一个 tick），此时宁可重放一次（按主键覆盖，内容不丢），
// 也不能把「其实就是最新内容」的那条丢掉。
func dropSupersededLocked(pending []pendingItem, entries map[string]*mem.Entry) []pendingItem {
	if len(pending) == 0 {
		return pending
	}
	kept := make([]pendingItem, 0, len(pending))
	for _, it := range pending {
		if cur, ok := entries[it.Entry.EntryID]; ok && cur.CreatedAt.After(it.Entry.CreatedAt) {
			continue
		}
		kept = append(kept, it)
	}
	return kept
}

// Replay 把补写队列里的条目重放一遍（重放驱动的单趟循环体）。
//
// 返回 (成功条数, 失败条数)。语义逐条对齐写路径：
//  1. 先库后内存——库写不进去即留在队列等下一趟（**绝不**只写内存）
//  2. 索引写失败回滚台账并留在队列（写路径同款「回滚三件套」：只落台账
//     不落索引＝「存了但检索不到」，而那正是队列要修的那个不变式）
//  3. 库存但内存没有的条目：补进内存（写入后必须立即可被检索）
//
// 未注入 store 时整趟空转（没有台账可重放，条目留在队列里，健康面
// 照常报积压）。同一 entry_id 只重放**最后入队**的那条：UpsertEntry
// 按主键覆盖，重放旧内容等于把新内容盖回去。
func (s *Service) Replay(ctx context.Context) (ok, failed int) {
	if s.store == nil {
		return 0, 0
	}
	s.mu.Lock()
	if len(s.pending) == 0 {
		s.mu.Unlock()
		return 0, 0
	}
	// 按 entry_id 去重：后者胜，顺序按首次出现（早入队的先补，写序不乱）。
	order := make([]string, 0, len(s.pending))
	latest := make(map[string]pendingItem, len(s.pending))
	for _, it := range s.pending {
		id := it.Entry.EntryID
		if _, seen := latest[id]; !seen {
			order = append(order, id)
		}
		latest[id] = it
	}
	kept := make([]pendingItem, 0, len(s.pending))
	type done struct {
		action, result, detail string
		agent, user            string
	}
	var events []done
	var alerts []string
	for _, id := range order {
		it := latest[id]
		if err := s.store.UpsertEntry(ctx, it.Entry); err != nil {
			it.Attempts++
			it.Err = "重放写入失败：" + err.Error()
			kept = append(kept, it)
			failed++
			continue
		}
		if s.index != nil && !s.indexDown {
			if err := s.index.Upsert(ctx, it.Entry); err != nil {
				// 台账已写、索引没写：撤掉台账（不撤＝「存了但检索不到」），
				// 条目留在队列等下一趟。
				if _, dErr := s.store.DeleteEntries(ctx, []string{it.Entry.EntryID}); dErr != nil {
					alerts = append(alerts, "重放回滚不彻底（台账残留 "+it.Entry.EntryID+"）："+dErr.Error())
				}
				it.Attempts++
				it.Err = "重放索引写入失败：" + err.Error()
				kept = append(kept, it)
				failed++
				continue
			}
		}
		if _, exists := s.entries[it.Entry.EntryID]; !exists {
			cp := it.Entry
			cp.Metadata = copyMeta(it.Entry.Metadata)
			s.entries[cp.EntryID] = &cp
			s.order = append(s.order, cp.EntryID)
		}
		s.writeTot.Inc()
		ok++
		events = append(events, done{
			action: "write", result: "replayed", detail: it.Entry.EntryID,
			agent: it.Entry.Scope.AgentID, user: it.Entry.Scope.UserID,
		})
	}
	s.pending = kept
	if err := s.rewriteQueueLocked(); err != nil {
		alerts = append(alerts, "补写队列收口失败（下一趟会重放已成功的条目）："+err.Error())
	}
	s.mu.Unlock()

	// 留痕与告警出锁再做：审计走 C21（自己还有 WAL 与台账），
	// 拿着本组件的锁去调它，等于把两条慢路径串成一条。
	for _, ev := range events {
		s.audit(ev.action, mem.Scope{AgentID: ev.agent, UserID: ev.user}, ev.result, ev.detail)
	}
	for _, a := range alerts {
		s.alert(a)
	}
	return ok, failed
}
