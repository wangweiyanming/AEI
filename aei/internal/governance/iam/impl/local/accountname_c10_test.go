package local

// 账号标识的形态判据是**纵深**，不只挂在站点那一层。
//
// 为什么在这里也要断：C33 的 `Validate` 是「友好前门」，而账号是在 C26 铸出来的。
// 只要铸造口不查，第二个调用方（安装器建管理员、将来的 CLI）就会绕过去——
// 教训 151 的同型：入口不止一个时，只在前门挡的那道闸等于没挡。

import (
	"context"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

func TestLocalIAMRefusesMarkupAccountName(t *testing.T) {
	ctx := context.Background()
	bad := "<script>xaad1</script>"
	// 两个入口分开断、都跑到（早先用 map 遍历，第一个 Fatal 就把第二个遮住了——
	// 而「只修了其中一个入口」正是这条缺陷最可能的复发形态）。
	cases := []struct {
		name string
		fn   func(*Service) error
	}{
		{"CreateAccount", func(s *Service) error {
			return s.CreateAccount(ctx, bad, "P@ss-1234", "t1", []string{"operator"})
		}},
		{"RegisterAccount", func(s *Service) error {
			return s.RegisterAccount(ctx, bad, "P@ss-1234", "t1", []string{"operator"})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := New()
			err := c.fn(s)
			if err == nil {
				t.Fatalf("%s 必须拒绝带标记的账号名（否则第二入口绕过前门）", c.name)
			}
			if e, ok := aerrors.As(err); !ok || e.Message == "" {
				t.Fatalf("%s 的拒绝必须说清为什么：%v", c.name, err)
			}
			// 被拒之后不许留下半个账号：查得到就是「先建后拒」。
			if s.HasAccount(bad) {
				t.Fatalf("%s 被拒之后不许留下账号", c.name)
			}
		})
	}
}

func TestLocalIAMStillAcceptsLegitimateNames(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"admin", "expert@example", "张三", "ops-1"} {
		s := New()
		if err := s.CreateAccount(ctx, name, "P@ss-1234", "t1", []string{"operator"}); err != nil {
			t.Fatalf("合法账号名被拒 %q：%v", name, err)
		}
	}
}

// TestLocalIAMDoesNotLockOutPreexistingName 是**边界**，不是漏洞：
// 形态判据只管「新建」。库里已有的名字（历史数据）必须还能登录——
// 在认证口加同一道闸，等于升级当天把老账号全锁在门外。
func TestLocalIAMDoesNotLockOutPreexistingName(t *testing.T) {
	ctx := context.Background()
	s := New()
	h, err := hashPassword("P@ss-1234")
	if err != nil {
		t.Fatalf("前置：散列失败 %v", err)
	}
	// 直接落到内存表里，绕开创建口——模拟「升级前就已经存在」的账号。
	s.mu.Lock()
	s.accounts["legacy name"] = &account{
		Username: "legacy name", TenantID: "t1", Hash: h, CreatedAt: time.Now().UTC(),
	}
	s.roles["legacy name"] = []string{"operator"}
	s.mu.Unlock()

	if _, err := s.Authenticate(ctx, iam.Credential{
		Type:    iam.CredLocal,
		Payload: map[string]string{"username": "legacy name", "password": "P@ss-1234"},
	}); err != nil {
		t.Fatalf("历史账号必须还能登录（判据只管新建）：%v", err)
	}
}
