// Package ident 提供「标识形态」的唯一判据。
//
// 为什么要有这个包：账号名会流到四五个面上——审计的 `Subject`、导出件、
// 集成面的 `username`、各站点的回显。这些面上的「一个字符串」本来是给
// 人看的名字，一旦允许 `<` `>` `"` `'` `&` `/` `\` 这类结构字符，它就从
// 「名字」变成了「一段可以被别处解释的文本」：审计页按 HTML 渲染它、导出件
// 按 CSV 拼它、集成方按 JSON 再包一层——每一处都可能把它当成语法。
//
// 判据放在 platform 而不是某个组件的 contract 里，是因为**它必须只有一份**：
// 用户站点（C33 的 `RegisterRequest.Validate`）与本地账号层（C26 的
// `CreateAccount` / `RegisterAccount`）都要问同一句话，而 contract 不能
// 互相 import、更不能 import 别家 impl。放 platform 谁都能问，且不增加
// 任何组件的冻结接口面（`test/contract/surface_golden.txt` 只收 contract 包）。
package ident

import (
	"fmt"
	"unicode"
)

// MaxAccountNameRunes 是账号标识的长度上限（按**字符**数，不是字节）。
//
// 与 C33 的 `MaxUsernameLength` 同值：那一处是站点层的输入上限，这一处是
// 标识本身的形状上限。两处同值不是重复约束——站点层还可能继续收紧自己的
// 输入框，而任何一层都不许超过这里：超了就是「这个名字不成立」，不是
// 「这个站点不喜欢」。
const MaxAccountNameRunes = 128

// AccountName 判定一个账号标识是否可用；可用返回 nil，否则返回**说清为什么**的错误。
//
// 允许的形态（白名单，不是黑名单）：
//   - 首字符：Unicode 字母或数字；
//   - 其余字符：Unicode 字母、数字，以及 `._-@+` 五个分隔/标记字符；
//   - 长度 1—128 个字符。
//
// 为什么是白名单：黑名单永远漏一个。这里漏掉的每一个字符，都会在某个下游
// 面上变成语法——审计页的 HTML、导出件的 CSV、集成方的 JSON。
//
// 为什么允许 `@` `+`：既有账号里真的有 `expert@example` 这种形态
// （`contract_test.go` 拿它当合法样例），邮箱当账号名是常见用法，`@` 不含
// 结构意义。`+` 同理（`user+tag@example.com`）。`._-` 是分隔符。
//
// 为什么允许中日韩文字：本系统的操作者是中文用户，用中文名当账号是正常需求；
// 这些字符在任何渲染/序列化面上都没有结构意义。首字符放开到「字母或数字」，
// 正是为了它。
//
// **不做的事**：不 TrimSpace、不改大小写。归一化是调用方的策略（C33 用
// `NormalizeUsername` 去空白并转小写），判据只管「这个字符串本身成不成立」。
// 前后带空格的名字在这里就是不合法的——这比「静默地替你修好」清楚得多：
// 用户以为自己叫 `admin `，登录时敲 `admin ` 与 `admin` 是两回事。
func AccountName(s string) error {
	if s == "" {
		return fmt.Errorf("账号名不能为空")
	}
	runes := []rune(s)
	if len(runes) > MaxAccountNameRunes {
		return fmt.Errorf("账号名最多 %d 个字符，实得 %d 个", MaxAccountNameRunes, len(runes))
	}
	for i, r := range runes {
		if !accountNameRune(r) {
			return fmt.Errorf("账号名第 %d 个字符 %q 不合法：只能用字母、数字与 . _ - @ +", i+1, r)
		}
		if i == 0 && !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return fmt.Errorf("账号名必须以字母或数字开头，实得 %q", r)
		}
	}
	return nil
}

// accountNameRune 是「某个字符能不能出现在账号名里」的唯一实现。
func accountNameRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '.', '_', '-', '@', '+':
		return true
	}
	return false
}
