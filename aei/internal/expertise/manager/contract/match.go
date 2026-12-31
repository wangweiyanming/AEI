package contract

import (
	"sort"
	"strings"
	"unicode"

	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/locator"
)

// ---------- 包内容校验 ----------

// ValidatePackage 校验包内容；**每条错误都指向具体字段**。
//
// 契约卡原文要求"报错指向具体字段"，本函数就是那个落点：
// 返回的错误文案一律是 `rules[2].confidence 必须落在 [0,1]` 这种形态，
// 而不是"包不合法"。包作者照着前者改一次就能改对，
// 照着后者要逐字段试一遍。
//
// 与 C11 的 `Package.Validate` 分工：C11 管"能不能存进仓库"（PKG-422-004），
// 本组件管"能不能变成运行期条目"（EXP-400-001）。
// 判据大部分重叠是**故意的**——存进来的包迟早要被加载，
// 两处都判才不会出现"存得进去但加载不了"的死角。
func ValidatePackage(p pkgrepo.Package) error {
	if strings.TrimSpace(p.Name) == "" {
		return fieldErr("name 为空")
	}
	if strings.TrimSpace(p.Domain) == "" {
		return fieldErr("domain 为空")
	}
	if p.Version == "" || p.Version == pkgrepo.VersionLatest {
		return fieldErr("version 必须是确定版本，不得为 latest：" + p.Version)
	}
	if !IsValidVersion(p.Version) {
		return fieldErr("version 非法：" + p.Version)
	}
	for i, t := range p.Triggers {
		n := 0
		if t.Keyword != "" {
			n++
		}
		if t.APIEvent != "" {
			n++
		}
		switch {
		case n == 0:
			return fieldErr("triggers[" + itoa(i) + "] 三种触发方式均未给出")
		case n > 1:
			return fieldErr("triggers[" + itoa(i) + "] 同时给出 " +
				itoa(n) + " 种触发方式，语义不明")
		case strings.TrimSpace(t.Keyword) == "" && strings.TrimSpace(t.APIEvent) == "":
			return fieldErr("triggers[" + itoa(i) + "] 触发方式内容为空白")
		}
	}
	for i, r := range p.Rules {
		if strings.TrimSpace(r.Condition) == "" {
			return fieldErr("rules[" + itoa(i) + "].condition 为空")
		}
		if strings.TrimSpace(r.Conclusion) == "" {
			return fieldErr("rules[" + itoa(i) + "].conclusion 为空")
		}
		if r.Confidence < 0 || r.Confidence > 1 {
			return fieldErr("rules[" + itoa(i) + "].confidence 必须落在 [0,1]：" +
				ftoa(r.Confidence))
		}
	}
	for i, t := range p.Tools {
		if strings.TrimSpace(t.Name) == "" {
			return fieldErr("tools[" + itoa(i) + "].name 为空")
		}
	}
	for name, body := range p.Prompts {
		if strings.TrimSpace(name) == "" {
			return fieldErr("prompts 存在空名称")
		}
		if strings.TrimSpace(body) == "" {
			return fieldErr("prompts[" + name + "] 正文为空")
		}
	}
	for name, body := range p.Workflow {
		if strings.TrimSpace(name) == "" {
			return fieldErr("workflow 存在空名称")
		}
		if strings.TrimSpace(body) == "" {
			return fieldErr("workflow[" + name + "] 正文为空")
		}
	}
	return nil
}

func fieldErr(msg string) error {
	return errors.Wrap(ErrInvalid.Code, msg, nil)
}

// ---------- 条目展开 ----------

// BuildEntries 把包内容展开成检索条目。
//
// **顺序固定**（triggers → rules → prompts → tools → workflow → test_cases，
// 两个 map 按名排序）：map 的遍历顺序在 Go 里是随机的，
// 不排序的话"同一份包两次加载得到的条目序列不同"，
// 而排序的次级键就是路径——顺序一漂移，匹配结果就会抖动。
//
// 展开是一次性的：条目在加载时算完，之后只读。
// 这既是热加载不碰在途推理的前提（硬边界第 1 条），
// 也让 `Match` 不必在每次推理时重新解析包正文。
func BuildEntries(p pkgrepo.Package) ([]Entry, error) {
	ref, err := CanonicalVersioned(p.Domain+"/"+p.Name, p.Version)
	if err != nil {
		return nil, err
	}
	var out []Entry
	add := func(kind, path, text string, terms []string, conf float64, estimated bool) error {
		if len(out) >= MaxEntries {
			return fieldErr("条目数超过上限 " + itoa(MaxEntries) +
				"（先命中 " + path + "）")
		}
		out = append(out, Entry{
			ID:         ref + "#" + path,
			PackageRef: ref,
			Version:    p.Version,
			Kind:       kind,
			Path:       path,
			Text:       text,
			Terms:      terms,
			Confidence: conf,
			Estimated:  estimated,
			Locator: locator.Ref{
				Source: Component,
				Locator: locator.Locator{
					SourceRef: "expertise://" + ref + "#" + path,
				},
			},
		})
		return nil
	}

	for i, t := range p.Triggers {
		text := t.Keyword
		if text == "" {
			text = t.APIEvent
		}
		// 事件名与关键词**整体也参与比对**：它们是标识符不是散文，
		// `sensor_alert` 被切碎成 `sensor` / `alert` 之后，
		// 任何事件名都再也匹配不上——那等于把 `api_event` 这一类信号废掉。
		terms := ExtractTerms(t.Keyword + " " + t.APIEvent)
		if t.APIEvent != "" {
			terms = appendTerm(terms, t.APIEvent)
		}
		if t.Keyword != "" {
			terms = appendTerm(terms, t.Keyword)
		}
		if err := add(KindTrigger, "triggers/"+itoa(i), text,
			terms, ConfidenceUnknown, true); err != nil {
			return nil, err
		}
	}
	for i, r := range p.Rules {
		terms := ExtractTerms(r.Condition + " " + r.Conclusion)
		// 规则自带置信度是包里**显式声明**的值，不是本组件估计出来的。
		if err := add(KindRule, "rules/"+itoa(i),
			r.Condition+" ⇒ "+r.Conclusion, terms, r.Confidence, false); err != nil {
			return nil, err
		}
	}
	for _, name := range sortedKeys(p.Prompts) {
		// 提示词**只按名检索**：正文是模板，把整篇模板的词都当命中依据，
		// "请""根据" 这类词会命中一切上下文，反而没有区分度。
		if err := add(KindPrompt, "prompts/"+name, p.Prompts[name],
			ExtractTerms(name), ConfidenceUnknown, true); err != nil {
			return nil, err
		}
	}
	for i, t := range p.Tools {
		terms := ExtractTerms(t.Name + " " + t.Handler)
		for _, k := range sortedKeys(t.Input) {
			terms = append(terms, ExtractTerms(k)...)
		}
		if err := add(KindTool, "tools/"+itoa(i), t.Name,
			terms, ConfidenceUnknown, true); err != nil {
			return nil, err
		}
	}
	for _, name := range sortedKeys(p.Workflow) {
		if err := add(KindWorkflow, "workflow/"+name, p.Workflow[name],
			ExtractTerms(name), ConfidenceUnknown, true); err != nil {
			return nil, err
		}
	}
	for i, tc := range p.Evaluation.TestCases {
		terms := ExtractTerms(tc.Expected)
		for _, k := range sortedKeys(tc.Input) {
			terms = append(terms, ExtractTerms(k)...)
		}
		if err := add(KindCase, "evaluation/test_cases/"+itoa(i),
			tc.Expected, terms, ConfidenceUnknown, true); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------- 检索词 ----------

// ExtractTerms 从正文抽取检索词。
//
// 切分口径：**连续的字/数字成词，其余一切当分隔符**（含 `_` 与 `-`）。
// 这样 `振动频率 > 2kHz` 抽出 `振动频率` 与 `2kHz`，
// `diagnosis_plan` 抽出 `diagnosis` 与 `plan`——
// 中文没有空格，按"非字即分隔"切正好把中文短语整段留下来，
// 而子串匹配（`strings.Contains`）在这种词上是对的做法。
//
// 单字词丢弃：中文的"的/了/与"与单个 ASCII 字母都会命中一切，留着只有噪音。
// 去重按 `EqualFold`（`Frequency` 与 `frequency` 是同一个词）。
func ExtractTerms(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) >= 2 {
			out = appendTerm(out, string(cur))
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if r == '_' || r == '-' || !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			flush()
			continue
		}
		cur = append(cur, r)
		if len(out) >= MaxTerms {
			break
		}
	}
	flush()
	if len(out) > MaxTerms {
		out = out[:MaxTerms]
	}
	return out
}

// appendTerm 追加一个检索词（截断到 `MaxTermLen` 并按 `EqualFold` 去重）。
func appendTerm(out []string, w string) []string {
	if len(w) > MaxTermLen {
		w = w[:MaxTermLen]
	}
	if w == "" {
		return out
	}
	for _, x := range out {
		if strings.EqualFold(x, w) {
			return out
		}
	}
	if len(out) >= MaxTerms {
		return out
	}
	return append(out, w)
}

// ---------- 评分与排序 ----------

// ScoreEntry 计算一条条目与上下文的匹配得分。
//
// 返回 `(score, matched, matched_on)`：
//   - **score 取命中的最高信号值**，不做累加。
//     累加会让"上下文里碰巧出现很多次同一个词"的条目得分虚高，
//     而分数要能在包之间比较——同一个词出现三次不表示更相关
//   - **matched 是命中信号的条数**，只作排序的次级键，
//     不参与 score（理由同上：它衡量的是重复，不是相关度）
//   - score 为 0 表示**没有任何命中依据**，该条目不进结果
//
// 两类信号的分值冻结，与 C12 同源（见 `ScoreEvent` 等常量）。
//
// 只比特征**键**不比值：本组件判的是"这条经验是否相关"；Lite 不含传感器量阈值判定。
func ScoreEntry(c MatchContext, e Entry) (float64, int, []string) {
	text := strings.ToLower(c.Text)
	if len(text) > MaxTextLen {
		text = text[:MaxTextLen]
	}
	score := 0.0
	matched := 0
	var on []string

	hit := func(v float64, why string) {
		if v > score {
			score = v
		}
		matched++
		on = append(on, why)
	}

	for _, ev := range sortedStrings(c.Events) {
		for _, t := range e.Terms {
			if strings.EqualFold(ev, t) {
				hit(ScoreEvent, "event:"+ev)
				break
			}
		}
	}
	for _, k := range sortedKeys(c.Features) {
		for _, t := range e.Terms {
			if strings.EqualFold(k, t) {
				hit(ScoreFeature, "feature:"+k)
				break
			}
		}
	}
	if text != "" {
		for _, t := range e.Terms {
			if len([]rune(t)) < 2 {
				continue
			}
			if strings.Contains(text, strings.ToLower(t)) {
				hit(ScoreKeyword, "keyword:"+t)
			}
		}
	}
	return score, matched, on
}

// LessEntries 条目排序判据——**全序**，任何两条都可比。
//
// 顺序：score 降 → triggered 降 → matched 降 → 包引用升 → 路径升。
// 四级之后仍相同只可能是同一包的同一条目（不可能出现），故为全序。
// 全序的意义：匹配结果必须可复现，同样的上下文永远得到同样的序列，
// 否则"这次为什么用了这条经验"就无法回答。
func LessEntries(a, b Entry) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.Triggered != b.Triggered {
		return a.Triggered
	}
	if a.Matched != b.Matched {
		return a.Matched > b.Matched
	}
	if a.PackageRef != b.PackageRef {
		return a.PackageRef < b.PackageRef
	}
	return a.Path < b.Path
}

// ---------- 内部小工具 ----------

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func itoa(v int) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func ftoa(v float64) string {
	return itoa(int(v)) + "." + itoa(int((v-float64(int(v)))*1000+0.5))
}
