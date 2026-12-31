package editor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/editor/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

type memStore struct {
	pkgs     map[string]contract.VersionedPackage
	err      error
	pubErr   error
	pubCalls int
	lastIdem string
}

func (m *memStore) Load(ctx context.Context, ref string) (contract.VersionedPackage, error) {
	if m.err != nil {
		return contract.VersionedPackage{}, m.err
	}
	vp, ok := m.pkgs[ref]
	if !ok {
		return contract.VersionedPackage{}, aerrors.New(
			aerrors.NewCode("PKG", aerrors.NotFound, 1), "包不存在："+ref)
	}
	return vp, nil
}

func (m *memStore) Publish(ctx context.Context, req contract.PublishRequest) (contract.Version, error) {
	m.pubCalls++
	m.lastIdem = req.IdempotencyKey
	if m.pubErr != nil {
		return contract.Version{}, m.pubErr
	}
	return contract.Version{
		Ref: req.Ref + "@2.0.0", Version: "2.0.0", Previous: "1.0.0",
		CreatedAt: time.Now().UTC(),
	}, nil
}

type policyStub struct {
	governed []string
	govErr   error
	allow    bool
	authErr  error
	asked    int
}

func (p *policyStub) GovernedFields(ctx context.Context, ref string) ([]string, error) {
	return p.governed, p.govErr
}

func (p *policyStub) Authorize(ctx context.Context, req contract.AuthorizeRequest) (contract.AuthorizeResult, error) {
	p.asked++
	if p.authErr != nil {
		return contract.AuthorizeResult{}, p.authErr
	}
	if p.allow {
		return contract.AuthorizeResult{Allowed: true}, nil
	}
	return contract.AuthorizeResult{
		Allowed: false, DeniedPaths: req.Paths, Reason: "非专家角色",
	}, nil
}

type auditStub struct {
	events []contract.AuditEvent
	err    error
}

func (a *auditStub) Emit(ctx context.Context, ev contract.AuditEvent) error {
	if a.err != nil {
		return a.err
	}
	a.events = append(a.events, ev)
	return nil
}

// ---------- 工具 ----------

func content() contract.PackageContent {
	return contract.PackageContent{
		Name:        "predictive_maintenance",
		Version:     "1.0.0",
		Domain:      "industrial_manufacturing",
		Description: "压缩机振动故障诊断",
		Triggers:    []contract.Trigger{{Keyword: "振动异常"}},
		Prompts:     map[string]string{"diagnosis": "你是旋转机械故障诊断专家。"},
		Rules: []contract.Rule{
			{Condition: "振动 2 倍频占主导", Conclusion: "不平衡", Confidence: 0.8},
		},
	}
}

type rig struct {
	svc  *Service
	st   *memStore
	pol  *policyStub
	aud  *auditStub
	view contract.PackageView
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st := &memStore{pkgs: map[string]contract.VersionedPackage{}}
	c := content()
	st.pkgs["industrial_manufacturing/predictive_maintenance"] = contract.VersionedPackage{
		Ref:     "industrial_manufacturing/predictive_maintenance@1.0.0",
		Version: "1.0.0", Content: c, Checksum: c.Checksum(),
	}
	pol := &policyStub{governed: []string{"triggers", "rules"}, allow: true}
	aud := &auditStub{}
	svc, err := New(st, pol, aud, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Open(context.Background(), contract.OpenRequest{
		Ref: "industrial_manufacturing/predictive_maintenance", Actor: "zhang_engineer",
	})
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}
	return &rig{svc: svc, st: st, pol: pol, aud: aud, view: v}
}

func (r *rig) ctx() context.Context { return context.Background() }

// ---------- 构造 ----------

func TestNewRequiresPorts(t *testing.T) {
	st := &memStore{}
	pol := &policyStub{allow: true}
	aud := &auditStub{}
	if _, err := New(nil, pol, aud, nil); err == nil {
		t.Error("缺 store 应报错")
	}
	if _, err := New(st, nil, aud, nil); err == nil {
		t.Error("缺 policy 应报错")
	}
	if _, err := New(st, pol, nil, nil); err == nil {
		t.Error("缺 audit 应报错")
	}
	if s, err := New(st, pol, aud, nil); err != nil || s.reg == nil {
		t.Error("未给注册表时应自建")
	}
}

// ---------- Open ----------

func TestOpenBasics(t *testing.T) {
	r := newRig(t)
	if r.view.SessionID == "" {
		t.Fatal("应给出会话标识")
	}
	if r.view.BaseVersion != "1.0.0" || r.view.BaseChecksum == "" {
		t.Fatalf("锚点不全：%+v", r.view)
	}
	if r.view.Dirty {
		t.Error("刚打开不应有未保存改动")
	}
	if len(r.view.Entries) == 0 {
		t.Error("应给出条目索引")
	}
	// 受治理标记来自策略
	gov := 0
	for _, e := range r.view.Entries {
		if e.Governed {
			gov++
		}
	}
	if gov != 2 {
		t.Errorf("受治理条目应为 2（triggers + rules），实际 %d", gov)
	}
	if len(r.aud.events) != 1 || r.aud.events[0].Action != "open" {
		t.Errorf("应记一条 open 审计，实际 %+v", r.aud.events)
	}
}

func TestOpenErrors(t *testing.T) {
	st := &memStore{}
	pol := &policyStub{allow: true}
	svc, err := New(st, pol, &auditStub{}, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Open(context.Background(), contract.OpenRequest{}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("空 ref 应报 400，实际 %v", err)
	}
	if _, err := svc.Open(context.Background(),
		contract.OpenRequest{Ref: "d/n"}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.NotFound {
		t.Errorf("包不存在应报 404，实际 %v", err)
	}
	// 存储不可用
	st.err = errors.New("存储挂了")
	if _, err := svc.Open(context.Background(),
		contract.OpenRequest{Ref: "d/n"}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Errorf("存储不可用应报 503，实际 %v", err)
	}
}

func TestOpenRejectsInvalidContent(t *testing.T) {
	st := &memStore{pkgs: map[string]contract.VersionedPackage{}}
	bad := contract.PackageContent{Version: "1.0.0", Domain: "d"} // 缺 name
	st.pkgs["d/n"] = contract.VersionedPackage{Ref: "d/n@1.0.0", Version: "1.0.0", Content: bad}
	svc, err := New(st, &policyStub{allow: true}, &auditStub{}, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Open(context.Background(),
		contract.OpenRequest{Ref: "d/n"}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Errorf("内容非法应报 503，实际 %v", err)
	}
}

// ---------- Edit ----------

func TestEditAppliesPatch(t *testing.T) {
	r := newRig(t)
	v, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/0",
		Patch: []contract.PatchOp{
			{Op: contract.OpReplace, Path: "/rules/0/conclusion", Value: "不对中"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !v.Dirty {
		t.Error("改动后应标记为有未保存改动")
	}
	if v.Content.Rules[0].Conclusion != "不对中" {
		t.Errorf("改动未生效：%+v", v.Content.Rules)
	}
	if v.Checksum == v.BaseChecksum {
		t.Error("内容变了指纹必须变")
	}
	if v.Patches != 1 {
		t.Errorf("Patches 应为 1，实际 %d", v.Patches)
	}
}

func TestEditDenied(t *testing.T) {
	r := newRig(t)
	r.pol.allow = false
	_, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/0",
		Patch: []contract.PatchOp{
			{Op: contract.OpReplace, Path: "/rules/0/conclusion", Value: "x"},
		},
	})
	if err == nil {
		t.Fatal("无权应报错")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrDenied.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrDenied.Code, err)
	}
	if r.svc.Health().Status != health.Degraded {
		t.Error("最近一次失败应让健康态降级")
	}
	// **改动一个字节都不该落下去**
	v2, err := r.svc.Open(r.ctx(), contract.OpenRequest{
		Ref: "industrial_manufacturing/predictive_maintenance"})
	if err != nil {
		t.Fatal(err)
	}
	if v2.Content.Rules[0].Conclusion != "不平衡" {
		t.Error("被拒的改动不得落到内容上")
	}
	// 拒绝要进审计
	denied := false
	for _, ev := range r.aud.events {
		if ev.Action == "denied" {
			denied = true
		}
	}
	if !denied {
		t.Error("拒绝应写审计")
	}
}

func TestEditAuthorizerUnavailableIsFailClosed(t *testing.T) {
	r := newRig(t)
	r.pol.authErr = errors.New("C26 挂了")
	_, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	})
	if err == nil {
		t.Fatal("授权不可用应按无权处理")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrDenied.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrDenied.Code, err)
	}
}

func TestEditBadRequests(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("空 session_id 应报 400，实际 %v", err)
	}
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
	}); err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("空 patch 应报 400，实际 %v", err)
	}
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/9",
		Patch: []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("条目不存在应报 400，实际 %v", err)
	}
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: "不存在的会话",
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("会话不存在应报 400，实际 %v", err)
	}
}

func TestEditPatchInvalid(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: "move", Path: "/a", Value: "x"}},
	}); err == nil || aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("非法 patch 应报 400，实际 %v", err)
	}
}

func TestEditRejectsBrokenResult(t *testing.T) {
	r := newRig(t)
	// patch 本身挑不出毛病，但改完之后 confidence 越界
	_, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/0",
		Patch: []contract.PatchOp{
			{Op: contract.OpReplace, Path: "/rules/0/confidence", Value: 9},
		},
	})
	if err == nil {
		t.Fatal("改坏内容应报错")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrPatchInvalid.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrPatchInvalid.Code, err)
	}
}

// ---------- Save ----------

func TestSavePublishesNewVersion(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/0",
		Patch: []contract.PatchOp{
			{Op: contract.OpReplace, Path: "/rules/0/conclusion", Value: "不对中"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	v, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "save-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != "2.0.0" || v.Previous != "1.0.0" {
		t.Errorf("版本不对：%+v", v)
	}
	if r.st.pubCalls != 1 {
		t.Errorf("应发布 1 次，实际 %d", r.st.pubCalls)
	}
	// 保存后会话仍可用，锚点挪到新版本
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "再改"}},
	}); err != nil {
		t.Fatalf("保存后应能继续编辑：%v", err)
	}
	// 审计留痕
	found := false
	for _, ev := range r.aud.events {
		if ev.Action == "save" {
			found = true
		}
	}
	if !found {
		t.Error("保存应写审计")
	}
}

func TestSaveIdempotent(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
			SessionID: r.view.SessionID, IdempotencyKey: "same-key",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if r.st.pubCalls != 1 {
		t.Errorf("同一幂等键重复保存只应发布 1 次，实际 %d", r.st.pubCalls)
	}
}

func TestSaveNoChangeNoVersion(t *testing.T) {
	r := newRig(t)
	v, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != "1.0.0" {
		t.Errorf("无改动不应产生新版本，实际 %s", v.Version)
	}
	if r.st.pubCalls != 0 {
		t.Errorf("无改动不应发布，实际 %d 次", r.st.pubCalls)
	}
}

func TestSaveConflictOnVersion(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	// 别人发了新版本
	r.st.pkgs["industrial_manufacturing/predictive_maintenance"] = contract.VersionedPackage{
		Ref: "industrial_manufacturing/predictive_maintenance@1.1.0", Version: "1.1.0",
		Content: content(), Checksum: content().Checksum(),
	}
	_, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	})
	if err == nil {
		t.Fatal("版本已被他人更新应报冲突")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrVersionConflict.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrVersionConflict.Code, err)
	}
	if r.st.pubCalls != 0 {
		t.Error("冲突时绝不发布")
	}
}

func TestSaveConflictOnChecksum(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	// 版本号没变但内容被改了（例如 C11 侧直接改了库）
	other := content()
	other.Description = "别人改的"
	r.st.pkgs["industrial_manufacturing/predictive_maintenance"] = contract.VersionedPackage{
		Ref: "industrial_manufacturing/predictive_maintenance@1.0.0", Version: "1.0.0",
		Content: other, Checksum: other.Checksum(),
	}
	_, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	})
	if err == nil {
		t.Fatal("版本相同但内容已变也应报冲突")
	}
	if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrVersionConflict.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrVersionConflict.Code, err)
	}
}

func TestSaveDenied(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.pol.allow = false
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	}); err == nil {
		t.Fatal("无权保存应报错")
	} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrDenied.Code {
		t.Fatalf("应报 %s，实际 %v", contract.ErrDenied.Code, err)
	}
	if r.st.pubCalls != 0 {
		t.Error("被拒时绝不发布")
	}
}

func TestSavePublishError(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.st.pubErr = aerrors.New(aerrors.NewCode("PKG", aerrors.Conflict, 3), "版本冲突")
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	}); err == nil {
		t.Fatal("发布失败应报错")
	} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrVersionConflict.Code {
		t.Fatalf("C11 的 409 应映射为 %s，实际 %v", contract.ErrVersionConflict.Code, err)
	}
	r.st.pubErr = errors.New("存储挂了")
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k2",
	}); err == nil || aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Fatalf("发布失败应报 503，实际 %v", err)
	}
}

func TestSaveCannotVerifyVersion(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	r.st.err = errors.New("存储挂了")
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k",
	}); err == nil || aerrors.CategoryOf(err) != aerrors.Unavailable {
		t.Fatalf("无法确认当前版本应中止并报 503，实际 %v", err)
	}
	if r.st.pubCalls != 0 {
		t.Error("无法确认版本时绝不发布")
	}
}

func TestSaveRequiresIdempotencyKey(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("缺幂等键应报 400，实际 %v", err)
	}
}

// ---------- Diff ----------

func TestDiffTwoVersions(t *testing.T) {
	r := newRig(t)
	newer := content()
	newer.Description = "新说明"
	r.st.pkgs["industrial_manufacturing/predictive_maintenance@1.0.0"] = contract.VersionedPackage{
		Ref: "industrial_manufacturing/predictive_maintenance@1.0.0", Version: "1.0.0",
		Content: content(), Checksum: content().Checksum(),
	}
	r.st.pkgs["industrial_manufacturing/predictive_maintenance@2.0.0"] = contract.VersionedPackage{
		Ref: "industrial_manufacturing/predictive_maintenance@2.0.0", Version: "2.0.0",
		Content: newer, Checksum: newer.Checksum(),
	}
	got, err := r.svc.Diff(r.ctx(), contract.DiffRequest{
		Ref: "industrial_manufacturing/predictive_maintenance", From: "1.0.0", To: "2.0.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "/description" || got[0].Op != contract.OpReplace {
		t.Fatalf("差异不符：%+v", got)
	}
}

func TestDiffErrors(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Diff(r.ctx(), contract.DiffRequest{}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("空 ref 应报 400，实际 %v", err)
	}
	if _, err := r.svc.Diff(r.ctx(), contract.DiffRequest{
		Ref: "industrial_manufacturing/predictive_maintenance", From: "1.0.0"}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Errorf("缺 to 应报 400，实际 %v", err)
	}
	if _, err := r.svc.Diff(r.ctx(), contract.DiffRequest{
		Ref: "industrial_manufacturing/predictive_maintenance", From: "9.9.9", To: "1.0.0"}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.NotFound {
		t.Errorf("版本不存在应报 404，实际 %v", err)
	}
}

// ---------- 审计绝不丢弃 ----------

func TestAuditPendingAndFlush(t *testing.T) {
	r := newRig(t)
	r.aud.err = errors.New("审计服务挂了")
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err) // 审计失败不影响编辑本身
	}
	if got := r.svc.PendingAudit(); len(got) != 1 {
		t.Fatalf("应有 1 条待补写，实际 %d", len(got))
	}
	if r.svc.Health().Status != health.Degraded {
		t.Error("审计欠账应让健康态降级")
	}
	// 恢复后下一次写操作应先补写
	r.aud.err = nil
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "y"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := r.svc.PendingAudit(); len(got) != 0 {
		t.Errorf("恢复后应补写干净，实际还有 %d 条", len(got))
	}
	if len(r.aud.events) != 3 {
		t.Errorf("应补上 1 条 + 新写 1 条 + open 1 条，实际 %d", len(r.aud.events))
	}
}

func TestPendingAuditCapped(t *testing.T) {
	r := newRig(t)
	r.aud.err = errors.New("一直挂")
	for i := 0; i < contract.MaxPendingAudit+10; i++ {
		if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
			SessionID: r.view.SessionID,
			Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(r.svc.PendingAudit()); got > contract.MaxPendingAudit {
		t.Fatalf("待补队列应截断到 %d，实际 %d", contract.MaxPendingAudit, got)
	}
}

// ---------- 会话 ----------

func TestSessionExpiry(t *testing.T) {
	r := newRig(t)
	r.svc.mu.Lock()
	r.svc.sessions[r.view.SessionID].UpdatedAt = time.Now().UTC().Add(-contract.MaxSessionAge - time.Minute)
	r.svc.mu.Unlock()
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err == nil || !strings.Contains(err.Error(), "重新打开") {
		t.Errorf("超期会话应要求重新打开，实际 %v", err)
	}
}

func TestSessionEviction(t *testing.T) {
	r := newRig(t)
	r.svc.mu.Lock()
	for i := 0; i < contract.MaxSessions+5; i++ {
		id := "s" + itoa(i)
		r.svc.sessions[id] = &session{ID: id, UpdatedAt: time.Now().UTC()}
	}
	for id, s := range r.svc.sessions {
		if s.ID != r.view.SessionID {
			s.UpdatedAt = time.Now().UTC().Add(-contract.MaxSessionAge - time.Minute)
			_ = id
		}
	}
	r.svc.mu.Unlock()
	// 再开一个会触发回收
	if _, err := r.svc.Open(r.ctx(), contract.OpenRequest{
		Ref: "industrial_manufacturing/predictive_maintenance"}); err != nil {
		t.Fatal(err)
	}
	r.svc.mu.RLock()
	n := len(r.svc.sessions)
	r.svc.mu.RUnlock()
	if n > contract.MaxSessions {
		t.Errorf("会话数应被压到上限内，实际 %d", n)
	}
}

// ---------- 健康与指标 ----------

func TestHealthNoDown(t *testing.T) {
	r := newRig(t)
	if _, err := r.svc.Edit(r.ctx(), contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Save(r.ctx(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	rep := r.svc.Health()
	if rep.Status == health.Down {
		t.Errorf("本组件不应有 down 态，实际 %s", rep.Status)
	}
	if rep.Status != health.Healthy {
		t.Errorf("一切正常应 healthy，实际 %s（%+v）", rep.Status, rep.Checks)
	}
}

func TestMetrics(t *testing.T) {
	reg := metrics.NewMem()
	st := &memStore{pkgs: map[string]contract.VersionedPackage{}}
	c := content()
	st.pkgs["d/n"] = contract.VersionedPackage{Ref: "d/n@1.0.0", Version: "1.0.0",
		Content: c, Checksum: c.Checksum()}
	svc, err := New(st, &policyStub{allow: true}, &auditStub{}, reg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Open(context.Background(), contract.OpenRequest{Ref: "d/n", Actor: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Edit(context.Background(), contract.EditRequest{
		SessionID: v.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save(context.Background(), contract.SaveRequest{
		SessionID: v.SessionID, IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	snap := reg.Snapshot()
	if snap[contract.MetricSaveTotal] != 1 {
		t.Errorf("save_total 应为 1，实际 %v", snap[contract.MetricSaveTotal])
	}
	// 再来一次拒绝与冲突
	pol := &policyStub{allow: false}
	svc2, _ := New(st, pol, &auditStub{}, reg)
	v2, _ := svc2.Open(context.Background(), contract.OpenRequest{Ref: "d/n", Actor: "a"})
	if _, err := svc2.Edit(context.Background(), contract.EditRequest{
		SessionID: v2.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err == nil {
		t.Fatal("应被拒")
	}
	snap = reg.Snapshot()
	if snap[contract.MetricDeniedTotal] != 1 {
		t.Errorf("denied_total 应为 1，实际 %v", snap[contract.MetricDeniedTotal])
	}
}

// ---------- 契约一致性 ----------

func TestImplementsContract(t *testing.T) {
	var _ contract.Editor = (*Service)(nil)
}

func TestBaseOf(t *testing.T) {
	if got := baseOf("d/n@1.0.0"); got != "d/n" {
		t.Errorf("got %q", got)
	}
	if got := baseOf("d/n"); got != "d/n" {
		t.Errorf("got %q", got)
	}
}

func TestItoa(t *testing.T) {
	if got := itoa(-5); got != "-5" {
		t.Errorf("got %q", got)
	}
	if got := itoa(0); got != "0" {
		t.Errorf("got %q", got)
	}
}
