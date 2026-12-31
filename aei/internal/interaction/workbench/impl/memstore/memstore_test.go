package memstore

import (
	"context"
	"testing"
	"time"

	"github.com/aei/aei/internal/interaction/workbench/contract"
	"github.com/aei/aei/internal/platform/errors"
)

func wbpTask(id, agent, tenant, subject string, st contract.TaskState) contract.TaskRecord {
	return contract.TaskRecord{
		Task:     contract.TaskHandle{TaskID: id, AgentID: agent, State: st, UpdatedAt: time.Now()},
		Subject:  subject,
		TenantID: tenant,
		Question: "q",
		TraceID:  contract.TraceKeyOf(id),
	}
}

func TestPutAndGetTask(t *testing.T) {
	s := New()
	rec := wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)
	if err := s.PutTask(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetTask(context.Background(), "t-1")
	if err != nil || !ok {
		t.Fatalf("读回失败：%v / ok=%v", err, ok)
	}
	if got.Task.TaskID != "t-1" || got.Subject != "u-1" {
		t.Fatalf("读回 = %+v", got)
	}
	if s.TaskCount() != 1 {
		t.Fatalf("条数 = %d", s.TaskCount())
	}
}

// TestFailWritesVsFailTimes 整个存储不可用时连「在不在」都答不上来，
// 走不到「读得出来但写不进去」那条路径——两档必须分开。
func TestFailWritesVsFailTimes(t *testing.T) {
	boom := errors.New(contract.ErrStoreUnavailable.Code, "存储不可用")

	s := New()
	s.FailTimes(-1, boom)
	if _, _, err := s.GetTask(context.Background(), "t-1"); err == nil {
		t.Fatal("整个存储不可用时应读不出")
	}
	if err := s.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)); err == nil {
		t.Fatal("整个存储不可用时应写不进")
	}

	s2 := New()
	s2.FailWrites(-1, boom)
	if _, _, err := s2.GetTask(context.Background(), "t-1"); err != nil {
		t.Fatalf("只写失败时读该照常：%v", err)
	}
	if err := s2.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)); err == nil {
		t.Fatal("只写失败时写该失败")
	}

	s2.ClearFault()
	if err := s2.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)); err != nil {
		t.Fatalf("清掉故障后该恢复：%v", err)
	}
}

func TestClosedStoreRejectsWrites(t *testing.T) {
	s := New()
	s.Close()
	if err := s.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)); err == nil {
		t.Fatal("关闭后的写该报 WBP-503-006")
	}
	s.Open()
	if err := s.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued)); err != nil {
		t.Fatalf("重开后该恢复：%v", err)
	}
}

func TestReset(t *testing.T) {
	s := New()
	_ = s.PutTask(context.Background(), wbpTask("t-1", "a-1", "tnt-1", "u-1", contract.StateQueued))
	s.Reset()
	if s.TaskCount() != 0 {
		t.Fatalf("Reset 后条数 = %d", s.TaskCount())
	}
}
