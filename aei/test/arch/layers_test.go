// Package arch 用 AST 扫描静态校验编译期依赖方向。
//
// 依据设计文档 5.2.1「组件分层与开发顺序」与 6.4.1「组件化规则」：
//  1. **编译期只向下**——任一组件的编译期接口依赖只能指向比它更低的层；
//     同层之间互相调用必须走接口契约，不得直接持有对方的实现类型
//  2. **组件间只依赖契约**——禁止直接引用其他组件的 `impl`
//
// 本测试把这两条变成 CI 门禁：违反即失败。
package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// layer 是 5.2.1 分层表中的层号，L0 最低。
type layer int

const (
	infra layer = -1 // 平台层与装配层：所有组件都可依赖
	l0    layer = 0
	l1    layer = 1
	l2    layer = 2
	l3    layer = 3
	l4    layer = 4
	l5    layer = 5
)

// componentLayer 是 5.2.1 分层表的代码化。新增组件必须在此登记，
// 否则本测试会因"未知组件"失败——这是防止漏登记的手段。
var componentLayer = map[string]layer{
	// L0 底座层（8）
	"internal/governance/audit":        l0, // C21
	"internal/governance/isolation":    l0, // C22
	"internal/governance/iam":          l0, // C26
	"internal/governance/tenant":       l0, // C27
	"internal/governance/localization": l0, // C29
	"internal/storage/rdbms":           l0, // C23
	"internal/storage/cache":           l0, // C24
	"internal/storage/object":          l0, // C25

	// L1 治理与可信层（5）
	"internal/governance/decisionchain": l1, // C19
	"internal/governance/vault":         l1, // C20
	"internal/governance/masking":       l1, // C28
	"internal/execution/signoff":        l1, // 旧C36
	"internal/execution/configversion":  l1, // 旧C38

	// L2 基础能力层（25）——待实现，先登记以便后续组件落地即受门禁约束
	"internal/llm":       l2,
	"internal/ml":        l2,
	"internal/expertise": l2,
	"internal/input":     l2,
	"internal/document":  l2,
	"internal/runtime":   l2,

	// internal/llm 下已落地的组件细化登记（componentOf 取最长前缀，细化优先）。
	// **C04/C05 按 5.2.1 归 L3 领域能力层**，与 L2 的 C01/C02/C03/C06 不同层，
	// 因此 C04 引用 C03 的 contract 是"向下"，合规。
	"internal/llm/gateway":    l2, // C01
	"internal/llm/router":     l2, // C02
	"internal/llm/contextmgr": l2, // C03
	"internal/llm/safety":     l2, // C06
	"internal/llm/prompter":   l3, // C04
	"internal/llm/parser":     l3, // C05

	// internal/expertise 下已落地的组件细化登记。
	// **C09 / C10 按 5.2.1 归 L3 领域能力层**，与 L2 的 C08 / C11 不同层，
	// 因此 C10 引用 C11、C01 的 contract 是"向下"，合规。
	"internal/expertise/rawexp":     l2, // C08
	"internal/expertise/pkgrepo":    l2, // C11
	"internal/expertise/distiller":  l3, // C09
	"internal/expertise/manager":    l3, // C07
	"internal/expertise/evaluator":  l3, // C10
	"internal/expertise/trigger":    l3, // C12
	"internal/expertise/editor":     l3, // C13
	"internal/execution/ruleengine": l3, // 旧C26
	"internal/execution/clamp":      l3, // 旧C28
	"internal/execution/template":   l3, // 旧C29
	"internal/input/scheduler":      l3, // 旧C24
	// 旧C73 传感器接入管理。它整体归 L2（与 `internal/input` 兜底同层），
	// 细化登记的理由不是"免得判错层"，而是**让它在门禁里有名字**：
	// 只靠前缀兜底时，报错信息里只会出现 `internal/input`，谁也不知道是哪个组件越了界。
	"internal/input/sensor":      l2, // 旧C73
	"internal/input/sampler":     l2, // 旧C74（落地；与旧C73 同层，只依赖对方的 contract）
	"internal/ml/modelsvcrouter": l3, // 旧C8

	// C17 按 5.2.1 归 L4 执行与协调层。**必须细化到子目录**：
	// `internal/runtime` 整体登记为 L2（C18 记忆组件），不细化的话 C17
	// 会被兜底的 L2 吞掉，于是它引用 C07（L3）的契约会被误判成"向上依赖"。
	"internal/runtime/agentruntime": l4, // C17

	// 旧C51 同样按 5.2.1 归 L4。**必须细化到子目录**：`internal/runtime`
	// 整体登记为 L2（C18 记忆组件），不细化 旧C51 就会被兜底成 L2。
	// 与 C17 不同的是，旧C51 目前只向下依赖（C26 / C21 都在 L0），
	// 因此"少了这条登记"当下**不会**让门禁变红——这条登记防的是以后：
	// 一旦有 L2 / L3 组件想去 import 旧C51 的契约，只在这一条存在时才会被判成向上依赖。
	"internal/runtime/toolregistry": l4, // 旧C51

	// 旧C52 同样按 5.2.1 归 L4。**必须细化到子目录**，理由与 旧C51 一致：
	// 不细化就会被 `internal/runtime` 的 L2 兜底吞掉。
	// 与 旧C51 不同的是，旧C52 装配时**要接同层的 C17**（执行端口），
	// 因此这条登记不只是"防以后"——它让"L4 之间编译期不得互赖"这条
	// 在 旧C52 身上真的成立（接线走 `boot` 的端口投影）。
	"internal/runtime/triggersvc": l4, // 旧C52

	// 旧C54 同样按 5.2.1 归 L4。**必须细化到子目录**，理由与 旧C51 / 旧C52 一致：
	// 不细化就会被 `internal/runtime` 的 L2 兜底吞掉。
	// 本组件与 旧C51 在**运行期互相依赖**（旧C51 是容器、旧C54 是内容），
	// 这条登记让"两者编译期不互赖"成为一件被门禁守住的事——
	// 接线全部走 `boot` 的端口投影（`skRegistry` 与 `rtSkills`）。
	"internal/runtime/skillsvc":          l4, // 旧C54
	"internal/execution/docchannel":      l4, // 旧C30
	"internal/execution/idempotency":     l4, // 旧C34
	"internal/execution/devicechannel":   l4, // 旧C32
	"internal/execution/softwarechannel": l4, // 旧C33
	"internal/execution/humanchannel":    l4, // 旧C31
	"internal/execution/receipts":        l4, // 旧C35
	"internal/execution/dryrun":          l4, // 旧C59
	"internal/execution/configagent":     l4, // 旧C37

	// 旧C65 按 5.2.1 归 L4 执行与协调层。**必须细化到子目录**：
	// `internal/interaction` 整体登记为 L5（C14—旧C49 交付与呈现），不细化的话
	// 旧C65 会被 L5 兜底吞掉，于是它引用 旧C31（L4）的契约会被误判成"向上依赖"，
	// 而实际上 L4 同层之间**允许**互相依赖对方的 `contract` 子包。
	// 这条登记让"L4 之间编译期不得依赖 impl"在 旧C65 身上真的成立——
	// 旧C31 / 旧C35 的接线全部走 `boot` 的端口投影。
	"internal/interaction/notifysvc": l4, // 旧C65

	// L3 领域能力层（12）与 L4/L5：按模块目录整体登记，细化到子目录后替换
	"internal/execution":   l3,
	"internal/interaction": l5,

	// C30—C33（交付与资产管理）整体登记为 L5。**必须细化到模块目录**，
	// 理由与 `internal/interaction` 一致：不登记就会落到默认层，
	// 于是 C30 引用 C23 / C20 / C26（全在 L0）时反而被当成向上依赖。
	//
	// 这一条同时守住了 6.1 的「单二进制硬约束」在交付域的落点：
	// C30 只依赖平台与 L0 契约，任何"顺手 import 一个 L3 组件"的写法
	// 都会在这里变红
	"internal/delivery": l5,
}

// componentOf 把包目录映射到它所属的组件目录。
func componentOf(pkgDir string) (string, bool) {
	best := ""
	found := false
	for prefix := range componentLayer {
		if pkgDir == prefix || strings.HasPrefix(pkgDir, prefix+"/") {
			if len(prefix) > len(best) {
				best = prefix
				found = true
			}
		}
	}
	return best, found
}

func TestDependencyDirection(t *testing.T) {
	root := repoRoot(t)
	var violations []string

	err := filepath.Walk(filepath.Join(root, "internal"), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("解析失败 %s: %v", path, err)
			return nil
		}
		srcComp, srcIsComp := componentOf(rel)
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			const mod = "github.com/aei/aei/"
			if !strings.HasPrefix(p, mod) {
				continue
			}
			target := strings.TrimPrefix(p, mod)
			// 平台层与装配层：谁都可以依赖（boot 除外，见下）。
			if strings.HasPrefix(target, "internal/platform/") {
				continue
			}
			// 组件不得反向依赖装配层。
			if strings.HasPrefix(target, "internal/boot") {
				if srcIsComp {
					violations = append(violations, rel+" -> "+target+"：组件不得依赖装配层 boot")
				}
				continue
			}
			// 装配层是唯一被允许实例化 impl 的地方——它的职责就是"选实现并连线"。
			// 组件之间仍然禁止互相引用 impl，这条豁免不适用于任何组件包。
			if rel == "internal/boot" {
				continue
			}
			tgtComp, tgtIsComp := componentOf(target)
			if !tgtIsComp {
				violations = append(violations, rel+" -> "+target+"：目标包未登记层级，请补录 componentLayer")
				continue
			}
			// 规则 2：禁止 import 其他组件的 impl。
			if strings.Contains(target, "/impl") && srcComp != tgtComp {
				violations = append(violations, rel+" -> "+target+"：禁止直接引用其他组件的 impl（6.4.1）")
				continue
			}
			if srcComp == tgtComp {
				continue // 同一组件内部自由
			}
			if !srcIsComp {
				continue
			}
			// 规则 1：只允许向下；同层只允许依赖对方的 contract 子包。
			srcL, tgtL := componentLayer[srcComp], componentLayer[tgtComp]
			isContract := strings.HasSuffix(target, "/contract") || strings.Contains(target, "/contract/")
			switch {
			case tgtL < srcL:
				// 向下，允许
			case tgtL == srcL && isContract:
				// 同层走契约，允许
			case tgtL == srcL:
				violations = append(violations, rel+" -> "+target+
					"：同层依赖必须走对方的 contract 子包（5.2.1）")
			default:
				violations = append(violations, rel+" -> "+target+
					"：编译期依赖只可向下（源 L"+itoa(int(srcL))+" → 目标 L"+itoa(int(tgtL))+"）")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历失败：%v", err)
	}
	if len(violations) > 0 {
		for _, v := range violations {
			t.Error("依赖方向违规：" + v)
		}
	}
}

// TestNoCgoImport 保证免 cgo 硬要求：业务代码不得出现 import "C"。
func TestNoCgoImport(t *testing.T) {
	root := repoRoot(t)
	err := filepath.Walk(filepath.Join(root, "internal"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			return nil
		}
		for _, imp := range f.Imports {
			if strings.Trim(imp.Path.Value, `"`) == "C" {
				t.Errorf("发现 cgo 依赖（6.11.4：make build 必须能在 CGO_ENABLED=0 下完成）：%s", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历失败：%v", err)
	}
}

// TestMigrationPairs 校验每个迁移都有配对的回滚脚本。
func TestMigrationPairs(t *testing.T) {
	root := repoRoot(t)
	for _, dialect := range []string{"sqlite", "postgres"} {
		dir := filepath.Join(root, "migrations", dialect)
		ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if len(ups) == 0 {
			t.Errorf("%s：没有任何迁移脚本", dialect)
			continue
		}
		for _, up := range ups {
			down := strings.TrimSuffix(up, ".up.sql") + ".down.sql"
			if _, err := os.Stat(down); err != nil {
				t.Errorf("迁移缺少回滚脚本（必须配 .down.sql）：%s", filepath.Base(up))
			}
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("未找到 go.mod")
	return ""
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

var _ = ast.Print
