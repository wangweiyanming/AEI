package userportal

import (
	"context"
	"errors"
	"testing"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	uspmem "github.com/aei/aei/internal/delivery/userportal/impl/memstore"
	ext "github.com/aei/aei/internal/expertise/distiller/contract"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

type arDistiller struct {
	draft    ext.Draft
	decision []ext.Decision
	confirm  bool
}

func (d *arDistiller) Distill(context.Context, ext.DistillRequest) (ext.Draft, error) {
	return d.draft, nil
}
func (d *arDistiller) GetDraft(context.Context, string) (ext.Draft, error) {
	return d.draft, nil
}
func (d *arDistiller) Confirm(_ context.Context, req ext.ConfirmRequest) (ext.ConfirmResult, error) {
	d.confirm = true
	d.decision = req.Decisions
	return ext.ConfirmResult{EntryIDs: []string{"e1"}, PackageVersion: "1.0.1"}, nil
}

type arPackages struct{}

func (arPackages) Fetch(context.Context, string) (pkg.Package, error) {
	return pkg.Package{}, nil
}
func (arPackages) Publish(context.Context, pkg.PublishRequest) (pkg.Version, error) {
	return pkg.Version{}, nil
}

type arResolver struct {
	decisions []ext.Decision
	err       error
}

func (r arResolver) Resolve(context.Context, ext.Draft) ([]ext.Decision, error) {
	return r.decisions, r.err
}

func autoDraft() ext.Draft {
	return ext.Draft{
		ID: "d1", TargetPackage: "合同审核助手/experience",
		Entries: []ext.Entry{
			{ID: "e1", Type: ext.TypeLogic, Content: "付款条款须写明验收后 30 日内支付"},
			{ID: "e2", Type: ext.TypePitfall, Content: "违约金按日万分之五计算",
				Conflicts: []ext.Conflict{{ExistingEntryID: "p:1", Reason: "与已有规则重复"}}},
		},
	}
}

func TestFallbackAutoDecisionsRejectsConflicts(t *testing.T) {
	got := FallbackAutoDecisions(autoDraft())
	if len(got) != 2 || got[0].Action != ext.ActionAccept || got[1].Action != ext.ActionReject {
		t.Fatalf("兜底决定不对：%+v", got)
	}
}

func TestValidateAutoDecisions(t *testing.T) {
	draft := autoDraft()
	valid := []ext.Decision{
		{EntryID: "e1", Action: ext.ActionAccept},
		{EntryID: "e2", Action: ext.ActionModify, Content: "违约金上限为合同总额 5%，按日万分之五计"},
	}
	if err := validateAutoDecisions(draft, valid); err != nil {
		t.Fatalf("合法 AI 决定被拒：%v", err)
	}
	bad := [][]ext.Decision{
		valid[:1],
		{{EntryID: "e1", Action: ext.ActionAccept}, {EntryID: "e2", Action: ext.ActionAccept}},
		{{EntryID: "e1", Action: ext.ActionAccept}, {EntryID: "e2", Action: ext.ActionModify, Content: "   "}},
		{{EntryID: "e1", Action: ext.ActionAccept}, {EntryID: "ghost", Action: ext.ActionReject}},
		{{EntryID: "e1", Action: ext.ActionAccept}, {EntryID: "e1", Action: ext.ActionAccept}},
	}
	for i, decisions := range bad {
		if err := validateAutoDecisions(draft, decisions); err == nil {
			t.Fatalf("第 %d 组非法决定未被拦下：%+v", i, decisions)
		}
	}
}

func TestAutoDistillResolvesAndConfirms(t *testing.T) {
	ctx := context.Background()
	sess := iam.Session{Subject: "u1", TenantID: "t1"}
	d := &arDistiller{draft: autoDraft()}
	svc := New(
		WithAccounts(spAccounts{}),
		WithAuthorizer(spAuthz{}),
		WithAgents(spAgents{name: "合同审核助手"}),
		WithRecords(newSPRecords()),
		WithStore(uspmem.New()),
		WithDistiller(d),
		WithPackages(arPackages{}),
		WithDistillPackage("experience"),
		WithAutoResolver(arResolver{decisions: []ext.Decision{
			{EntryID: "e1", Action: ext.ActionAccept},
			{EntryID: "e2", Action: ext.ActionModify, Content: "违约金按日万分之五计算，总额不超过合同价 5%"},
		}}),
	)
	req := contract.ExperienceRequest{
		AuthRequest: contract.AuthRequest{SessionToken: "t"},
		AgentID:     "a1", Kind: contract.ExperienceText,
		Content: "付款条款须写明验收后 30 日内支付", IdempotencyKey: "k1",
	}
	ref := contract.Ref{RecordID: "rec-1", TranscriptStatus: contract.TranscriptNotRequired}
	got := svc.autoDistill(ctx, sess, req, "rec-1", &ref)
	if got != contract.DistillConfirmed {
		t.Fatalf("期望自动固化，实得 %q reason=%q", got, ref.DistillReason)
	}
	if !d.confirm || len(d.decision) != 2 || d.decision[1].Action != ext.ActionModify {
		t.Fatalf("C09 Confirm 未按 AI 决定执行：%+v", d.decision)
	}

	// AI 排解失败时保留草稿供人工兜底，不推翻归档。
	d.confirm = false
	svc.resolver = arResolver{err: errors.New("model down")}
	ref2 := contract.Ref{RecordID: "rec-2", TranscriptStatus: contract.TranscriptNotRequired}
	got2 := svc.autoDistill(ctx, sess, req, "rec-2", &ref2)
	if got2 != contract.DistillDrafted || ref2.DistillDraftID != "d1" || d.confirm {
		t.Fatalf("AI 失败应保留草稿且不固化：state=%q draft=%q confirm=%v", got2, ref2.DistillDraftID, d.confirm)
	}
}
