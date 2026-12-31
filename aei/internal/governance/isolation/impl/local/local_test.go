package local

import (
	"context"
	"strings"
	"testing"

	isolation "github.com/aei/aei/internal/governance/isolation/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func TestScopeErrors(t *testing.T) {
	iso := New(Policy{DedicatedTenants: map[string]bool{"t-ded": true}})
	iso.RegisterInstance("a1", "t1", "")
	iso.RegisterInstance("a2", "t-ded", "")

	if _, err := iso.Scope(context.Background(), isolation.Context{Subject: "u1"}); err == nil {
		t.Fatal("缺 tenant_id 应报错")
	}
	// 主体租户与实例登记租户不一致 → 拒绝。
	if _, err := iso.Scope(context.Background(), isolation.Context{Subject: "u1", TenantID: "t-other", AgentID: "a1"}); err == nil {
		t.Fatal("租户不一致应拒绝")
	}
	sc, err := iso.Scope(context.Background(), isolation.Context{Subject: "u1", TenantID: "t-ded", AgentID: "a2"})
	if err != nil || sc.DataBoundary != "dedicated" || sc.QuotaRef != "tenant:t-ded" {
		t.Fatalf("专属租户作用域异常：%#v err=%v", sc, err)
	}
	if _, err := iso.Scope(context.Background(), isolation.Context{Subject: "u1", TenantID: "t9", AgentID: "a9"}); err != nil {
		t.Fatalf("未登记实例但租户一致时不应报错：%v", err)
	}
}

func TestEnforceFailClosed(t *testing.T) {
	iso := New(Policy{})
	ctx := context.Background()
	c := isolation.Context{Subject: "u1", TenantID: "t1", AgentID: "a1"}
	iso.RegisterInstance("a1", "t1", "")

	// 缺 resource.type / id → 拒绝。
	if d, _ := iso.Enforce(ctx, c, isolation.Resource{ID: "x"}, isolation.ActionRead); d.Allowed {
		t.Fatal("缺 type 应拒绝")
	}
	if d, _ := iso.Enforce(ctx, c, isolation.Resource{Type: isolation.ResourceMemory}, isolation.ActionRead); d.Allowed {
		t.Fatal("缺 id 应拒绝")
	}
	// 缺 subject → 拒绝。
	if d, _ := iso.Enforce(ctx, isolation.Context{TenantID: "t1"}, isolation.Resource{
		Type: isolation.ResourceMemory, ID: "m", OwnerTenant: "t1"}, isolation.ActionRead); d.Allowed {
		t.Fatal("缺 subject 应拒绝")
	}
	// 未知动作也不得放行（枚举外一律拒绝）。
	d, err := iso.Enforce(ctx, c, isolation.Resource{Type: isolation.ResourceMemory, ID: "m", OwnerTenant: "t1"}, isolation.Action("drop"))
	if d.Allowed {
		t.Fatal("未知动作应拒绝")
	}
	if err == nil || err.Error() == "" {
		t.Fatal("拒绝必须带原因（供 C21 留痕）")
	}
	// 允许跨 Agent 读的策略开关。
	iso2 := New(Policy{AllowCrossAgentRead: true})
	iso2.RegisterInstance("a1", "t1", "")
	iso2.RegisterInstance("a2", "t1", "")
	d, _ = iso2.Enforce(ctx, isolation.Context{Subject: "u", TenantID: "t1", AgentID: "a2"},
		isolation.Resource{Type: isolation.ResourceMemory, ID: "m", OwnerTenant: "t1", OwnerAgent: "a1"}, isolation.ActionRead)
	if !d.Allowed {
		t.Fatal("策略放开后跨实例读应允许")
	}
	d, _ = iso2.Enforce(ctx, isolation.Context{Subject: "u", TenantID: "t1", AgentID: "a2"},
		isolation.Resource{Type: isolation.ResourceMemory, ID: "m", OwnerTenant: "t1", OwnerAgent: "a1"}, isolation.ActionWrite)
	if d.Allowed {
		t.Fatal("跨实例写仍应拒绝")
	}
}

func TestPurgeKeepsPendingList(t *testing.T) {
	iso := New(Policy{})
	iso.RegisterInstance("a1", "t1", "")
	if _, err := iso.Purge(context.Background(), ""); err == nil {
		t.Fatal("空 instanceID 应报错")
	}
	// 注入真实现：成功路径的计数必须来自钩子的真实返回（拆自证）。
	SetPurgeHook(func(kind, instanceID string) (int, error) {
		if instanceID == "" {
			return 0, aerrors.New(isolation.ErrBadContext.Code, "instanceID 不能为空")
		}
		if kind == "memory" {
			return 7, nil // 该实例真有 7 条记忆
		}
		return 0, nil // 其余类别该实例没有数据——0 也是诚实的 0
	})
	t.Cleanup(func() { SetPurgeHook(nil) })
	res, err := iso.Purge(context.Background(), "a1")
	if err != nil {
		t.Fatalf("注入后正常清理应成功：%v", err)
	}
	if res.DeletedCounts["memory"] != 7 {
		t.Fatalf("memory 计数应为钩子真实返回的 7：%#v", res.DeletedCounts)
	}
	if res.DeletedCounts["document"] != 0 {
		t.Fatalf("没清到数据的类别应如实记 0：%#v", res.DeletedCounts)
	}
	if len(res.DeletedCounts) != 6 {
		t.Fatalf("六类各有真实计数：%#v", res.DeletedCounts)
	}
	if !iso.instances["a1"].deleted {
		t.Fatal("清理成功后应标记删除")
	}
	// 未注入清理实现：必须 fail-loud——
	// 不报清理成功、不编造 DeletedCounts，全部类别挂清单、点名装配缺口。
	iso.RegisterInstance("a2", "t1", "")
	SetPurgeHook(nil)
	res, err = iso.Purge(context.Background(), "a2")
	if err == nil {
		t.Fatal("未注入清理实现时 Purge 必须失败，不得报清理成功")
	}
	if len(res.DeletedCounts) != 0 {
		t.Fatalf("零清理不得编造计数：%#v", res.DeletedCounts)
	}
	if len(res.Pending) == 0 {
		t.Fatalf("全部类别应挂入待清理清单：%#v", res.Pending)
	}
	if !strings.Contains(err.Error(), "清理实现未注入") {
		t.Fatalf("拒绝原因必须点名装配缺口：%v", err)
	}
	if iso.instances["a2"].deleted {
		t.Fatal("清理未完成不得标记删除")
	}
	// 清理中断 → 保留待清理清单并告警。
	iso.RegisterInstance("a3", "t1", "")
	SetPurgeHook(func(kind, instanceID string) (int, error) {
		return 0, aerrors.New(isolation.ErrMarkedDeleted.Code, "清理中断")
	})
	res, err = iso.Purge(context.Background(), "a3")
	if err == nil || len(res.Pending) == 0 {
		t.Fatalf("中断后应返回待清理清单：%#v err=%v", res, err)
	}
	if rep := iso.Health(); rep.Status != "degraded" {
		t.Fatalf("有待清理清单时应为 degraded，实际 %s", rep.Status)
	}
	if _, err := iso.Purge(context.Background(), "a3"); err == nil || !strings.Contains(err.Error(), "待清理") {
		t.Fatalf("再次清理应先报待清理项：%v", err)
	}
}

func TestHealthAndHelpers(t *testing.T) {
	iso := New(Policy{})
	iso.RegisterInstance("a1", "t1", "")
	rep := iso.Health()
	if rep.Component != "C22" || rep.Status != "healthy" {
		t.Fatalf("健康检查异常：%#v", rep)
	}
	if itoa(0) != "0" || itoa(123) != "123" {
		t.Fatal("itoa 异常")
	}
	if ErrUnavailable == nil {
		t.Fatal("ErrUnavailable 应存在")
	}
	SetPurgeHook(nil)
	if _, err := purgeResource("memory", ""); err == nil {
		t.Fatal("默认钩子应校验 instanceID")
	}
	// 默认钩子 fail-loud：未注入即拒绝，绝不零清理报成功。
	if _, err := purgeResource("memory", "a1"); err == nil {
		t.Fatal("默认钩子（未注入）必须报错：没有任何数据被真正删除")
	} else if !strings.Contains(err.Error(), "清理实现未注入") {
		t.Fatalf("默认钩子应点名装配缺口：%v", err)
	}
}
