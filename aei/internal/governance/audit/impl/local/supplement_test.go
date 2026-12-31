package local

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
	"github.com/aei/aei/internal/platform/metrics"
)

// TestAuditWithRegistry 覆盖装配选项：注入的注册中心必须真正接管指标。
func TestAuditWithRegistry(t *testing.T) {
	reg := metrics.NewMem()
	svc := New(WithRegistry(reg))
	if svc.reg != reg {
		t.Fatal("WithRegistry 未生效")
	}
	if err := svc.Emit(context.Background(), audit.Event{Ts: time.Now().UTC(), Actor: "C01",
		Action: audit.ActionConfigChange, Object: "o", Result: audit.ResultSuccess, TenantID: "t1"}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	// 无 WAL 时 persist 直接返回 nil——进程内索引已经承载了事件。
	if err := svc.persist(context.Background(), audit.Event{ID: "x"}); err != nil {
		t.Fatalf("无 WAL 时不应报错：%v", err)
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("无 WAL 时关闭应为 no-op：%v", err)
	}
}

// TestAuditRecoverBranches 覆盖 Recover 的四条分支：
// 无 WAL 路径 / WAL 不存在 / 打开失败（非 NotExist）/ 含不可解析行。
func TestAuditRecoverBranches(t *testing.T) {
	ctx := context.Background()

	// ① 未配置 WAL 路径。
	if ok, failed := New().Recover(ctx); ok != 0 || failed != 0 {
		t.Fatalf("无 WAL 路径应直接返回：%d/%d", ok, failed)
	}

	// ② WAL 文件尚不存在。
	svc := New(WithWAL(filepath.Join(t.TempDir(), "missing.wal")))
	if ok, failed := svc.Recover(ctx); ok != 0 || failed != 0 {
		t.Fatalf("WAL 不存在应返回 0/0：%d/%d", ok, failed)
	}

	// ③ 打开失败且不是 NotExist（路径是目录）。
	dir := t.TempDir()
	if ok, failed := New(WithWAL(dir)).Recover(ctx); ok != 0 || failed != 0 {
		t.Fatalf("打开失败应返回 0/0：%d/%d", ok, failed)
	}

	// ④ 部分行不可解析：可解析的补写，不可解析的继续留在 WAL——绝不丢弃。
	wal := filepath.Join(t.TempDir(), "audit.wal")
	good := audit.Event{ID: "g1", Ts: time.Now().UTC(), Actor: "C01", Action: audit.ActionConfigChange,
		Object: "o", Result: audit.ResultSuccess, TenantID: "t1"}
	line, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	body := string(line) + "\n{not-json\n\n"
	if err := os.WriteFile(wal, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	svc2 := New(WithWAL(wal))
	ok, failed := svc2.Recover(ctx)
	if ok != 1 || failed != 1 {
		t.Fatalf("混合 WAL 应补写 1 条、保留 1 条，实际 %d/%d", ok, failed)
	}
	res, err := svc2.Search(ctx, audit.SearchQuery{TenantID: "t1"})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("补写结果异常：%#v err=%v", res.Items, err)
	}
	// 保留的行必须仍在 WAL 里，等待下次恢复。
	left, err := os.ReadFile(wal)
	if err != nil || !strings.Contains(string(left), "{not-json") {
		t.Fatalf("不可解析行不应被丢弃，实际 WAL 内容：%q", string(left))
	}
	if rep := svc2.Health(); rep.Status != "degraded" {
		t.Fatalf("仍有待补写内容应为 degraded，实际 %s", rep.Status)
	}
	// 全部补写完成后回到 healthy。
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if o, f := svc2.Recover(ctx); o != 0 || f != 0 {
		t.Fatalf("空 WAL 应返回 0/0：%d/%d", o, f)
	}
	if rep := svc2.Health(); rep.Status != "healthy" {
		t.Fatalf("补写完成后应恢复 healthy，实际 %s", rep.Status)
	}
}

// TestAuditAppendWALFailure 覆盖 appendWAL 的失败分支：父路径是普通文件时 MkdirAll 必失败。
func TestAuditAppendWALFailure(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(WithWAL(filepath.Join(blocker, "sub", "audit.wal")))
	if err := svc.appendWAL(audit.Event{ID: "x"}); err == nil {
		t.Skip("当前环境允许在该路径建目录，跳过")
	}
	// Emit 走同一条路径：重试耗尽后转死信，绝不静默丢弃。
	_ = svc.Emit(context.Background(), audit.Event{Ts: time.Now().UTC(), Actor: "C01",
		Action: audit.ActionConfigChange, Object: "o", Result: audit.ResultSuccess, TenantID: "t1"})
	if len(svc.DeadLetters()) != 1 {
		t.Fatalf("落盘失败应进死信队列：%#v", svc.DeadLetters())
	}
}

// TestAuditExportCSV 覆盖 runExport 的 CSV 分支与任务缺失分支。
func TestAuditExportCSV(t *testing.T) {
	ctx := context.Background()
	svc := New()
	if err := svc.Emit(ctx, audit.Event{Ts: time.Now().UTC(), Actor: "C26",
		Action: audit.ActionLimitBlock, Object: "obj", Result: audit.ResultDenied,
		Reason: "超阈值", TenantID: "t1", TraceID: "tr-1"}); err != nil {
		t.Fatal(err)
	}
	jobID, err := svc.Export(ctx, audit.ExportQuery{RequesterRole: "auditor",
		Format: audit.FormatCSV, SearchQuery: audit.SearchQuery{TenantID: "t1"}})
	if err != nil {
		t.Fatalf("CSV 导出失败：%v", err)
	}
	waitJob(t, svc, jobID)
	j, err := svc.GetJob(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(j.Data), "limit_block") || !strings.Contains(string(j.Data), "超阈值") {
		t.Fatalf("CSV 内容异常：%s", j.Data)
	}
	if !strings.HasPrefix(string(j.Data), "id,ts,actor,action,object,result,reason,tenant_id,trace_id") {
		t.Fatalf("CSV 表头异常：%s", j.Data)
	}
	// 任务不存在。
	if _, err := svc.GetJob(ctx, "missing"); err == nil {
		t.Fatal("不存在的任务应报 AUD-404-004")
	}
	// runExport 对未知 jobID 直接返回，不 panic。
	svc.runExport("missing", audit.ExportQuery{Format: audit.FormatJSON})
}

// TestAuditSearchFilters 覆盖检索的全部过滤条件分支。
func TestAuditSearchFilters(t *testing.T) {
	ctx := context.Background()
	svc := New()
	now := time.Now().UTC()
	must := func(e audit.Event) {
		if err := svc.Emit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	must(audit.Event{ID: "a", Ts: now.Add(-time.Hour), Actor: "C01", Action: audit.ActionConfigChange,
		Object: "o1", Result: audit.ResultSuccess, TenantID: "t1", TraceID: "x"})
	must(audit.Event{ID: "b", Ts: now, Actor: "C26", Action: audit.ActionLimitBlock,
		Object: "o2", Result: audit.ResultDenied, TenantID: "t2", TraceID: "y"})

	cases := []struct {
		name string
		q    audit.SearchQuery
		want int
	}{
		{"按 actor", audit.SearchQuery{Actor: "C01"}, 1},
		{"按 action", audit.SearchQuery{Action: audit.ActionLimitBlock}, 1},
		{"按 object", audit.SearchQuery{Object: "o1"}, 1},
		{"按租户", audit.SearchQuery{TenantID: "t2"}, 1},
		{"时间下界", audit.SearchQuery{From: now.Add(-time.Minute)}, 1},
		{"时间上界", audit.SearchQuery{To: now.Add(-time.Minute)}, 1},
		{"时间窗内无命中", audit.SearchQuery{From: now.Add(time.Hour)}, 0},
		{"游标不存在则从头", audit.SearchQuery{Cursor: "nope"}, 2},
		{"无过滤", audit.SearchQuery{}, 2},
	}
	for _, c := range cases {
		res, err := svc.Search(ctx, c.q)
		if err != nil {
			t.Fatalf("%s 检索失败：%v", c.name, err)
		}
		if len(res.Items) != c.want {
			t.Fatalf("%s 应命中 %d 条，实际 %d", c.name, c.want, len(res.Items))
		}
	}
}

// TestEmitFailMetricCounted Emit 失败必须计数。
//
// 不合规格的事件进不了台账、也不进死信——若调用方再吞掉错误，
// 「留痕」就成了只在顺路时成立的承诺。aei_audit_emit_fail_total 是
// 这类失败唯一留下的声音；persist 失败路径（调用方拿到 err 的另一路）
// 同口径计数。
func TestEmitFailMetricCounted(t *testing.T) {
	ctx := context.Background()
	svc := New(WithRegistry(metrics.NewMem()))

	// ① 不合规格：缺 Actor/Action/Object/Result/TenantID 之一
	if err := svc.Emit(ctx, audit.Event{Ts: time.Now().UTC(), Actor: "a"}); err == nil {
		t.Fatal("缺字段的事件必须报错，绝不能假装留痕成功")
	}
	if got := svc.reg.Snapshot()[audit.MetricEmitFailTotal]; got != 1 {
		t.Fatalf("不合规格的 Emit 应计入 %s（=1），实得 %v",
			audit.MetricEmitFailTotal, got)
	}
	// 再来一次仍然累计——计数器不会因为「已经失败过」就停摆
	if err := svc.Emit(ctx, audit.Event{Ts: time.Now().UTC(), Object: "o"}); err == nil {
		t.Fatal("缺字段的事件必须报错")
	}
	if got := svc.reg.Snapshot()[audit.MetricEmitFailTotal]; got != 2 {
		t.Fatalf("失败指标应累计到 2，实得 %v", got)
	}
	if len(svc.DeadLetters()) != 0 {
		t.Fatal("不合规格的事件不该进死信：死信是「写不进去」，这是「根本不合格」")
	}

	// ② persist 失败：调用方同样拿到 err，同口径计数。
	// 注入方式：WAL 路径指向一个已存在的目录——OpenFile(写) 在目录上
	// 必失败（Windows/Unix 同判），不依赖「极可能不可写」的环境运气
	svc2 := New(WithRegistry(metrics.NewMem()))
	walDir := filepath.Join(t.TempDir(), "wal-is-a-dir")
	if err := os.MkdirAll(walDir, 0o755); err != nil {
		t.Fatalf("构造不可写 WAL 目标失败：%v", err)
	}
	svc2.walPath = walDir
	if err := svc2.Emit(ctx, audit.Event{Ts: time.Now().UTC(), Actor: "C01",
		Action: audit.ActionConfigChange, Object: "o", Result: audit.ResultSuccess,
		TenantID: "t1"}); err == nil {
		t.Fatal("WAL 落盘失败必须让 Emit 报错，不能假装留痕成功")
	}
	if got := svc2.reg.Snapshot()[audit.MetricEmitFailTotal]; got < 1 {
		t.Fatalf("persist 失败也应计入 %s（≥1），实得 %v",
			audit.MetricEmitFailTotal, got)
	}
	if len(svc2.DeadLetters()) < 1 {
		t.Fatal("persist 失败应同时转入死信队列")
	}
}
