package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
)

// 条目类型。
const (
	EntryTrigger    = "trigger"
	EntryPrompt     = "prompt"
	EntryRule       = "rule"
	EntryTool       = "tool"
	EntryWorkflow   = "workflow"
	EntryEvaluation = "evaluation"
)

// Trigger 触发条件（C11 `Trigger` 在本组件侧的投影）。
type Trigger struct {
	Keyword  string `json:"keyword,omitempty"`
	APIEvent string `json:"api_event,omitempty"`
}

// Rule 经验规则——**经验型、概率型、可推翻**。
type Rule struct {
	Condition  string  `json:"condition"`
	Conclusion string  `json:"conclusion"`
	Confidence float64 `json:"confidence"`
}

// Tool 领域专用工具。
type Tool struct {
	Name    string            `json:"name"`
	Handler string            `json:"handler,omitempty"`
	Input   map[string]string `json:"input,omitempty"`
	Output  map[string]string `json:"output,omitempty"`
}

// TestCase 评估用例。
type TestCase struct {
	Input    map[string]any `json:"input,omitempty"`
	Expected string         `json:"expected,omitempty"`
}

// Evaluation 评估标准。
type Evaluation struct {
	SuccessCriteria string     `json:"success_criteria,omitempty"`
	TestCases       []TestCase `json:"test_cases,omitempty"`
}

// PackageContent 包内容——C11 `Package` 的可编辑部分在本组件侧的投影。
//
// **字段必须与 C11 的 `Package` 一一对应**：编辑器改的就是这份内容，
// 少了任何一个字段，"保存后运行期加载的还是不是专家编辑的那份"就说不清了。
type PackageContent struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Domain      string            `json:"domain"`
	Contributor string            `json:"contributor,omitempty"`
	Description string            `json:"description,omitempty"`
	Triggers    []Trigger         `json:"triggers,omitempty"`
	Prompts     map[string]string `json:"prompts,omitempty"`
	Rules       []Rule            `json:"rules,omitempty"`
	Tools       []Tool            `json:"tools,omitempty"`
	Workflow    map[string]string `json:"workflow,omitempty"`
	Evaluation  Evaluation        `json:"evaluation,omitempty"`
}

// Validate 结构校验——失败即 `EDT-400-002`。
//
// 判据与 C11 的 `Package.Validate` 对齐：**编辑出来的包必须过得了发布时的同一道校验**。
// 两边判据一旦分叉，就会出现"编辑器里看着没问题、一保存就报错"，
// 而专家看到的报错来自另一个组件，根本无从下手。
func (c PackageContent) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New(ErrPatchInvalid.Code, "缺少 name")
	}
	if strings.TrimSpace(c.Domain) == "" {
		return errors.New(ErrPatchInvalid.Code, "缺少 domain")
	}
	if c.Version == "" || c.Version == "latest" {
		return errors.New(ErrPatchInvalid.Code, "version 必须是确定版本，不得为 latest："+c.Version)
	}
	for _, p := range strings.Split(c.Version, ".") {
		if p == "" {
			return errors.New(ErrPatchInvalid.Code, "version 非法："+c.Version)
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return errors.New(ErrPatchInvalid.Code, "version 非法："+c.Version)
			}
		}
	}
	for i, t := range c.Triggers {
		if t.Keyword == "" && t.APIEvent == "" {
			return errors.New(ErrPatchInvalid.Code,
				"triggers["+itoa(i)+"] 两种触发方式均未给出")
		}
	}
	for i, r := range c.Rules {
		if strings.TrimSpace(r.Condition) == "" || strings.TrimSpace(r.Conclusion) == "" {
			return errors.New(ErrPatchInvalid.Code,
				"rules["+itoa(i)+"] 缺少 condition 或 conclusion")
		}
		if r.Confidence < 0 || r.Confidence > 1 {
			return errors.New(ErrPatchInvalid.Code,
				"rules["+itoa(i)+"].confidence 必须落在 [0,1]")
		}
	}
	for i, t := range c.Tools {
		if strings.TrimSpace(t.Name) == "" {
			return errors.New(ErrPatchInvalid.Code, "tools["+itoa(i)+"] 缺少 name")
		}
	}
	for name := range c.Prompts {
		if strings.TrimSpace(name) == "" {
			return errors.New(ErrPatchInvalid.Code, "prompts 存在空名称")
		}
	}
	return nil
}

// Checksum 内容指纹。
//
// 走 `canonical` 而不是 `json.Marshal`：**map 的键序在 Go 里是随机的**，
// 直接 Marshal 会得到一个每次都不同的指纹，那"保存时内容有没有被别人改过"
// 就永远判断不对。
func (c PackageContent) Checksum() string {
	b, err := canonical.Bytes(c)
	if err != nil {
		// canonical 只会在遇到无法序列化的类型时失败，
		// 而本结构全是标量、切片与 map——到不了这里。
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Entries 生成条目索引。
//
// `governed` 是受治理的顶层字段名清单（由 C26 策略给出，见 `Policy.GovernedFields`）。
func (c PackageContent) Entries(governed []string) []Entry {
	isGov := map[string]bool{}
	for _, g := range governed {
		isGov[strings.TrimSpace(g)] = true
	}
	out := make([]Entry, 0, len(c.Triggers)+len(c.Prompts)+len(c.Rules)+
		len(c.Tools)+len(c.Workflow)+1)
	for i, t := range c.Triggers {
		out = append(out, Entry{
			Kind: EntryTrigger, Path: "triggers/" + itoa(i),
			Label: triggerLabel(t), Governed: isGov["triggers"],
		})
	}
	for i := range c.Rules {
		out = append(out, Entry{
			Kind: EntryRule, Path: "rules/" + itoa(i),
			Label: firstLine(c.Rules[i].Condition), Governed: isGov["rules"],
		})
	}
	for _, k := range sortedKeys(c.Prompts) {
		out = append(out, Entry{
			Kind: EntryPrompt, Path: "prompts/" + k,
			Label: firstLine(c.Prompts[k]), Governed: isGov["prompts"],
		})
	}
	for i, t := range c.Tools {
		out = append(out, Entry{
			Kind: EntryTool, Path: "tools/" + itoa(i),
			Label: t.Name, Governed: isGov["tools"],
		})
	}
	for _, k := range sortedKeys(c.Workflow) {
		out = append(out, Entry{
			Kind: EntryWorkflow, Path: "workflow/" + k,
			Label: firstLine(c.Workflow[k]), Governed: isGov["workflow"],
		})
	}
	if c.Evaluation.SuccessCriteria != "" || len(c.Evaluation.TestCases) > 0 {
		out = append(out, Entry{
			Kind: EntryEvaluation, Path: "evaluation",
			Label: firstLine(c.Evaluation.SuccessCriteria), Governed: isGov["evaluation"],
		})
	}
	return out
}

// HasEntry 是否存在该逻辑路径的条目（**空串表示包级，恒为 true**）。
func (c PackageContent) HasEntry(path string) bool {
	p := strings.Trim(strings.TrimSpace(path), "/")
	if p == "" {
		return true
	}
	for _, e := range c.Entries(nil) {
		if e.Path == p {
			return true
		}
	}
	return false
}

func triggerLabel(t Trigger) string {
	switch {
	case t.Keyword != "":
		return "keyword:" + t.Keyword
	case t.APIEvent != "":
		return "event:" + t.APIEvent
	}
	return "(空)"
}

// firstLine 取首行并截断（条目摘要只用于"一眼认出是哪一条"）。
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	runes := []rune(s)
	if len(runes) > 60 {
		s = string(runes[:60]) + "…"
	}
	return s
}

// sortedKeys map 键排序（**保证条目索引顺序稳定**）。
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
