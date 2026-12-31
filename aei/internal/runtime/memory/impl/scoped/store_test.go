package scoped

// C18 记忆台账持久化端口判据。
//
// 缺陷形状：记忆条目只存进程内——serve 重启后对话历史、用户偏好、
// 专家经验与案例全部消失。注入 Store 端口后：写路径先库后内存，库
// 写不进去**转本地补写队列并报错**（契约语义「写入失败转本地补写
// 队列后重试」）；删除路径先库后内存（库删不进去即失败——内存删了
// 库没删等于重启后复活）；启动 Load 按写入序重建。
//
// 与 boot 层 memorystore_test.go 的分工：本文件钉**内存层语义**
// （写路径经端口、失败形状、回滚完整性、删除两段序）；跨进程行为
// （冷实例检索、隔离仍生效、Forget 跨实例彻底）由 boot 层钉。判据
// 全部先红后绿：拆 WithStore 注入、拆回滚、拆两段序，对应用例必须红。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	aerrors "github.com/aei/aei/internal/platform/errors"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
)

// recMemStore 记录并按方法定点失败的持久化替身。
type recMemStore struct {
	mu      sync.Mutex
	fails   map[string]bool // "UpsertEntry" / "DeleteEntries"
	upserts []mem.Entry
	deleted []string
	deleteN int // DeleteEntries 被调次数
	loaded  []mem.Entry
}

func newRecMemStore() *recMemStore {
	return &recMemStore{fails: map[string]bool{}}
}

func (r *recMemStore) UpsertEntry(_ context.Context, e mem.Entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails["UpsertEntry"] {
		return aerrors.New(mem.ErrUnavailable.Code, "记忆台账写入失败（替身）")
	}
	r.upserts = append(r.upserts, e)
	return nil
}

func (r *recMemStore) DeleteEntries(_ context.Context, ids []string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteN++
	if r.fails["DeleteEntries"] {
		return 0, aerrors.New(mem.ErrUnavailable.Code, "记忆台账删除失败（替身）")
	}
	r.deleted = append(r.deleted, ids...)
	return len(ids), nil
}

func (r *recMemStore) LoadEntries(context.Context) ([]mem.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]mem.Entry, len(r.loaded))
	copy(out, r.loaded)
	return out, nil
}

// badIndex 索引写失败的替身。
type badIndex struct{}

func (badIndex) Upsert(context.Context, mem.Entry) error {
	return aerrors.New(mem.ErrUnavailable.Code, "索引写入失败（替身）")
}
func (badIndex) Delete(context.Context, mem.Scope) (int, error) { return 0, nil }
func (badIndex) Search(context.Context, mem.Scope, mem.RetrieveOptions) ([]mem.Entry, error) {
	return nil, nil
}

func scopeOf(agent, user string, kind mem.Kind) mem.Scope {
	return mem.Scope{AgentID: agent, UserID: user, Kind: kind, TenantID: "t-1"}
}

func sessionScope(agent, user, session string) mem.Scope {
	return mem.Scope{AgentID: agent, UserID: user, Kind: mem.KindSession,
		SessionID: session, TenantID: "t-1"}
}

// retrieveKeyword 用关键词模式检索（不依赖索引）。
func retrieveKeyword(t *testing.T, s *Service, scope mem.Scope, q string) []mem.Entry {
	t.Helper()
	hits, err := s.Retrieve(context.Background(), scope, mem.RetrieveOptions{
		Query: q, Mode: mem.ModeKeyword})
	if err != nil {
		t.Fatalf("Retrieve 失败：%v", err)
	}
	return hits
}

// TestWritePersistsThroughPort 判据①：写入经端口整条落库——替身收到
// 的必须是最终形态（EntryID 已分配、Metadata 拷贝、CreatedAt 已填），
// 不是调用方的原始入参。
//
// 反证锚点：把 Write 的 store 分支删掉，本用例红在替身没收到条目。
func TestWritePersistsThroughPort(t *testing.T) {
	ctx := context.Background()
	rs := newRecMemStore()
	s := New(WithStore(rs))

	out, err := s.Write(ctx, scopeOf("agent-1", "user-1", mem.KindPreference), mem.Entry{
		Content:  "偏好深色主题",
		Metadata: map[string]string{"src": "ui"},
	})
	if err != nil {
		t.Fatalf("Write 失败：%v", err)
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.upserts) != 1 {
		t.Fatalf("记忆必须经端口落库（先库后内存），实收 %d 条", len(rs.upserts))
	}
	got := rs.upserts[0]
	if got.EntryID != out.EntryID || got.EntryID == "" {
		t.Fatalf("落库条目必须带分配后的 EntryID：%+v（want %s）", got, out.EntryID)
	}
	if got.Content != "偏好深色主题" || got.Metadata["src"] != "ui" {
		t.Fatalf("落库条目必须是最终形态：%+v", got)
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("落库条目必须带 CreatedAt")
	}
}

// TestWriteDBFailureGoesToPendingQueue 判据②：库写不进去**转本地补写
// 队列并报错**（契约语义，区别于治理态的管理写失败即失败）——内存
// 不提交（检索查不到），队列可观测（Pending=1），调用方拿到明确错误。
//
// 反证锚点：把「先库后内存」改成「先内存后库」（或吞掉库错误静默只
// 写内存），本用例红在检索竟然命中了。
func TestWriteDBFailureGoesToPendingQueue(t *testing.T) {
	ctx := context.Background()
	rs := newRecMemStore()
	rs.fails["UpsertEntry"] = true
	s := New(WithStore(rs))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)

	_, err := s.Write(ctx, sc, mem.Entry{Content: "偏好深色主题"})
	if err == nil {
		t.Fatal("库失败时 Write 必须失败（不静默成功）")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != mem.ErrUnavailable.Code {
		t.Fatalf("错误码应为 MEM-503-004，实际 %v", err)
	}
	if s.Pending() != 1 {
		t.Fatalf("失败写入必须转本地补写队列（契约语义），队列长度 %d", s.Pending())
	}
	if hits := retrieveKeyword(t, s, sc, "偏好"); len(hits) != 0 {
		t.Fatalf("库失败的写入不得提交内存（检索竟然命中）：%+v", hits)
	}
}

// TestIndexFailureRollsBackStore 判据③：索引写失败的回滚必须**连台账
// 一起撤**——只撤内存不撤台账，重启 Load 会带回一条「内存从来没有
// 过」的条目。
//
// 反证锚点：把 rollback 里的 store.DeleteEntries 删掉，本用例红在
// 替身的台账残留。
func TestIndexFailureRollsBackStore(t *testing.T) {
	ctx := context.Background()
	rs := newRecMemStore()
	s := New(WithStore(rs), WithIndexStore(badIndex{}))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)

	_, err := s.Write(ctx, sc, mem.Entry{Content: "偏好深色主题"})
	if err == nil {
		t.Fatal("索引失败时 Write 必须失败")
	}
	rs.mu.Lock()
	upserted := len(rs.upserts)
	deleted := len(rs.deleted)
	rs.mu.Unlock()
	if upserted != 1 {
		t.Fatalf("台账应先收后撤（upsert %d 条）", upserted)
	}
	if deleted != 1 {
		t.Fatalf("回滚必须连台账一起撤（DeleteEntries 实删 %d 条）", deleted)
	}
	if hits := retrieveKeyword(t, s, sc, "偏好"); len(hits) != 0 {
		t.Fatalf("回滚后内存不得残留：%+v", hits)
	}
	if s.Pending() != 1 {
		t.Fatalf("失败写入应转补写队列，队列长度 %d", s.Pending())
	}
}

// TestLoadRebuildsFromStore 判据④：Load 按写入序重建——冷内存实例
// 检索得到前进程写的条目（含注入样串与 Metadata 过滤），且**隔离判定
// 照常生效**（跨主体检索一无所获——隔离不靠库，重建后的每条检索都
// 过 allowLocked）。
//
// 反证锚点：删掉 Load（或重建循环），第一段红；删掉检索侧的隔离
// 判定，第二段红。
func TestLoadRebuildsFromStore(t *testing.T) {
	ctx := context.Background()
	inj := "memo: 关键词 v'; DROP TABLE memory_entries; --"
	rs := newRecMemStore()
	e1 := mem.Entry{EntryID: "e-1", Scope: scopeOf("agent-1", "user-1", mem.KindPreference),
		Content: "第一轮偏好", CreatedAt: time.Now().UTC()}
	e2 := mem.Entry{EntryID: "e-2", Scope: scopeOf("agent-1", "user-1", mem.KindPreference),
		Content: inj, Metadata: map[string]string{"src": "ui"}, CreatedAt: time.Now().UTC()}
	e3 := mem.Entry{EntryID: "e-3", Scope: scopeOf("agent-2", "user-2", mem.KindPreference),
		Content: "别家的记忆", CreatedAt: time.Now().UTC()}
	rs.loaded = []mem.Entry{e1, e2, e3}

	s := New(WithStore(rs))
	if err := s.Load(ctx); err != nil {
		t.Fatalf("Load 重建失败：%v", err)
	}
	// 前进程的条目回来了：关键词命中 + 写入序稳定（e1 在 e2 前）。
	hits := retrieveKeyword(t, s, e1.Scope, "偏好")
	if len(hits) != 1 || hits[0].EntryID != "e-1" {
		t.Fatalf("重建后应检索到前进程条目，实得 %+v", hits)
	}
	// 注入样串原样存取 + Metadata 过滤可用。
	injHits, err := s.Retrieve(ctx, e2.Scope, mem.RetrieveOptions{
		Query: "DROP TABLE", Mode: mem.ModeKeyword,
		Filters: mem.Filters{Metadata: map[string]string{"src": "ui"}}})
	if err != nil || len(injHits) != 1 || injHits[0].Content != inj {
		t.Fatalf("注入样串应原样重建且 Metadata 过滤可用：%v %+v", err, injHits)
	}
	// 隔离照常：跨主体检索一无所获（重建不豁免隔离判定）。
	if hits := retrieveKeyword(t, s, scopeOf("agent-x", "user-1", mem.KindPreference), "记忆"); len(hits) != 0 {
		t.Fatalf("隔离判定在重建后必须照常生效（跨主体竟然命中）：%+v", hits)
	}
	// 未注入端口时 Load 无事可做。
	s2 := New()
	if err := s2.Load(ctx); err != nil {
		t.Fatalf("未注入端口的 Load 应为空操作：%v", err)
	}
}

// TestForgetDeletesStoreBeforeMemory 判据⑤：Forget 先库后内存——库
// 删失败时内存不动（原样重试幂等，不产生「内存没了台账还在」的反
// 向残影）；库恢复后重试必须两侧都删干净。
//
// 反证锚点：把两段序反过来（先删内存再删库、吞库错误），本用例红在
// 库失败后内存竟然已删空。
func TestForgetDeletesStoreBeforeMemory(t *testing.T) {
	ctx := context.Background()
	rs := newRecMemStore()
	s := New(WithStore(rs))
	sc := scopeOf("agent-1", "user-1", mem.KindPreference)
	if _, err := s.Write(ctx, sc, mem.Entry{Content: "偏好深色主题"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(ctx, scopeOf("agent-2", "user-2", mem.KindPreference), mem.Entry{
		Content: "别家的记忆"}); err != nil {
		t.Fatal(err)
	}

	// 库删失败：内存不动、报错。
	rs.mu.Lock()
	rs.fails["DeleteEntries"] = true
	rs.mu.Unlock()
	if _, err := s.Forget(ctx, sc); err == nil {
		t.Fatal("库删失败时 Forget 必须失败")
	}
	if hits := retrieveKeyword(t, s, sc, "偏好"); len(hits) != 1 {
		t.Fatalf("库删失败时内存不得先删（调用方重试的依据）：%+v", hits)
	}
	// 库恢复后重试：两侧都删干净、只删匹配主体。
	rs.mu.Lock()
	rs.fails["DeleteEntries"] = false
	rs.mu.Unlock()
	res, err := s.Forget(ctx, sc)
	if err != nil {
		t.Fatalf("库恢复后重试 Forget 必须成功：%v", err)
	}
	if res.Purged != 1 {
		t.Fatalf("应删 1 条，实得 %d", res.Purged)
	}
	if hits := retrieveKeyword(t, s, sc, "偏好"); len(hits) != 0 {
		t.Fatalf("重试后内存必须删干净：%+v", hits)
	}
	// 隔离主体不受影响（别家的记忆还在）。
	if hits := retrieveKeyword(t, s, scopeOf("agent-2", "user-2", mem.KindPreference), "别家"); len(hits) != 1 {
		t.Fatalf("别的主体不得被连带删除：%+v", hits)
	}
}

// TestClearSessionDeletesStore 判据⑥：会话清理按 session 过滤连带
// 台账与内存（同主体别的会话不受影响）。
//
// 反证锚点：拆 deleteIDsLocked 的台账删除（只删内存），替身台账
// 残留非零即红。
func TestClearSessionDeletesStore(t *testing.T) {
	ctx := context.Background()
	rs := newRecMemStore()
	s := New(WithStore(rs))
	owner := mem.Scope{AgentID: "agent-1", UserID: "user-1", Kind: mem.KindSession, TenantID: "t-1"}
	if _, err := s.Write(ctx, sessionScope("agent-1", "user-1", "sess-a"), mem.Entry{
		Content: "会话甲"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(ctx, sessionScope("agent-1", "user-1", "sess-b"), mem.Entry{
		Content: "会话乙"}); err != nil {
		t.Fatal(err)
	}

	n, err := s.ClearSession(ctx, owner, "sess-a")
	if err != nil {
		t.Fatalf("ClearSession 失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("应清 1 条会话甲，实得 %d", n)
	}
	rs.mu.Lock()
	deleted := len(rs.deleted)
	rs.mu.Unlock()
	if deleted != 1 {
		t.Fatalf("会话清理必须连带台账（实删 %d 条）", deleted)
	}
	// 会话乙还在（过滤正确），甲没了（检索 scope 各带各的会话标识）。
	if hits := retrieveKeyword(t, s, sessionScope("agent-1", "user-1", "sess-b"), "会话乙"); len(hits) != 1 {
		t.Fatalf("别的会话不得被连带删除：%+v", hits)
	}
	if hits := retrieveKeyword(t, s, sessionScope("agent-1", "user-1", "sess-a"), "会话甲"); len(hits) != 0 {
		t.Fatalf("目标会话必须删干净：%+v", hits)
	}
}

// TestHealthReportsPersisted 判据⑦：健康面必须说出持久化状态
// （memory-only 是「配了没生效」的形状）。
//
// 反证锚点：删掉 Health 的 persisted 分支，本用例红。
func TestHealthReportsPersisted(t *testing.T) {
	s0 := New()
	if d := memStoreDetail(s0); d == "" || strings.HasSuffix(d, ",persisted") {
		t.Fatalf("未注入 store 不应标 ,persisted，实得 %q", d)
	}
	s1 := New(WithStore(newRecMemStore()))
	if d := memStoreDetail(s1); !strings.HasSuffix(d, ",persisted") {
		t.Fatalf("注入 store 后 store 行必须标 ,persisted，实得 %q", d)
	}
}

func memStoreDetail(s *Service) string {
	for _, c := range s.Health().Checks {
		if c.Name == "store" {
			return c.Detail
		}
	}
	return ""
}
