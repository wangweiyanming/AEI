package userportal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/delivery/userportal/contract"
	uspmem "github.com/aei/aei/internal/delivery/userportal/impl/memstore"
	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

type spAccounts struct{}

func (spAccounts) RegisterAccount(context.Context, string, string, string, []string) error {
	return nil
}
func (spAccounts) Authenticate(context.Context, iam.Credential) (iam.Session, error) {
	return iam.Session{}, nil
}
func (spAccounts) ValidateSession(context.Context, string) (iam.Session, error) {
	return iam.Session{Subject: "u1", TenantID: "t1", Roles: []string{"operator"}}, nil
}
func (spAccounts) Revoke(context.Context, string) error { return nil }

type spAuthz struct{}

func (spAuthz) Authorize(_ context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{Allowed: true}, nil
}

type spAgents struct{ name string }

func (a spAgents) List(context.Context, agm.Filter) ([]agm.AgentSummary, error) { return nil, nil }
func (a spAgents) Get(_ context.Context, req agm.GetRequest) (agm.AgentDetail, error) {
	return agm.AgentDetail{
		AgentSummary: agm.AgentSummary{
			AgentID: req.AgentID, Name: a.name, Named: a.name != "",
			State: "active", CreatedAt: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		},
	}, nil
}
func (a spAgents) StartCreate(context.Context, agm.StartCreateRequest) (agm.SessionRef, error) {
	return agm.SessionRef{}, nil
}
func (a spAgents) Retire(context.Context, agm.RetireRequest) (agm.Result, error) {
	return agm.Result{}, nil
}
func (a spAgents) Update(context.Context, agm.UpdateRequest) (agm.Result, error) {
	return agm.Result{}, nil
}
func (a spAgents) Transit(context.Context, agm.TransitRequest) (agm.Result, error) {
	return agm.Result{}, nil
}
func (a spAgents) Progress(context.Context, agm.JobRequest) (agm.Progress, error) {
	return agm.Progress{}, nil
}

type spRecords struct {
	recs    map[string]raw.Record
	content map[string][]byte
}

func newSPRecords() *spRecords {
	return &spRecords{recs: map[string]raw.Record{}, content: map[string][]byte{}}
}
func (r *spRecords) Append(_ context.Context, req raw.AppendRequest) (string, error) {
	id := "rec-" + string(rune('0'+len(r.recs)+1))
	ref := "obj://aei/raw/" + id
	r.content[ref] = append([]byte(nil), req.Content...)
	r.recs[id] = raw.Record{
		ID: id, Domain: req.Domain, Source: req.Source, Author: req.Author,
		CreatedAt: req.CreatedAt, SourceRef: ref, Metadata: req.Metadata,
		TenantID: req.TenantID,
	}
	return id, nil
}
func (r *spRecords) Get(_ context.Context, req raw.GetRequest) (raw.Record, error) {
	rec, ok := r.recs[req.ID]
	if !ok {
		return raw.Record{}, raw.ErrNotFound
	}
	return rec, nil
}
func (r *spRecords) List(_ context.Context, f raw.ExportFilter, tenantID string, limit int) ([]raw.Record, error) {
	out := make([]raw.Record, 0)
	for _, rec := range r.recs {
		if f.Domain != "" && rec.Domain != f.Domain {
			continue
		}
		if f.Author != "" && rec.Author != f.Author {
			continue
		}
		if tenantID != "" && rec.TenantID != tenantID {
			continue
		}
		out = append(out, rec)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
func (r *spRecords) Content(_ context.Context, ref string) ([]byte, error) {
	return append([]byte(nil), r.content[ref]...), nil
}

type spTagger struct {
	tags []string
	err  error
}

func (t spTagger) Tag(context.Context, string, []string) ([]string, error) { return t.tags, t.err }

func newSPService(ag spAgents, rec *spRecords, tag contract.SpecialtyTagger) *Service {
	return New(
		WithAccounts(spAccounts{}),
		WithAuthorizer(spAuthz{}),
		WithAgents(ag),
		WithRecords(rec),
		WithStore(uspmem.New()),
		WithSpecialtyTagger(tag),
	)
}

func TestScopeStableAcrossRename(t *testing.T) {
	ctx := context.Background()
	sess := iam.Session{Subject: "u1", TenantID: "t1"}
	svc := newSPService(spAgents{name: "设备运维助手"}, newSPRecords(), nil)
	first, err := svc.scopeFor(ctx, sess, "a1", "")
	if err != nil {
		t.Fatalf("首次绑定失败：%v", err)
	}
	if first.Domain != "设备运维助手" {
		t.Fatalf("首次 domain 期望设备运维助手，实得 %q", first.Domain)
	}
	svc.agents = spAgents{name: "改名后的助手"}
	again, err := svc.scopeFor(ctx, sess, "a1", "别的域")
	if err != nil {
		t.Fatalf("改名后取绑定失败：%v", err)
	}
	if again.Domain != "设备运维助手" {
		t.Fatalf("改名后 domain 必须稳定，实得 %q", again.Domain)
	}
}

func TestRefreshSpecialtyLLMAndKeywordFallback(t *testing.T) {
	ctx := context.Background()
	sess := iam.Session{Subject: "u1", TenantID: "t1"}
	rec := newSPRecords()
	_, _ = rec.Append(ctx, raw.AppendRequest{
		Domain: "设备运维助手", Source: raw.SourceText, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(), Content: []byte("联轴器对中偏差导致设备异响，每次检修都要复查联轴器对中。"),
	})
	_, _ = rec.Append(ctx, raw.AppendRequest{
		Domain: "设备运维助手", Source: raw.SourceText, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(), Content: []byte("联轴器对中异常时先停机检查轴承温度，再复核联轴器对中数据。"),
	})

	svc := newSPService(spAgents{name: "设备运维助手"}, rec, spTagger{tags: []string{"设备运维", "故障诊断"}})
	scope, _ := svc.scopeFor(ctx, sess, "a1", "")
	if err := svc.refreshSpecialty(ctx, sess, scope); err != nil {
		t.Fatalf("刷新专业范围失败：%v", err)
	}
	got, _, _ := svc.store.GetAgentScope(ctx, "t1", "u1", "a1")
	if got.SpecialtySource != "llm" || len(got.Specialties) != 2 || got.ExperienceCount != 2 {
		t.Fatalf("模型归纳结果不符：%+v", got)
	}

	// 模型挂了必须降级关键词，且标签非空。
	svc.tagger = spTagger{err: errors.New("model down")}
	if err := svc.refreshSpecialty(ctx, sess, scope); err != nil {
		t.Fatalf("降级刷新不该报错：%v", err)
	}
	got, _, _ = svc.store.GetAgentScope(ctx, "t1", "u1", "a1")
	if got.SpecialtySource != "keyword" || len(got.Specialties) == 0 {
		t.Fatalf("关键词兜底未生效：%+v", got)
	}
	joined := strings.Join(got.Specialties, "|")
	if !strings.Contains(joined, "联轴器") && !strings.Contains(joined, "对中") {
		t.Fatalf("兜底标签没有体现经验主题：%s", joined)
	}
}

func TestSubmitExperienceWithAgentIDTagsScope(t *testing.T) {
	ctx := context.Background()
	svc := newSPService(spAgents{name: "售后客服"}, newSPRecords(), spTagger{tags: []string{"售后客服", "投诉处理"}})
	ref, err := svc.SubmitExperience(ctx, contract.ExperienceRequest{
		AuthRequest:    contract.AuthRequest{SessionToken: "t"},
		AgentID:        "a1",
		Kind:           contract.ExperienceText,
		Content:        "遇到客户投诉先核对订单，再按超时规则给出处理方案。",
		IdempotencyKey: "k1",
	})
	if err != nil {
		t.Fatalf("按 Agent 录入经验失败：%v", err)
	}
	if ref.RecordID == "" {
		t.Fatal("回执缺 record_id")
	}
	scope, ok, err := svc.store.GetAgentScope(ctx, "t1", "u1", "a1")
	if err != nil || !ok {
		t.Fatalf("归属投影未落盘：ok=%v err=%v", ok, err)
	}
	if scope.Domain != "售后客服" || scope.ExperienceCount != 1 || len(scope.Specialties) != 2 {
		t.Fatalf("专业范围未按经验自动标记：%+v", scope)
	}
	rec, err := svc.records.Get(ctx, raw.GetRequest{ID: ref.RecordID, TenantID: "t1"})
	if err != nil || rec.Metadata["agent_id"] != "a1" {
		t.Fatalf("经验元数据缺 agent_id：%+v err=%v", rec.Metadata, err)
	}
}

func TestKeywordFallbackNoSentenceFragments(t *testing.T) {
	ctx := context.Background()
	sess := iam.Session{Subject: "u1", TenantID: "t1"}
	rec := newSPRecords()
	_, _ = rec.Append(ctx, raw.AppendRequest{
		Domain: "设备点检助手", Source: raw.SourceText, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(),
		Content:   []byte("设备震动超过5毫米每秒时，应停机检查轴承和地脚螺栓，排除异常后再启动。"),
	})
	svc := newSPService(spAgents{name: "设备点检助手"}, rec, spTagger{err: errors.New("model down")})
	scope, _ := svc.scopeFor(ctx, sess, "a1", "")
	if err := svc.refreshSpecialty(ctx, sess, scope); err != nil {
		t.Fatalf("降级刷新不该报错：%v", err)
	}
	got, _, _ := svc.store.GetAgentScope(ctx, "t1", "u1", "a1")
	for _, tag := range got.Specialties {
		if strings.ContainsAny(tag, "0123456789，。") || !contract.ValidSpecialtyTag(tag) {
			t.Fatalf("兜底标签仍是句子碎片：%+v", got.Specialties)
		}
	}
	if len(got.Specialties) != 1 || got.Specialties[0] != "设备点检" {
		t.Fatalf("兜底期望只用助手名称派生标签，实得：%+v", got.Specialties)
	}
}

func TestListAssetsUpgradesKeywordScopeToLLM(t *testing.T) {
	ctx := context.Background()
	sess := iam.Session{Subject: "u1", TenantID: "t1"}
	rec := newSPRecords()
	_, _ = rec.Append(ctx, raw.AppendRequest{
		Domain: "设备点检助手", Source: raw.SourceText, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(),
		Content:   []byte("设备震动超过5毫米每秒时，应停机检查轴承和地脚螺栓，排除异常后再启动。"),
	})
	svc := newSPService(spAgents{name: "设备点检助手"}, rec, spTagger{tags: []string{"设备点检", "振动监测", "故障排查"}})
	scope, _ := svc.scopeFor(ctx, sess, "a1", "")
	scope.Specialties = []string{"应停机检查轴承和地脚螺栓", "设备震动超过5毫米每秒时"}
	scope.SpecialtySource = "keyword"
	if err := svc.store.PutAgentScope(ctx, scope); err != nil {
		t.Fatal(err)
	}
	assets, err := svc.ListAssets(ctx, contract.AssetsRequest{AuthRequest: contract.AuthRequest{SessionToken: "t"}})
	if err != nil {
		t.Fatalf("读取资产失败：%v", err)
	}
	if len(assets.AgentScopes) != 1 {
		t.Fatalf("期望 1 个归属投影，实得 %d", len(assets.AgentScopes))
	}
	got := assets.AgentScopes[0]
	if got.SpecialtySource != "llm" || len(got.Specialties) != 3 || got.Specialties[0] != "设备点检" {
		t.Fatalf("存量关键词标签未升级为模型归纳：%+v", got)
	}
	stored, _, _ := svc.store.GetAgentScope(ctx, "t1", "u1", "a1")
	if stored.SpecialtySource != "llm" {
		t.Fatalf("升级结果未落盘：%+v", stored)
	}
}

func TestListAssetsIncludesRecordContents(t *testing.T) {
	ctx := context.Background()
	rec := newSPRecords()
	text := "设备震动超过5毫米每秒时，应停机检查轴承和地脚螺栓。"
	voice := "联轴器对中偏差要在停机后复查。"
	textID, err := rec.Append(ctx, raw.AppendRequest{
		Domain: "设备点检助手", Source: raw.SourceText, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(), Content: []byte(text),
	})
	if err != nil {
		t.Fatal(err)
	}
	transcriptRef := "obj://aei/raw/rec-v.transcript.txt"
	rec.recs["rec-v"] = raw.Record{
		ID: "rec-v", Domain: "设备点检助手", Source: raw.SourceVoice, Author: "u1", TenantID: "t1",
		CreatedAt: time.Now().UTC(), TranscriptRef: transcriptRef,
	}
	rec.content[transcriptRef] = []byte(voice)

	svc := newSPService(spAgents{name: "设备点检助手"}, rec, nil)
	assets, err := svc.ListAssets(ctx, contract.AssetsRequest{AuthRequest: contract.AuthRequest{SessionToken: "t"}})
	if err != nil {
		t.Fatalf("读取资产失败：%v", err)
	}
	if got := assets.RecordContents[textID]; got != text {
		t.Fatalf("文字经验正文不符：got=%q want=%q", got, text)
	}
	if got := assets.RecordContents["rec-v"]; got != voice {
		t.Fatalf("语音经验转写不符：got=%q want=%q", got, voice)
	}
}
