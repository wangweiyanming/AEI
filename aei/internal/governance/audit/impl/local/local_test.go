package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audit "github.com/aei/aei/internal/governance/audit/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func TestAuditWALAndDeadLetter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	svc := New(WithWAL(filepath.Join(dir, "audit.wal")))

	ev := func(i int) audit.Event {
		return audit.Event{Ts: time.Now().UTC(), Actor: "C26", Action: audit.ActionLimitBlock,
			Object: "o", Result: audit.ResultDenied, TenantID: "t1", Details: map[string]any{"i": i}}
	}
	for i := 0; i < 3; i++ {
		if err := svc.Emit(ctx, ev(i)); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	// 检索带时间窗与游标。
	res, err := svc.Search(ctx, audit.SearchQuery{TenantID: "t1", Limit: 2})
	if err != nil || len(res.Items) != 2 || res.NextCursor == "" {
		t.Fatalf("分页检索异常：%#v err=%v", res, err)
	}
	page2, _ := svc.Search(ctx, audit.SearchQuery{TenantID: "t1", Cursor: res.NextCursor, Limit: 2})
	if len(page2.Items) != 1 {
		t.Fatalf("第二页应剩 1 条：%#v", page2)
	}
	if _, err := svc.Search(ctx, audit.SearchQuery{
		From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour), Action: audit.ActionDataExport}); err != nil {
		t.Fatalf("时间窗检索失败：%v", err)
	}
	if _, err := svc.Search(ctx, audit.SearchQuery{Limit: 9999}); err != nil {
		t.Fatalf("Limit 超上限应被收敛：%v", err)
	}

	// JSON 导出。
	jobID, err := svc.Export(ctx, audit.ExportQuery{
		RequesterRole: "security_admin", Format: audit.FormatJSON,
		SearchQuery: audit.SearchQuery{TenantID: "t1"}})
	if err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	waitJob(t, svc, jobID)
	j, _ := svc.GetJob(ctx, jobID)
	if !strings.Contains(string(j.Data), "limit_block") {
		t.Fatalf("JSON 导出内容异常：%s", j.Data)
	}

	// WAL 恢复：写入后关闭，新实例应能补写。
	if err := svc.Close(); err != nil {
		t.Fatalf("关闭失败：%v", err)
	}
	recovered := New(WithWAL(filepath.Join(dir, "audit.wal")))
	ok, failed := recovered.Recover(ctx)
	if ok < 3 || failed != 0 {
		t.Fatalf("WAL 恢复不完整：ok=%d failed=%d（违反禁止丢弃）", ok, failed)
	}
	_ = recovered.Close()
	// 不存在 WAL 时 Recover 应安全返回。
	if ok, failed := New().Recover(ctx); ok != 0 || failed != 0 {
		t.Fatal("无 WAL 时恢复应返回 0")
	}
	if err := New().Close(); err != nil {
		t.Fatalf("无 WAL 时关闭应无错：%v", err)
	}
}

func TestAuditWALFailureGoesDeadLetter(t *testing.T) {
	ctx := context.Background()
	// WAL 指向一个不可写的路径：重试耗尽后必须进死信队列，告警而非静默失败。
	svc := New(WithWAL(filepath.Join(t.TempDir(), "no-such-dir", "audit.wal")))
	if err := os.MkdirAll(filepath.Join(t.TempDir()), 0o500); err != nil {
		t.Skip("无法构造不可写目录")
	}
	svc.walPath = filepath.Join(string(filepath.Separator)+"proc", "audit.wal") // 极可能不可写
	err := svc.Emit(ctx, audit.Event{Ts: time.Now().UTC(), Actor: "C01",
		Action: audit.ActionConfigChange, Object: "o", Result: audit.ResultSuccess, TenantID: "t1"})
	if err == nil {
		t.Skip("当前环境允许写入该路径，跳过死信路径验证")
	}
	if len(svc.DeadLetters()) != 1 {
		t.Fatalf("重试耗尽后应转入死信队列：%#v", svc.DeadLetters())
	}
	if rep := svc.Health(); rep.Status == "healthy" {
		t.Fatal("出现死信后健康态不应为 healthy")
	}
	_ = svc.Close()
}

func TestAuditHealthAndMisc(t *testing.T) {
	svc := New()
	rep := svc.Health()
	if rep.Component != "C21" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	if svc.DeadLetters() == nil {
		t.Fatal("DeadLetters 应返回非 nil 切片")
	}
	// 死信转入与指标。
	svc.toDeadLetter(audit.Event{ID: "x"})
	if len(svc.DeadLetters()) != 1 {
		t.Fatal("死信未记录")
	}
	if rep := svc.Health(); rep.Status != "degraded" {
		t.Fatalf("有死信应为 degraded，实际 %s", rep.Status)
	}
	if len(missingAuditFields(audit.Event{})) != 5 {
		t.Fatal("缺字段清单应包含全部必填项")
	}
	if itoa(0) != "0" || itoa(7) != "7" {
		t.Fatal("itoa 异常")
	}
	if ErrRoleDenied == nil {
		t.Fatal("ErrRoleDenied 应存在")
	}
	// 导出任务缺失参数：默认格式回落到 json。
	if _, err := svc.Export(context.Background(), audit.ExportQuery{RequesterRole: "auditor"}); err != nil {
		t.Fatalf("默认格式导出应可用：%v", err)
	}
	// 未通过角色检查的导出必须被拒。
	if _, err := svc.Export(context.Background(), audit.ExportQuery{RequesterRole: "x"}); err == nil {
		t.Fatal("非审计角色应被拒")
	} else if e, ok := aerrors.As(err); !ok || e.Code != audit.ErrExportDenied.Code {
		t.Fatalf("错误码应为 AUD-403-002，实际 %v", err)
	}
}

func waitJob(t *testing.T, svc *Service, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := svc.GetJob(context.Background(), id); err == nil && j.Status == audit.JobFinished {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("导出任务未在超时前完成")
}
