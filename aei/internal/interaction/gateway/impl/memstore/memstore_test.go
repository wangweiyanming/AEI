package memstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aei/aei/internal/interaction/gateway/contract"
)

func rec(id, agent, tenant string) contract.TaskRecord {
	now := time.Now()
	return contract.TaskRecord{
		TaskID: id, AgentID: agent, TenantID: tenant, Subject: "u-1",
		State: contract.StateQueued, TraceID: "tr-" + id,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
}

func ev(id, task, agent string) contract.EventRecord {
	now := time.Now()
	return contract.EventRecord{
		EventID: id, TaskID: task, AgentID: agent, TenantID: "t-1",
		Type: contract.EventQueued, State: contract.DeliveryPending,
		TraceID: "tr-" + id, CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}
}

func sub(id, agent, url string) contract.Subscription {
	now := time.Now()
	return contract.Subscription{
		SubscriptionID: id, AgentID: agent, TenantID: "t-1",
		CallbackURL: url, SecretRef: "vault://s",
		Status: contract.SubActive, CreatedAt: now, UpdatedAt: now,
	}
}

func TestTaskPutGet(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, ok, err := s.GetTask(ctx, "task-1")
	if err != nil || !ok {
		t.Fatalf("应能读到：ok=%v err=%v", ok, err)
	}
	if got.AgentID != "a-1" || got.TenantID != "t-1" {
		t.Fatalf("内容不符：%+v", got)
	}
	if _, ok, _ := s.GetTask(ctx, "nope"); ok {
		t.Error("不存在的任务不该读到")
	}
}

func TestTaskListIsDescending(t *testing.T) {
	s := New()
	ctx := context.Background()
	for _, id := range []string{"task-1", "task-2", "task-3"} {
		if err := s.PutTask(ctx, rec(id, "a-1", "t-1")); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	list, err := s.ListTasks(ctx, contract.ListEventsRequest{AgentID: "a-1", TenantID: "t-1"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if len(list) != 3 {
		t.Fatalf("应有 3 条，实得 %d", len(list))
	}
	if list[0].TaskID != "task-3" {
		t.Errorf("应按创建倒序，首条实得 %s", list[0].TaskID)
	}
}

func TestListFiltersTenant(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := s.PutTask(ctx, rec("task-2", "a-1", "t-2")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	list, err := s.ListTasks(ctx, contract.ListEventsRequest{AgentID: "a-1", TenantID: "t-2"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if len(list) != 1 || list[0].TaskID != "task-2" {
		t.Fatalf("租户过滤不符：%+v", list)
	}
}

func TestSubscriptionCallbackLookup(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutSubscription(ctx, sub("sub-1", "a-1", "https://e/cb")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	found, ok, err := s.FindSubByCallback(ctx, "a-1", "https://e/cb")
	if err != nil || !ok || found.SubscriptionID != "sub-1" {
		t.Fatalf("按地址应能找到：%+v ok=%v err=%v", found, ok, err)
	}
	if _, ok, _ := s.FindSubByCallback(ctx, "a-1", "https://other/cb"); ok {
		t.Error("不存在的地址不该找到")
	}
}

func TestEventPutGetListDrop(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutEvent(ctx, ev("ev-1", "task-1", "a-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := s.PutEvent(ctx, ev("ev-2", "task-1", "a-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, ok, err := s.GetEvent(ctx, "ev-1")
	if err != nil || !ok || got.EventID != "ev-1" {
		t.Fatalf("应能读到：%+v ok=%v err=%v", got, ok, err)
	}
	list, err := s.ListEvents(ctx, contract.ListEventsRequest{TaskID: "task-1", TenantID: "t-1"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if len(list) != 2 {
		t.Fatalf("应有 2 条，实得 %d", len(list))
	}
	if list[0].EventID != "ev-2" {
		t.Errorf("应按创建倒序，首条实得 %s", list[0].EventID)
	}
	if err := s.DropEvent(ctx, "ev-1"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if _, ok, _ := s.GetEvent(ctx, "ev-1"); ok {
		t.Error("删除后不该读到")
	}
	if s.EventCount() != 1 {
		t.Errorf("应剩 1 条，实得 %d", s.EventCount())
	}
}

func TestEventFilterByState(t *testing.T) {
	s := New()
	ctx := context.Background()
	a := ev("ev-1", "task-1", "a-1")
	b := ev("ev-2", "task-1", "a-1")
	b.State = contract.DeliveryDead
	if err := s.PutEvent(ctx, a); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := s.PutEvent(ctx, b); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	list, err := s.ListEvents(ctx, contract.ListEventsRequest{
		TaskID: "task-1", TenantID: "t-1", State: contract.DeliveryDead,
	})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if len(list) != 1 || list[0].EventID != "ev-2" {
		t.Fatalf("状态过滤不符：%+v", list)
	}
}

func TestListEmptyIsNotNil(t *testing.T) {
	s := New()
	ctx := context.Background()
	tasks, err := s.ListTasks(ctx, contract.ListEventsRequest{AgentID: "none"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if tasks == nil {
		t.Error("空任务列表应是空切片而不是 nil")
	}
	events, err := s.ListEvents(ctx, contract.ListEventsRequest{TaskID: "none"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if events == nil {
		t.Error("空事件列表应是空切片而不是 nil")
	}
	subs, err := s.ListSubscriptions(ctx, contract.ListSubscriptionsRequest{AgentID: "none"})
	if err != nil {
		t.Fatalf("列表失败：%v", err)
	}
	if subs == nil {
		t.Error("空订阅列表应是空切片而不是 nil")
	}
}

func TestReadFaultAffectsEveryRead(t *testing.T) {
	s := New()
	ctx := context.Background()
	boom := errors.New("store boom")
	s.FailTimes(-1, boom)
	if _, _, err := s.GetTask(ctx, "task-1"); err == nil {
		t.Error("读任务应失败")
	}
	if _, err := s.ListTasks(ctx, contract.ListEventsRequest{}); err == nil {
		t.Error("列任务应失败")
	}
	if _, _, err := s.GetEvent(ctx, "ev-1"); err == nil {
		t.Error("读事件应失败")
	}
	if _, _, err := s.GetSubscription(ctx, "sub-1"); err == nil {
		t.Error("读订阅应失败")
	}
	if _, err := s.ListSubscriptions(ctx, contract.ListSubscriptionsRequest{}); err == nil {
		t.Error("列订阅应失败")
	}
}

func TestWriteOnlyFault(t *testing.T) {
	s := New()
	ctx := context.Background()
	boom := errors.New("disk full")
	s.FailWrites(-1, boom)
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err == nil {
		t.Error("写应失败")
	}
	// 读不受影响：这正是「读得出来但写不进去」那条路径
	if _, _, err := s.GetTask(ctx, "task-1"); err != nil {
		t.Errorf("读不该被写故障影响，实得 %v", err)
	}
	s.ClearFault()
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err != nil {
		t.Errorf("清故障之后应能写，实得 %v", err)
	}
}

func TestClosedStoreRejectsWrites(t *testing.T) {
	s := New()
	ctx := context.Background()
	s.Close()
	err := s.PutTask(ctx, rec("task-1", "a-1", "t-1"))
	if err == nil {
		t.Fatal("关闭后写应失败")
	}
	s.Open()
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err != nil {
		t.Errorf("重新打开后应能写，实得 %v", err)
	}
}

func TestResetClearsEverything(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutTask(ctx, rec("task-1", "a-1", "t-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := s.PutEvent(ctx, ev("ev-1", "task-1", "a-1")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := s.PutSubscription(ctx, sub("sub-1", "a-1", "https://e/cb")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	s.Reset()
	if s.TaskCount() != 0 || s.EventCount() != 0 || s.SubscriptionCount() != 0 {
		t.Fatalf("Reset 后应全空：%d / %d / %d",
			s.TaskCount(), s.EventCount(), s.SubscriptionCount())
	}
}

// TestSubscriptionRevokeRemovesCallbackIndex 吊销之后不再按地址命中。
//
// 索引不摘掉的话，一个已吊销的订阅仍然会被 `FindSubByCallback` 找出来，
// 于是「吊销了但还在收」——而这件事在任何一屏上都看不出来
func TestSubscriptionRevokeRemovesCallbackIndex(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutSubscription(ctx, sub("sub-1", "a-1", "https://e/cb")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	revoked := sub("sub-1", "a-1", "https://e/cb")
	revoked.Status = contract.SubRevoked
	if err := s.PutSubscription(ctx, revoked); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if _, ok, _ := s.FindSubByCallback(ctx, "a-1", "https://e/cb"); ok {
		t.Error("已吊销的订阅不该再被地址命中")
	}
}
