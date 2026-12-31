package contract

// 判据：账号标识必须先过形态这一关。
//
// 报告里的实测载荷是 `<script>xaad1</script>`，注册返回 **201**。它往下会进
// 审计的 `Subject`、导出件与集成面的 `username`——每一处都可能把它当语法读。
// 这三条钉三件事：恶意形态被拒且说得出为什么、正常形态一个都不许误伤、
// 长度按字符数算。

import (
	"strings"
	"testing"

	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/ident"
)

func registerWith(username string) RegisterRequest {
	return RegisterRequest{
		Username: username, Password: "a-long-password",
		TenantID: "t-1", IdempotencyKey: "reg-c10",
	}
}

// TestRegisterRejectsMarkupAccountName 是这一约束的本体。
func TestRegisterRejectsMarkupAccountName(t *testing.T) {
	err := registerWith("<script>xaad1</script>").Validate()
	if err == nil {
		t.Fatal("带标记的账号名必须被拒（报告里这条实测 201）")
	}
	if codeOf(err) != "USP-400-006" {
		t.Fatalf("应报 400（请求非法），实得 %s", codeOf(err))
	}
	e, ok := perrors.As(err)
	if !ok {
		t.Fatalf("错误形状不对：%v", err)
	}
	if e.Details["field"] != "username" {
		t.Fatalf("details 要点名是哪个字段：%v", e.Details)
	}
	// 同一个诉求：422/400 的 details 要能回答「我该改什么」。
	why, _ := e.Details["why"].(string)
	if strings.TrimSpace(why) == "" {
		t.Fatalf("details 必须带 why（用户要知道改成什么样）：%v", e.Details)
	}
}

// TestRegisterAcceptsLegitimateAccountNames 守「别误伤」：
// 中文名、邮箱形态、分隔符与纯数字开头都必须照旧放行。
func TestRegisterAcceptsLegitimateAccountNames(t *testing.T) {
	for _, name := range []string{
		"admin", "expert@example", "user+tag@example.com", "ops-1", "u.2",
		"svc_worker", "张三", "用户_01", "1abc", strings.Repeat("张", MaxUsernameLength),
	} {
		if err := registerWith(name).Validate(); err != nil {
			t.Errorf("合法账号名被拒 %q：%v", name, err)
		}
	}
}

// TestRegisterRejectsNameOverLimitByRunes 钉长度口径：128 个**字符**，不是字节。
func TestRegisterRejectsNameOverLimitByRunes(t *testing.T) {
	if err := registerWith(strings.Repeat("张", MaxUsernameLength+1)).Validate(); err == nil {
		t.Fatal("超长必须拒")
	}
}

// TestUsernameUpperBoundHasOneSource 钉「上限只有一个数」。
//
// 站点层的 `MaxUsernameLength` 与判据的 `ident.MaxAccountNameRunes` 是两个
// 常量：一旦哪天只改了一处，就会出现「站点放行、判据拒绝」或反过来——
// 而两边都还是绿的（各自只测自己那一段）。所以在这里把它们绑在一起。
func TestUsernameUpperBoundHasOneSource(t *testing.T) {
	if MaxUsernameLength != ident.MaxAccountNameRunes {
		t.Fatalf("上限两处不一致：C33 %d / 判据 %d", MaxUsernameLength, ident.MaxAccountNameRunes)
	}
}
