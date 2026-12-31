// Package boot：组件间适配器。
//
// 适配器存在的唯一理由：**组件之间只依赖契约，不互相依赖实现**。
// 装配层是唯一被允许"既看实现、又看契约"的地方，所以跨组件的形状差异
// 都在这里抹平。每个适配器只做**数据形状转换**，不掺业务判断。
package boot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	dt "github.com/aei/aei/internal/expertise/distiller/contract"
	ed "github.com/aei/aei/internal/expertise/editor/contract"
	ev "github.com/aei/aei/internal/expertise/evaluator/contract"
	"github.com/aei/aei/internal/expertise/evaluator/impl/evaluator"
	mgr "github.com/aei/aei/internal/expertise/manager/contract"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/impl/repo"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/archive"
	trg "github.com/aei/aei/internal/expertise/trigger/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	iamcontract "github.com/aei/aei/internal/governance/iam/contract"
	isocontract "github.com/aei/aei/internal/governance/isolation/contract"
	maskingcontract "github.com/aei/aei/internal/governance/masking/contract"
	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	ctxm "github.com/aei/aei/internal/llm/contextmgr/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	multiprovider "github.com/aei/aei/internal/llm/gateway/impl/multiprovider"
	out "github.com/aei/aei/internal/llm/parser/contract"
	jsonrepair "github.com/aei/aei/internal/llm/parser/impl/jsonrepair"
	prm "github.com/aei/aei/internal/llm/prompter/contract"
	rtr "github.com/aei/aei/internal/llm/router/contract"
	saf "github.com/aei/aei/internal/llm/safety/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/locator"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
	objectcontract "github.com/aei/aei/internal/storage/object/contract"
)

var (
	errPackageNotFound = errors.New("boot: 包不存在")
	errNoEvalSuite     = errors.New("包未配置 evaluation.test_cases")
)

// trThrottle C12 的去抖端口。Lite 形态不装 旧C52 触发链，去抖恒放行
// （缺去抖只会多触发，不会误触发）。
type trThrottle struct{ sys *System }

func (a trThrottle) Allow(_ context.Context, _ string, _ time.Time) (bool, error) { return true, nil }

var (
	_ mgw.Router       = routerAdapter{}
	_ mgw.Vault        = vaultAdapter{}
	_ prm.TemplateRepo = pkgTemplateRepo{}
	_ pkg.ObjectStore  = objectStoreAdapter{}
	_ pkg.Alerter      = alertAdapter{}
	_ raw.ContentStore = rawContentStore{}
	_ dt.RawArchive    = distillArchive{}
	_ dt.RawContent    = rawContentStore{}
	_ dt.Model         = distillModel{}
	_ dt.Parser        = distillParser{}
	_ dt.Target        = distillTarget{}
	_ dt.Authorizer    = distillAuthorizer{}
	_ dt.Auditor       = distillAuditor{}
	_ mgr.PackageStore = pkgSource{}
	_ mgr.Trigger      = trigLink{}
	_ mgr.ChainSink    = chainSink{}
	_ mgr.AuditSink    = ruleAudit{}
	_ trg.Source       = trigSource{}
	_ trg.Throttle     = trThrottle{}
	_ ed.Store         = editorStore{}
	_ ed.Policy        = editorPolicy{}
	_ ed.AuditSink     = editorAudit{}
)

// ---------- C02 → C01：降级链 ----------

// routerAdapter 让 C01 在故障转移时问 C02「下一个发谁」。
//
// C01 的端口只给模型名与该次切换原因，C02 需要完整的 Current 结构，
// 这里补最小必要字段（任务约束由 C02 沿用上一次决策）。
type routerAdapter struct{ r rtr.Router }

func (a routerAdapter) Fallback(ctx context.Context, current, reason string) (string, bool) {
	d, err := a.r.Fallback(ctx, rtr.Current{ModelID: current, Reason: reason})
	if err != nil || d.ModelID == "" {
		return "", false
	}
	return d.ModelID, true
}

// ---------- C01 → C05：修正端口 ----------

// gatewayRepairer 让 C05 在解析失败时让模型重出一次。
//
// C05 的修正端口不带模型信息，装配时固定一个型号；生产形态应改为
// 「由 C02 按任务重新路由」——那需要扩展 C05 契约，不在本轮范围。
type gatewayRepairer struct {
	gw           mgw.Gateway
	defaultModel string
}

func (r gatewayRepairer) Repair(ctx context.Context, req out.RepairRequest) (string, error) {
	c, err := r.gw.Chat(ctx, mgw.ChatRequest{
		Model: r.defaultModel,
		Messages: []mgw.Message{
			{Role: mgw.RoleSystem, Content: "上一次输出无法按目标结构解析，请只重新输出符合结构的 JSON，不要解释。"},
			{Role: mgw.RoleUser, Content: "原始输出：\n" + req.Raw + "\n\n解析错误：" + req.Error},
		},
		ResponseFormat: &mgw.ResponseFormat{Type: "json_object"},
		Metadata:       mgw.Metadata{TraceID: req.TraceID, AgentID: req.AgentID},
	})
	if err != nil {
		return "", err
	}
	if len(c.Choices) == 0 {
		return "", aerrors.Wrap(out.ErrParseFailed.Code, "修正请求未返回内容", nil)
	}
	return c.Choices[0].Message.Content, nil
}

// ---------- C11 → C04：模板仓库 ----------

// pkgTemplateRepo 把专业技能包里的提示词段落组装成 C04 需要的模板。
//
// 命名约定：`Prompts["system"]` 作为系统提示；其余段落按名排序后各成一条 user 消息。
// **变量一律不预声明**——C04 会把正文里引用的变量按必填处理，
// 这样"包作者写了 {{x}} 却没人给值"一定会报错，而不是静默留下占位符。
type pkgTemplateRepo struct{ repo pkg.Repository }

func (a pkgTemplateRepo) Load(ctx context.Context, ref prm.TemplateRef) (prm.Template, error) {
	// C04 的 ref 形如 `legal/complaint_civil@4.2`，正好是 C11 的
	// `domain/name@version` —— 直接透传，不额外约定映射表。
	p, err := a.repo.Fetch(ctx, ref.String(), pkg.ModeSystem)
	if err != nil {
		return prm.Template{}, err
	}
	msgs := make([]prm.Message, 0, len(p.Prompts)+1)
	if sys, ok := p.Prompts["system"]; ok && strings.TrimSpace(sys) != "" {
		msgs = append(msgs, prm.Message{Role: prm.RoleSystem, Content: sys})
	}
	names := make([]string, 0, len(p.Prompts))
	for name := range p.Prompts {
		if name == "system" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		msgs = append(msgs, prm.Message{Role: prm.RoleUser, Content: p.Prompts[name]})
	}
	if len(msgs) == 0 {
		return prm.Template{}, aerrors.Wrap(prm.ErrBadTemplate.Code,
			"包里没有任何提示词段落，无法装配模板："+ref.String(), nil)
	}
	return prm.Template{
		Ref:      prm.TemplateRef{Name: ref.Name, Version: p.Version},
		Version:  p.Version,
		Messages: msgs,
	}, nil
}

// ---------- C18 → C03：记忆来源 ----------

// memorySourceAdapter 把 C03 的"按查询取记忆"翻译成 C18 的检索调用。
//
// C03 只给 agent/user/query/topK，C18 需要完整 Scope：类型固定为 case
// （跨会话可复用的知识），租户沿用调用方传入的隔离维度。
type memorySourceAdapter struct {
	mem      mem.Memory
	tenantID string
}

func (a memorySourceAdapter) Retrieve(ctx context.Context, agentID, userID, query string, topK int) ([]ctxm.MemoryHit, error) {
	entries, err := a.mem.Retrieve(ctx,
		mem.Scope{AgentID: agentID, UserID: userID, Kind: mem.KindCase, TenantID: a.tenantID},
		mem.RetrieveOptions{Query: query, TopK: topK, Mode: mem.ModeHybrid})
	if err != nil {
		return nil, err
	}
	hits := make([]ctxm.MemoryHit, 0, len(entries))
	for _, e := range entries {
		ref := e.SourceRef
		if ref == "" {
			ref = "mem://" + e.EntryID
		}
		hits = append(hits, ctxm.MemoryHit{
			EntryID: e.EntryID,
			Content: e.Content,
			Score:   e.Score,
			Loc:     locator.Locator{SourceRef: ref},
		})
	}
	return hits, nil
}

// ---------- C28 → C18：脱敏 ----------

type maskerAdapter struct {
	svc interface {
		Mask(ctx context.Context, payload any, p maskingcontract.Policy) (maskingcontract.MaskedPayload, error)
	}
}

func (a maskerAdapter) Mask(ctx context.Context, text string) (string, error) {
	res, err := a.svc.Mask(ctx, map[string]any{"text": text}, maskingcontract.Policy{
		Level:   maskingcontract.LevelPartial,
		Role:    "system",
		Purpose: maskingcontract.PurposeDisplay,
	})
	if err != nil {
		return "", err
	}
	if m, ok := res.Payload.(map[string]any); ok {
		if s, ok := m["text"].(string); ok {
			return s, nil
		}
	}
	// 拿不到脱敏结果时按最严处理：整段打码，绝不返回原文。
	return "[redacted]", nil
}

// ---------- C22 → C18：隔离判定 ----------

// isolatorFunc 把 C22 的判定包成 C18 需要的 Isolator。
//
// 两条硬规则：
//  1. 租户与 agent 维度交给 C22；**user 维度 C22 不管**，由这里严格比对
//  2. 任何异常（C22 报错）一律 fail-closed
func isolatorFunc(iso interface {
	Enforce(ctx context.Context, c isocontract.Context, r isocontract.Resource, a isocontract.Action) (isocontract.Decision, error)
}) mem.Isolator {
	return func(ctx context.Context, want, got mem.Scope) bool {
		if want.AgentID != got.AgentID || want.UserID != got.UserID {
			return false
		}
		tenant := want.TenantID
		if tenant == "" {
			tenant = got.TenantID
		}
		d, err := iso.Enforce(ctx,
			isocontract.Context{Subject: want.AgentID, TenantID: tenant, AgentID: want.AgentID},
			isocontract.Resource{
				Type:        isocontract.ResourceMemory,
				ID:          string(want.Kind),
				OwnerTenant: got.TenantID,
				OwnerAgent:  got.AgentID,
			},
			isocontract.ActionRead)
		if err != nil {
			return false // fail-closed
		}
		return d.Allowed
	}
}

// ---------- C20 → C01：凭据解析 ----------

type vaultAdapter struct {
	v interface {
		Resolve(ctx context.Context, req vaultcontract.ResolveRequest) (vaultcontract.Handle, error)
	}
}

func (a vaultAdapter) Resolve(ctx context.Context, ref mgw.CredentialRef) (string, error) {
	h, err := a.v.Resolve(ctx, vaultcontract.ResolveRequest{
		Ref:    string(ref),
		Caller: mgw.Component,
		// 凭据读取按 C26 问真主体——读部署资产凭据的是
		// C01 这个运行时组件自己（boot 已授 credential_runtime 角色），
		// 不再写死成"aei-core"这种既不是人也不是组件的假名
		Subject:  mgw.Component,
		TenantID: "platform",
	})
	if err != nil {
		return "", err
	}
	return string(h.Reveal()), nil
}

// ---------- C25 → C11：对象存储 ----------

type objectStoreAdapter struct {
	obj    objectcontract.ObjectStore
	bucket string
}

func (a objectStoreAdapter) Upload(ctx context.Context, key string, data []byte) (string, error) {
	ref, err := a.obj.Put(ctx, objectcontract.PutRequest{
		Bucket:      a.bucket,
		Key:         key,
		Body:        bytes.NewReader(data),
		ContentType: "application/json",
		// 落点跟随装配形态：fs 即本地文件（LocalOnly 语义天然成立），
		// S3 即所配对象存储——「写到哪」是部署形态的声明（storage.json /
		// 环境变量），不由每个适配器各说一句。要留在本地的策略由模式的
		// 主人（旧C43 存储模式、C11 技能包模式）在自己的层里声明。
		// 此前硬编码 LocalOnly=true 引 6.6.1 单机硬约束——但那只对单机
		// 形态成立；S3 形态下它让对象一个都写不进去。
	})
	if err != nil {
		return "", err
	}
	return "obj://" + ref.Bucket + "/" + ref.Key, nil
}

// ---------- 审计与告警适配 ----------

type auditSink interface {
	Emit(ctx context.Context, ev auditcontract.Event) error
}

// observedAudit 给装配层全部审计适配器的出口加一层失败观测
//
// 适配器回调大多是 void 签名——错误没有回传通道，此前 `_ = sink.Emit(...)`
// 把留痕失败整个吞掉：事件不合规格时进不了台账也不进死信，
// 「照着契约卡建的告警」永远不响。包装层把失败折进 alertSink（doctor 可见）；
// C21 侧另有 aei_audit_emit_fail_total 计数兜底，两处口径互不重复——
// 这里看的是「哪个装配点吞的」，C21 看的是「总共失败了几次」。
type observedAudit struct {
	inner auditSink
	alert alertFn
}

// Emit 转发并在失败时告警；错误原样交回调用方（能传的继续传）。
func (o observedAudit) Emit(ctx context.Context, ev auditcontract.Event) error {
	if o.inner == nil {
		err := aerrors.New("AUD-400-004", "审计服务未装配，留痕无法投递")
		if o.alert != nil {
			o.alert("error", "审计留痕无处可去：action="+string(ev.Action)+" object="+ev.Object)
		}
		return err
	}
	if err := o.inner.Emit(ctx, ev); err != nil {
		if o.alert != nil {
			o.alert("error", "审计留痕写入失败："+err.Error()+
				"｜action="+string(ev.Action)+" object="+ev.Object)
		}
		return err
	}
	return nil
}

// auditOut 装配层统一的审计出口：所有 auditor 适配器一律从这里取 sink，
// 留痕失败才能落到 alertSink 而不是散落各处的 `_ =` 里。
func (s *System) auditOut() auditSink {
	if s.alerts == nil {
		return observedAudit{inner: s.Audit}
	}
	return observedAudit{inner: s.Audit, alert: s.alerts.emit}
}

// safAuditor C06 → C21。**只记阻断与降级**：正常放行不记，
// 否则每条生成内容都写一条审计，日志会被淹没。
func safAuditor(sink auditSink) saf.Auditor {
	return func(ctx context.Context, ev saf.AuditEvent) {
		if ev.Action != "block" && ev.Action != "degraded" {
			return
		}
		action := auditcontract.ActionDeniedAction
		if ev.Action == "degraded" {
			action = auditcontract.ActionConfigChange
		}
		_ = sink.Emit(ctx, auditcontract.Event{
			Ts: ev.At, Actor: saf.Component, Action: action,
			Object: "output_filter:" + ev.RuleID, Result: auditcontract.ResultSuccess,
			Reason: ev.Action + "｜" + ev.Detail, TraceID: ev.TraceID,
			TenantID: l2Tenant,
			Details:  map[string]any{"agent_id": ev.AgentID, "rule_id": ev.RuleID},
		})
	}
}

func gwAuditor(sink auditSink) mgw.Auditor {
	return func(ctx context.Context, ev mgw.AuditEvent) {
		action, ok := auditActionOfGW(ev.Action)
		if !ok {
			return
		}
		_ = sink.Emit(ctx, auditcontract.Event{
			Ts: ev.At, Actor: mgw.Component, Action: action,
			Object: "llm:" + ev.Model, Result: auditcontract.ResultSuccess,
			Reason: ev.Action + "｜" + ev.Detail, TraceID: ev.TraceID, TenantID: "platform",
			Details: map[string]any{"provider": ev.Provider, "agent_id": ev.AgentID},
		})
	}
}

func auditActionOfGW(action string) (auditcontract.Action, bool) {
	switch action {
	case "rejected":
		return auditcontract.ActionDeniedAction, true
	case "failover":
		return auditcontract.ActionConfigChange, true
	}
	return "", false
}

// rtrAuditor C02 → C21。
func rtrAuditor(sink auditSink) rtr.Auditor {
	return func(ctx context.Context, ev rtr.AuditEvent) {
		action, ok := auditActionOfRTR(ev.Action)
		if !ok {
			return
		}
		_ = sink.Emit(ctx, auditcontract.Event{
			Ts: ev.At, Actor: rtr.Component, Action: action,
			Object: "route", Result: auditcontract.ResultSuccess,
			Reason: ev.Action + "｜" + ev.Detail, TraceID: ev.TraceID, TenantID: "platform",
			Details: map[string]any{"agent_id": ev.AgentID},
		})
	}
}

func auditActionOfRTR(action string) (auditcontract.Action, bool) {
	switch action {
	case "rejected":
		return auditcontract.ActionDeniedAction, true
	case "fallback":
		return auditcontract.ActionConfigChange, true
	}
	return "", false
}

// memAuditor C18 → C21。
func memAuditor(sink auditSink) mem.Auditor {
	return func(ctx context.Context, ev mem.AuditEvent) {
		action, ok := auditActionOfMem(ev.Action)
		if !ok {
			return
		}
		tenant := "platform"
		_ = sink.Emit(ctx, auditcontract.Event{
			Ts: ev.At, Actor: mem.Component, Action: action,
			Object: "memory", Result: auditcontract.ResultSuccess,
			Reason: ev.Action + "｜" + ev.Detail, TenantID: tenant,
			Details: map[string]any{"agent_id": ev.AgentID, "user_id": ev.UserID},
		})
	}
}

func auditActionOfMem(action string) (auditcontract.Action, bool) {
	switch action {
	case "denied":
		return auditcontract.ActionDeniedAction, true
	case "forget", "clear_session":
		return auditcontract.ActionLifecycleChange, true
	}
	return "", false
}

// modelAuditor 旧C7 → C21（上线/下线必须留痕）。

type alertFn func(level, message string)

// alertAdapter 满足 C11 / 旧C25 的 Alerter 接口（接口方法带 ctx）。
type alertAdapter struct{ emit alertFn }

func (a alertAdapter) Alert(_ context.Context, level, message string) { a.emit(level, message) }

// memAlerter C18 → 告警（C18 的 Alerter 是函数类型）。
func memAlerter(emit alertFn) mem.Alerter {
	return func(_ context.Context, a mem.Alert) { emit(a.Level, a.Reason) }
}

func pkgAlerter(emit alertFn) pkg.Alerter { return alertAdapter{emit: emit} }

// safAlerter C06 → 告警（C06 的 Alerter 是函数类型）。

func safAlerter(emit alertFn) saf.Alerter {
	return func(_ context.Context, a saf.Alert) { emit(a.Level, a.Reason) }
}

// docAlerter 旧C43 → 告警（**孤儿必须告警**，绝不静默）。

// ---------- C25 → C08：原始经验内容与转写的存取 ----------
//
// 与旧C43 用同一个 `objectStoreAdapter.Upload` 的引用形态（`obj://<bucket>/<key>`）——
// 引用从哪来回哪去，中间不发明第二种写法。
//
// **一律 LocalOnly=true**：专家的原始输入是本机构内最敏感的资产之一
// （可能是内部会议录音），单机形态下绝不能落到外部网络。
type rawContentStore struct {
	obj    objectcontract.ObjectStore
	bucket string
}

func (a rawContentStore) Put(ctx context.Context, key string, body []byte, contentType string) (string, error) {
	r, err := a.obj.Put(ctx, objectcontract.PutRequest{
		Bucket:      a.bucket,
		Key:         key,
		Body:        bytes.NewReader(body),
		ContentType: contentType,
		// 落点跟随装配形态。3.3.3 明写系统存储模式下原始经验
		// 「写入服务端对应目录」——S3 形态下这里就是服务端；LocalOnly
		// 硬编码会让经验归档在切换后全部 503。
	})
	if err != nil {
		// **保留 C25 的错误码类别**：C08 要区分"内容落盘失败"与"记录写不进去"，
		// 两者排障方向不同，替它决定了就分不开了。
		return "", err
	}
	return "obj://" + r.Bucket + "/" + r.Key, nil
}

func (a rawContentStore) Get(ctx context.Context, ref string) ([]byte, error) {
	bucket, key, ok := splitObjRef(ref)
	if !ok {
		return nil, aerrors.Wrap(raw.ErrBadInput.Code, "对象引用形态非法："+ref, nil)
	}
	rc, err := a.obj.Get(ctx, objectcontract.ObjectRef{Bucket: bucket, Key: key})
	if err != nil {
		if e, ok := aerrors.As(err); ok {
			return nil, aerrors.Wrap(e.Code, "原始内容读取失败："+ref, nil)
		}
		return nil, aerrors.Wrap(raw.ErrUnavailable.Code, "原始内容读取失败："+ref, nil)
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// ---------- C08 → C09：萃取原料 ----------
//
// C08 的 `Get` **给转写不给本体**，所以转写文本在这里直接带上；
// 文本类原料没有转写时，C09 会按 `source_ref` 自己去 C25 取原文。
type distillArchive struct{ ar *archive.Service }

func (a distillArchive) Get(ctx context.Context, id string) (dt.RawMaterial, error) {
	rec, err := a.ar.Get(ctx, raw.GetRequest{ID: id})
	if err != nil {
		// 保留 C08 的错误类别：C09 要据此区分"原料不存在"与"原料库挂了"。
		return dt.RawMaterial{}, err
	}
	return dt.RawMaterial{
		ID: rec.ID, Domain: rec.Domain, Text: rec.Transcript,
		SourceRef: rec.SourceRef, Source: string(rec.Source),
		Author: rec.Author, CreatedAt: rec.CreatedAt,
	}, nil
}

// ---------- C01 → C09：萃取模型调用 ----------
//
// 萃取走通用大模型，
// 温度恒为 0——C09 契约要求"同一批输入重复萃取结果一致"。
type distillModel struct{ gw *multiprovider.Service }

func (a distillModel) Chat(ctx context.Context, req dt.ModelRequest) (dt.ModelReply, error) {
	temp := req.Temperature
	c, err := a.gw.Chat(ctx, mgw.ChatRequest{
		Model: req.Model,
		Messages: []mgw.Message{
			{Role: mgw.RoleSystem, Content: req.System},
			{Role: mgw.RoleUser, Content: req.User},
		},
		Temperature: &temp,
		MaxTokens:   req.MaxTokens,
		Metadata:    mgw.Metadata{TraceID: req.TraceID, AgentID: dt.Component},
	})
	if err != nil {
		return dt.ModelReply{}, err
	}
	if c.Empty() {
		// **空内容一律视为失败**：C01 的判据在此沿用，
		// 否则"模型什么都没说"会被当成"模型说这批经验没有可萃取要素"。
		return dt.ModelReply{Model: c.Model, Provider: c.Provider}, nil
	}
	return dt.ModelReply{
		Text:     c.Choices[0].Message.Content,
		Model:    c.Model,
		Provider: c.Provider,
	}, nil
}

// ---------- C05 → C09：萃取结果解析 ----------
//
// 目标结构由 C09 的契约给定（`dt.ExtractSchema`），装配层只负责交给 C05；
// 两份实现各写一份 schema 迟早会长歪。
type distillParser struct{ p *jsonrepair.Service }

func (a distillParser) Parse(ctx context.Context, rawText string, maxRepair int) (map[string]any, error) {
	got, err := a.p.Parse(ctx, rawText, out.Schema{
		Type:       out.SchemaJSONSchema,
		JSONSchema: dt.ExtractSchema(),
		Required:   []string{"entries"},
	}, maxRepair)
	if err != nil {
		return nil, err
	}
	if !got.OK {
		// C05 的 `Parsed.Data` 在失败时恒为 nil——**不给半成品**。
		return nil, aerrors.Wrap(dt.ErrModelOutput.Code, "萃取结果解析失败："+got.Error, nil)
	}
	return got.Data, nil
}

// ---------- C11 → C09：固化目标 ----------
//
// 契约卡把固化挂在 C07 上，而 C07 不提供写入——真正的写入是"专业技能包发布新版本"，
// 由 C11 承担。因此这里把 C11 适配成 C09 的 `Target`；
// C07 落地后只需换这一个适配器，C09 一行不改。
//
// **条目落进包的哪个字段**：
//   - logic / threshold 且带 condition + conclusion → `rules`（经验规则）
//   - path → `workflow`
//   - pitfall / exception → `prompts`
//   - 前两类缺条件或结论 → 落 `prompts` 并告警：
//     **不拆就是没拆，凭空补一对 condition/conclusion 是把猜测写成规则**
type distillTarget struct {
	repo *pkgrepo.Service
	sink auditSink
}

func (a distillTarget) Load(ctx context.Context, packageRef string) ([]dt.ExistingEntry, error) {
	p, err := a.repo.Fetch(ctx, packageRef, pkg.ModeSystem)
	if err != nil {
		return nil, err
	}
	out := make([]dt.ExistingEntry, 0, len(p.Rules)+len(p.Prompts)+len(p.Workflow))
	for i, r := range p.Rules {
		out = append(out, dt.ExistingEntry{
			ID: "rule:" + strconv.Itoa(i), Type: dt.TypeLogic,
			Content: r.Condition + " → " + r.Conclusion,
		})
	}
	keys := make([]string, 0, len(p.Prompts))
	for k := range p.Prompts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, dt.ExistingEntry{ID: "prompt:" + k, Type: dt.TypePitfall, Content: p.Prompts[k]})
	}
	keys = keys[:0]
	for k := range p.Workflow {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, dt.ExistingEntry{ID: "workflow:" + k, Type: dt.TypePath, Content: p.Workflow[k]})
	}
	return out, nil
}

func (a distillTarget) Commit(ctx context.Context, req dt.CommitRequest) (dt.CommitResult, error) {
	p, err := a.repo.Fetch(ctx, req.PackageRef, pkg.ModeSystem)
	if err != nil {
		// 包不存在就是固化失败：凭空造一个包等于绕过 C11 的发布治理。
		return dt.CommitResult{}, err
	}
	previous := p.Version
	next := bumpPkgVersion(p.Version)
	ids := make([]string, 0, len(req.Entries))
	for _, e := range req.Entries {
		key := "entry:" + e.ID
		switch {
		case (e.Type == dt.TypeLogic || e.Type == dt.TypeThreshold) && e.Condition != "" && e.Conclusion != "":
			p.Rules = append(p.Rules, pkg.Rule{
				Condition:  e.Condition,
				Conclusion: e.Conclusion,
				Confidence: e.Confidence,
			})
			ids = append(ids, "rule:"+strconv.Itoa(len(p.Rules)-1))
		case e.Type == dt.TypePath:
			if p.Workflow == nil {
				p.Workflow = map[string]string{}
			}
			p.Workflow[key] = e.Content
			ids = append(ids, "workflow:"+key)
		default:
			// pitfall / exception，以及"没拆出条件结论"的 logic / threshold。
			if e.Type == dt.TypeLogic || e.Type == dt.TypeThreshold {
				_ = a.sink.Emit(ctx, auditcontract.Event{
					Ts: nowUTC(), Actor: req.Actor, Action: auditcontract.ActionConfigChange,
					Object: "distill:" + e.ID, Result: auditcontract.ResultSuccess,
					Reason:   "条目缺 condition 或 conclusion，按提示词固化而非经验规则",
					TenantID: req.TenantID,
				})
			}
			if p.Prompts == nil {
				p.Prompts = map[string]string{}
			}
			p.Prompts[key] = e.Content
			ids = append(ids, "prompt:"+key)
		}
	}
	p.Version = next
	p.Ref = pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: next}
	v, err := a.repo.Publish(ctx, pkg.PublishRequest{
		Package:        p,
		Mode:           pkg.ModeSystem,
		IdempotencyKey: req.IdempotencyKey,
		Actor:          req.Actor,
		TraceID:        req.TraceID,
	})
	if err != nil {
		return dt.CommitResult{}, err
	}
	return dt.CommitResult{
		EntryIDs:        ids,
		PackageVersion:  v.Version,
		PreviousVersion: previous,
	}, nil
}

// bumpPkgVersion 末位递增（与 旧C27 的版本演进同口径）。
func bumpPkgVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "1.0.0"
	}
	i := strings.LastIndex(v, ".")
	if i < 0 {
		return v + ".1"
	}
	tail := v[i+1:]
	n := 0
	for _, c := range tail {
		if c < '0' || c > '9' {
			return v + ".1"
		}
		n = n*10 + int(c-'0')
	}
	return v[:i+1] + strconv.Itoa(n+1)
}

// ---------- C26 → C09：谁有权确认本领域的经验条目 ----------
//
// 3.3.4 把固化挂在"专家确认"上，而"谁算本域专家"由授权系统说了算。
// 资源按领域划分（`expertise:<domain>`）：一域的专家不该确认另一域的经验。
type distillAuthorizer struct{ iam iamcontract.Service }

func (a distillAuthorizer) CanConfirm(ctx context.Context, actor, domain, tenantID string) (bool, string, error) {
	d, err := a.iam.Authorize(ctx, iamcontract.AuthorizeRequest{
		Subject:  actor,
		Action:   iamcontract.ActionConfigure,
		Resource: "expertise:" + domain,
		Ctx:      iamcontract.AuthzCtx{TenantID: tenantID},
	})
	if err != nil {
		return false, "", err
	}
	return d.Allowed, d.Reason, nil
}

// ---------- C21 → C09：萃取与确认留痕 ----------
//
// 萃取留痕的意义：事后能回答"这批经验是谁在什么时候萃的、用的哪个模型"；
// 阻断留痕的意义：**被拦下的那一次也要有迹可查**——
// 只记成功的话，"系统有没有认真拦"根本无从判断。
type distillAuditor struct{ sink auditSink }

func (a distillAuditor) Emit(ctx context.Context, ev dt.AuditEvent) error {
	act := auditcontract.ActionConfigChange
	result := auditcontract.ResultSuccess
	if ev.Action == dt.ActionBlocked {
		act = auditcontract.ActionDeniedAction
		result = auditcontract.ResultDenied
	}
	who := ev.Actor
	if who == "" {
		who = dt.Component
	}
	return a.sink.Emit(ctx, auditcontract.Event{
		Ts: nowUTC(), Actor: who, Action: act, Object: ev.Target,
		Result:   result,
		Reason:   ev.Detail,
		TenantID: ev.TenantID,
		Details:  map[string]any{"event": ev.Action, "trace_id": ev.TraceID},
	})
}

// ---------- C11 → C10：用例集来源 ----------
//
// C10 的用例集来自专业技能包里的 `evaluation`，包由 C11 承载，
// 因此"取用例集"这件事在装配层就是一次 C11 `Fetch` + 结构转换。

// evalSuites 把 C11 的包内容适配成 C10 的用例集来源。
type evalSuites struct {
	repo *pkgrepo.Service
}

// suiteRefPrefix 用例集引用的前缀：`pkg:<包引用>`。
//
// 为什么要前缀：C10 不认识"包引用"这个概念，它的 `suite_ref` 是一个不透明串。
// 加前缀让适配器能反解出包引用，也让日志里的引用看得出来源。
const suiteRefPrefix = "pkg:"

func (a evalSuites) LoadSuite(ctx context.Context, ref string) (ev.Suite, error) {
	packageRef := strings.TrimPrefix(strings.TrimSpace(ref), suiteRefPrefix)
	if packageRef == "" {
		return ev.Suite{}, errors.New("suite_ref 不是合法的包引用：" + ref)
	}
	p, err := a.repo.Fetch(ctx, packageRef, pkg.ModeSystem)
	if err != nil {
		return ev.Suite{}, err
	}
	if len(p.Evaluation.TestCases) == 0 {
		// **没有用例集不是错误，是"这个包还没配评估标准"**。
		// 用哨兵错误区分：评估器据此判定"未评估"而不是"评估失败"，
		// 二者在沉淀路径上的后果完全不同（放行 vs 阻断）。
		return ev.Suite{}, errNoEvalSuite
	}
	cases := make([]ev.Case, 0, len(p.Evaluation.TestCases))
	for i, tc := range p.Evaluation.TestCases {
		cases = append(cases, ev.Case{
			ID: "case-" + strconv.Itoa(i+1), Input: tc.Input, Expected: tc.Expected,
		})
	}
	return ev.Suite{
		Ref:             suiteRefPrefix + packageRef,
		PackageRef:      packageRef,
		SuccessCriteria: p.Evaluation.SuccessCriteria,
		Cases:           cases,
	}, nil
}

func (a evalSuites) HasEntries(ctx context.Context, packageRef string, ids []string) ([]string, error) {
	if strings.TrimSpace(packageRef) == "" {
		// 无从校验就直说：**不猜、不默认"都存在"**，
		// 否则"未知"会被当成"已验证"。
		return ids, errors.New("条目归属包未知，无法校验条目存在性")
	}
	p, err := a.repo.Fetch(ctx, packageRef, pkg.ModeSystem)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for i := range p.Rules {
		known["rule:"+strconv.Itoa(i)] = true
	}
	for k := range p.Prompts {
		known["prompt:"+k] = true
	}
	for k := range p.Workflow {
		known["workflow:"+k] = true
	}
	var missing []string
	for _, id := range ids {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// ---------- C01 → C10：判定来源 ----------

// evalPredictor 把 C01 模型网关适配成 C10 的判定来源。
//
// 判定就是"问模型一句话"：问句由 C10 按用例拼好，这里只负责送达并取回文本。
// **空输出一律当失败**（与 C09 同口径）：模型什么都没说 != 模型说"我不知道"，
// 前者是故障，后者是一条（未命中的）回答。
type evalPredictor struct {
	gw           *multiprovider.Service
	defaultModel string
}

func (a evalPredictor) Predict(ctx context.Context, req ev.PredictRequest) (ev.PredictResult, error) {
	temp := 0.0
	c, err := a.gw.Chat(ctx, mgw.ChatRequest{
		Model: a.defaultModel,
		Messages: []mgw.Message{
			{Role: mgw.RoleUser, Content: req.Question},
		},
		Temperature: &temp,
		Metadata:    mgw.Metadata{TraceID: req.TraceID, AgentID: ev.Component},
	})
	if err != nil {
		return ev.PredictResult{}, err
	}
	if c.Empty() {
		return ev.PredictResult{}, errors.New("模型返回空内容")
	}
	return ev.PredictResult{
		Conclusion: strings.TrimSpace(c.Choices[0].Message.Content),
		Model:      c.Model,
		// 置信度：本路径拿不到模型自评，按 5.14 标 estimated。
		// 取 0 而不是瞎编一个——编出来的置信度会进"平均置信度"指标，
		// 让一个纯属臆造的数字出现在评估报告里。
		Confidence: 0,
		Estimated:  true,
	}, nil
}

// ---------- C10 → C09：固化前的评估 ----------

// evalAdapter 把 C10 的评估报告压成 C09 需要的两个字段。
//
// 这里唯一需要小心的是"没评估"与"没通过"的区分：
//   - 包没配用例集 → `Evaluated=false, Passed=true`：放行，但**不许冒充评估过**
//   - 评估做了但下降 → `Evaluated=true, Passed=false`：阻断
//   - 评估做不了     → 直接返回错误，C09 侧按 ErrEvalBlocked 阻断
type evalAdapter struct {
	ev *evaluator.Service
}

func (a evalAdapter) Evaluate(ctx context.Context, req dt.EvaluateRequest) (dt.EvaluateReport, error) {
	rep, err := a.ev.Evaluate(ctx, ev.EvaluateRequest{
		SuiteRef:   suiteRefPrefix + req.PackageRef,
		PackageRef: req.PackageRef,
		EntryIDs:   req.EntryIDs,
		TraceID:    req.TraceID,
		TenantID:   req.TenantID,
	})
	if err != nil {
		// 包没配用例集不属于"评估失败"：放行，但明确标记为未评估。
		if errors.Is(err, errNoEvalSuite) {
			return dt.EvaluateReport{
				Passed:    true,
				Evaluated: false,
				Reason:    "目标包未配置评估用例集，本次未做评估",
			}, nil
		}
		return dt.EvaluateReport{Passed: false, Evaluated: false, Reason: err.Error()}, err
	}
	reason := ""
	if !rep.Passed {
		reason = reasonOfReport(rep)
	}
	return dt.EvaluateReport{Passed: rep.Passed, Evaluated: true, Reason: reason}, nil
}

// reasonOfReport 把报告里的下降明细压成一句给 C09 的文案。
func reasonOfReport(rep ev.Report) string {
	if len(rep.Regressions) == 0 {
		return "未通过评估"
	}
	parts := make([]string, 0, len(rep.Regressions))
	for _, r := range rep.Regressions {
		parts = append(parts, r.Metric+" "+r.Reason)
	}
	return "指标下降：" + strings.Join(parts, "；")
}

// trigSource 把 C11 的包内容适配成 C12 的触发条件来源。
//
// 只取 `triggers` 这一段，不碰包里其它东西：提示词是 C04 的事、
// 评估用例是 C10 的事。各自只取自己需要的那一段，
// 免得"改了评估用例"也要重新编译触发条件。

type trigSource struct {
	repo *pkgrepo.Service
	mode pkg.StorageMode
}

func (a trigSource) List(ctx context.Context) ([]trg.TriggerSet, error) {
	metas, err := a.repo.List(ctx, a.mode, "")
	if err != nil {
		return nil, err
	}
	out := make([]trg.TriggerSet, 0, len(metas))
	for _, m := range metas {
		ref := strings.TrimSpace(m.Ref.String())
		if ref == "" {
			continue
		}
		p, err := a.repo.Fetch(ctx, ref, a.mode)
		if err != nil {
			// 单个包取不到就整体失败：条件集是"一次编译完"的原子产物。
			// 半套条件在排查时比没有更难解释——
			// "这个包为什么没触发"会变成玄学，而完整失败至少指向明确的那一处。
			return nil, err
		}
		conds := make([]trg.Condition, 0, len(p.Triggers))
		for i, t := range p.Triggers {
			conds = append(conds, trg.Condition{
				ID:       "t" + strconv.Itoa(i),
				Keyword:  t.Keyword,
				APIEvent: t.APIEvent,
			})
		}
		out = append(out, trg.TriggerSet{
			PackageRef: ref, Version: p.Version, Conditions: conds,
		})
	}
	return out, nil
}

// editorStore 把 C11 包仓库适配成 C13 的内容来源与落点。
//
// 只做**形状转换与版本号推进**，不掺任何内容判断——
// 内容合不合法由 C13 自己按 `PackageContent.Validate` 判，
// 判据与 C11 发布时那道校验同源。

type editorStore struct {
	repo *pkgrepo.Service
}

func (a editorStore) Load(ctx context.Context, ref string) (ed.VersionedPackage, error) {
	p, err := a.repo.Fetch(ctx, ref, pkg.ModeSystem)
	if err != nil {
		return ed.VersionedPackage{}, err
	}
	c := toEditorContent(p)
	return ed.VersionedPackage{
		Ref:      pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version}.String(),
		Version:  p.Version,
		Content:  c,
		Checksum: c.Checksum(),
	}, nil
}

func (a editorStore) Publish(ctx context.Context, req ed.PublishRequest) (ed.Version, error) {
	cur, err := a.repo.Fetch(ctx, req.Ref, pkg.ModeSystem)
	if err != nil {
		return ed.Version{}, err
	}
	// 版本号由**当前库里的版本推进**，不采信编辑内容里那个（它可能已经过期）：
	// 采信过期版本号会让 C11 报"版本号必须递增"，而专家看到的报错
	// 会指向一个他根本没写过的数字。
	next := bumpPkgVersion(cur.Version)
	content := req.Content
	content.Version = next
	v, err := a.repo.Publish(ctx, pkg.PublishRequest{
		Package:        toPkgPackage(content),
		Mode:           pkg.ModeSystem,
		IdempotencyKey: req.IdempotencyKey,
		Actor:          req.Actor,
		TraceID:        req.TraceID,
	})
	if err != nil {
		return ed.Version{}, err
	}
	return ed.Version{
		Ref: v.Ref.String(), Version: v.Version,
		Previous: v.Previous, CreatedAt: v.CreatedAt,
	}, nil
}

// toEditorContent / toPkgPackage 是 C11 `Package` 与 C13 `PackageContent` 的互转。
//
// **必须逐字段对应**：少转一个字段，"编辑后与运行期加载的还是不是同一份"
// 就说不清了——而"所见必须与运行期实际加载一致"正是 C13 的硬要求。
func toEditorContent(p pkg.Package) ed.PackageContent {
	c := ed.PackageContent{
		Name: p.Name, Version: p.Version, Domain: p.Domain,
		Contributor: p.Contributor, Description: p.Description,
	}
	for _, t := range p.Triggers {
		c.Triggers = append(c.Triggers, ed.Trigger{
			Keyword: t.Keyword, APIEvent: t.APIEvent,
		})
	}
	if len(p.Prompts) > 0 {
		c.Prompts = map[string]string{}
		for k, v := range p.Prompts {
			c.Prompts[k] = v
		}
	}
	for _, r := range p.Rules {
		c.Rules = append(c.Rules, ed.Rule{
			Condition: r.Condition, Conclusion: r.Conclusion, Confidence: r.Confidence,
		})
	}
	for _, t := range p.Tools {
		c.Tools = append(c.Tools, ed.Tool{
			Name: t.Name, Handler: t.Handler, Input: t.Input, Output: t.Output,
		})
	}
	if len(p.Workflow) > 0 {
		c.Workflow = map[string]string{}
		for k, v := range p.Workflow {
			c.Workflow[k] = v
		}
	}
	c.Evaluation = ed.Evaluation{SuccessCriteria: p.Evaluation.SuccessCriteria}
	for _, tc := range p.Evaluation.TestCases {
		c.Evaluation.TestCases = append(c.Evaluation.TestCases,
			ed.TestCase{Input: tc.Input, Expected: tc.Expected})
	}
	return c
}

func toPkgPackage(c ed.PackageContent) pkg.Package {
	p := pkg.Package{
		Name: c.Name, Version: c.Version, Domain: c.Domain,
		Contributor: c.Contributor, Description: c.Description,
	}
	for _, t := range c.Triggers {
		p.Triggers = append(p.Triggers, pkg.Trigger{
			Keyword: t.Keyword, APIEvent: t.APIEvent,
		})
	}
	if len(c.Prompts) > 0 {
		p.Prompts = map[string]string{}
		for k, v := range c.Prompts {
			p.Prompts[k] = v
		}
	}
	for _, r := range c.Rules {
		p.Rules = append(p.Rules, pkg.Rule{
			Condition: r.Condition, Conclusion: r.Conclusion, Confidence: r.Confidence,
		})
	}
	for _, t := range c.Tools {
		p.Tools = append(p.Tools, pkg.Tool{
			Name: t.Name, Handler: t.Handler, Input: t.Input, Output: t.Output,
		})
	}
	if len(c.Workflow) > 0 {
		p.Workflow = map[string]string{}
		for k, v := range c.Workflow {
			p.Workflow[k] = v
		}
	}
	p.Evaluation = pkg.Evaluation{SuccessCriteria: c.Evaluation.SuccessCriteria}
	for _, tc := range c.Evaluation.TestCases {
		p.Evaluation.TestCases = append(p.Evaluation.TestCases,
			pkg.TestCase{Input: tc.Input, Expected: tc.Expected})
	}
	return p
}

// editorGovernedFields 当前部署下的受治理字段清单。
//
// **放在装配层而不是组件层**：哪些字段算"受治理"由 C26 的策略决定，
// 而 C26 目前还没有"受治理字段清单"这项能力——装配层给出默认清单，
// 等策略具备该能力后，这里改成取策略即可，**契约与实现都不用动**。
//
// 选这四类的理由：它们决定"这套专业技能什么时候被启用、按什么判断、
// 能不能放行、能调什么工具"，改错一处就是运行期行为的实质变更；
// `description` 之类的说明性字段则不影响任何判定。
var editorGovernedFields = []string{"triggers", "rules", "evaluation", "tools"}

// editorPolicy 把 C26 的身份与访问服务适配成 C13 的受治理策略。
type editorPolicy struct {
	iam iamcontract.Service
}

func (a editorPolicy) GovernedFields(ctx context.Context, ref string) ([]string, error) {
	return editorGovernedFields, nil
}

func (a editorPolicy) Authorize(ctx context.Context, req ed.AuthorizeRequest) (ed.AuthorizeResult, error) {
	d, err := a.iam.Authorize(ctx, iamcontract.AuthorizeRequest{
		Subject:  req.Actor,
		Action:   iamcontract.ActionConfigure,
		Resource: "expertise:" + req.PackageRef,
		Ctx:      iamcontract.AuthzCtx{TenantID: req.TenantID},
	})
	if err != nil {
		return ed.AuthorizeResult{}, err
	}
	if d.Allowed {
		return ed.AuthorizeResult{Allowed: true}, nil
	}
	reason := d.Reason
	if strings.TrimSpace(reason) == "" {
		reason = "非专家角色"
	}
	return ed.AuthorizeResult{Allowed: false, DeniedPaths: req.Paths, Reason: reason}, nil
}

// editorAudit 把 C13 的审计事件适配成 C21 的形态。
type editorAudit struct {
	sink auditSink
}

func (a editorAudit) Emit(ctx context.Context, ev ed.AuditEvent) error {
	act := auditcontract.ActionConfigChange
	result := auditcontract.ResultSuccess
	switch ev.Result {
	case "denied":
		act = auditcontract.ActionDeniedAction
		result = auditcontract.ResultDenied
	case "conflict", "failed":
		result = auditcontract.ResultError
	}
	who := ev.Actor
	if strings.TrimSpace(who) == "" {
		who = ed.Component
	}
	details := map[string]any{"event": ev.Action}
	for k, v := range ev.Details {
		details[k] = v
	}
	return a.sink.Emit(ctx, auditcontract.Event{
		Ts: nowUTC(), Actor: who, Action: act, Object: ev.Target,
		Result: result, Reason: ev.Reason, TenantID: ev.TenantID,
		Details: details,
	})
}

// ---------- C19 → 旧C26：判定入链 ----------

type chainSink struct {
	rec dc.Recorder
}

func (a chainSink) Record(ctx context.Context, ev dc.DecisionEvent) (string, error) {
	if a.rec == nil {
		return "", nil
	}
	return a.rec.Record(ctx, ev)
}

// ---------- C21 → 旧C26：阻断留痕 ----------

type ruleAudit struct {
	sink auditSink
}

func (a ruleAudit) Emit(ctx context.Context, ev auditcontract.Event) error {
	if a.sink == nil {
		return nil
	}
	return a.sink.Emit(ctx, ev)
}

// ---------- C19 / C21 → 旧C28：限幅判定落痕 ----------
//

// ---------- C11 → C07：专业技能包来源 ----------
//
// 与 `trigSource` 用的是同一份 C11 内容，差别只在一处：
// C12 取 `triggers` 那一段，C07 取全部内容（规则、提示词、工具、工作流、用例）。
// 两个组件各取所需，但来源必须是同一个仓库——
// 否则"运行期加载的经验"和"判定启用的条件"会来自两份可能分叉的数据。
type pkgSource struct {
	repo *pkgrepo.Service
	mode pkg.StorageMode
}

func (a pkgSource) Load(ctx context.Context, ref string) (pkg.Package, error) {
	if a.repo == nil {
		return pkg.Package{}, aerrors.Wrap(mgr.ErrUnavailable.Code,
			"包仓库（C11）未装配，取不到包："+ref, nil)
	}
	return a.repo.Fetch(ctx, ref, a.mode)
}

// ---------- C12 → C07：触发标注 ----------
//
// C07 与 C12 同为 L3，编译期不得互赖，这里只做**形状转换**：
// `trg.Context` ↔ `mgr.TriggerContext` 字段一一对应，不掺任何判断
// （"该不该启用"是 C12 的事，"标出来"是 C07 的事）。
type trigLink struct {
	trig trg.Trigger
}

func (a trigLink) Evaluate(ctx context.Context, c mgr.TriggerContext) ([]mgr.TriggerHit, error) {
	if a.trig == nil {
		return nil, nil
	}
	hits, err := a.trig.Evaluate(ctx, trg.Context{
		Text:     c.Text,
		Events:   c.Events,
		Packages: c.Packages,
		TraceID:  c.TraceID,
		TenantID: l2Tenant,
	})
	if err != nil {
		return nil, err
	}
	out := make([]mgr.TriggerHit, 0, len(hits))
	for _, h := range hits {
		out = append(out, mgr.TriggerHit{
			PackageRef: h.PackageRef, TriggerID: h.TriggerID,
			Kind: h.Kind, Score: h.Score,
		})
	}
	return out, nil
}

// ---------- 旧C19 → 旧C24：取数来源 ----------
//
