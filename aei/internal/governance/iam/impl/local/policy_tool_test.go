package local

// operator 的工具调用授权判据。
//
// 缺陷形状：operator 建好 Agent、请教请求被接受，
// 但任务执行阶段返回
//
//	WBP-503-004 → REG-403-003 权限判定失败，命中拒绝策略 → IAM-403-002 未授权
//
// 入口（`agent:`）、派发（`channel:`）、生命周期（`configure agent:`）四条
// 策略都在，唯独旧C51 的工具调用（execute，资源 `tool:<权限项>`）没有一条
// 命中——operator 走到工具节点就被拒。
//
// 判据三条：
//  1. operator 调 `tool:` 资源必须放行（否则「问得进去、跑不起来」）
//  2. 收窄在 `tool:` 前缀：别的 execute 资源不因这条策略放行
//  3. 别的角色（viewer）不因这条策略拿到工具调用权

import (
	"context"
	"testing"

	iam "github.com/aei/aei/internal/governance/iam/contract"
)

func TestOperatorCanInvokeTools(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.CreateAccount(ctx, "ops", "pw", "t1", []string{"operator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAccount(ctx, "looker", "pw", "t1", []string{"viewer"}); err != nil {
		t.Fatal(err)
	}
	auth := func(subject string, action iam.Action, resource string) (iam.Decision, error) {
		return s.Authorize(ctx, iam.AuthorizeRequest{Subject: subject, Action: action,
			Resource: resource, Ctx: iam.AuthzCtx{TenantID: "t1"}})
	}

	// ① 工具调用放行（旧C51 的 execute / tool:<权限项>）
	d, err := auth("ops", iam.ActionExecute, "tool:render")
	if err != nil || !d.Allowed {
		t.Fatalf("operator 调工具应放行：%#v err=%v（否则执行期必撞 IAM-403-002）", d, err)
	}
	if d.PolicyID != "iam:operator-tool-use" {
		t.Fatalf("放行应记在这条策略上，实际 %q", d.PolicyID)
	}

	// ② 只收窄在 tool: 前缀：其余 execute 资源仍按原有口径判
	if d, err := auth("ops", iam.ActionExecute, "conn:erp"); err == nil && d.Allowed {
		t.Fatalf("operator 不该因工具策略拿到 conn: 的执行权：%#v", d)
	}

	// ③ viewer 不因这条策略获得工具调用权
	if d, err := auth("looker", iam.ActionExecute, "tool:render"); err == nil && d.Allowed {
		t.Fatalf("viewer 不该能调工具：%#v", d)
	}
}
