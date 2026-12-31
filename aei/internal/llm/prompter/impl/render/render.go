// Package render 是 C04 提示词装配器的默认实现（模板加载 + 变量替换 + 冲突校验）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **变量缺失一律报错，绝不静默保留占位符**——缺失变量**全量收集后一次性回带**
//     （不早退），错误 details 与 Prompt.MissingVariables 都带完整清单；
//     渲染完成后再扫一遍残留 `{{...}}`，有残留即失败
//  2. **模板不可用时阻断本次生成**——读取失败重试 1 次仍失败即报错，
//     **不做降级拼装**（绝不拿别的内容凑一个提示词出来）
//  3. **实际加载的模板版本可查**——Prompt.TemplateVersion 恒为确定版本；
//     请求指定了版本而仓库返回别的版本，按版本非法阻断
//  4. **DryRun 与 Assemble 走同一条渲染路径**，只是不把结果发往 C01
//
// 模板来自 C11 专业技能包仓库（TemplateRepo 端口）；骨架阶段不直接依赖 C07。
package render

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"sync"

	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	prm "github.com/aei/aei/internal/llm/prompter/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// varRefRe 匹配 `{{name}}`（允许内部空白）。
var varRefRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\}\}`)

// residualRe 匹配任意残留占位符——**渲染后必须为空**。
var residualRe = regexp.MustCompile(`\{\{[^{}]*\}\}`)

// Service 提示词装配器实现。
type Service struct {
	mu sync.Mutex

	repo prm.TemplateRepo

	reg           metrics.Registry
	assembleTot   metrics.Counter
	missingVarTot metrics.Counter
	tmplVerTot    metrics.Counter

	// lastFail 最近一次失败原因，供健康态回带。
	lastFail string
}

// Option 配置装配器。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithTemplateRepo 注入模板仓库（C11 侧）。
func WithTemplateRepo(r prm.TemplateRepo) Option { return func(s *Service) { s.repo = r } }

// New 构造装配器。
func New(opts ...Option) *Service {
	s := &Service{}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.assembleTot = s.reg.Counter(prm.MetricAssembleTotal)
	s.missingVarTot = s.reg.Counter(prm.MetricMissingVarTotal)
	s.tmplVerTot = s.reg.Counter(prm.MetricTemplateVersionTot)
	return s
}

// Assemble 装配最终提示词。
func (s *Service) Assemble(ctx context.Context, req prm.AssembleRequest) (prm.Prompt, error) {
	return s.assemble(ctx, req, false)
}

// DryRun 与 Assemble 走同一条渲染路径，只是不把结果发往 C01。
func (s *Service) DryRun(ctx context.Context, req prm.AssembleRequest) (prm.Prompt, error) {
	return s.assemble(ctx, req, true)
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := []health.Check{{
		Name: "template_repo",
		Status: func() health.Status {
			if s.repo == nil {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.repo == nil {
				return "模板仓库未装配：无法加载模板（装配一律阻断）"
			}
			return "已装配"
		}(),
	}}
	checks = append(checks, health.Check{
		Name: "last_assemble",
		Status: func() health.Status {
			if s.lastFail != "" {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.lastFail != "" {
				return "最近一次失败：" + s.lastFail
			}
			return "无失败"
		}(),
	})
	return health.Aggregate(prm.Component, checks...)
}

// ---------- 内部实现 ----------

func (s *Service) assemble(ctx context.Context, req prm.AssembleRequest, dry bool) (prm.Prompt, error) {
	// ① 模板引用解析（`name@version` 冻结写法）。
	ref, err := prm.ParseTemplateRef(req.TemplateRef)
	if err != nil {
		return prm.Prompt{}, s.failed(err)
	}
	// ② 约束先校验——约束本身写法非法不是"冲突"，是入参非法。
	for _, c := range req.Constraints {
		if verr := c.Validate(); verr != nil {
			return prm.Prompt{}, s.failed(verr)
		}
	}
	// ③ context 必填（C03 产出）。
	if isZeroContext(req.Context) {
		return prm.Prompt{}, s.failed(errors.Wrap(prm.ErrBadInput.Code,
			"context 未提供：C03 上下文为必填入参", nil))
	}

	// ④ 加载模板：**失败重试 1 次**，仍失败即阻断，绝不降级拼装。
	tpl, err := s.loadTemplate(ctx, ref)
	if err != nil {
		return prm.Prompt{}, s.failed(err)
	}
	if verr := tpl.Validate(); verr != nil {
		return prm.Prompt{}, s.failed(verr)
	}
	if ref.Specified() && tpl.Version != ref.Version {
		return prm.Prompt{}, s.failed(errors.Wrap(prm.ErrBadTemplate.Code,
			"模板版本不匹配：请求 "+ref.Version+"，实际加载 "+tpl.Version, nil))
	}

	// ⑤ 模板与约束冲突——在渲染之前判定，避免白干。
	refs := referencedVars(tpl.Messages)
	if cerr := checkConstraints(tpl, req.Constraints, refs); cerr != nil {
		return prm.Prompt{}, s.failed(cerr)
	}

	// ⑥ 变量解析：**缺失全量收集**，不早退。
	values, missing, varWarnings := resolveVars(tpl, req, refs)
	if len(missing) > 0 {
		s.missingVarTot.Inc()
		msg := "必填变量缺失（" + prm.Itoa(len(missing)) + " 个）：" + strings.Join(missing, "、")
		e := errors.Wrap(prm.ErrMissingVars.Code, msg, nil)
		e.Details = map[string]any{"missing_variables": missing}
		s.setLastFail(msg)
		// 失败也回带已解析出的部分，便于调用方一次看清缺了什么。
		return prm.Prompt{
			Ref:              prm.TemplateRef{Name: tpl.Ref.Name, Version: tpl.Version},
			TemplateVersion:  tpl.Version,
			MissingVariables: missing,
			Warnings:         varWarnings,
			DryRun:           dry,
		}, e
	}

	// ⑦ 渲染 + 残留兜底。
	msgs := renderMessages(tpl.Messages, values)
	for i, m := range msgs {
		if residualRe.MatchString(m.Content) {
			msg := "第 " + prm.Itoa(i+1) + " 条消息仍残留未替换的占位符：" +
				strings.Join(residualRe.FindAllString(m.Content, 3), "、")
			return prm.Prompt{}, s.failed(errors.Wrap(prm.ErrMissingVars.Code, msg, nil))
		}
	}

	warnings := append([]string{}, varWarnings...)
	if req.Context.Partial {
		warnings = append(warnings, "上下文为部分可用（partial）：注入内容可能不完整，置信度需下调")
	}
	if req.Context.Truncated {
		warnings = append(warnings, "上下文已被裁剪（truncated）：中间历史可能缺失")
	}

	s.assembleTot.Inc()
	s.tmplVerTot.Inc() // 版本明细写入审计与日志，指标只记次数
	s.setLastFail("")

	total := 0
	for _, m := range msgs {
		total += m.Tokens
	}
	return prm.Prompt{
		Ref:             prm.TemplateRef{Name: tpl.Ref.Name, Version: tpl.Version},
		TemplateVersion: tpl.Version,
		Messages:        msgs,
		Warnings:        warnings,
		TokenEstimate:   total,
		DryRun:          dry,
	}, nil
}

func (s *Service) failed(err error) error {
	if err != nil {
		s.setLastFail(err.Error())
	}
	return err
}

func (s *Service) setLastFail(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFail = reason
}

// loadTemplate 模板读取：失败重试 1 次（契约明确），仍失败即阻断。
func (s *Service) loadTemplate(ctx context.Context, ref prm.TemplateRef) (prm.Template, error) {
	s.mu.Lock()
	repo := s.repo
	s.mu.Unlock()
	if repo == nil {
		return prm.Template{}, errors.Wrap(prm.ErrBadTemplate.Code,
			"模板仓库未装配，无法加载模板（阻断本次生成，不做降级拼装）", nil)
	}
	var last error
	for i := 0; i <= prm.MaxTemplateLoadRetries; i++ {
		tpl, err := repo.Load(ctx, ref)
		if err == nil {
			return tpl, nil
		}
		last = err
	}
	return prm.Template{}, errors.Wrap(prm.ErrBadTemplate.Code,
		"模板不存在、版本非法或仓库不可用："+ref.String(), last)
}

// isZeroContext 判定 C03 上下文是否为空壳。
func isZeroContext(c ctxm.Context) bool {
	return c.SessionID == "" && len(c.Messages) == 0 && len(c.Injected) == 0
}

// referencedVars 扫出模板正文引用到的变量名（去重、排序）。
func referencedVars(msgs []prm.Message) []string {
	seen := map[string]bool{}
	for _, m := range msgs {
		for _, sub := range varRefRe.FindAllStringSubmatch(m.Content, -1) {
			seen[sub[1]] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// resolveVars 解析变量取值，返回（取值表, 缺失清单, 告警清单）。
//
// 判定顺序：内置变量（由 C03 上下文自动填充）→ 调用方给的取值 → 声明的缺省值
// → 仍无值且必填则记入缺失。**必填变量不得用缺省值顶替**。
func resolveVars(tpl prm.Template, req prm.AssembleRequest, refs []string) (map[string]string, []string, []string) {
	needed := map[string]bool{}
	required := map[string]bool{}
	defaults := map[string]string{}
	for _, v := range tpl.Variables {
		needed[v.Name] = true
		if v.Required {
			required[v.Name] = true
		} else if v.Default != "" {
			defaults[v.Name] = v.Default
		}
	}
	// 正文里引用了但模板没声明——按必填处理，绝不因为没声明就漏掉。
	for _, name := range refs {
		if !needed[name] {
			needed[name] = true
			required[name] = true
		}
	}

	names := make([]string, 0, len(needed))
	for k := range needed {
		names = append(names, k)
	}
	sort.Strings(names)

	values := map[string]string{}
	var missing []string
	for _, name := range names {
		switch {
		case prm.IsBuiltinVariable(name):
			values[name] = renderBuiltin(name, req.Context)
		default:
			if v, ok := req.Variables[name]; ok && v != "" {
				values[name] = v
				continue
			}
			if d, ok := defaults[name]; ok {
				values[name] = d
				continue
			}
			if required[name] {
				missing = append(missing, name) // **不早退，全量收集**
			}
		}
	}

	// 多余变量不报错，只提示——调用方多给值不构成失败理由。
	var warnings []string
	extra := make([]string, 0)
	for k := range req.Variables {
		if !needed[k] && !prm.IsBuiltinVariable(k) {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		warnings = append(warnings, "模板未使用的变量："+strings.Join(extra, "、"))
	}
	return values, missing, warnings
}

// renderBuiltin 渲染内置变量——注入内容一律带来源标识，**可溯源**。
func renderBuiltin(name string, c ctxm.Context) string {
	var b strings.Builder
	switch name {
	case prm.VarContextMessages:
		for _, m := range c.Messages {
			b.WriteString(string(m.Role))
			b.WriteString(": ")
			b.WriteString(m.Content)
			b.WriteByte('\n')
		}
	case prm.VarContextInjected:
		for _, inj := range c.Injected {
			b.WriteString("[")
			b.WriteString(inj.SourceRef)
			b.WriteString("] ")
			b.WriteString(inj.Content)
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// renderMessages 逐条替换变量并估算 token。
func renderMessages(msgs []prm.Message, values map[string]string) []prm.Message {
	out := make([]prm.Message, 0, len(msgs))
	for _, m := range msgs {
		content := renderContent(m.Content, values)
		out = append(out, prm.Message{Role: m.Role, Content: content, Tokens: estimateTokens(content)})
	}
	return out
}

// renderContent 按 `{{name}}` 精确替换；查不到的原样保留，
// 由调用方的残留扫描判定为失败——**绝不静默留着占位符**。
func renderContent(content string, values map[string]string) string {
	return varRefRe.ReplaceAllStringFunc(content, func(matched string) string {
		sub := varRefRe.FindStringSubmatch(matched)
		if len(sub) < 2 {
			return matched
		}
		if v, ok := values[sub[1]]; ok {
			return v
		}
		return matched
	})
}

// checkConstraints 模板与约束冲突判定——在渲染前完成，避免白干。
func checkConstraints(tpl prm.Template, cs []prm.Constraint, refs []string) error {
	for _, c := range cs {
		switch c.Kind {
		case prm.ConstraintForbidRole:
			for _, m := range tpl.Messages {
				if string(m.Role) == c.Value {
					return errors.Wrap(prm.ErrConflict.Code,
						"模板含被约束禁用的角色 "+c.Value, nil)
				}
			}
		case prm.ConstraintForbidVariable:
			for _, v := range tpl.Variables {
				if v.Name == c.Value {
					return errors.Wrap(prm.ErrConflict.Code,
						"模板声明了被约束禁用的变量 "+c.Value, nil)
				}
			}
			for _, r := range refs {
				if r == c.Value {
					return errors.Wrap(prm.ErrConflict.Code,
						"模板引用了被约束禁用的变量 "+c.Value, nil)
				}
			}
		case prm.ConstraintMaxMessages:
			n, ok := prm.Atoi(c.Value)
			if !ok || n <= 0 {
				return errors.Wrap(prm.ErrBadInput.Code, "max_messages 必须为正整数："+c.Value, nil)
			}
			if len(tpl.Messages) > n {
				return errors.Wrap(prm.ErrConflict.Code,
					"模板消息 "+prm.Itoa(len(tpl.Messages))+" 条，超出约束上限 "+c.Value, nil)
			}
		}
	}
	return nil
}

// estimateTokens token 估算，口径与 C03 一致：中文 1 字 1 token、
// 英文按 4 字符 1 token，取大者。接入真实模型时替换为真实 tokenizer。
func estimateTokens(s string) int {
	runes := 0
	for range s {
		runes++
	}
	by4 := (len(s) + 3) / 4
	if runes > by4 {
		return runes
	}
	return by4
}
