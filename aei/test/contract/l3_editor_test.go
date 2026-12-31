package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/editor/contract"
	"github.com/aei/aei/internal/expertise/editor/impl/editor"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

type edStore struct {
	pkgs   map[string]contract.VersionedPackage
	err    error
	pubErr error
	calls  int
}

func (s *edStore) Load(context.Context, string) (contract.VersionedPackage, error) {
	if s.err != nil {
		return contract.VersionedPackage{}, s.err
	}
	return contract.VersionedPackage{}, aerrors.New(
		aerrors.NewCode("PKG", aerrors.NotFound, 1), "包不存在")
}

func (s *edStore) Publish(context.Context, contract.PublishRequest) (contract.Version, error) {
	s.calls++
	if s.pubErr != nil {
		return contract.Version{}, s.pubErr
	}
	return contract.Version{Ref: "d/n@2.0.0", Version: "2.0.0",
		Previous: "1.0.0", CreatedAt: time.Now().UTC()}, nil
}

// edStore2 可用的存储替身（`edStore` 只用于错误路径）。
type edStore2 struct {
	current contract.VersionedPackage
	byVer   map[string]contract.VersionedPackage
	calls   int
}

func (s *edStore2) Load(_ context.Context, ref string) (contract.VersionedPackage, error) {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		vp, ok := s.byVer[ref[i+1:]]
		if !ok {
			return contract.VersionedPackage{}, aerrors.New(
				aerrors.NewCode("PKG", aerrors.NotFound, 1), "版本不存在："+ref)
		}
		return vp, nil
	}
	return s.current, nil
}

func (s *edStore2) Publish(_ context.Context, _ contract.PublishRequest) (contract.Version, error) {
	s.calls++
	return contract.Version{Ref: "industrial_manufacturing/pm@2.0.0", Version: "2.0.0",
		Previous: s.current.Version, CreatedAt: time.Now().UTC()}, nil
}

type edPolicy struct {
	governed []string
	allow    bool
	err      error
}

func (p *edPolicy) GovernedFields(context.Context, string) ([]string, error) {
	return p.governed, nil
}

func (p *edPolicy) Authorize(_ context.Context, req contract.AuthorizeRequest) (contract.AuthorizeResult, error) {
	if p.err != nil {
		return contract.AuthorizeResult{}, p.err
	}
	if p.allow {
		return contract.AuthorizeResult{Allowed: true}, nil
	}
	return contract.AuthorizeResult{Allowed: false, DeniedPaths: req.Paths, Reason: "非专家角色"}, nil
}

type edAudit struct {
	evs []contract.AuditEvent
	err error
}

func (a *edAudit) Emit(_ context.Context, ev contract.AuditEvent) error {
	if a.err != nil {
		return a.err
	}
	a.evs = append(a.evs, ev)
	return nil
}

// ---------- 工具 ----------

func edContent() contract.PackageContent {
	return contract.PackageContent{
		Name:        "pm",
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

type edRig struct {
	svc  *editor.Service
	st   *edStore2
	pol  *edPolicy
	aud  *edAudit
	view contract.PackageView
}

func newEdRig(t *testing.T) *edRig {
	t.Helper()
	c := edContent()
	st := &edStore2{
		current: contract.VersionedPackage{
			Ref: "industrial_manufacturing/pm@1.0.0", Version: "1.0.0",
			Content: c, Checksum: c.Checksum(),
		},
		byVer: map[string]contract.VersionedPackage{"1.0.0": {
			Ref: "industrial_manufacturing/pm@1.0.0", Version: "1.0.0",
			Content: c, Checksum: c.Checksum(),
		}},
	}
	pol := &edPolicy{governed: []string{"triggers", "rules"}, allow: true}
	aud := &edAudit{}
	svc, err := editor.New(st, pol, aud, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	v, err := svc.Open(context.Background(), contract.OpenRequest{
		Ref: "industrial_manufacturing/pm", Actor: "zhang_engineer"})
	if err != nil {
		t.Fatal(err)
	}
	return &edRig{svc: svc, st: st, pol: pol, aud: aud, view: v}
}

// TestContractEditorC18 逐条验 C13 契约卡的字段。
func TestContractEditorC18(t *testing.T) {
	t.Run("组件编号与错误码域", func(t *testing.T) {
		if contract.Component != "C13" {
			t.Errorf("组件编号应为 C13，实际 %s", contract.Component)
		}
		if contract.Domain != "EDT" {
			t.Errorf("错误码域应为 EDT，实际 %s", contract.Domain)
		}
		for _, c := range []string{"EDT-403-001", "EDT-400-002", "EDT-409-003"} {
			if !strings.HasPrefix(c, contract.Domain+"-") {
				t.Errorf("错误码 %s 不属于域 %s", c, contract.Domain)
			}
		}
	})

	t.Run("四个接口齐备", func(t *testing.T) {
		var _ contract.Editor = (*editor.Service)(nil)
	})

	t.Run("本地操作 1s", func(t *testing.T) {
		if contract.LocalOpTimeout != time.Second {
			t.Errorf("本地操作预算应为 1s，实际 %v", contract.LocalOpTimeout)
		}
	})

	t.Run("指标名对上契约卡", func(t *testing.T) {
		want := []string{"aei_editor_save_total", "aei_editor_denied_total",
			"aei_editor_conflict_total"}
		got := []string{contract.MetricSaveTotal, contract.MetricDeniedTotal,
			contract.MetricConflictTotal}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("指标名应为 %s，实际 %s", want[i], got[i])
			}
		}
	})

	t.Run("patch 输入 Schema 是 {op, path, value}", func(t *testing.T) {
		b, err := json.Marshal(contract.PatchOp{Op: "replace", Path: "/name", Value: "x"})
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"op", "path", "value"} {
			if _, ok := m[k]; !ok {
				t.Errorf("patch 缺少字段 %s", k)
			}
		}
	})
}

// TestContractEditorOpenEditSave 验 `Open → Edit → Save` 的主链路。
func TestContractEditorOpenEditSave(t *testing.T) {
	r := newEdRig(t)
	ctx := context.Background()

	// 所见必须与运行期加载一致
	if r.view.Content.Checksum() != r.st.current.Checksum {
		t.Fatal("视图内容必须就是运行期加载的那份")
	}
	if r.view.BaseVersion != "1.0.0" {
		t.Errorf("锚点应为 1.0.0，实际 %s", r.view.BaseVersion)
	}

	edited, err := r.svc.Edit(ctx, contract.EditRequest{
		SessionID: r.view.SessionID, Entry: "rules/0",
		Patch: []contract.PatchOp{
			{Op: contract.OpReplace, Path: "/rules/0/conclusion", Value: "不对中"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !edited.Dirty {
		t.Error("改动后应标记为未保存")
	}
	if edited.Content.Rules[0].Conclusion != "不对中" {
		t.Errorf("改动未生效：%+v", edited.Content.Rules)
	}

	v, err := r.svc.Save(ctx, contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "idem-1"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != "2.0.0" || v.Previous != "1.0.0" {
		t.Errorf("版本不对：%+v", v)
	}
}

// TestContractEditorErrors 验三个契约错误码。
func TestContractEditorErrors(t *testing.T) {
	t.Run("EDT-403-001 非专家角色改受治理字段", func(t *testing.T) {
		r := newEdRig(t)
		r.pol.allow = false
		_, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID, Entry: "rules/0",
			Patch: []contract.PatchOp{
				{Op: contract.OpReplace, Path: "/rules/0/conclusion", Value: "x"}},
		})
		if err == nil {
			t.Fatal("应被拒")
		}
		if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrDenied.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrDenied.Code, err)
		}
		// 授权不可用时同样按无权处理（fail-closed）
		r2 := newEdRig(t)
		r2.pol.err = errors.New("C26 挂了")
		if _, err := r2.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r2.view.SessionID,
			Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
		}); err == nil {
			t.Fatal("授权不可用应被拒")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrDenied.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrDenied.Code, err)
		}
	})

	t.Run("EDT-400-002 patch 非法", func(t *testing.T) {
		r := newEdRig(t)
		if _, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID,
			Patch:     []contract.PatchOp{{Op: "move", Path: "/a", Value: "x"}},
		}); err == nil {
			t.Fatal("非法 patch 应报错")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrPatchInvalid.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrPatchInvalid.Code, err)
		}
		// 改完之后内容不合法，同样是 400-002
		if _, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID, Entry: "rules/0",
			Patch: []contract.PatchOp{
				{Op: contract.OpReplace, Path: "/rules/0/confidence", Value: 9}},
		}); err == nil {
			t.Fatal("改坏内容应报错")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrPatchInvalid.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrPatchInvalid.Code, err)
		}
	})

	t.Run("EDT-409-003 版本已被他人更新", func(t *testing.T) {
		r := newEdRig(t)
		if _, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID,
			Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
		}); err != nil {
			t.Fatal(err)
		}
		other := edContent()
		other.Description = "别人改的"
		r.st.current = contract.VersionedPackage{
			Ref: "industrial_manufacturing/pm@1.1.0", Version: "1.1.0",
			Content: other, Checksum: other.Checksum(),
		}
		_, err := r.svc.Save(context.Background(), contract.SaveRequest{
			SessionID: r.view.SessionID, IdempotencyKey: "k"})
		if err == nil {
			t.Fatal("版本已被他人更新应报冲突")
		}
		if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrVersionConflict.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrVersionConflict.Code, err)
		}
		if r.st.calls != 0 {
			t.Error("冲突时绝不发布")
		}
	})
}

// TestContractEditorDegradation 验降级：**不可用→只读浏览仍可用，编辑阻断**。
func TestContractEditorDegradation(t *testing.T) {
	t.Run("端口缺失即装配失败", func(t *testing.T) {
		st := &edStore2{}
		pol := &edPolicy{allow: true}
		aud := &edAudit{}
		if _, err := editor.New(nil, pol, aud, nil); err == nil {
			t.Error("缺 store 应报错")
		}
		if _, err := editor.New(st, nil, aud, nil); err == nil {
			t.Error("缺 policy 应报错")
		}
		if _, err := editor.New(st, pol, nil, nil); err == nil {
			t.Error("缺 audit 应报错")
		}
	})

	t.Run("内容取不到时打开失败而不是给空视图", func(t *testing.T) {
		svc, err := editor.New(&edStore{err: errors.New("C11 挂了")},
			&edPolicy{allow: true}, &edAudit{}, metrics.NewMem())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Open(context.Background(), contract.OpenRequest{Ref: "d/n"}); err == nil {
			t.Fatal("取不到内容应报错，而不是返回一个空视图让人以为包本来就是空的")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrUnavailable.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrUnavailable.Code, err)
		}
	})

	t.Run("审计失败不阻断编辑，但必须留得下", func(t *testing.T) {
		r := newEdRig(t)
		r.aud.err = errors.New("C21 挂了")
		if _, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID,
			Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
		}); err != nil {
			t.Fatalf("审计失败不应阻断编辑：%v", err)
		}
		if got := r.svc.PendingAudit(); len(got) != 1 {
			t.Fatalf("应有 1 条待补写审计，实际 %d", len(got))
		}
		if r.svc.Health().Status != health.Degraded {
			t.Error("审计欠账应让健康态降级")
		}
		r.aud.err = nil
		if _, err := r.svc.Edit(context.Background(), contract.EditRequest{
			SessionID: r.view.SessionID,
			Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "y"}},
		}); err != nil {
			t.Fatal(err)
		}
		if got := r.svc.PendingAudit(); len(got) != 0 {
			t.Errorf("恢复后应补写干净，实际还有 %d 条", len(got))
		}
	})
}

// TestContractEditorSaveIdempotent 验"保存需幂等键"。
func TestContractEditorSaveIdempotent(t *testing.T) {
	r := newEdRig(t)
	ctx := context.Background()
	if _, err := r.svc.Edit(ctx, contract.EditRequest{
		SessionID: r.view.SessionID,
		Patch:     []contract.PatchOp{{Op: contract.OpReplace, Path: "/description", Value: "x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Save(ctx, contract.SaveRequest{
		SessionID: r.view.SessionID}); err == nil ||
		aerrors.CategoryOf(err) != aerrors.BadRequest {
		t.Fatalf("缺幂等键应报 400，实际 %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.svc.Save(ctx, contract.SaveRequest{
			SessionID: r.view.SessionID, IdempotencyKey: "same"}); err != nil {
			t.Fatal(err)
		}
	}
	if r.st.calls != 1 {
		t.Errorf("同一幂等键重复保存只应发布 1 次，实际 %d", r.st.calls)
	}
}

// TestContractEditorNoChangeNoVersion 验"无改动不产生新版本"。
func TestContractEditorNoChangeNoVersion(t *testing.T) {
	r := newEdRig(t)
	v, err := r.svc.Save(context.Background(), contract.SaveRequest{
		SessionID: r.view.SessionID, IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Version != "1.0.0" || r.st.calls != 0 {
		t.Errorf("无改动不应发布：%+v / %d 次", v, r.st.calls)
	}
}

// TestContractEditorDiff 验 `Diff(v1, v2)`。
func TestContractEditorDiff(t *testing.T) {
	r := newEdRig(t)
	newer := edContent()
	newer.Description = "新说明"
	r.st.byVer["2.0.0"] = contract.VersionedPackage{
		Ref: "industrial_manufacturing/pm@2.0.0", Version: "2.0.0",
		Content: newer, Checksum: newer.Checksum(),
	}
	got, err := r.svc.Diff(context.Background(), contract.DiffRequest{
		Ref: "industrial_manufacturing/pm", From: "1.0.0", To: "2.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "/description" || got[0].Op != contract.OpReplace {
		t.Fatalf("差异不符：%+v", got)
	}
	// 同一版本无差异
	same, err := r.svc.Diff(context.Background(), contract.DiffRequest{
		Ref: "industrial_manufacturing/pm", From: "1.0.0", To: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if len(same) != 0 {
		t.Errorf("同版本应无差异，实际 %+v", same)
	}
}

// TestContractEditorNoDownState 验健康态：本组件没有 down 态。
func TestContractEditorNoDownState(t *testing.T) {
	r := newEdRig(t)
	rep := r.svc.Health()
	if rep.Status == health.Down {
		t.Errorf("本组件不应有 down 态，实际 %s", rep.Status)
	}
	if rep.Status != health.Healthy {
		t.Errorf("一切正常应 healthy，实际 %s（%+v）", rep.Status, rep.Checks)
	}
}
