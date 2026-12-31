package contract

import (
	"strconv"
	"strings"
)

// OpTruncated 差异条数超限的标记（不是 JSON Patch 的 op，
// 刻意用一个不可能是 op 的名字，免得被当成可应用的改动）。
const OpTruncated = "truncated"

// DiffContent 对比两份包内容的差异。
//
// 差异用 **JSON Patch 的形态**表达（`add` / `remove` / `replace`），
// 是为了让"看差异的人"和"做改动的人"读同一种结构——
// 复用同一套路径坐标，就不会出现"报告里说的是 A、改的时候改到 B"。
//
// 超过 `MaxDiffChanges` 时截断，并在末尾追加一条 `truncated` 标记：
// 静默截断会让"只看到前十条差异"的人以为那就是全部。
func DiffContent(before, after PackageContent) ([]Change, error) {
	a, err := ToDoc(before)
	if err != nil {
		return nil, err
	}
	b, err := ToDoc(after)
	if err != nil {
		return nil, err
	}
	var out []Change
	diffValue("", a, b, &out)
	if len(out) > MaxDiffChanges {
		rest := len(out) - MaxDiffChanges
		out = append(out[:MaxDiffChanges], Change{
			Op:    OpTruncated,
			Path:  "",
			After: rest,
		})
	}
	return out, nil
}

// diffValue 递归对比两个值；路径为空表示根。
func diffValue(path string, a, b any, out *[]Change) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, Change{Op: OpReplace, Path: pathOrRoot(path), Before: a, After: b})
			return
		}
		// 只在一侧出现的键，整棵子树算一处差异——
		// 逐层展开会把它拆成几十条，反而看不出"这一整块是新增的"。
		for _, k := range unionKeys(x, y) {
			p := path + "/" + escapeToken(k)
			va, inA := x[k]
			vb, inB := y[k]
			switch {
			case !inB:
				*out = append(*out, Change{Op: OpRemove, Path: p, Before: va})
			case !inA:
				*out = append(*out, Change{Op: OpAdd, Path: p, After: vb})
			default:
				diffValue(p, va, vb, out)
			}
		}
		return

	case []any:
		y, ok := b.([]any)
		if !ok {
			*out = append(*out, Change{Op: OpReplace, Path: pathOrRoot(path), Before: a, After: b})
			return
		}
		// 按**下标**逐个比，不做内容匹配：
		// `[a,b]` 与 `[b,a]` 若按内容配对会被判成"没变化"，
		// 而顺序在 `rules` 与 `triggers` 里是有含义的。
		n := len(x)
		if len(y) > n {
			n = len(y)
		}
		for i := 0; i < n; i++ {
			p := path + "/" + strconv.Itoa(i)
			switch {
			case i >= len(y):
				*out = append(*out, Change{Op: OpRemove, Path: p, Before: x[i]})
			case i >= len(x):
				*out = append(*out, Change{Op: OpAdd, Path: p, After: y[i]})
			default:
				diffValue(p, x[i], y[i], out)
			}
		}
		return
	}

	if !deepEqual(a, b) {
		*out = append(*out, Change{Op: OpReplace, Path: pathOrRoot(path), Before: a, After: b})
	}
}

// unionKeys 两侧键的并集（**按字典序**，保证差异顺序稳定）。
func unionKeys(a, b map[string]any) []string {
	seen := map[string]bool{}
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range b {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// escapeToken JSON Pointer 转义（`~`→`~0`、`/`→`~1`，顺序同解析相反）。
func escapeToken(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	return strings.ReplaceAll(s, "/", "~1")
}

// pathOrRoot 空路径表示为 `/`（RFC 6901 的整文档指针）。
func pathOrRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}
