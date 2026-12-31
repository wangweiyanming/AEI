package boot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	usp "github.com/aei/aei/internal/delivery/userportal/contract"
	uspmem "github.com/aei/aei/internal/delivery/userportal/impl/memstore"
	uspimpl "github.com/aei/aei/internal/delivery/userportal/impl/userportal"
	dt "github.com/aei/aei/internal/expertise/distiller/contract"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	gw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/platform/health"
	rtm "github.com/aei/aei/internal/runtime/agentruntime/contract"
	obj "github.com/aei/aei/internal/storage/object/contract"
)

// DistillPackageName 单机形态的经验包名（部署事实）。
const DistillPackageName = "experience"

// TranscribeDefaultEndpoint 外部语音转写服务的缺省端点（框架外服务）。
const TranscribeDefaultEndpoint = "http://127.0.0.1:8300/transcribe"

// TranscribeEndpointEnv 可配置的转写服务端点环境变量。
const TranscribeEndpointEnv = "AEI_TRANSCRIBE_URL"

// UserPortal 是 C33 在整机上的落点。
type UserPortal struct {
	Service *uspimpl.Service
}

// Health 健康报告。
func (p *UserPortal) Health() health.Report {
	if p == nil || p.Service == nil {
		return health.Report{Component: usp.Component, Status: health.Down}
	}
	return p.Service.Health()
}

func (p *UserPortal) healthReports() []health.Report {
	if p == nil || p.Service == nil {
		return nil
	}
	return []health.Report{p.Service.Health()}
}

// wireUserPortal 装配 C33（Lite）。
//
// C14/C31/C09 等 L5/L3 组件经只持 *System 的延迟适配器接入。
// 语音转写经框架外 HTTP 服务完成。
func (s *System) wireUserPortal() (*UserPortal, error) {
	if s.IAM == nil {
		return nil, errors.New("boot: 身份与访问服务（C26）未装配")
	}
	if s.AgentManager == nil || s.AgentManager.Service == nil {
		return nil, errors.New("boot: Agent 管理器（C31）未装配")
	}
	if s.Localization == nil {
		return nil, errors.New("boot: 多语言与本地化服务（C29）未装配")
	}
	if s.L2 == nil || s.L2.RawArchive == nil || s.L2.RawStore == nil {
		return nil, errors.New("boot: 原始经验库（C08）未装配")
	}
	var uspStore usp.Store = uspmem.New()
	if ls := wireUserPortalStore(s.storage, s.RDBMS); ls.db != nil {
		uspStore = ls
	}
	opts := []uspimpl.Option{
		uspimpl.WithAccounts(s.IAM),
		uspimpl.WithAuthorizer(s.IAM),
		uspimpl.WithAgents(uspAgents{sys: s}),
		uspimpl.WithRecords(uspRecords{
			ar: s.L2.RawArchive, st: s.L2.RawStore,
			content: rawContentStore{obj: s.Object, bucket: "aei"},
		}),
		uspimpl.WithLocalizer(s.Localization),
		uspimpl.WithSpecialtyTagger(uspSpecialtyTagger{sys: s}),
		uspimpl.WithAutoResolver(uspAutoResolver{sys: s}),
		uspimpl.WithStore(uspStore),
		uspimpl.WithMetrics(s.Registry),
		uspimpl.WithCreators(uspCreators{sys: s}),
		uspimpl.WithDeploymentBindings(func() rtm.Bindings {
			return DeploymentBindings(s.chatModelForAssembly())
		}),
		uspimpl.WithDistiller(uspDistiller{sys: s}),
		uspimpl.WithPackages(uspPackages{repo: s.L2.PkgRepo}),
		uspimpl.WithDistillPackage(DistillPackageName),
		uspimpl.WithDefaultTenant(defaultTenantID),
		// 语音转写走框架外 HTTP 服务。
		uspimpl.WithTranscriber(uspTranscriber{sys: s}),
		// 媒体上传（C25 写投影）。
		uspimpl.WithMediaStore(uspMediaStore{obj: s.Object}),
	}
	if s.Audit != nil {
		opts = append(opts, uspimpl.WithAuditor(ruleAudit{sink: s.auditOut()}))
	}
	return &UserPortal{Service: uspimpl.New(opts...)}, nil
}

// ---------- 适配器 ----------

type uspCreators struct{ sys *System }

func (c uspCreators) GetSession(ctx context.Context, sessionID string) (cre.Session, error) {
	if c.sys == nil || c.sys.Creator == nil || c.sys.Creator.Service == nil {
		return cre.Session{}, errors.New("boot: Agent 创建代理未就绪")
	}
	return c.sys.Creator.Service.GetSession(ctx, sessionID)
}

func (c uspCreators) Answer(ctx context.Context, req cre.AnswerRequest) (cre.AnswerResult, error) {
	if c.sys == nil || c.sys.Creator == nil || c.sys.Creator.Service == nil {
		return cre.AnswerResult{}, errors.New("boot: Agent 创建代理未就绪")
	}
	return c.sys.Creator.Service.Answer(ctx, req)
}

func (c uspCreators) Commit(ctx context.Context, req cre.CommitRequest) (cre.AgentInstance, error) {
	if c.sys == nil || c.sys.Creator == nil || c.sys.Creator.Service == nil {
		return cre.AgentInstance{}, errors.New("boot: Agent 创建代理未就绪")
	}
	return c.sys.Creator.Service.Commit(ctx, req)
}

type uspAgents struct{ sys *System }

func (a uspAgents) List(ctx context.Context, f agm.Filter) ([]agm.AgentSummary, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return nil, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.List(ctx, f)
}
func (a uspAgents) Get(ctx context.Context, req agm.GetRequest) (agm.AgentDetail, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.AgentDetail{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.Get(ctx, req)
}
func (a uspAgents) StartCreate(ctx context.Context, req agm.StartCreateRequest) (agm.SessionRef, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.SessionRef{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.StartCreate(ctx, req)
}
func (a uspAgents) Retire(ctx context.Context, req agm.RetireRequest) (agm.Result, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.Result{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.Retire(ctx, req)
}
func (a uspAgents) Update(ctx context.Context, req agm.UpdateRequest) (agm.Result, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.Result{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.Update(ctx, req)
}
func (a uspAgents) Transit(ctx context.Context, req agm.TransitRequest) (agm.Result, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.Result{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.Transit(ctx, req)
}
func (a uspAgents) Progress(ctx context.Context, req agm.JobRequest) (agm.Progress, error) {
	if a.sys == nil || a.sys.AgentManager == nil {
		return agm.Progress{}, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service.Progress(ctx, req)
}

// uspMediaStore 是 C25 的媒体写投影。
type uspMediaStore struct {
	obj obj.ObjectStore
}

func (a uspMediaStore) Put(ctx context.Context, p usp.MediaPut) (string, error) {
	ref, err := a.obj.Put(ctx, obj.PutRequest{
		Bucket:      BucketPrimary,
		Key:         "media/" + p.TenantID + "/" + p.Subject + "/" + p.Name,
		Body:        bytes.NewReader(p.Body),
		ContentType: p.ContentType,
	})
	if err != nil {
		return "", err
	}
	return "obj://" + ref.Bucket + "/" + ref.Key, nil
}

// uspRecords 把 C08 的 Archive 与 Store.List 组成 C33 所需投影。
type uspRecords struct {
	ar interface {
		Append(context.Context, raw.AppendRequest) (string, error)
		Get(context.Context, raw.GetRequest) (raw.Record, error)
	}
	st interface {
		List(context.Context, raw.ExportFilter, string, int) ([]raw.Record, error)
	}
	content interface {
		Get(context.Context, string) ([]byte, error)
	}
}

func (r uspRecords) Append(ctx context.Context, req raw.AppendRequest) (string, error) {
	return r.ar.Append(ctx, req)
}
func (r uspRecords) Get(ctx context.Context, req raw.GetRequest) (raw.Record, error) {
	return r.ar.Get(ctx, req)
}
func (r uspRecords) List(ctx context.Context, f raw.ExportFilter, tenantID string, limit int) ([]raw.Record, error) {
	return r.st.List(ctx, f, tenantID, limit)
}
func (r uspRecords) Content(ctx context.Context, ref string) ([]byte, error) {
	if r.content == nil {
		return nil, errors.New("boot: 原始内容读取口未装配")
	}
	return r.content.Get(ctx, ref)
}

// uspSpecialtyTagger 用本机对话模型按 Agent 名下经验归纳专业范围标签。
//
// 与转写器同纪律：它是软端口，失败或返回空都交由本站降级为关键词抽取，
// 绝不因为打标签失败推翻经验归档。
type uspSpecialtyTagger struct{ sys *System }

func (t uspSpecialtyTagger) Tag(ctx context.Context, agentLabel string, materials []string) ([]string, error) {
	if t.sys == nil || t.sys.L2 == nil || t.sys.L2.Gateway == nil {
		return nil, errors.New("boot: 模型网关未就绪")
	}
	model := t.sys.chatModelForAssembly()
	if model == devModelEcho {
		return nil, errors.New("boot: 未配置真实对话模型")
	}
	joined := strings.Join(materials, "\n---\n")
	if len(joined) > 6000 {
		joined = joined[:6000]
	}
	sysPrompt := "你是专业范围归纳器。根据一个智能助手名下的经验，归纳它擅长的「专业领域 / 任务类型」标签。" +
		"只输出一个 JSON 对象：{\"tags\":[\"标签1\",\"标签2\"]}。" +
		"要求：1 到 4 个标签，每个 2 到 8 个汉字（或 2 到 3 个英文单词），是能概括一类能力的名词短语；" +
		"只写领域或任务类型，如「设备点检」「振动监测」「故障诊断」「售后客服」「合同审核」；" +
		"不要照抄经验原句，不要写具体阈值、数值、操作步骤、条件或结论，" +
		"如「设备震动超过5毫米每秒时」「应停机检查轴承和地脚螺栓」「排除异常后再启动」都不是合格标签；" +
		"不要输出解释、编号或 markdown。"
	userPrompt := "助手名称：" + agentLabel + "\n\n经验内容：\n" + joined

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	temp := 0.0
	out, err := t.sys.L2.Gateway.Chat(runCtx, gw.ChatRequest{
		Model: model,
		Messages: []gw.Message{
			{Role: gw.RoleSystem, Content: sysPrompt},
			{Role: gw.RoleUser, Content: userPrompt},
		},
		Temperature: &temp,
		MaxTokens:   256,
	})
	if err != nil {
		return nil, err
	}
	text := ""
	for _, ch := range out.Choices {
		if ch.Message.Content != "" {
			text = ch.Message.Content
			break
		}
	}
	return parseSpecialtyTags(text)
}

// parseSpecialtyTags 从模型输出里取出标签数组；容忍 JSON 外的前后缀。
func parseSpecialtyTags(text string) ([]string, error) {
	text = strings.TrimSpace(text)
	if i := strings.Index(text, "{"); i >= 0 {
		if j := strings.LastIndex(text, "}"); j > i {
			text = text[i : j+1]
		}
	}
	var obj struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	tags := make([]string, 0, 4)
	for _, raw := range obj.Tags {
		tag := strings.TrimSpace(raw)
		if tag == "" || seen[tag] || !usp.ValidSpecialtyTag(tag) {
			continue
		}
		seen[tag] = true
		tags = append(tags, tag)
		if len(tags) == 4 {
			break
		}
	}
	if len(tags) == 0 {
		return nil, errors.New("boot: 模型未给出有效专业标签")
	}
	return tags, nil
}

// uspAutoResolver 用真实对话模型为自动萃取草稿排解冲突。
//
// 人只录入，AI 负责决定每条规则是采纳、驳回还是改写后采纳。
// 无冲突的草稿直接全采纳，不额外调模型；有冲突时把条目与包内已有规则一并
// 交给模型；模型失败或输出不可解析时退到确定性兜底（冲突条目一律驳回），
// 绝不把冲突原样放行，也不静默覆盖包内已有规则。
type uspAutoResolver struct{ sys *System }

func (r uspAutoResolver) Resolve(ctx context.Context, draft dt.Draft) ([]dt.Decision, error) {
	if len(draft.Entries) == 0 {
		return nil, nil
	}
	conflicted := false
	for _, e := range draft.Entries {
		if e.HasConflict() {
			conflicted = true
			break
		}
	}
	if !conflicted {
		out := make([]dt.Decision, 0, len(draft.Entries))
		for _, e := range draft.Entries {
			out = append(out, dt.Decision{EntryID: e.ID, Action: dt.ActionAccept})
		}
		return out, nil
	}
	if r.sys == nil || r.sys.L2 == nil || r.sys.L2.Gateway == nil {
		return uspimpl.FallbackAutoDecisions(draft), nil
	}
	model := r.sys.chatModelForAssembly()
	if model == devModelEcho {
		return uspimpl.FallbackAutoDecisions(draft), nil
	}
	sysPrompt := "你负责为智能助手自动审校新提炼的经验规则，排解与已有规则的冲突。" +
		"每条规则给出且只给出一个决定：\n" +
		"1. 没有冲突标记的条目：action 填 accept，content 留空。\n" +
		"2. 有冲突标记的条目：若只是换句话重复已有规则，action 填 reject；" +
		"若带来了新信息或更准确的表述，action 填 modify，并在 content 写出合并后的完整规则正文，" +
		"要求不与已有规则重复或矛盾、保留新信息、语义自洽。\n" +
		"有冲突的条目绝对不能填 accept。只输出一个 JSON 对象：" +
		"{\"decisions\":[{\"entry_id\":\"...\",\"action\":\"accept|reject|modify\",\"content\":\"...\"}]}，" +
		"不要输出解释、编号或 markdown。"
	userPrompt := buildAutoResolvePrompt(ctx, r.sys, draft)
	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	temp := 0.0
	out, err := r.sys.L2.Gateway.Chat(runCtx, gw.ChatRequest{
		Model: model,
		Messages: []gw.Message{
			{Role: gw.RoleSystem, Content: sysPrompt},
			{Role: gw.RoleUser, Content: userPrompt},
		},
		Temperature: &temp,
		MaxTokens:   2048,
	})
	if err != nil {
		return uspimpl.FallbackAutoDecisions(draft), nil
	}
	text := ""
	for _, ch := range out.Choices {
		if ch.Message.Content != "" {
			text = ch.Message.Content
			break
		}
	}
	decisions, err := parseAutoDecisions(text, draft)
	if err != nil {
		return uspimpl.FallbackAutoDecisions(draft), nil
	}
	return decisions, nil
}

// buildAutoResolvePrompt 拼已有规则与新条目；内容有上限，避免把提示词撑爆。
func buildAutoResolvePrompt(ctx context.Context, sys *System, draft dt.Draft) string {
	var b strings.Builder
	b.WriteString("目标技能包：")
	b.WriteString(draft.TargetPackage)
	b.WriteString("\n\n已有规则（供比对）：\n")
	if sys != nil && sys.L2 != nil && sys.L2.PkgRepo != nil {
		if pkgData, err := sys.L2.PkgRepo.Fetch(ctx, draft.TargetPackage, pkg.ModeSystem); err == nil {
			for i, rule := range pkgData.Rules {
				if i >= 20 {
					b.WriteString("（其余规则略）\n")
					break
				}
				line := strings.TrimSpace(rule.Condition + " → " + rule.Conclusion)
				if len([]rune(line)) > 300 {
					line = string([]rune(line)[:300]) + "…"
				}
				b.WriteString(strconv.Itoa(i + 1))
				b.WriteString(". ")
				b.WriteString(line)
				b.WriteByte('\n')
			}
		}
	}
	b.WriteString("\n本次新提炼的规则：\n")
	for i, e := range draft.Entries {
		if i >= 32 {
			b.WriteString("（其余条目略）\n")
			break
		}
		b.WriteString("- entry_id: ")
		b.WriteString(e.ID)
		b.WriteString(" | 类型: ")
		b.WriteString(string(e.Type))
		b.WriteString(" | 正文: ")
		content := strings.TrimSpace(e.Content)
		if len([]rune(content)) > 400 {
			content = string([]rune(content)[:400]) + "…"
		}
		b.WriteString(content)
		for j, c := range e.Conflicts {
			if j >= 3 {
				break
			}
			b.WriteString(" | 冲突")
			b.WriteString(strconv.Itoa(j + 1))
			b.WriteString("（已有条目 ")
			b.WriteString(c.ExistingEntryID)
			b.WriteString("）: ")
			b.WriteString(c.Reason)
		}
		for _, raw := range e.UnparsedConflicts {
			b.WriteString(" | 冲突原文: ")
			b.WriteString(raw)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// parseAutoDecisions 从模型输出中取 decisions，严格按草稿条目对齐；
// 任何缺失、幻觉条目或给冲突条目填 accept 都判失败，交给兜底。
func parseAutoDecisions(text string, draft dt.Draft) ([]dt.Decision, error) {
	s := strings.TrimSpace(text)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var obj struct {
		Decisions []struct {
			EntryID string `json:"entry_id"`
			Action  string `json:"action"`
			Content string `json:"content"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		return nil, err
	}
	if len(obj.Decisions) != len(draft.Entries) {
		return nil, errors.New("boot: AI 排解决策条数与草稿不一致")
	}
	byID := make(map[string]dt.Entry, len(draft.Entries))
	for _, e := range draft.Entries {
		byID[e.ID] = e
	}
	out := make([]dt.Decision, 0, len(obj.Decisions))
	seen := make(map[string]bool, len(obj.Decisions))
	for _, d := range obj.Decisions {
		entry, ok := byID[strings.TrimSpace(d.EntryID)]
		if !ok || seen[d.EntryID] {
			return nil, errors.New("boot: AI 排解决策引用了未知条目")
		}
		seen[d.EntryID] = true
		action := dt.DecisionAction(strings.TrimSpace(d.Action))
		if !dt.IsValidAction(action) || (entry.HasConflict() && action == dt.ActionAccept) {
			return nil, errors.New("boot: AI 排解决策违反冲突闸")
		}
		if action == dt.ActionModify && strings.TrimSpace(d.Content) == "" {
			return nil, errors.New("boot: AI 改写条目缺少正文")
		}
		out = append(out, dt.Decision{
			EntryID: d.EntryID, Action: action, Content: d.Content,
		})
	}
	return out, nil
}

// uspDistiller 是 C09 的延迟适配器。
type uspDistiller struct{ sys *System }

func (d uspDistiller) Distill(ctx context.Context, req dt.DistillRequest) (dt.Draft, error) {
	if d.sys == nil || d.sys.Expertise == nil || d.sys.Expertise.Distiller == nil {
		return dt.Draft{}, errors.New("boot: 精华萃取器（C09）未就绪")
	}
	return d.sys.Expertise.Distiller.Distill(ctx, req)
}

func (d uspDistiller) GetDraft(ctx context.Context, id string) (dt.Draft, error) {
	if d.sys == nil || d.sys.Expertise == nil || d.sys.Expertise.Distiller == nil {
		return dt.Draft{}, errors.New("boot: 精华萃取器（C09）未就绪")
	}
	return d.sys.Expertise.Distiller.GetDraft(ctx, id)
}

func (d uspDistiller) Confirm(ctx context.Context, req dt.ConfirmRequest) (dt.ConfirmResult, error) {
	if d.sys == nil || d.sys.Expertise == nil || d.sys.Expertise.Distiller == nil {
		return dt.ConfirmResult{}, errors.New("boot: 精华萃取器（C09）未就绪")
	}
	return d.sys.Expertise.Distiller.Confirm(ctx, req)
}

// uspPackages 是 C11 的投影适配器：Fetch 固定系统态，Publish 原样转发。
type uspPackages struct {
	repo interface {
		Fetch(context.Context, string, pkg.StorageMode) (pkg.Package, error)
		Publish(context.Context, pkg.PublishRequest) (pkg.Version, error)
	}
}

func (p uspPackages) Fetch(ctx context.Context, ref string) (pkg.Package, error) {
	return p.repo.Fetch(ctx, ref, pkg.ModeSystem)
}

func (p uspPackages) Publish(ctx context.Context, req pkg.PublishRequest) (pkg.Version, error) {
	return p.repo.Publish(ctx, req)
}

// uspTranscriber 语音转写适配器：调用框架外 HTTP 服务（默认本机 8300）。
//
// 对象取不回 / 服务不可达 / 返回空文本——三种失败都原样上抛，由录入侧如实标
// pending_transcript（原件仍归档，不丢）。
type uspTranscriber struct{ sys *System }

func (a uspTranscriber) Transcribe(ctx context.Context, mediaRef, contentType string) (string, error) {
	if a.sys == nil || a.sys.Object == nil {
		return "", errors.New("boot: 对象存储（C25）未就绪")
	}
	bucket, key, ok := splitObjRef(mediaRef)
	if !ok {
		return "", fmt.Errorf("boot: 媒体引用格式非法：%q", mediaRef)
	}
	rc, err := a.sys.Object.Get(ctx, obj.ObjectRef{Bucket: bucket, Key: key})
	if err != nil {
		return "", fmt.Errorf("boot: 取回媒体原件失败：%w", err)
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return "", fmt.Errorf("boot: 读取媒体原件失败：%w", err)
	}
	name := key
	if i := strings.LastIndex(key, "/"); i >= 0 && i+1 < len(key) {
		name = key[i+1:]
	}
	// Dify 等外部服务按文件名后缀与 part 的 Content-Type 判定音频格式；
	// 对象键没有后缀，这里按上传时记录的 contentType 补齐，避免被当成二进制流拒收。
	mimeType := usp.NormalizeMediaType(contentType)
	if mimeType == "" {
		mimeType = "audio/webm"
	}
	fileName := name + audioExtensionOf(mimeType)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + fileName + `"`},
		"Content-Type":        {mimeType},
	})
	if err != nil {
		return "", err
	}
	if _, err := part.Write(raw); err != nil {
		return "", err
	}
	_ = mw.WriteField("content_type", mimeType)
	// 框架外转写服务（8300）要求 request_id 必填（同 ID 幂等）。用媒体引用本身
	// 作请求标识：同一原件稳定得到同一 ID，重放命中服务端缓存，语义与幂等一致。
	_ = mw.WriteField("request_id", mediaRef)
	if err := mw.Close(); err != nil {
		return "", err
	}
	formType := mw.FormDataContentType()
	payload := body.Bytes()

	candidates := a.sys.transcribePoolCandidates()
	if len(candidates) == 0 {
		cfg := a.sys.transcribeConfig()
		candidates = []TranscribePoolConfig{{ID: "asr-default", Endpoint: cfg.Endpoint, TimeoutSeconds: cfg.TimeoutSeconds}}
	}
	var lastErr error
	for i, e := range candidates {
		secret := transcribePoolSecret(e)
		text, callErr := callTranscribeEndpoint(ctx, e.Endpoint, e.TimeoutSeconds, formType, payload, secret)
		if callErr == nil {
			a.sys.markPoolProbe(adc.ServiceTranscribe, e.ID, true, "转写正常", 0)
			return text, nil
		}
		lastErr = callErr
		a.sys.markPoolProbe(adc.ServiceTranscribe, e.ID, false, scrubSecret(callErr.Error(), secret), 0)
		if i < len(candidates)-1 {
			continue
		}
		return "", fmt.Errorf("全部可用语音转写端点均不可用（已尝试 %d 个）：%w", i+1, lastErr)
	}
	return "", lastErr
}

func audioExtensionOf(mimeType string) string {
	switch mimeType {
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/mp4", "audio/x-m4a", "audio/aac":
		return ".m4a"
	case "audio/webm":
		return ".webm"
	default:
		return ".webm"
	}
}

func callTranscribeEndpoint(ctx context.Context, endpoint string, timeoutSec int, formType string, payload []byte, secret string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", formType)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if timeoutSec <= 0 {
		timeoutSec = transcribeDefaultTimeout
	}
	resp, err := (&http.Client{Timeout: time.Duration(timeoutSec) * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("语音转写服务不可达（%s）：%s", endpoint, scrubSecret(err.Error(), secret))
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取转写响应失败：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("语音转写服务返回 %d：%s", resp.StatusCode, scrubSecret(strings.TrimSpace(string(respBody)), secret))
	}
	var parsed struct {
		Text   string `json:"text"`
		Result string `json:"result"`
	}
	if json.Unmarshal(respBody, &parsed) == nil {
		if t := strings.TrimSpace(parsed.Text); t != "" {
			return t, nil
		}
		if t := strings.TrimSpace(parsed.Result); t != "" {
			return t, nil
		}
	}
	if t := strings.TrimSpace(string(respBody)); t != "" {
		return t, nil
	}
	return "", errors.New("语音转写服务返回空文本")
}

var (
	_ usp.Accounts    = (*iamlocal.Service)(nil)
	_ usp.Authorizer  = (*iamlocal.Service)(nil)
	_ usp.Agents      = uspAgents{}
	_ usp.Records     = uspRecords{}
	_ usp.Auditor     = ruleAudit{}
	_ usp.Distiller   = uspDistiller{}
	_ usp.Packages    = uspPackages{}
	_ usp.Transcriber = uspTranscriber{}
	_ usp.MediaStore  = uspMediaStore{}
)
