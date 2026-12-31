package contract

import (
	"encoding/json"
	"strings"

	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
)

// 支持的 patch 操作。
const (
	OpAdd     = "add"
	OpRemove  = "remove"
	OpReplace = "replace"
	OpTest    = "test"
)

// ParsePointer 解析 JSON Pointer（RFC 6901）为 token 序列。
//
// 转义按 RFC 6901：`~1` → `/`、`~0` → `~`，且**必须先解 `~1` 再解 `~0`**——
// 反过来会把 `~01` 先解成 `/` 再解一次 `~0`，得到错的 token。
func ParsePointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if p[0] != '/' {
		return nil, errors.New(ErrPatchInvalid.Code,
			"JSON Pointer 必须以 / 开头或为空："+p)
	}
	raw := strings.Split(p[1:], "/")
	toks := make([]string, 0, len(raw))
	for _, r := range raw {
		r = strings.ReplaceAll(r, "~1", "/")
		r = strings.ReplaceAll(r, "~0", "~")
		toks = append(toks, r)
	}
	return toks, nil
}

// ValidatePatch 校验 patch 的语法层（不涉及内容）。
//
// 四类问题都在这里拦下：op 不支持、Pointer 写不出来、
// 该带 value 的没带、**指向整个文档**（那等于重建包，属于"发布新包"而不是"改动"）。
func ValidatePatch(ops []PatchOp) error {
	if len(ops) == 0 {
		return errors.New(ErrPatchInvalid.Code, "patch 不能为空")
	}
	if len(ops) > MaxPatchOps {
		return errors.New(ErrPatchInvalid.Code,
			"patch 条数超过上限 "+itoa(MaxPatchOps)+"："+itoa(len(ops)))
	}
	for i, op := range ops {
		switch op.Op {
		case OpAdd, OpRemove, OpReplace, OpTest:
		default:
			return errors.New(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 不支持的 op："+op.Op+
					"（只支持 add / remove / replace / test；move 与 copy 需要 from 字段，不在本契约的输入 Schema 内）")
		}
		if _, err := ParsePointer(op.Path); err != nil {
			return errors.Wrap(ErrPatchInvalid.Code, "patch["+itoa(i)+"] 的 path 非法", err)
		}
		if op.Op == OpRemove {
			continue // remove 的 value 按 RFC 6902 忽略
		}
		if op.Value == nil {
			return errors.New(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 的 "+op.Op+" 必须给出 value")
		}
		if op.Path == "" && op.Op != OpTest {
			return errors.New(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 指向整个包；整体替换请改用发布新包")
		}
	}
	return nil
}

// PatchPaths 收集 patch 命中的顶层字段（去噪后用于受治理判定）。
//
// 去重是因为判定只关心"动到了哪几个顶层字段"——
// 同一个字段下改十处和改一处，结论完全一样。
func PatchPaths(ops []PatchOp) []string {
	var out []string
	for _, op := range ops {
		t := TopSegment(op.Path)
		if t == "" {
			t = "(root)"
		}
		dup := false
		for _, x := range out {
			if x == t {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, t)
		}
	}
	return out
}

// ApplyPatch 把 patch 应用到文档上（**整批原子**：副本上应用、成功才提交）。
//
// 传入的 `doc` 必须是"JSON 原生"形态（map[string]any / []any / float64 /
// string / bool / nil），实现层用 `ToDoc` 得到它；
// 否则类型断言会到处落空，而那种失败很难从报错里看出根因。
//
// 中途任何一条失败，`doc` **一个字节都不动**：
// 「改了一半」的文档比整体失败更难处理——调用方拿到 error 时不知道
// 哪些改动已经生效，重试也不是、放弃也不是。
func ApplyPatch(doc map[string]any, ops []PatchOp) error {
	if err := ValidatePatch(ops); err != nil {
		return err
	}
	shadow, ok := deepCopyValue(doc).(map[string]any)
	if !ok {
		return errors.New(ErrPatchInvalid.Code, "文档必须是 map[string]any")
	}
	// 全部 op 在副本上跑完且无一失败，才把结果就地提交回调用方的 map
	// （引用不变，调用方手里的指针继续有效）。
	if err := applyOps(shadow, ops); err != nil {
		return err
	}
	for k := range doc {
		delete(doc, k)
	}
	for k, v := range shadow {
		doc[k] = v
	}
	return nil
}

// applyOps 把一批 op 顺序应用到 doc 上（调用方保证已在副本上）。
func applyOps(doc map[string]any, ops []PatchOp) error {
	norm := make([]PatchOp, 0, len(ops))
	for _, op := range ops {
		if op.Value != nil {
			nv, err := normalizeValue(op.Value)
			if err != nil {
				return err
			}
			op.Value = nv
		}
		norm = append(norm, op)
	}
	ops = norm
	for i, op := range ops {
		toks, err := ParsePointer(op.Path)
		if err != nil {
			return err
		}
		if len(toks) == 0 {
			// 整文档：只有 test 能走到这里（其余已在 ValidatePatch 被拒）。
			if !deepEqual(doc, op.Value) {
				return errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的 test 不成立（整包比对不符）")
			}
			continue
		}
		last := toks[len(toks)-1]
		if len(toks) == 1 {
			// 根上的字段：doc 自己是容器，改完不必回写。
			if _, err := applyContainer(doc, last, op, op.Path, i); err != nil {
				return err
			}
			continue
		}
		grand, err := walk(doc, toks[:len(toks)-2])
		if err != nil {
			return errors.Wrap(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 的路径不可达："+op.Path, err)
		}
		key := toks[len(toks)-2]
		container, err := childOf(grand, key)
		if err != nil {
			return errors.Wrap(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 的路径不可达："+op.Path, err)
		}
		next, err := applyContainer(container, last, op, op.Path, i)
		if err != nil {
			return err
		}
		// **切片必须回写**：append 可能重新分配底层数组，
		// 不回写的话上层拿到的还是旧头，表现就是"改了没生效"。
		if err := setChild(grand, key, next); err != nil {
			return errors.Wrap(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 无法回写："+op.Path, err)
		}
	}
	return nil
}

// deepCopyValue 深拷贝 JSON 原生值——整批 patch 原子性的基础：
// 副本上应用、成功才提交，失败时调用方的文档一个字节都不动。
func deepCopyValue(v any) any {
	switch cur := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(cur))
		for k, x := range cur {
			out[k] = deepCopyValue(x)
		}
		return out
	case []any:
		out := make([]any, len(cur))
		for i, x := range cur {
			out[i] = deepCopyValue(x)
		}
		return out
	default:
		return v
	}
}

// applyContainer 在容器（map 或 slice）上执行一条 op，返回**可能换了新的**容器。
func applyContainer(container any, key string, op PatchOp, path string, i int) (any, error) {
	switch cur := container.(type) {
	case map[string]any:
		switch op.Op {
		case OpAdd:
			cur[key] = op.Value
		case OpReplace:
			if _, ok := cur[key]; !ok {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的 replace 目标不存在："+path)
			}
			cur[key] = op.Value
		case OpRemove:
			if _, ok := cur[key]; !ok {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的 remove 目标不存在："+path)
			}
			delete(cur, key)
		case OpTest:
			if !deepEqual(cur[key], op.Value) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的 test 不成立："+path)
			}
		}
		return cur, nil

	case []any:
		if key == "-" && op.Op != OpAdd {
			return nil, errors.New(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 的 `-` 只用于 add："+path)
		}
		idx, ok := arrayIndex(key, len(cur))
		if !ok {
			return nil, errors.New(ErrPatchInvalid.Code,
				"patch["+itoa(i)+"] 的数组下标非法："+path)
		}
		switch op.Op {
		case OpAdd:
			if idx > len(cur) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的下标越界："+path)
			}
			out := make([]any, 0, len(cur)+1)
			out = append(out, cur[:idx]...)
			out = append(out, op.Value)
			out = append(out, cur[idx:]...)
			return out, nil
		case OpReplace:
			if idx >= len(cur) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的下标越界："+path)
			}
			cur[idx] = op.Value
		case OpRemove:
			if idx >= len(cur) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的下标越界："+path)
			}
			return append(cur[:idx], cur[idx+1:]...), nil
		case OpTest:
			if idx >= len(cur) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的下标越界："+path)
			}
			if !deepEqual(cur[idx], op.Value) {
				return nil, errors.New(ErrPatchInvalid.Code,
					"patch["+itoa(i)+"] 的 test 不成立："+path)
			}
		}
		return cur, nil
	}
	return nil, errors.New(ErrPatchInvalid.Code,
		"patch["+itoa(i)+"] 的父节点不是容器："+path)
}

// walk 按 token 序列走到指定节点。
func walk(doc any, toks []string) (any, error) {
	cur := doc
	for _, t := range toks {
		next, err := childOf(cur, t)
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// childOf 取容器内的子节点。
func childOf(node any, key string) (any, error) {
	switch n := node.(type) {
	case map[string]any:
		v, ok := n[key]
		if !ok {
			return nil, errors.New(ErrPatchInvalid.Code, "路径不存在："+key)
		}
		return v, nil
	case []any:
		idx, ok := arrayIndex(key, len(n))
		if !ok || idx >= len(n) {
			return nil, errors.New(ErrPatchInvalid.Code, "数组下标越界："+key)
		}
		return n[idx], nil
	}
	return nil, errors.New(ErrPatchInvalid.Code, "路径上的节点不是容器："+key)
}

// setChild 把子节点写回容器。
func setChild(node any, key string, v any) error {
	switch n := node.(type) {
	case map[string]any:
		n[key] = v
		return nil
	case []any:
		idx, ok := arrayIndex(key, len(n))
		if !ok || idx >= len(n) {
			return errors.New(ErrPatchInvalid.Code, "数组下标越界："+key)
		}
		n[idx] = v
		return nil
	}
	return errors.New(ErrPatchInvalid.Code, "路径上的节点不是容器："+key)
}

// arrayIndex 解析数组下标；`-` 表示末尾（仅 add 有意义）。
func arrayIndex(tok string, n int) (int, bool) {
	if tok == "-" {
		return n, true
	}
	if tok == "" {
		return 0, false
	}
	if len(tok) > 1 && tok[0] == '0' {
		return 0, false // 前导零不允许（RFC 6901）
	}
	v := 0
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, false
		}
		v = v*10 + int(tok[i]-'0')
	}
	return v, true
}

// deepEqual 深度比较（只处理 JSON 原生的六种形态）。
func deepEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if !deepEqual(v, y[k]) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !deepEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// ToDoc 把任意值转成 JSON 原生形态的文档（canonical → 解码）。
//
// 走 `canonical` 而不是直接断言：结构体里的 `float64` 与用户写进 patch 的 `int`
// 不是同一个类型，不先在边界上做一次往返归一，
// 后面的每一次比较都要靠猜类型。
func ToDoc(v any) (map[string]any, error) {
	b, err := canonical.Bytes(v)
	if err != nil {
		return nil, errors.Wrap(ErrPatchInvalid.Code, "内容无法序列化", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, errors.Wrap(ErrPatchInvalid.Code, "内容不是对象", err)
	}
	return doc, nil
}

// normalizeValue 把值归一到 JSON 原生形态。
//
// 为什么必须做：调用方（含 UI 与脚本）写进 patch 的 `1` 是 `int`，
// 而内容经 ToDoc 之后同一个数是 `float64`。不归一就直接比，
// 每一次 `test` 都会因为类型不同而失败，而报错只会说"test 不成立"——
// 看不出是值不同还是类型不同。
func normalizeValue(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, errors.Wrap(ErrPatchInvalid.Code, "value 无法序列化", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, errors.Wrap(ErrPatchInvalid.Code, "value 不是合法 JSON 值", err)
	}
	return out, nil
}

// FromDoc 把文档还原成结构体。
func FromDoc(doc map[string]any, out any) error {
	b, err := json.Marshal(doc)
	if err != nil {
		return errors.Wrap(ErrPatchInvalid.Code, "内容无法序列化", err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return errors.Wrap(ErrPatchInvalid.Code, "改动后的内容不合法", err)
	}
	return nil
}
