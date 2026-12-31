package boot

// Lite 版测试公共夹具（替代随删除模块一并移除的旧夹具）。
//
// 旧夹具里的 seed / 规则集 / 工具注册 / 六可选槽位 / 幂等键
// 在 Lite 中均不存在，这里只保留 Lite 仍成立的最小装配链路。

import (
	"context"
	"strings"
	"testing"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
)

// seedStandards 在 Lite 中无需投放任何规则集或工具条目：保留空实现
// 只为兼容仍以「先投放、再创建」顺序书写的用例。
func seedStandards(t *testing.T, sys *System) {
	t.Helper()
	_ = sys
}

// newSeededSys 起一台整机（Lite 无部署前置投放）。
func newSeededSys(t *testing.T) *System {
	t.Helper()
	return newInsSys(t)
}

func uspSys(t *testing.T) *System {
	t.Helper()
	return newSeededSys(t)
}

func uspCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}

func uspLogin(t *testing.T, sys *System, username string) usp.Session {
	t.Helper()
	sess, err := sys.UserPortal.Service.Login(context.Background(), usp.LoginRequest{
		Username: username, Password: "portal-password-12", TenantID: "t-1",
	})
	if err != nil {
		t.Fatalf("用户站点登录：%v", err)
	}
	return sess
}

func uspRegisterLogin(t *testing.T, sys *System, username string) usp.Session {
	t.Helper()
	account, err := sys.UserPortal.Service.Register(context.Background(), usp.RegisterRequest{
		Username: username, Password: "portal-password-12", TenantID: "t-1", IdempotencyKey: "register-" + username,
	})
	if err != nil {
		t.Fatalf("用户站点注册：%v", err)
	}
	if len(account.Roles) != 1 || account.Roles[0] != usp.RegisterRole {
		t.Fatalf("自助注册不得授管理员角色：%+v", account.Roles)
	}
	return uspLogin(t, sys, username)
}

func uspAuth(sess usp.Session) usp.AuthRequest { return usp.AuthRequest{SessionToken: sess.Token} }

// uspAgent 从 C33 的入口发起创建，再由真 C14 完成三槽对话与提交。
func uspAgent(t *testing.T, sys *System, portalSession usp.Session) string {
	t.Helper()
	ctx := context.Background()
	ref, err := sys.UserPortal.Service.StartCreate(ctx, usp.StartCreateRequest{
		AuthRequest: uspAuth(portalSession), Intent: "帮我写每周的工作周报",
	})
	if err != nil {
		t.Fatalf("C33.StartCreate：%v", err)
	}
	answers := []string{
		"帮我写每周的工作周报",
		"每周的工作记录，放在一个文档里",
		"一份周报文档",
	}
	for _, answer := range answers {
		res, err := sys.CreatorAnswer(ctx, cre.AnswerRequest{SessionID: ref.SessionID, Utterance: answer})
		if err != nil {
			t.Fatalf("CreatorAnswer(%q)：%v", answer, err)
		}
		if res.Preview != nil {
			return uspCommit(t, sys, ref.SessionID, portalSession)
		}
	}
	t.Fatalf("三槽填完后仍未产出装配预览")
	return ""
}

func uspCommit(t *testing.T, sys *System, sessionID string, portalSession usp.Session) string {
	t.Helper()
	inst, err := sys.CreatorCommit(context.Background(), cre.CommitRequest{
		Bindings:  devBindings(),
		SessionID: sessionID, Confirmed: true,
		Operator: portalSession.Subject,
	})
	if err != nil {
		t.Fatalf("CreatorCommit：%v", err)
	}
	if inst.OwnerID != portalSession.Subject || inst.TenantID != portalSession.TenantID {
		t.Fatalf("创建归属必须来自站点会话：%+v", inst)
	}
	return inst.AgentID
}

func creatorCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("期望有错，实得 nil")
	}
	e, ok := perrors.As(err)
	if !ok {
		t.Fatalf("不是契约错误：%v", err)
	}
	return string(e.Code)
}

// applyQAAgent 通过 C14 对话式创建落一个问答型 Agent（Lite 三槽）。
func applyQAAgent(t *testing.T, sys *System, owner string) string {
	t.Helper()
	ctx := context.Background()
	sess, _, err := sys.CreatorStart(ctx, cre.StartRequest{
		UserID: owner, TenantID: "t-1", Intent: "回答用户的问题",
	})
	if err != nil {
		t.Fatalf("CreatorStart：%v", err)
	}
	answers := []string{"回答用户的问题", "已有的经验与资料", "文字答复"}
	for _, u := range answers {
		res, err := sys.CreatorAnswer(ctx, cre.AnswerRequest{SessionID: sess.SessionID, Utterance: u})
		if err != nil {
			t.Fatalf("CreatorAnswer(%q)：%v", u, err)
		}
		if res.Preview != nil {
			inst, err := sys.CreatorCommit(ctx, cre.CommitRequest{
				SessionID: sess.SessionID, Confirmed: true, Operator: owner, Bindings: devBindings(),
			})
			if err != nil {
				t.Fatalf("CreatorCommit：%v", err)
			}
			return inst.AgentID
		}
	}
	t.Fatal("三槽填完后仍未产出装配预览")
	return ""
}

func workbenchAgent(t *testing.T, sys *System) string {
	t.Helper()
	if err := sys.IAM.GrantRole(context.Background(), "u-1", "tenant_admin"); err != nil {
		t.Fatalf("GrantRole：%v", err)
	}
	return applyQAAgent(t, sys, "u-1")
}

func devBindings() rtm.Bindings { return DeploymentBindings("") }

var _ = strings.TrimSpace
