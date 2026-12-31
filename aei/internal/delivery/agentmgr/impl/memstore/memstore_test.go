package memstore

import (
	"context"
	"testing"

	"github.com/aei/aei/internal/delivery/agentmgr/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

func code(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}

// TestProfileRoundTripAndDelete Profile 存取、删除与幂等。
func TestProfileRoundTripAndDelete(t *testing.T) {
	s := New()
	ctx := context.Background()

	if _, ok, err := s.GetProfile(ctx, "a-1"); err != nil || ok {
		t.Fatalf("空库应查不到：ok=%v err=%v", ok, err)
	}
	p := contract.Profile{AgentID: "a-1", UserID: "u-1", Name: "客服", NameKey: contract.NameKey("u-1", "客服")}
	if err := s.PutProfile(ctx, p); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, ok, err := s.GetProfile(ctx, "a-1")
	if err != nil || !ok || got.Name != "客服" {
		t.Fatalf("读回不对：%+v ok=%v err=%v", got, ok, err)
	}

	if err := s.DeleteProfile(ctx, "a-1"); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	// 再删一次也成功：退役重投时"找不到"意味着"已经清过了"
	if err := s.DeleteProfile(ctx, "a-1"); err != nil {
		t.Errorf("删除应幂等：%v", err)
	}
	if _, ok, _ := s.GetProfile(ctx, "a-1"); ok {
		t.Error("删完应查不到")
	}
}

// TestPutProfileValidatesKey 空实例标识拒绝；**有名字就必须有判重键**。
func TestPutProfileValidatesKey(t *testing.T) {
	s := New()
	ctx := context.Background()
	if err := s.PutProfile(ctx, contract.Profile{Name: "x"}); code(err) != "AGM-400-005" {
		t.Errorf("缺实例标识期望 AGM-400-005，实得 %s", code(err))
	}
	if err := s.PutProfile(ctx, contract.Profile{AgentID: "a-1", Name: "x"}); code(err) != "AGM-400-005" {
		t.Errorf("有名字无判重键期望 AGM-400-005，实得 %s", code(err))
	}
	// 只写描述、还没起名：合法（"先写描述、后起名字"是最常见的顺序）
	if err := s.PutProfile(ctx, contract.Profile{AgentID: "a-2", Description: "d"}); err != nil {
		t.Errorf("无名字的 Profile 应允许：%v", err)
	}
	if got := code((func() error { _, _, err := s.GetProfile(ctx, ""); return err })()); got != "AGM-400-005" {
		t.Errorf("空标识读取期望 AGM-400-005，实得 %s", got)
	}
}

// TestFindByNameScopesToUser 判重只在同一主体内生效。
func TestFindByNameScopesToUser(t *testing.T) {
	s := New()
	ctx := context.Background()
	_ = s.PutProfile(ctx, contract.Profile{AgentID: "a-1", UserID: "u-1", Name: "同名", NameKey: contract.NameKey("u-1", "同名")})

	if p, ok, _ := s.FindByName(ctx, "u-1", contract.NameKey("u-1", "同名")); !ok || p.AgentID != "a-1" {
		t.Errorf("同主体应找到：%+v ok=%v", p, ok)
	}
	// 不同主体的同名互不影响 —— 两个人都可以有一个"客服助手"
	if _, ok, _ := s.FindByName(ctx, "u-2", contract.NameKey("u-2", "同名")); ok {
		t.Error("不同主体不该命中")
	}
	if _, ok, _ := s.FindByName(ctx, "u-1", contract.NameKey("u-1", "别的名字")); ok {
		t.Error("不同名字不该命中")
	}
}

// TestJobRoundTripAndValidation 任务进度存取与校验。
func TestJobRoundTripAndValidation(t *testing.T) {
	s := New()
	ctx := context.Background()
	if _, ok, _ := s.GetJob(ctx, "j-1"); ok {
		t.Error("空库应查不到任务")
	}
	if err := s.PutJob(ctx, contract.Progress{Op: "clone", State: contract.JobRunning}); code(err) != "AGM-400-005" {
		t.Errorf("缺任务标识期望 AGM-400-005，实得 %s", code(err))
	}
	if err := s.PutJob(ctx, contract.Progress{JobID: "j-1", State: "bogus"}); code(err) != "AGM-400-005" {
		t.Errorf("非法状态期望 AGM-400-005，实得 %s", code(err))
	}

	p := contract.Progress{JobID: "j-1", Op: "clone", State: contract.JobRunning, Step: "queued"}
	if err := s.PutJob(ctx, p); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	p.State = contract.JobSucceeded
	if err := s.PutJob(ctx, p); err != nil {
		t.Fatalf("覆盖失败：%v", err)
	}
	got, ok, _ := s.GetJob(ctx, "j-1")
	if !ok || got.State != contract.JobSucceeded {
		t.Errorf("同标识应覆盖：%+v", got)
	}
}

// TestLenAndReset 计数与清空（测试支撑）。
func TestLenAndReset(t *testing.T) {
	s := New()
	ctx := context.Background()
	_ = s.PutProfile(ctx, contract.Profile{AgentID: "a-1", Name: "x", NameKey: "k"})
	_ = s.PutJob(ctx, contract.Progress{JobID: "j-1", State: contract.JobRunning})
	if p, j := s.Len(); p != 1 || j != 1 {
		t.Errorf("计数不对：profile=%d job=%d", p, j)
	}
	s.Reset()
	if p, j := s.Len(); p != 0 || j != 0 {
		t.Errorf("清空后应归零：profile=%d job=%d", p, j)
	}
}
