package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	out "github.com/aei/aei/internal/llm/parser/contract"
	"github.com/aei/aei/internal/llm/parser/impl/jsonrepair"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

// fakeRepairer 修正端口替身：返回预设内容，记录被调用次数。
type fakeRepairer struct {
	reply string
	err   error
	calls int
	got   out.RepairRequest
}

func (f *fakeRepairer) Repair(_ context.Context, req out.RepairRequest) (string, error) {
	f.calls++
	f.got = req
	if f.err != nil {
		return "", f.err
	}
	return f.reply, nil
}

func wantOutCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("期望错误，实际为 nil")
	}
	ae, ok := aierrors.As(err)
	if !ok {
		t.Fatalf("不是 AEI 错误：%v", err)
	}
	if string(ae.Code) != want {
		t.Fatalf("错误码不符：期望 %s，实际 %s（%v）", want, ae.Code, err)
	}
}

func jsonSchema(required ...string) out.Schema {
	return out.Schema{
		Type: out.SchemaJSONSchema,
		JSONSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string"},
				"risk":  map[string]any{"type": "string"},
			},
		},
		Required: required,
	}
}

func newParserFixture(opts ...jsonrepair.Option) (*jsonrepair.Service, *metrics.Mem, *fakeRepairer) {
	reg := metrics.NewMem()
	r := &fakeRepairer{}
	base := []jsonrepair.Option{jsonrepair.WithRegistry(reg), jsonrepair.WithRepairer(r)}
	return jsonrepair.New(append(base, opts...)...), reg, r
}

// ---------- 契约测试 ----------

// TestContractParserC5 逐条验证 C05 契约卡的硬语义。
func TestContractParserC5(t *testing.T) {
	ctx := context.Background()

	t.Run("整段是 JSON 直接解析", func(t *testing.T) {
		svc, reg, _ := newParserFixture()
		p, err := svc.Parse(ctx, `{"title":"压力容器检验","risk":"中"}`, jsonSchema("title", "risk"), 0)
		if err != nil || !p.OK {
			t.Fatalf("解析失败：%+v / %v", p, err)
		}
		if p.Data["title"] != "压力容器检验" || p.Data["risk"] != "中" {
			t.Fatalf("数据不符：%+v", p.Data)
		}
		if reg.Snapshot()["aei_parser_parse_total"] != 1 {
			t.Fatal("解析计数不符")
		}
	})

	t.Run("正文包裹 JSON 时正确提取", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		raw := "好的，分析结果如下：\n\n```json\n{\"title\":\"结论\",\"risk\":\"低\"}\n```\n\n希望对你有帮助。"
		p, err := svc.Parse(ctx, raw, jsonSchema("title", "risk"), 0)
		if err != nil || !p.OK {
			t.Fatalf("应从围栏块中提取：%+v / %v", p, err)
		}
		if p.Data["risk"] != "低" {
			t.Fatalf("数据不符：%+v", p.Data)
		}
	})

	t.Run("无围栏时按括号配对提取", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		raw := "我的判断是 {\"title\":\"结果\",\"risk\":\"高\"} 供参考。"
		p, err := svc.Parse(ctx, raw, jsonSchema("title", "risk"), 0)
		if err != nil || !p.OK {
			t.Fatalf("应按括号配对提取：%+v / %v", p, err)
		}
	})

	t.Run("不受仿 JSON 文本误导：多候选需人工介入", func(t *testing.T) {
		svc, reg, r := newParserFixture()
		// 正文里先给了一个"示例"，后面才是真正的结果——两个互不嵌套的顶层对象。
		raw := "参考格式如 {\"title\":\"示例\",\"risk\":\"低\"}。\n本次结果：{\"title\":\"真实结论\",\"risk\":\"高\"}"
		p, err := svc.Parse(ctx, raw, jsonSchema("title", "risk"), 1)
		wantOutCode(t, err, "OUT-422-003")
		if p.OK || !p.Ambiguous {
			t.Fatalf("应判定为受干扰：%+v", p)
		}
		if p.Data != nil {
			t.Fatal("歧义时绝不能给出数据")
		}
		if r.calls != 0 {
			t.Fatal("歧义不应触发修正（再猜一次也还是歧义）")
		}
		if reg.Snapshot()["aei_parser_fail_total"] != 1 {
			t.Fatal("失败必须计数")
		}
	})

	t.Run("字符串内的花括号不干扰配对", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		raw := `{"title":"含 { 与 } 的标题","risk":"低"}`
		p, err := svc.Parse(ctx, raw, jsonSchema("title", "risk"), 0)
		if err != nil || !p.OK {
			t.Fatalf("应正确解析：%+v / %v", p, err)
		}
		if p.Data["title"] != "含 { 与 } 的标题" {
			t.Fatalf("内容被截断：%+v", p.Data)
		}
	})

	t.Run("缺少必需字段即解析失败", func(t *testing.T) {
		svc, _, r := newParserFixture()
		r.reply = `{"title":"补全了","risk":"中"}`
		p, err := svc.Parse(ctx, `{"title":"缺 risk"}`, jsonSchema("title", "risk"), 1)
		if err != nil {
			t.Fatalf("修正后应成功：%v", err)
		}
		if !p.OK || p.RepairsUsed != 1 {
			t.Fatalf("修正结果异常：%+v", p)
		}
		if p.Data["risk"] != "中" {
			t.Fatalf("修正后数据不符：%+v", p.Data)
		}
	})

	t.Run("修正重试最多 1 次", func(t *testing.T) {
		svc, _, r := newParserFixture()
		// 修正端口每次都返回坏内容。
		r.reply = "还是不对"
		_, err := svc.Parse(ctx, "不是 JSON", jsonSchema(), 5) // 故意传超过硬上限
		wantOutCode(t, err, "OUT-422-001")
		if r.calls != out.MaxRepairHard {
			t.Fatalf("修正次数 = %d，硬上限 %d", r.calls, out.MaxRepairHard)
		}
	})

	t.Run("失败绝不返回半成品数据", func(t *testing.T) {
		svc, _, r := newParserFixture()
		r.err = errors.New("模型不可用")
		p, err := svc.Parse(ctx, "不是 JSON", jsonSchema(), 1)
		wantOutCode(t, err, "OUT-422-001")
		if p.OK {
			t.Fatal("失败不得标记成功")
		}
		if p.Data != nil {
			t.Fatal("失败时 Data 必须为 nil（不得返回半成品）")
		}
		if p.Error == "" {
			t.Fatal("必须给出失败原因")
		}
	})

	t.Run("未装配修正端口时只能解析不能修正", func(t *testing.T) {
		svc := jsonrepair.New()
		if svc.Health().Status != health.Degraded {
			t.Fatal("未装配修正端口应为 degraded")
		}
		_, err := svc.Repair(ctx, "坏内容", jsonSchema(), errors.New("解析失败"))
		wantOutCode(t, err, "OUT-422-001")
	})

	t.Run("Repair 显式修正", func(t *testing.T) {
		svc, reg, r := newParserFixture()
		r.reply = `{"title":"修好了","risk":"低"}`
		p, err := svc.Repair(ctx, "坏内容", jsonSchema("title", "risk"), errors.New("不是合法 JSON"))
		if err != nil || !p.OK || p.RepairsUsed != 1 {
			t.Fatalf("显式修正失败：%+v / %v", p, err)
		}
		if !strings.Contains(r.got.Error, "不是合法 JSON") {
			t.Fatalf("失败原因未回传给模型：%+v", r.got)
		}
		if reg.Snapshot()["aei_parser_repair_total"] != 1 {
			t.Fatal("修正必须计数")
		}
	})

	t.Run("schema 非法即 400", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		for _, sc := range []out.Schema{
			{},
			{Type: "yaml"},
			{Type: out.SchemaJSONSchema},
			{Type: out.SchemaFunctionCall},
		} {
			if _, err := svc.Parse(ctx, `{"a":1}`, sc, 0); err == nil {
				t.Fatalf("schema %+v 应被拒绝", sc)
			} else {
				wantOutCode(t, err, "OUT-400-002")
			}
		}
	})

	t.Run("函数调用定义回填函数名", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		sc := out.Schema{
			Type:     out.SchemaFunctionCall,
			Function: out.FunctionDef{Name: "query_spec"},
			Required: []string{"clause"},
		}
		p, err := svc.Parse(ctx, `{"clause":"5.2.1"}`, sc, 0)
		if err != nil || !p.OK {
			t.Fatalf("解析失败：%+v / %v", p, err)
		}
		if p.Data["name"] != "query_spec" {
			t.Fatalf("函数名未回填：%+v", p.Data)
		}
	})

	t.Run("空输入与无结构输入", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		if _, err := svc.Parse(ctx, "   ", jsonSchema(), 0); err == nil {
			t.Fatal("空输入应被拒绝")
		} else {
			wantOutCode(t, err, "OUT-422-001")
		}
		_, err := svc.Parse(ctx, "完全没有结构化内容的一句话。", jsonSchema(), 0)
		wantOutCode(t, err, "OUT-422-001")
	})

	t.Run("健康三态", func(t *testing.T) {
		svc, _, _ := newParserFixture()
		if svc.Health().Status != health.Healthy {
			t.Fatal("装配完成且无失败时应健康")
		}
		if _, err := svc.Parse(ctx, "坏内容", jsonSchema(), 0); err == nil {
			t.Fatal("应失败")
		}
		if svc.Health().Status != health.Degraded {
			t.Fatal("最近一次失败应为 degraded")
		}
	})
}
