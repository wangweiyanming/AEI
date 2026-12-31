package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
	"github.com/aei/aei/internal/runtime/memory/impl/scoped"
)

// ---------- 测试替身 ----------

// fakeIndex 索引端口替身：记录 scope，验证"绝不依赖索引侧推断主体"。
type fakeIndex struct {
	upserts  []mem.Entry
	deletes  []mem.Scope
	searches []mem.Scope
	hits     []mem.Entry
	upErr    error
	delErr   error
	// delShort 让索引侧少删一条，用于验证残留必须报警。
	delShort  bool
	searchErr error
}

func (f *fakeIndex) Upsert(_ context.Context, e mem.Entry) error {
	if f.upErr != nil {
		return f.upErr
	}
	f.upserts = append(f.upserts, e)
	return nil
}

func (f *fakeIndex) Delete(_ context.Context, scope mem.Scope) (int, error) {
	if f.delErr != nil {
		return 0, f.delErr
	}
	f.deletes = append(f.deletes, scope)
	n := 0
	for _, e := range f.upserts {
		if e.Scope.Same(scope) {
			n++
		}
	}
	if f.delShort && n > 0 {
		n--
	}
	// 物理删除：从 upserts 里摘掉。
	kept := f.upserts[:0]
	for _, e := range f.upserts {
		if !e.Scope.Same(scope) {
			kept = append(kept, e)
		}
	}
	f.upserts = kept
	return n, nil
}

func (f *fakeIndex) Search(_ context.Context, scope mem.Scope, _ mem.RetrieveOptions) ([]mem.Entry, error) {
	f.searches = append(f.searches, scope)
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	return append([]mem.Entry(nil), f.hits...), nil
}

// leakyMasker 写入前脱敏替身：把敏感串替换掉。
type leakyMasker struct{ err error }

func (m *leakyMasker) Mask(_ context.Context, text string) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return strings.ReplaceAll(text, "身份证110101", "身份证***"), nil
}

func memScope(agent, user string, kind mem.Kind) mem.Scope {
	return mem.Scope{AgentID: agent, UserID: user, Kind: kind, TenantID: "t1"}
}

func sessionScope(agent, user, session string) mem.Scope {
	s := memScope(agent, user, mem.KindSession)
	s.SessionID = session
	return s
}

func wantMemCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("期望错误，实际为 nil")
	}
	ae, ok := aierrors.As(err)
	if !ok {
		t.Fatalf("不是 AEI 错误：%v", err)
	}
	if string(ae.Code) != want {
		t.Fatalf("错误码不符：期望 %s，实际 %s（%v）", want, ae.Code, err)
	}
}

func newMemFixture(opts ...scoped.Option) (*scoped.Service, *metrics.Mem, *fakeIndex, *[]mem.AuditEvent, *[]mem.Alert) {
	reg := metrics.NewMem()
	idx := &fakeIndex{}
	evs := &[]mem.AuditEvent{}
	al := &[]mem.Alert{}
	base := []scoped.Option{
		scoped.WithRegistry(reg),
		scoped.WithIndexStore(idx),
		scoped.WithAuditor(func(_ context.Context, e mem.AuditEvent) { *evs = append(*evs, e) }),
		scoped.WithAlerter(func(_ context.Context, a mem.Alert) { *al = append(*al, a) }),
	}
	return scoped.New(append(base, opts...)...), reg, idx, evs, al
}

// ---------- 契约测试 ----------

// TestContractMemoryC53 逐条验证 C18 契约卡的硬语义。
func TestContractMemoryC53(t *testing.T) {
	ctx := context.Background()

	t.Run("写入后立即可被检索", func(t *testing.T) {
		svc, reg, idx, _, _ := newMemFixture()
		scope := memScope("a1", "u1", mem.KindPreference)
		e, err := svc.Write(ctx, scope, mem.Entry{Content: "用户偏好深色模式"})
		if err != nil {
			t.Fatalf("写入失败：%v", err)
		}
		if e.EntryID == "" {
			t.Fatal("必须回带 entry_id")
		}
		if len(idx.upserts) != 1 {
			t.Fatal("必须同步写入索引（写入后即可检索）")
		}
		got, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{
			Query: "深色模式", Mode: mem.ModeKeyword,
		})
		if err != nil || len(got) != 1 || got[0].Content != "用户偏好深色模式" {
			t.Fatalf("写入后应立即检索到：%+v / %v", got, err)
		}
		if reg.Snapshot()["aei_memory_write_total"] != 1 {
			t.Fatal("写入计数不符")
		}
	})

	t.Run("任一 Agent 不可读取其他 Agent 的记忆", func(t *testing.T) {
		svc, reg, _, _, _ := newMemFixture()
		a := memScope("a1", "u1", mem.KindPreference)
		b := memScope("a2", "u1", mem.KindPreference)
		if _, err := svc.Write(ctx, a, mem.Entry{Content: "甲的秘密偏好"}); err != nil {
			t.Fatal(err)
		}
		got, err := svc.Retrieve(ctx, b, mem.RetrieveOptions{
			Query: "秘密偏好", Mode: mem.ModeKeyword,
		})
		if err != nil {
			t.Fatalf("跨 Agent 检索不应报错，应返回空：%v", err)
		}
		if len(got) != 0 {
			t.Fatalf("跨 Agent 竟然读到了：%+v", got)
		}
		if reg.Snapshot()["aei_memory_denied_total"] < 1 {
			t.Fatal("越权访问必须计数")
		}
	})

	t.Run("跨用户访问同样被拒", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		a := memScope("a1", "u1", mem.KindCase)
		b := memScope("a1", "u2", mem.KindCase)
		if _, err := svc.Write(ctx, a, mem.Entry{Content: "甲的案例"}); err != nil {
			t.Fatal(err)
		}
		got, err := svc.Retrieve(ctx, b, mem.RetrieveOptions{Query: "案例", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 0 {
			t.Fatalf("跨用户竟然读到了：%+v / %v", got, err)
		}
	})

	t.Run("判定归 C22 且未注入时严格比对", func(t *testing.T) {
		// C22 显式放行：即便 scope 不同也允许（判定权在 C22）。
		svc, _, _, _, _ := newMemFixture(scoped.WithIsolator(
			func(_ context.Context, _, _ mem.Scope) bool { return true }))
		a := memScope("a1", "u1", mem.KindCase)
		b := memScope("a9", "u9", mem.KindCase)
		if _, err := svc.Write(ctx, a, mem.Entry{Content: "共享案例"}); err != nil {
			t.Fatal(err)
		}
		got, err := svc.Retrieve(ctx, b, mem.RetrieveOptions{Query: "共享", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 1 {
			t.Fatalf("C22 放行后应能读到：%+v / %v", got, err)
		}
	})

	t.Run("向量检索必须显式传 agent_id 与 user_id", func(t *testing.T) {
		svc, _, idx, _, _ := newMemFixture()
		scope := memScope("a1", "u1", mem.KindExperience)
		if _, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{
			Query: "经验", Mode: mem.ModeVector,
		}); err != nil {
			t.Fatal(err)
		}
		if len(idx.searches) != 1 {
			t.Fatal("应调用索引一次")
		}
		if idx.searches[0].AgentID != "a1" || idx.searches[0].UserID != "u1" {
			t.Fatalf("scope 未原样传入索引：%+v", idx.searches[0])
		}
	})

	t.Run("索引返回结果仍要过隔离判定", func(t *testing.T) {
		// 索引故意返回别的主体的条目：本组件必须自己再判一遍。
		svc, reg, idx, _, _ := newMemFixture()
		idx.hits = []mem.Entry{
			{EntryID: "other", Scope: memScope("a9", "u9", mem.KindCase), Content: "别人的记忆"},
		}
		got, err := svc.Retrieve(ctx, memScope("a1", "u1", mem.KindCase),
			mem.RetrieveOptions{Query: "记忆", Mode: mem.ModeVector})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("不得信任下游的隔离判定：%+v", got)
		}
		if reg.Snapshot()["aei_memory_denied_total"] < 1 {
			t.Fatal("越权结果必须计数")
		}
	})

	t.Run("向量库不可用即明确报错不返空结果", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		svc.SetIndexDown(true)
		_, err := svc.Retrieve(ctx, memScope("a1", "u1", mem.KindCase),
			mem.RetrieveOptions{Query: "x", Mode: mem.ModeVector})
		wantMemCode(t, err, "MEM-503-004")
	})

	t.Run("写入前过脱敏", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture(scoped.WithMasker(&leakyMasker{}))
		e, err := svc.Write(ctx, memScope("a1", "u1", mem.KindPreference),
			mem.Entry{Content: "我的身份证110101xxxxxxxx"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(e.Content, "110101") {
			t.Fatalf("未脱敏就落盘了：%s", e.Content)
		}
		// 脱敏失败必须阻断写入。
		bad := scoped.New(scoped.WithMasker(&leakyMasker{err: errors.New("脱敏服务不可用")}))
		if _, err := bad.Write(ctx, memScope("a1", "u1", mem.KindPreference),
			mem.Entry{Content: "x"}); err == nil {
			t.Fatal("脱敏失败应阻断写入")
		} else {
			wantMemCode(t, err, "MEM-503-004")
		}
	})

	t.Run("内容与作用域校验", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		for _, c := range []struct {
			name  string
			scope mem.Scope
			entry mem.Entry
			code  string
		}{
			{"空内容", memScope("a1", "u1", mem.KindPreference), mem.Entry{Content: "   "}, "MEM-422-003"},
			{"超长内容", memScope("a1", "u1", mem.KindPreference),
				mem.Entry{Content: strings.Repeat("字", mem.MaxContentRunes+1)}, "MEM-422-003"},
			{"缺 agent_id", mem.Scope{UserID: "u1", Kind: mem.KindPreference}, mem.Entry{Content: "x"}, "MEM-403-001"},
			{"缺 user_id", mem.Scope{AgentID: "a1", Kind: mem.KindPreference}, mem.Entry{Content: "x"}, "MEM-403-001"},
			{"kind 非法", mem.Scope{AgentID: "a1", UserID: "u1", Kind: "dream"}, mem.Entry{Content: "x"}, "MEM-422-003"},
			{"session 缺 session_id", memScope("a1", "u1", mem.KindSession), mem.Entry{Content: "x"}, "MEM-422-003"},
		} {
			if _, err := svc.Write(ctx, c.scope, c.entry); err == nil {
				t.Fatalf("%s 应被拒绝", c.name)
			} else {
				wantMemCode(t, err, c.code)
			}
		}
		if _, err := svc.Retrieve(ctx, memScope("a1", "u1", mem.KindPreference),
			mem.RetrieveOptions{Query: "", Mode: mem.ModeKeyword}); err == nil {
			t.Fatal("空 query 应被拒绝")
		} else {
			wantMemCode(t, err, "MEM-422-003")
		}
		if _, err := svc.Retrieve(ctx, memScope("a1", "u1", mem.KindPreference),
			mem.RetrieveOptions{Query: "x", Mode: "fuzzy"}); err == nil {
			t.Fatal("非法 mode 应被拒绝")
		} else {
			wantMemCode(t, err, "MEM-422-003")
		}
	})

	t.Run("检索结果受 top_k 与过滤条件约束", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		scope := memScope("a1", "u1", mem.KindPreference)
		for i := 0; i < 5; i++ {
			if _, err := svc.Write(ctx, scope, mem.Entry{
				Content:  "重复的偏好内容",
				Metadata: map[string]string{"tag": "theme"},
			}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{
			Query: "偏好", Mode: mem.ModeKeyword, TopK: 2,
		})
		if err != nil || len(got) != 2 {
			t.Fatalf("top_k 未生效：%+v / %v", got, err)
		}
		got2, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{
			Query: "偏好", Mode: mem.ModeKeyword,
			Filters: mem.Filters{Metadata: map[string]string{"tag": "other"}},
		})
		if err != nil || len(got2) != 0 {
			t.Fatalf("元数据过滤未生效：%+v / %v", got2, err)
		}
	})

	t.Run("写入失败转本地补写队列不丢数据", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		svc.SetStoreDown(true)
		_, err := svc.Write(ctx, memScope("a1", "u1", mem.KindPreference), mem.Entry{Content: "x"})
		wantMemCode(t, err, "MEM-503-004")
		if svc.Pending() != 1 {
			t.Fatal("必须转入本地补写队列")
		}
		if svc.Health().Status != health.Down {
			t.Fatal("存储不可用时应为 down")
		}
	})

	t.Run("索引写失败回滚存储并转补写队列", func(t *testing.T) {
		svc, reg, idx, _, _ := newMemFixture()
		idx.upErr = errors.New("向量库不可写")
		scope := memScope("a1", "u1", mem.KindPreference)
		if _, err := svc.Write(ctx, scope, mem.Entry{Content: "x"}); err == nil {
			t.Fatal("索引写失败应报错")
		} else {
			wantMemCode(t, err, "MEM-503-004")
		}
		// 不能留下"存了但检索不到"的半成品。
		got, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{Query: "x", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 0 {
			t.Fatalf("竟留下半成品：%+v / %v", got, err)
		}
		if svc.Pending() != 1 {
			t.Fatal("应转补写队列")
		}
		if reg.Snapshot()["aei_memory_write_total"] != 0 {
			t.Fatal("失败的写入不得计入成功数")
		}
	})

	t.Run("清理会话同时清索引", func(t *testing.T) {
		svc, _, idx, _, _ := newMemFixture()
		scope := sessionScope("a1", "u1", "s1")
		if _, err := svc.Write(ctx, scope, mem.Entry{Content: "第一轮对话"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Write(ctx, sessionScope("a1", "u1", "s2"), mem.Entry{Content: "另一会话"}); err != nil {
			t.Fatal(err)
		}
		n, err := svc.ClearSession(ctx, memScope("a1", "u1", mem.KindSession), "s1")
		if err != nil || n != 1 {
			t.Fatalf("清理会话失败：%d / %v", n, err)
		}
		if len(idx.deletes) != 1 || idx.deletes[0].SessionID != "s1" {
			t.Fatalf("索引清理不符：%+v", idx.deletes)
		}
		// 另一会话不受影响。
		got, err := svc.Retrieve(ctx, sessionScope("a1", "u1", "s2"),
			mem.RetrieveOptions{Query: "另一会话", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 1 {
			t.Fatalf("其他会话被误删：%+v / %v", got, err)
		}
	})

	t.Run("一键清除必须物理删除且含索引", func(t *testing.T) {
		svc, reg, idx, _, _ := newMemFixture()
		scope := memScope("a1", "u1", mem.KindPreference)
		for i := 0; i < 3; i++ {
			if _, err := svc.Write(ctx, scope, mem.Entry{Content: "偏好内容"}); err != nil {
				t.Fatal(err)
			}
		}
		res, err := svc.Forget(ctx, scope)
		if err != nil {
			t.Fatalf("清除失败：%v", err)
		}
		if res.Purged != 3 || !res.IndexPurged {
			t.Fatalf("清除结果异常：%+v", res)
		}
		if len(idx.deletes) != 1 {
			t.Fatal("索引必须被清理")
		}
		if len(idx.upserts) != 0 {
			t.Fatalf("索引仍有残留 %d 条（必须是物理删除）", len(idx.upserts))
		}
		got, err := svc.Retrieve(ctx, scope, mem.RetrieveOptions{Query: "偏好", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 0 {
			t.Fatalf("清除后仍能检索到：%+v / %v", got, err)
		}
		if reg.Snapshot()["aei_memory_purge_total"] != 3 {
			t.Fatal("清除计数不符")
		}
	})

	t.Run("清除不彻底必须报错并告警", func(t *testing.T) {
		svc, _, idx, _, al := newMemFixture()
		scope := memScope("a1", "u1", mem.KindCase)
		if _, err := svc.Write(ctx, scope, mem.Entry{Content: "案例"}); err != nil {
			t.Fatal(err)
		}
		idx.delErr = errors.New("索引清理失败")
		res, err := svc.Forget(ctx, scope)
		wantMemCode(t, err, "MEM-503-004")
		if res.IndexPurged {
			t.Fatal("索引没清干净却报告成功——绝不假装清干净")
		}
		if len(*al) != 1 || (*al)[0].Level != "error" {
			t.Fatalf("清除残留必须告警：%+v", *al)
		}
	})

	t.Run("清除不得波及其他主体", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		if _, err := svc.Write(ctx, memScope("a1", "u1", mem.KindPreference), mem.Entry{Content: "甲的偏好"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Write(ctx, memScope("a2", "u2", mem.KindPreference), mem.Entry{Content: "乙的偏好"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Forget(ctx, memScope("a1", "u1", mem.KindPreference)); err != nil {
			t.Fatal(err)
		}
		got, err := svc.Retrieve(ctx, memScope("a2", "u2", mem.KindPreference),
			mem.RetrieveOptions{Query: "乙的偏好", Mode: mem.ModeKeyword})
		if err != nil || len(got) != 1 {
			t.Fatalf("清除了不该清的：%+v / %v", got, err)
		}
	})

	t.Run("健康三态", func(t *testing.T) {
		svc, _, _, _, _ := newMemFixture()
		if svc.Health().Status != health.Healthy {
			t.Fatal("装配完成且无积压时应健康")
		}
		svc.SetIndexDown(true)
		if svc.Health().Status != health.Down {
			t.Fatal("向量库不可用应为 down")
		}
		// 未装配索引：仅关键词可用，属降级而非不可用。
		noIdx := scoped.New()
		if noIdx.Health().Status != health.Degraded {
			t.Fatal("未装配索引应为 degraded")
		}
	})
}
