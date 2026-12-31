package contract

import (
	"sort"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/platform/errors"
)

// Validate 流程定义整体校验。
//
// 判据全部是**结构性问题**（能不能构成一张可执行的图），
// 与"节点指向的东西存不存在"分开——后者是被调组件在运行期回答的问题，
// 拿到这里来判会让"流程能不能登记"取决于 旧C51 / 旧C7 现在是不是可用。
//
// 六条判据：
//  1. 标识非空、长度有界、节点标识唯一
//  2. 节点类型是 8 类之一，且 config 带齐这一类该有的键
//  3. 边的端点都在 `nodes` 里，`when` 是 4 类之一
//  4. 同一 `(from, when)` 不得重复（多条同条件的边会让"走哪条"依赖数组顺序）
//  5. 图无环（拓扑排序排不出来即 `RTM-400-001`）
//  6. 入口（入度为 0 的节点）**必须唯一**；多个入口等于"从哪开始"没说清
func (f Flow) Validate() error {
	if len(f.ID) == 0 || len(f.ID) > MaxFlowIDLen {
		return errors.Wrap(ErrBadFlow.Code, "flow_id 为空或超长", nil)
	}
	if len(f.Nodes) == 0 || len(f.Nodes) > MaxNodes {
		return errors.Wrap(ErrBadFlow.Code, "节点数为 0 或超过上限", nil)
	}
	if len(f.Edges) > MaxEdges {
		return errors.Wrap(ErrBadFlow.Code, "边数超过上限", nil)
	}
	seen := make(map[string]bool, len(f.Nodes))
	for _, n := range f.Nodes {
		if len(n.ID) == 0 || len(n.ID) > MaxNodeIDLen {
			return errors.Wrap(ErrBadFlow.Code, "节点 id 为空或超长", nil)
		}
		if seen[n.ID] {
			return errors.Wrap(ErrBadFlow.Code, "节点 id 重复："+n.ID, nil)
		}
		seen[n.ID] = true
		if !IsValidNodeType(n.Type) {
			return errors.Wrap(ErrBadFlow.Code, "节点类型非法："+string(n.Type), nil)
		}
		if len(n.Config) > MaxConfigKeys {
			return errors.Wrap(ErrBadFlow.Code, "节点 config 键数超过上限："+n.ID, nil)
		}
		if err := n.validateConfig(f); err != nil {
			return err
		}
	}
	pairs := make(map[string]bool, len(f.Edges))
	for _, e := range f.Edges {
		if !seen[e.From] {
			return errors.Wrap(ErrBadFlow.Code, "边的起点不在节点清单里："+e.From, nil)
		}
		if !seen[e.To] {
			return errors.Wrap(ErrBadFlow.Code, "边的终点不在节点清单里："+e.To, nil)
		}
		if !IsValidWhen(e.WhenOrDefault()) {
			return errors.Wrap(ErrBadFlow.Code, "when 取值非法："+string(e.When), nil)
		}
		key := e.From + "|" + string(e.WhenOrDefault())
		if pairs[key] {
			return errors.Wrap(ErrBadFlow.Code,
				"同一节点下 when 重复，无法判定走哪条边："+key, nil)
		}
		pairs[key] = true
	}
	if _, err := f.Topo(); err != nil {
		return err
	}
	if _, err := f.Entry(); err != nil {
		return err
	}
	return nil
}

// validateConfig 节点配置的必填项与形态校验（**缺必填项报 422，不是 400**）。
func (n Node) validateConfig(f Flow) error {
	for _, k := range n.Type.RequiredKeys() {
		v, ok := n.Config[k]
		if !ok {
			return errors.Wrap(ErrNodeConfig.Code,
				"节点 "+n.ID+"（"+string(n.Type)+"）缺必填项 "+k, nil)
		}
		if v == nil {
			return errors.Wrap(ErrNodeConfig.Code,
				"节点 "+n.ID+" 的 "+k+" 为空", nil)
		}
	}
	if n.Retry != nil && *n.Retry < 0 {
		return errors.Wrap(ErrNodeConfig.Code, "节点 "+n.ID+" 的 retry 为负", nil)
	}
	if n.TimeoutMS < 0 {
		return errors.Wrap(ErrNodeConfig.Code, "节点 "+n.ID+" 的 timeout_ms 为负", nil)
	}
	return nil
}

// StringConfig 取 config 里的字符串项；缺失或不是字符串返回空串。
func (n Node) StringConfig(key string) string {
	if s, ok := n.Config[key].(string); ok {
		return s
	}
	return ""
}

// Node 按标识取节点。
func (f Flow) Node(id string) (Node, bool) {
	for _, n := range f.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Node{}, false
}

// Entry 取入口节点（**入度为 0 且唯一**）。
//
// 为什么要求唯一：两个入度为 0 的节点等于"从哪开始"没说清，
// 而这件事一旦靠数组顺序决定，同一份流程定义在不同次加载后会跑出不同结果。
func (f Flow) Entry() (string, error) {
	indeg := make(map[string]int, len(f.Nodes))
	for _, n := range f.Nodes {
		indeg[n.ID] = 0
	}
	for _, e := range f.Edges {
		indeg[e.To]++
	}
	var outs []string
	for _, n := range f.Nodes {
		if indeg[n.ID] == 0 {
			outs = append(outs, n.ID)
		}
	}
	switch len(outs) {
	case 0:
		return "", errors.Wrap(ErrBadFlow.Code, "流程没有入口节点（图中有环）", nil)
	case 1:
		return outs[0], nil
	}
	sort.Strings(outs)
	return "", errors.Wrap(ErrBadFlow.Code,
		"入口节点不唯一（"+strings.Join(outs, ", ")+"）：无法确定从哪个节点开始", nil)
}

// Topo 拓扑排序；**排不出来即有环**。
func (f Flow) Topo() ([]string, error) {
	indeg := make(map[string]int, len(f.Nodes))
	next := make(map[string][]string, len(f.Nodes))
	known := make(map[string]bool, len(f.Nodes))
	for _, n := range f.Nodes {
		indeg[n.ID] = 0
		known[n.ID] = true
	}
	for _, e := range f.Edges {
		next[e.From] = append(next[e.From], e.To)
		indeg[e.To]++
	}
	var ready []string
	for _, n := range f.Nodes {
		if indeg[n.ID] == 0 {
			ready = append(ready, n.ID)
		}
	}
	sort.Strings(ready)
	out := make([]string, 0, len(f.Nodes))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		out = append(out, cur)
		added := false
		for _, to := range next[cur] {
			indeg[to]--
			if indeg[to] == 0 {
				ready = append(ready, to)
				added = true
			}
		}
		if added {
			sort.Strings(ready)
		}
	}
	if len(out) != len(f.Nodes) {
		return nil, errors.Wrap(ErrBadFlow.Code, "流程定义有环：不是有向无环图", nil)
	}
	return out, nil
}

// EdgeCandidates 按落点给出候选边（**次序即优先级**）。
//
//   - 通过 → `passed` → `always`
//   - 判定不通过 → `failed` → `always`
//   - 执行出错 → `on_error` → `always`
func (f Flow) EdgeCandidates(status StepStatus, causedByError bool) []When {
	switch {
	case status == StepPassed:
		return []When{WhenPassed, WhenAlways}
	case causedByError:
		return []When{WhenOnError, WhenAlways}
	default:
		return []When{WhenFailed, WhenAlways}
	}
}

// NextWith 按候选次序找第一条存在的边。
//
// 返回 false 表示没有可走的边：此时该节点是流程的终点。
func (f Flow) NextWith(nodeID string, cands ...When) (string, bool) {
	for _, w := range cands {
		for _, e := range f.Edges {
			if e.From == nodeID && e.WhenOrDefault() == w {
				return e.To, true
			}
		}
	}
	return "", false
}

// Next 按落点选下一条边（`continue` 策略下的候选次序）。
//
// 执行引擎走的是 `EdgeCandidates` + `NextWith`：它知道本次的出错策略，
// 而本方法给"只想按落点问一句"的调用方（含测试）留一个不带策略的入口。
func (f Flow) Next(nodeID string, status StepStatus, causedByError bool) (string, bool) {
	return f.NextWith(nodeID, f.EdgeCandidates(status, causedByError)...)
}

// ---------- 引用解析 ----------

// Env 引用解析的环境：`input` 是入口数据，其余键是已完成节点的输出。
//
// **入口数据用 `input`，不用 `payload`**：流程里写的是 `${input.case_id}`，
// 多套一层会让每段配置都变成 `${input.payload.case_id}`。
type Env map[string]any

// ResolveRefs 递归解析值里的 `${...}` 引用。
//
// 两条判据：
//  1. **整串就是一个引用时保留原类型**（`${collect.rows}` 解析出的是切片，不是字符串）；
//     引用嵌在文本里时才做字符串替换
//  2. **解析不出来即报错**，不许留空串或 nil 让它"看起来配置过了"——
//     一个静默变空的引用会让下游拿着空值继续跑，而那是最难发现的一类错
func ResolveRefs(v any, env Env) (any, error) {
	switch x := v.(type) {
	case string:
		return resolveString(x, env)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			got, err := ResolveRefs(item, env)
			if err != nil {
				return nil, err
			}
			out[k] = got
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(x))
		for _, item := range x {
			got, err := ResolveRefs(item, env)
			if err != nil {
				return nil, err
			}
			out = append(out, got)
		}
		return out, nil
	case []string:
		out := make([]any, 0, len(x))
		for _, item := range x {
			got, err := ResolveRefs(item, env)
			if err != nil {
				return nil, err
			}
			out = append(out, got)
		}
		return out, nil
	}
	return v, nil
}

// resolveString 解析一个字符串里的引用。
func resolveString(s string, env Env) (any, error) {
	if whole, ok := wholeRef(s); ok {
		return lookupPath(whole, env)
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		start := strings.Index(s[i:], "${")
		if start < 0 {
			b.WriteString(s[i:])
			break
		}
		start += i
		end := strings.Index(s[start:], "}")
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		end += start
		b.WriteString(s[i:start])
		got, err := lookupPath(s[start+2:end], env)
		if err != nil {
			return nil, err
		}
		switch g := got.(type) {
		case string:
			b.WriteString(g)
		case nil:
			// 引用解出来是 nil 时写空串：嵌在文本里的引用没有"保留类型"这一说。
		default:
			b.WriteString(compact(got))
		}
		i = end + 1
	}
	return b.String(), nil
}

// wholeRef 判断整串是不是一个引用，并返回其路径。
func wholeRef(s string) (string, bool) {
	if !strings.HasPrefix(s, "${") || !strings.HasSuffix(s, "}") || len(s) < 4 {
		return "", false
	}
	inner := s[2 : len(s)-1]
	if strings.Contains(inner, "${") {
		return "", false
	}
	return inner, true
}

// lookupPath 按 `a.b.c` 的路径取值；**取不到即报错**。
func lookupPath(path string, env Env) (any, error) {
	parts := strings.Split(path, ".")
	if len(parts) == 0 || parts[0] == "" {
		return nil, errors.Wrap(ErrNodeConfig.Code, "引用非法：${"+path+"}", nil)
	}
	cur, ok := env[parts[0]]
	if !ok {
		return nil, errors.Wrap(ErrNodeConfig.Code,
			"引用 ${"+path+"} 指向了不存在的来源 "+parts[0], nil)
	}
	for _, p := range parts[1:] {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, errors.Wrap(ErrNodeConfig.Code,
				"引用 ${"+path+"} 的 "+p+" 不是对象字段", nil)
		}
		cur, ok = m[p]
		if !ok {
			return nil, errors.Wrap(ErrNodeConfig.Code,
				"引用 ${"+path+"} 在来源里取不到 "+p, nil)
		}
	}
	return cur, nil
}

// compact 把非字符串值拼进文本时的紧凑表示（只服务可读性，不参与判定）。
func compact(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	}
	return ""
}
