package contract

// 契约面冻结门禁。
//
// 为什么要有这一件：面测试此前是**手工写**的（`TestContractServiceSurface` 那种，
// 用 `reflect` 冻结 `Service` 的方法数与入参个数），全库 73 个契约包里只有五处这么写。
// 手工的规则必然漏：新增一个契约方法时，谁会想起来去补一个别处的 `want` map？
// 于是「加了方法、契约卡没改、面测试也没改」这种三方错位就没有任何一件门禁拦得住——
// 错码顺排问题正是这么漏出去的。
//
// 这一件换了个做法：不靠自觉，靠源码。把 `internal/**/contract` 下所有**导出接口的方法签名**
// 与**导出结构体的字段名与类型**摊平成一个可排序的文本清单，跟签入的
// `surface_golden.txt` 逐行比对。任何方法增删、参数个数变化、字段改名、字段类型变化
// （比如 `Index int` 改成 `Index *int` 这种「看着没动、语义全变」的改法）都会让门禁变红，
// 并在报错里直接给出差集——改契约的人必须显式跑一次 `-update` 把清单签进去，
// 顺手把 5.x 的契约卡跟上。**「必须显式做一次」就是这一件的全部价值**：它把
// 「契约面变了」从一个可能被忘掉的动作，变成一个不做就过不去的动作。
//
// 只取接口 + 结构体是有意的：错误码有各自的顺排用例（如 `TestContractErrorCodes`），
// 常量表有各自的阈值用例，这两类已有专门判据，这里重复冻结只会带来改一处忘一处。

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

var updateSurface = flag.Bool("update-surface", false,
	"重签契约面清单（surface_golden.txt）。只在确认契约变更是有意的时候用。")

const surfaceGoldenName = "surface_golden.txt"

// surfaceLines 把整个仓的契约面摊平成排序后的文本行。
//
// 行格式：
//
//	<包路径>|<接口或结构体名>|<成员表达式>
//
// 用 `|` 分隔，成员的参数类型里的 `,` 与空格都不会跟分隔符打架。
func surfaceLines(t *testing.T, root string) []string {
	t.Helper()
	dirs, err := contractDirs(root)
	if err != nil {
		t.Fatalf("扫契约包失败：%v", err)
	}
	// 74 是当前组件数。少一个就说明路径解析或目录结构变了——这时清单会「静悄悄地变小」，
	// 比对照样通过，门禁却已经不覆盖那个包了。宁可在这里红。
	// 73 = 72 + 旧C73；74 = 73 + 旧C74。
	// 这个数**必须跟着组件数走**：它红了不一定是有人加了包没登记，
	// 也可能是这里没跟上——两种情况都要人看一眼。
	if len(dirs) != 33 {
		t.Fatalf("契约包数 = %d，期望 33（Lite 保留的契约包总数；清单会漏包，先查目录结构或 root 定位）", len(dirs))
	}
	var lines []string
	for _, dir := range dirs {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			t.Fatalf("相对路径失败 %s：%v", dir, err)
		}
		pkg := filepath.ToSlash(rel)
		lines = append(lines, pkgLines(t, pkg, dir)...)
	}
	sort.Strings(lines)
	return lines
}

// contractDirs 列出所有 `internal/**/contract` 目录。
func contractDirs(root string) ([]string, error) {
	var dirs []string
	internal := filepath.Join(root, "internal")
	err := filepath.Walk(internal, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() && info.Name() == "contract" {
			dirs = append(dirs, path)
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	return dirs, nil
}

// pkgLines 摊平单个契约包。
func pkgLines(t *testing.T, pkg, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s 失败：%v", dir, err)
	}
	fset := token.NewFileSet()
	var out []string
	for _, ent := range ents {
		name := ent.Name()
		// 只取生产代码：测试文件里的辅助类型不是契约面。
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("解析 %s 失败：%v", name, err)
		}
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !ast.IsExported(ts.Name.Name) {
					continue
				}
				switch ty := ts.Type.(type) {
				case *ast.InterfaceType:
					out = append(out, interfaceLines(fset, pkg, ts.Name.Name, ty)...)
				case *ast.StructType:
					out = append(out, structLines(fset, pkg, ts.Name.Name, ty)...)
				}
			}
		}
	}
	return out
}

// interfaceLines 摊平一个接口：每个方法的入参类型、返回值类型逐个列出。
func interfaceLines(fset *token.FileSet, pkg, name string, ity *ast.InterfaceType) []string {
	var out []string
	if ity.Methods == nil {
		return out
	}
	for _, m := range ity.Methods.List {
		if len(m.Names) == 0 {
			// 内嵌接口：记下内嵌的是谁。内嵌方自己的成员在本包里另有行，
			// 跨包内嵌的那一方由它自己的包负责。
			out = append(out, pkg+"|"+name+"|embed "+renderType(fset, m.Type))
			continue
		}
		for _, n := range m.Names {
			if !ast.IsExported(n.Name) {
				continue
			}
			ft, ok := m.Type.(*ast.FuncType)
			if !ok {
				out = append(out, pkg+"|"+name+"|"+n.Name+" "+renderType(fset, m.Type))
				continue
			}
			out = append(out, pkg+"|"+name+"|"+n.Name+"("+fieldList(fset, ft.Params)+") ("+fieldList(fset, ft.Results)+")")
		}
	}
	return out
}

// structLines 摊平一个结构体：字段名 + 字段类型。
//
// 字段类型必须一起冻：`Index int` → `Index *int` 是一行只差两个字符的改动，
// 但前者「没有这个数」与后者「有这个数、值为零」在调用方看来是两件事
func structLines(fset *token.FileSet, pkg, name string, sty *ast.StructType) []string {
	var out []string
	if sty.Fields == nil {
		return out
	}
	for _, f := range sty.Fields.List {
		if len(f.Names) == 0 {
			out = append(out, pkg+"|"+name+"|embed "+renderType(fset, f.Type))
			continue
		}
		for _, n := range f.Names {
			if !ast.IsExported(n.Name) {
				continue
			}
			out = append(out, pkg+"|"+name+"|"+n.Name+" "+renderType(fset, f.Type))
		}
	}
	return out
}

// fieldList 把参数/返回值列表摊成 `a T, b U` 的形式；只有类型没有名字的按位置编号，
// 这样「把某个无名参数改成有名」也算契约面变化（对调用方无影响，但对实现者是指令）。
func fieldList(fset *token.FileSet, fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	var parts []string
	idx := 0
	for _, f := range fl.List {
		t := renderType(fset, f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, fmt.Sprintf("#%d %s", idx, t))
			idx++
			continue
		}
		for _, n := range f.Names {
			parts = append(parts, n.Name+" "+t)
			idx++
		}
	}
	return strings.Join(parts, ", ")
}

// renderType 把类型表达式打成单行文本。
func renderType(fset *token.FileSet, e ast.Expr) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, e); err != nil {
		return "<unrenderable>"
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

// moduleRoot 从本测试源文件位置向上找 go.mod。
//
// 不用工作目录：`cover.py` 是直接跑 `-c` 落盘的二进制，工作目录不一定是包目录。
func moduleRoot(t *testing.T) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("取不到本测试源文件位置")
	}
	dir := filepath.Dir(here)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("向上找不到 go.mod")
		}
		dir = parent
	}
}

// TestContractSurfaceFrozen 契约面与签入的清单逐行一致。
func TestContractSurfaceFrozen(t *testing.T) {
	root := moduleRoot(t)
	got := surfaceLines(t, root)
	goldenPath := filepath.Join(root, "test", "contract", surfaceGoldenName)

	if *updateSurface {
		if err := os.WriteFile(goldenPath, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatalf("重签失败：%v", err)
		}
		t.Logf("已重签 %s：%d 行", surfaceGoldenName, len(got))
		return
	}

	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("读不到 %s：%v（首次请用 -update-surface 生成）", surfaceGoldenName, err)
	}
	want := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(want) == 1 && want[0] == "" {
		want = nil
	}

	if len(got) == len(want) && strings.Join(got, "\n") == strings.Join(want, "\n") {
		return
	}

	// 报差集而不是整份清单：整份清单几千行，看一眼就滑过去了。
	wantSet := make(map[string]bool, len(want))
	for _, l := range want {
		wantSet[l] = true
	}
	gotSet := make(map[string]bool, len(got))
	for _, l := range got {
		gotSet[l] = true
	}
	var added, removed []string
	for _, l := range got {
		if !wantSet[l] {
			added = append(added, "+ "+l)
		}
	}
	for _, l := range want {
		if !gotSet[l] {
			removed = append(removed, "- "+l)
		}
	}
	t.Fatalf("契约面变了（+%d / -%d 行）。若是有意的，跑 `go test ./test/contract -run TestContractSurfaceFrozen -update-surface` 重签，"+
		"并同步 5.x 的契约卡；若不是有意的，说明改了不该改的东西。\n新增：\n%s\n消失：\n%s",
		len(added), len(removed), strings.Join(added, "\n"), strings.Join(removed, "\n"))
}

// TestContractSurfaceNotVacuous 清单不能是空的。
//
// 空清单与全等清单在字符串比较里长得一模一样（都是「比完了相等」）。
// 这一条单独把「有没有真扫到东西」拎出来判，免得路径解析坏掉那天门禁装成绿的。
func TestContractSurfaceNotVacuous(t *testing.T) {
	root := moduleRoot(t)
	lines := surfaceLines(t, root)
	if len(lines) < 400 {
		t.Fatalf("契约面清单只有 %d 行，明显没扫全（73 个包、当前 ~千行量级）", len(lines))
	}
	ifaces := 0
	for _, l := range lines {
		if strings.Contains(l, "|") {
			ifaces++
		}
	}
	if ifaces == 0 {
		t.Fatal("一行都没扫到")
	}
}
