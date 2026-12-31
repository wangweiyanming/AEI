package ident

import (
	"strings"
	"testing"
)

// TestAccountNameAcceptsLegitimateShapes 钉「别把人挡在门外」这一面。
//
// 白名单最容易犯的错不是漏掉恶意字符，而是**把正常名字判死**：中文名、
// 邮箱形态、带分隔符的服务账号，任何一种被拒都会变成一次真实的注册失败。
func TestAccountNameAcceptsLegitimateShapes(t *testing.T) {
	ok := []string{
		"admin",
		"operator",
		"ops-1",
		"u.2",
		"svc_worker",
		"expert@example",
		"user+tag@example.com",
		"张三",
		"用户_01",
		"abc123",
		"1abc",
		strings.Repeat("a", MaxAccountNameRunes),
	}
	for _, s := range ok {
		if err := AccountName(s); err != nil {
			t.Errorf("合法账号名被拒 %q：%v", s, err)
		}
	}
}

// TestAccountNameRejectsStructuralCharacters 是这一约束的本体：
// 报告里实测 201 的那个载荷必须被拒，且拒的理由要说得出来。
func TestAccountNameRejectsStructuralCharacters(t *testing.T) {
	bad := []string{
		"<script>xaad1</script>", // 原样载荷
		"a b",                    // 空格
		" admin",                 // 前后空白（不静默修剪）
		"admin ",                 // 同上
		"a/b",                    // 路径分隔
		`a\b`,                    // 路径分隔
		`a"b`,                    // 引号
		"a'b",                    // 引号
		"a&b",                    // 实体/参数分隔
		"a;b",                    // 命令/CSV 分隔
		"a=b",                    // 参数分隔
		"a<b",
		"a>b",
		"a\tb", // 控制字符
		"a\nb",
		"-lead", // 首字符不是字母数字
		".lead",
		"@lead",
		"_lead",
		"+lead",
		"",
		strings.Repeat("a", MaxAccountNameRunes+1),
	}
	for _, s := range bad {
		if err := AccountName(s); err == nil {
			t.Errorf("非法账号名被放行：%q", s)
		} else if strings.TrimSpace(err.Error()) == "" {
			t.Errorf("拒绝必须说清为什么：%q", s)
		}
	}
}

// TestAccountNameCountsRunesNotBytes 钉长度口径：按字符数，不按字节数。
//
// 中文名按字节算会「三个字就超长」——这正是 128 这个数被写成 rune 数的原因。
func TestAccountNameCountsRunesNotBytes(t *testing.T) {
	// 128 个汉字 = 384 字节，必须放行。
	if err := AccountName(strings.Repeat("张", 128)); err != nil {
		t.Fatalf("按字符数算应在上限内：%v", err)
	}
	if err := AccountName(strings.Repeat("张", 129)); err == nil {
		t.Fatal("129 个字符必须拒绝")
	}
}

// TestAccountNameIsLenientWithCaseAndDoesNotTrim 钉「判据不管归一化」这条边界。
func TestAccountNameIsLenientWithCaseAndDoesNotTrim(t *testing.T) {
	if err := AccountName("Admin"); err != nil {
		t.Fatalf("大小写是调用方的归一化策略，不是形态问题：%v", err)
	}
	if err := AccountName(" Admin"); err == nil {
		t.Fatal("前后空白必须拒（不静默修剪）")
	}
}
