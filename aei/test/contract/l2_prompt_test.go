package contract

import (
	"context"
	"errors"
	"strings"
	"testing"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	prm "github.com/aei/aei/internal/llm/prompter/contract"
	"github.com/aei/aei/internal/llm/prompter/impl/render"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

// fakeRepo 模板仓库替身（C11 侧）：可设定"前 N 次瞬时失败"与"不存在"。
type fakeRepo struct {
	tpl      prm.Template
	notFound bool
	failures int
	calls    int
	lastRef  prm.TemplateRef
}

func (f *fakeRepo) Load(_ context.Context, ref prm.TemplateRef) (prm.Template, error) {
	f.calls++
	f.lastRef = ref
	if f.failures > 0 {
		f.failures--
		return prm.Template{}, errors.New("模板仓库暂时不可用")
	}
	if f.notFound {
		return prm.Template{}, errors.New("模板不存在")
	}
	return f.tpl, nil
}

// ---------- 造数工具 ----------

func tplBasic() prm.Template {
	return prm.Template{
		Ref:     prm.TemplateRef{Name: "legal/complaint_civil", Version: "4.2"},
		Version: "4.2",
		Messages: []prm.Message{
			{Role: prm.RoleSystem, Content: "你是法律顾问，围绕 {{question}} 作答。"},
			{Role: prm.RoleUser, Content: "已知事实：{{facts}}\n\n对话历史：\n{{context.messages}}"},
		},
		Variables: []prm.VariableSpec{
			{Name: "question", Required: true},
			{Name: "facts", Required: true},
			{Name: "context.messages", Required: true},
		},
	}
}

func ctxBasic() ctxm.Context {
	return ctxm.Context{
		SessionID: "s-1",
		Messages: []ctxm.Message{
			{Role: ctxm.RoleUser, Content: "我想解除合同"},
			{Role: ctxm.RoleAssistant, Content: "请说明签约时间"},
		},
		Injected: []ctxm.Injected{
			{SourceRef: "mem-1", Content: "第二十四条：违约方应赔偿损失", Type: ctxm.SourceMemory},
		},
		TokenUsed:   120,
		TokenBudget: 1000,
	}
}

func newAssembler(t *testing.T, repo prm.TemplateRepo, mem *metrics.Mem) *render.Service {
	t.Helper()
	if mem == nil {
		mem = metrics.NewMem()
	}
	return render.New(render.WithRegistry(mem), render.WithTemplateRepo(repo))
}

func wantPrmCode(t *testing.T, err error, want string) *aierrors.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际为 nil", want)
	}
	ae, ok := aierrors.As(err)
	if !ok {
		t.Fatalf("不是 AEI 错误：%v", err)
	}
	if string(ae.Code) != want {
		t.Fatalf("错误码不符：期望 %s，实际 %s（%v）", want, ae.Code, err)
	}
	return ae
}

// TestContractPromptAssemblerC4 逐条断言 C04 契约卡（5.16）的硬语义。
func TestContractPromptAssemblerC4(t *testing.T) {
	t.Run("template_ref 解析：name@version 写法冻结", func(t *testing.T) {
		ref, err := prm.ParseTemplateRef("legal/complaint_civil@4.2")
		if err != nil {
			t.Fatalf("解析失败：%v", err)
		}
		if ref.Name != "legal/complaint_civil" || ref.Version != "4.2" {
			t.Fatalf("解析结果不符：%+v", ref)
		}
		if ref.String() != "legal/complaint_civil@4.2" {
			t.Fatalf("String 还原不符：%s", ref.String())
		}
		if !ref.Specified() {
			t.Fatal("显式指定版本时 Specified 应为 true")
		}
	})

	t.Run("template_ref 解析：省略版本与 latest 等价", func(t *testing.T) {
		r1, err := prm.ParseTemplateRef("legal/complaint_civil")
		if err != nil || r1.Version != "" || r1.Specified() {
			t.Fatalf("省略版本解析不符：%+v err=%v", r1, err)
		}
		r2, err := prm.ParseTemplateRef("legal/complaint_civil@latest")
		if err != nil || r2.Version != prm.VersionLatest || r2.Specified() {
			t.Fatalf("latest 解析不符：%+v err=%v", r2, err)
		}
	})

	t.Run("template_ref 非法：空串／多个 @／版本为空／版本非点分数字", func(t *testing.T) {
		cases := []struct{ name, ref string }{
			{"空串", ""},
			{"多个 @", "a@b@c"},
			{"@ 后无版本", "legal/x@"},
			{"版本非点分数字", "legal/x@v4"},
			{"模板名为空", "@4.2"},
		}
		for _, c := range cases {
			if _, err := prm.ParseTemplateRef(c.ref); err == nil {
				t.Fatalf("%s 应判非法，实际通过：%q", c.name, c.ref)
			} else {
				wantPrmCode(t, err, "PRM-400-001")
			}
		}
	})

	t.Run("装配成功：变量全部替换且模板版本可查", func(t *testing.T) {
		mem := metrics.NewMem()
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, mem)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables: map[string]string{
				"question": "合同解除的后果",
				"facts":    "甲方逾期 30 天未付款",
			},
		})
		if err != nil {
			t.Fatalf("装配失败：%v", err)
		}
		if p.TemplateVersion != "4.2" {
			t.Fatalf("模板版本不可查：期望 4.2，实际 %q", p.TemplateVersion)
		}
		if len(p.Messages) != 2 {
			t.Fatalf("消息条数不符：%d", len(p.Messages))
		}
		if !strings.Contains(p.Messages[0].Content, "合同解除的后果") ||
			!strings.Contains(p.Messages[1].Content, "甲方逾期 30 天未付款") {
			t.Fatalf("变量未替换：%+v", p.Messages)
		}
		for i, m := range p.Messages {
			if strings.Contains(m.Content, "{{") || strings.Contains(m.Content, "}}") {
				t.Fatalf("第 %d 条仍有占位符残留：%s", i+1, m.Content)
			}
			if m.Tokens <= 0 {
				t.Fatalf("第 %d 条未估算 token", i+1)
			}
		}
		if got := mem.Snapshot()[prm.MetricAssembleTotal]; got != 1 {
			t.Fatalf("assemble_total 应为 1，实际 %v", got)
		}
		if got := mem.Snapshot()[prm.MetricTemplateVersionTot]; got != 1 {
			t.Fatalf("template_version_total 应为 1，实际 %v", got)
		}
	})

	t.Run("内置变量 context.messages 由上下文自动填充，无需调用方给值", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		if err != nil {
			t.Fatalf("装配失败：%v", err)
		}
		last := p.Messages[len(p.Messages)-1].Content
		if !strings.Contains(last, "user: 我想解除合同") ||
			!strings.Contains(last, "assistant: 请说明签约时间") {
			t.Fatalf("内置变量未正确渲染对话历史：%s", last)
		}
	})

	t.Run("内置变量 context.injected 填充并带来源标识（可溯源）", func(t *testing.T) {
		tpl := prm.Template{
			Ref:       prm.TemplateRef{Name: "qa/basic", Version: "1.0"},
			Version:   "1.0",
			Messages:  []prm.Message{{Role: prm.RoleUser, Content: "依据：\n{{context.injected}}"}},
			Variables: []prm.VariableSpec{{Name: "context.injected", Required: true}},
		}
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "qa/basic@1.0",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		if err != nil {
			t.Fatalf("装配失败：%v", err)
		}
		if !strings.Contains(p.Messages[0].Content, "[mem-1] 第二十四条：违约方应赔偿损失") {
			t.Fatalf("注入内容缺少来源标识：%s", p.Messages[0].Content)
		}
	})

	t.Run("变量缺失：全量回带清单，绝不静默保留占位符", func(t *testing.T) {
		mem := metrics.NewMem()
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, mem)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{}, // question 与 facts 都缺
		})
		ae := wantPrmCode(t, err, "PRM-422-002")
		if len(p.MissingVariables) != 2 {
			t.Fatalf("缺失清单不全（应一次回带全部）：%+v", p.MissingVariables)
		}
		if p.MissingVariables[0] != "facts" || p.MissingVariables[1] != "question" {
			t.Fatalf("缺失清单应确定排序：%+v", p.MissingVariables)
		}
		det, _ := ae.Details["missing_variables"].([]string)
		if len(det) != 2 {
			t.Fatalf("details.missing_variables 缺失：%+v", ae.Details)
		}
		if len(p.Messages) != 0 {
			t.Fatal("变量缺失时不得产出提示词消息")
		}
		if got := mem.Snapshot()[prm.MetricMissingVarTotal]; got != 1 {
			t.Fatalf("missing_var_total 应为 1，实际 %v", got)
		}
	})

	t.Run("正文引用但未声明的变量按必填处理", func(t *testing.T) {
		tpl := tplBasic()
		tpl.Messages = append(tpl.Messages, prm.Message{
			Role: prm.RoleUser, Content: "联系电话：{{phone}}",
		})
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-422-002")
		found := false
		for _, m := range p.MissingVariables {
			if m == "phone" {
				found = true
			}
		}
		if !found {
			t.Fatalf("未声明但被引用的 phone 应记入缺失：%+v", p.MissingVariables)
		}
	})

	t.Run("非必填变量无值时用缺省值，不报错", func(t *testing.T) {
		tpl := prm.Template{
			Ref:       prm.TemplateRef{Name: "qa/basic", Version: "1.0"},
			Version:   "1.0",
			Messages:  []prm.Message{{Role: prm.RoleUser, Content: "语气：{{tone}}"}},
			Variables: []prm.VariableSpec{{Name: "tone", Default: "正式"}},
		}
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "qa/basic@1.0",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		if err != nil {
			t.Fatalf("缺省值应生效：%v", err)
		}
		if p.Messages[0].Content != "语气：正式" {
			t.Fatalf("缺省值未生效：%s", p.Messages[0].Content)
		}
	})

	t.Run("必填变量不得被缺省值顶替", func(t *testing.T) {
		tpl := prm.Template{
			Ref:      prm.TemplateRef{Name: "qa/basic", Version: "1.0"},
			Version:  "1.0",
			Messages: []prm.Message{{Role: prm.RoleUser, Content: "当事人：{{party}}"}},
			Variables: []prm.VariableSpec{
				{Name: "party", Required: true, Default: "甲方"},
			},
		}
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "qa/basic@1.0",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		wantPrmCode(t, err, "PRM-422-002")
	})

	t.Run("占位符带空白也能替换，不留残留", func(t *testing.T) {
		tpl := prm.Template{
			Ref:       prm.TemplateRef{Name: "qa/basic", Version: "1.0"},
			Version:   "1.0",
			Messages:  []prm.Message{{Role: prm.RoleUser, Content: "主题：{{ topic }}／{{topic}}"}},
			Variables: []prm.VariableSpec{{Name: "topic", Required: true}},
		}
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "qa/basic@1.0",
			Context:     ctxBasic(),
			Variables:   map[string]string{"topic": "违约金"},
		})
		if err != nil {
			t.Fatalf("装配失败：%v", err)
		}
		if p.Messages[0].Content != "主题：违约金／违约金" {
			t.Fatalf("带空白的占位符未替换：%s", p.Messages[0].Content)
		}
	})

	t.Run("模板不存在：阻断本次生成，不做降级拼装", func(t *testing.T) {
		repo := &fakeRepo{notFound: true}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/not_exist@1.0",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		wantPrmCode(t, err, "PRM-400-001")
		if len(p.Messages) != 0 {
			t.Fatal("模板不可用时不得产出任何消息（绝不降级拼装）")
		}
	})

	t.Run("模板读取失败重试 1 次：第二次成功即成功", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic(), failures: 1}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		if err != nil {
			t.Fatalf("重试后应成功：%v", err)
		}
		if repo.calls != 2 {
			t.Fatalf("模板读取应重试 1 次（共 2 次调用），实际 %d", repo.calls)
		}
	})

	t.Run("模板读取重试后仍失败：阻断且只重试 1 次", func(t *testing.T) {
		repo := &fakeRepo{failures: 5}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		wantPrmCode(t, err, "PRM-400-001")
		if repo.calls != 2 {
			t.Fatalf("只应重试 1 次（共 2 次调用），实际 %d", repo.calls)
		}
	})

	t.Run("模板仓库未装配：一律阻断", func(t *testing.T) {
		s := render.New(render.WithRegistry(metrics.NewMem()))
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		})
		wantPrmCode(t, err, "PRM-400-001")
	})

	t.Run("请求版本与实际加载版本不一致：按版本非法阻断", func(t *testing.T) {
		tpl := tplBasic()
		tpl.Version = "4.1" // 仓库只拿得出 4.1
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-400-001")
	})

	t.Run("约束冲突：禁用角色", func(t *testing.T) {
		tpl := tplBasic()
		tpl.Messages = append(tpl.Messages, prm.Message{Role: prm.RoleTool, Content: "工具结果"})
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Constraints: []prm.Constraint{{Kind: prm.ConstraintForbidRole, Value: "tool"}},
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-409-003")
	})

	t.Run("约束冲突：禁用变量（声明与引用都算）", func(t *testing.T) {
		tpl := tplBasic()
		tpl.Variables = append(tpl.Variables, prm.VariableSpec{Name: "id_card", Required: false})
		repo := &fakeRepo{tpl: tpl}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Constraints: []prm.Constraint{{Kind: prm.ConstraintForbidVariable, Value: "id_card"}},
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-409-003")
	})

	t.Run("约束冲突：消息条数超上限", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Constraints: []prm.Constraint{{Kind: prm.ConstraintMaxMessages, Value: "1"}},
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-409-003")
	})

	t.Run("约束写法非法：入参错误不是冲突", func(t *testing.T) {
		for _, c := range []prm.Constraint{
			{Kind: "bogus", Value: "x"},
			{Kind: prm.ConstraintMaxMessages, Value: "abc"},
			{Kind: prm.ConstraintForbidRole, Value: "wizard"},
			{Kind: prm.ConstraintForbidVariable, Value: ""},
		} {
			repo := &fakeRepo{tpl: tplBasic()}
			s := newAssembler(t, repo, nil)
			_, err := s.Assemble(context.Background(), prm.AssembleRequest{
				TemplateRef: "legal/complaint_civil@4.2",
				Context:     ctxBasic(),
				Constraints: []prm.Constraint{c},
				Variables:   map[string]string{"question": "q", "facts": "f"},
			})
			wantPrmCode(t, err, "PRM-400-004")
		}
	})

	t.Run("context 未提供：入参非法", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		_, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		wantPrmCode(t, err, "PRM-400-004")
	})

	t.Run("DryRun 走同一条渲染路径，只返回不发送", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		req := prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{"question": "q", "facts": "f"},
		}
		full, err := s.Assemble(context.Background(), req)
		if err != nil {
			t.Fatalf("装配失败：%v", err)
		}
		dry, err := s.DryRun(context.Background(), req)
		if err != nil {
			t.Fatalf("试跑失败：%v", err)
		}
		if !dry.DryRun {
			t.Fatal("DryRun 结果必须标记 dry_run=true")
		}
		if full.DryRun {
			t.Fatal("Assemble 结果不应标记 dry_run")
		}
		if len(dry.Messages) != len(full.Messages) ||
			dry.Messages[0].Content != full.Messages[0].Content ||
			dry.Messages[1].Content != full.Messages[1].Content {
			t.Fatal("DryRun 与 Assemble 必须走同一条渲染路径，内容应一致")
		}
	})

	t.Run("上下文不完整时给出告警但不阻断", func(t *testing.T) {
		c := ctxBasic()
		c.Partial = true
		c.Truncated = true
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     c,
			Variables:   map[string]string{"question": "q", "facts": "f"},
		})
		if err != nil {
			t.Fatalf("partial/truncated 不应阻断：%v", err)
		}
		joined := strings.Join(p.Warnings, "|")
		if !strings.Contains(joined, "partial") || !strings.Contains(joined, "truncated") {
			t.Fatalf("缺少上下文不完整告警：%+v", p.Warnings)
		}
	})

	t.Run("多余变量只告警不报错", func(t *testing.T) {
		repo := &fakeRepo{tpl: tplBasic()}
		s := newAssembler(t, repo, nil)
		p, err := s.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables: map[string]string{
				"question": "q", "facts": "f", "unused": "x",
			},
		})
		if err != nil {
			t.Fatalf("多余变量不应报错：%v", err)
		}
		joined := strings.Join(p.Warnings, "|")
		if !strings.Contains(joined, "unused") {
			t.Fatalf("缺少多余变量告警：%+v", p.Warnings)
		}
	})

	t.Run("健康态：仓库未装配降级，装配后健康，失败后降级", func(t *testing.T) {
		s := render.New(render.WithRegistry(metrics.NewMem()))
		if got := s.Health().Status; got != health.Degraded {
			t.Fatalf("仓库未装配应为 degraded，实际 %v", got)
		}
		repo := &fakeRepo{tpl: tplBasic()}
		s2 := newAssembler(t, repo, nil)
		if got := s2.Health().Status; got != health.Healthy {
			t.Fatalf("装配后应为 healthy，实际 %v", got)
		}
		if _, err := s2.Assemble(context.Background(), prm.AssembleRequest{
			TemplateRef: "legal/complaint_civil@4.2",
			Context:     ctxBasic(),
			Variables:   map[string]string{},
		}); err == nil {
			t.Fatal("缺变量应失败")
		}
		if got := s2.Health().Status; got != health.Degraded {
			t.Fatalf("最近一次失败后应为 degraded，实际 %v", got)
		}
	})
}
