package distiller

import (
	"strings"
	"testing"
)

// 提示词与收敛规则必须对得上：collect 对每条 entries[i].content 强制非空
// （半成品绝不放过），systemPrompt 就必须把这条要求明确告诉模型——
// 否则真实模型按提示词生成的条目会在收敛处整批失败。
// 本测试锚定提示词文本：去掉 content 必填指令必须变红。
func TestSystemPromptRequiresContent(t *testing.T) {
	p := systemPrompt()
	for _, needle := range []string{
		"`content` 是该条要素的可读正文，每条必填、不能为空",
		"`source_refs` 必须给出该条依据来自哪几条原料",
		"没有识别出任何要素时，`entries` 给空数组",
	} {
		if !strings.Contains(p, needle) {
			t.Errorf("systemPrompt 缺少指令片段: %q", needle)
		}
	}
}
