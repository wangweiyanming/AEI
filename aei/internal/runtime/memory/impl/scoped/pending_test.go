package scoped

// C18 本地补写队列持久化与重放驱动的判据。
//
// 缺陷形状：写入失败转本地补写队列后，「重试」只活在进程内——进程退出
// 队列一起消失，调用方拿到的 MEM-503-004 背后那条记忆永远不会落地。
// 契约「写入失败转本地补写队列后重试」在跨进程口径下从未成立。
//
// 判据全部按「同进程两个 Service 实例 + 同一队列文件」模拟跨进程：
// 实例一写失败入队 → 实例二（冷内存，从文件恢复）必须接着重试。
// 反证锚点写在每个用例头上：拆队列落盘、拆重放、拆收口、拆清除连带，
// 对应用例必须红。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/platform/health"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
)

// ctxBg 判据统一取上下文（不引入新依赖）。
func ctxBg() context.Context { return context.Background() }

// queueLines 读队列文件里的有效条目数（判据辅助）。
func queueLines(t *testing.T, path string) int {
	t.Helper()
	items, _, err := readQueueFile(path)
	if err != nil {
		t.Fatalf("读队列文件失败：%v", err)
	}
	return len(items)
}

// TestPendingQueueSurvivesProcess 判据①：写失败入队的条目必须落盘，
// 冷实例 Load 恢复进队列、Replay 补写进台账并可检索，收口后文件清空。
//
// 反证锚点：enqueue 不落盘（queuePath 不生效），本用例红在实例二
// Pending()==0；拆 Replay 的 store.UpsertEntry，红在台账/检索面。
func TestPendingQueueSurvivesProcess(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)

	// 实例一：库不可用，写入转队列并报错。
	rs1 := newRecMemStore()
	rs1.fails["UpsertEntry"] = true
	s1 := New(WithStore(rs1), WithPendingFile(qp))
	if _, err := s1.Write(ctxBg(), sc, mem.Entry{Content: "偏好深色主题"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}
	if s1.Pending() != 1 {
		t.Fatalf("失败写入必须入队，队列长度 %d", s1.Pending())
	}
	if n := queueLines(t, qp); n != 1 {
		t.Fatalf("入队条目必须落盘（重启后还要重试），文件里 %d 条", n)
	}

	// 实例二：冷内存 + 同队列文件。
	rs2 := newRecMemStore()
	s2 := New(WithStore(rs2), WithPendingFile(qp))
	if err := s2.Load(ctxBg()); err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	if s2.Pending() != 1 {
		t.Fatalf("队列必须活过进程（Load 后队列长度 %d）", s2.Pending())
	}
	ok, failed := s2.Replay(ctxBg())
	if ok != 1 || failed != 0 {
		t.Fatalf("重放应成功 1 条，实得 ok=%d failed=%d", ok, failed)
	}
	rs2.mu.Lock()
	upserts := append([]mem.Entry(nil), rs2.upserts...)
	rs2.mu.Unlock()
	if len(upserts) != 1 || upserts[0].Content != "偏好深色主题" {
		t.Fatalf("补写必须落进台账且内容原样：%+v", upserts)
	}
	// 重放后必须立即可被检索（内存补进去），队列收口清空。
	if hits := retrieveKeyword(t, s2, sc, "偏好"); len(hits) != 1 {
		t.Fatalf("重放后必须立即可检索：%+v", hits)
	}
	if s2.Pending() != 0 {
		t.Fatalf("重放成功后队列必须清空，实得 %d", s2.Pending())
	}
	if n := queueLines(t, qp); n != 0 {
		t.Fatalf("重放成功后队列文件必须清空，实得 %d 行", n)
	}
}

// TestReplayKeepsPendingWhenStoreStillDown 判据②：库还挂着时重放失败
// 必须**留在队列**（含文件，重启还能再试），并累计尝试次数。
//
// 反证锚点：重放失败分支把条目丢掉，本用例红在 Pending()==0/文件空。
func TestReplayKeepsPendingWhenStoreStillDown(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	rs := newRecMemStore()
	rs.fails["UpsertEntry"] = true
	s := New(WithStore(rs), WithPendingFile(qp))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)
	if _, err := s.Write(ctxBg(), sc, mem.Entry{Content: "待补写"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}

	ok, failed := s.Replay(ctxBg())
	if ok != 0 || failed != 1 {
		t.Fatalf("库仍不可用时重放应失败 1 条，实得 ok=%d failed=%d", ok, failed)
	}
	if s.Pending() != 1 {
		t.Fatalf("重放失败的条目不得丢弃，队列长度 %d", s.Pending())
	}
	items, _, err := readQueueFile(qp)
	if err != nil || len(items) != 1 {
		t.Fatalf("重放失败的条目必须留在文件里（%v %d 条）", err, len(items))
	}
	if items[0].Attempts != 1 {
		t.Fatalf("尝试次数应累计到 1，实得 %d", items[0].Attempts)
	}
	if items[0].Err == "" {
		t.Fatal("最近失败原因必须可观测")
	}
	// 库恢复：同一实例再重放一趟即落地。
	rs.mu.Lock()
	rs.fails["UpsertEntry"] = false
	rs.mu.Unlock()
	if ok, failed := s.Replay(ctxBg()); ok != 1 || failed != 0 {
		t.Fatalf("库恢复后重放应成功：ok=%d failed=%d", ok, failed)
	}
}

// TestReplayDropsStalePendingAfterNewerWrite 判据③：同 entry_id 的新写
// 成功后，队列里的旧账必须撤掉——重放是 Upsert 覆盖，旧内容重放会把
// 新内容盖回去（「重试成功」变成「旧值复活」）。
//
// 反证锚点：拆 Write 尾部的 dropPendingEntry，本用例红在重放后台账
// 最后一条是旧内容。
func TestReplayDropsStalePendingAfterNewerWrite(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	rs := newRecMemStore()
	rs.fails["UpsertEntry"] = true
	s := New(WithStore(rs), WithPendingFile(qp))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)

	// 旧账 v1 入队。
	if _, err := s.Write(ctxBg(), sc, mem.Entry{EntryID: "e-1", Content: "旧内容"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}
	if s.Pending() != 1 {
		t.Fatalf("旧账应入队，队列长度 %d", s.Pending())
	}
	// 库恢复后同 ID 新写成功。
	rs.mu.Lock()
	rs.fails["UpsertEntry"] = false
	rs.mu.Unlock()
	if _, err := s.Write(ctxBg(), sc, mem.Entry{EntryID: "e-1", Content: "新内容"}); err != nil {
		t.Fatalf("库恢复后写入必须成功：%v", err)
	}
	if s.Pending() != 0 {
		t.Fatalf("新写成功后旧账必须撤出队列，实得 %d", s.Pending())
	}
	if n := queueLines(t, qp); n != 0 {
		t.Fatalf("队列文件也必须收口，实得 %d 行", n)
	}
	if ok, failed := s.Replay(ctxBg()); ok != 0 || failed != 0 {
		t.Fatalf("队列已空，重放应无事可做：ok=%d failed=%d", ok, failed)
	}
	rs.mu.Lock()
	last := ""
	if n := len(rs.upserts); n > 0 {
		last = rs.upserts[n-1].Content
	}
	rs.mu.Unlock()
	if last != "新内容" {
		t.Fatalf("台账最后一条必须是新内容（旧账不得盖回去），实得 %q", last)
	}
	if hits := retrieveKeyword(t, s, sc, "新内容"); len(hits) != 1 {
		t.Fatalf("内存必须是新内容：%+v", hits)
	}
}

// TestForgetClearsPendingQueue 判据④：「一键清除必须彻底」要覆盖**还没
// 写成功**的条目——不清队列的话，清除之后重放会把记忆写回台账。
//
// 反证锚点：拆 Forget 的 dropPendingWhere，本用例红在队列残留 /
// 冷实例重放后检索命中。
func TestForgetClearsPendingQueue(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)
	other := scopeOf("agent-2", "user-2", mem.KindPreference)

	rs1 := newRecMemStore()
	rs1.fails["UpsertEntry"] = true
	s1 := New(WithStore(rs1), WithPendingFile(qp))
	if _, err := s1.Write(ctxBg(), sc, mem.Entry{Content: "待补写的我的记忆"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}
	if _, err := s1.Write(ctxBg(), other, mem.Entry{Content: "别家的待补写"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}
	if _, err := s1.Forget(ctxBg(), sc); err != nil {
		t.Fatalf("Forget 失败：%v", err)
	}
	if s1.Pending() != 1 {
		t.Fatalf("只清匹配主体（别家条目留着），队列长度 %d", s1.Pending())
	}
	// 冷实例：库恢复，重放后我这条不得复活；别家那条正常落地。
	rs2 := newRecMemStore()
	s2 := New(WithStore(rs2), WithPendingFile(qp))
	if err := s2.Load(ctxBg()); err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	if s2.Pending() != 1 {
		t.Fatalf("清除后队列应只剩别家 1 条，实得 %d", s2.Pending())
	}
	if ok, failed := s2.Replay(ctxBg()); ok != 1 || failed != 0 {
		t.Fatalf("重放别家条目应成功：ok=%d failed=%d", ok, failed)
	}
	if hits := retrieveKeyword(t, s2, sc, "我的记忆"); len(hits) != 0 {
		t.Fatalf("已清除的记忆不得借重放复活：%+v", hits)
	}
	if hits := retrieveKeyword(t, s2, other, "别家"); len(hits) != 1 {
		t.Fatalf("别的主体不受影响：%+v", hits)
	}
}

// TestLoadDropsPendingSupersededByLedger 判据⑤：台账里已有**更新版本**
// 的同 ID 条目时，队列里那条是旧账，Load 恢复队列时必须丢掉——否则
// 重放把旧内容盖回去。
//
// 反证锚点：拆 Load 里的 dropSupersededLocked，本用例红在重放后台账
// 内容被旧值覆盖。
func TestLoadDropsPendingSupersededByLedger(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)

	rs1 := newRecMemStore()
	rs1.fails["UpsertEntry"] = true
	s1 := New(WithStore(rs1), WithPendingFile(qp))
	if _, err := s1.Write(ctxBg(), sc, mem.Entry{EntryID: "e-1", Content: "旧内容"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}

	// 台账里已有更晚的同 ID 版本（模拟「另一次写入成功」）。
	newer := mem.Entry{EntryID: "e-1", Scope: sc, Content: "新内容",
		CreatedAt: time.Now().UTC().Add(time.Minute)}
	rs2 := newRecMemStore()
	rs2.loaded = []mem.Entry{newer}
	s2 := New(WithStore(rs2), WithPendingFile(qp))
	if err := s2.Load(ctxBg()); err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	if s2.Pending() != 0 {
		t.Fatalf("被台账更新版本覆盖的旧账必须丢掉，队列长度 %d", s2.Pending())
	}
	if n := queueLines(t, qp); n != 0 {
		t.Fatalf("队列文件也要同步收口，实得 %d 行", n)
	}
	if ok, _ := s2.Replay(ctxBg()); ok != 0 {
		t.Fatalf("无条目可重放，实得 ok=%d", ok)
	}
	rs2.mu.Lock()
	upserts := len(rs2.upserts)
	rs2.mu.Unlock()
	if upserts != 0 {
		t.Fatalf("旧账不得被重放（台账已被覆盖写 %d 次）", upserts)
	}
	if hits := retrieveKeyword(t, s2, sc, "内容"); len(hits) != 1 || hits[0].Content != "新内容" {
		t.Fatalf("内存应是台账里的新版本：%+v", hits)
	}
}

// TestPendingQueueHealthReportsPersistence 判据⑥：健康面必须说出队列
// 是否落盘（纯内存队列＝重启即丢），落盘失败必须报 Down 而不是
// 「正常积压」。
//
// 反证锚点：拆 Health 的 queueDown / persisted 分支，本用例红在明细
// 缺 ,persisted 或状态不是 Down。
func TestPendingQueueHealthReportsPersistence(t *testing.T) {
	dir := t.TempDir()
	qp := filepath.Join(dir, "memory.pending.wal")
	s := New(WithStore(newRecMemStore()), WithPendingFile(qp))
	if d := pendingDetail(s); d != "待补写 0 条,persisted" {
		t.Fatalf("落盘队列的空闲明细应标 ,persisted，实得 %q", d)
	}
	// 队列文件写不进去（父路径是普通文件）：落盘失败必须报 Down。
	blocked := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatalf("造夹具失败：%v", err)
	}
	rs := newRecMemStore()
	rs.fails["UpsertEntry"] = true
	sBad := New(WithStore(rs), WithPendingFile(filepath.Join(blocked, "q.wal")))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)
	if _, err := sBad.Write(ctxBg(), sc, mem.Entry{Content: "入队"}); err == nil {
		t.Fatal("库失败时 Write 必须失败")
	}
	if sBad.Pending() != 1 {
		t.Fatalf("入队本身不受落盘失败影响（在内存里等重试），队列长度 %d", sBad.Pending())
	}
	for _, c := range sBad.Health().Checks {
		if c.Name != "pending_queue" {
			continue
		}
		if c.Status != health.Down {
			t.Fatalf("队列落盘失败必须报 down（重启即丢），实得 %v", c.Status)
		}
		if !strings.Contains(c.Detail, "重启会丢") {
			t.Fatalf("明细必须说清后果，实得 %q", c.Detail)
		}
	}
}

func pendingDetail(s *Service) string {
	for _, c := range s.Health().Checks {
		if c.Name == "pending_queue" {
			return c.Detail
		}
	}
	return ""
}
