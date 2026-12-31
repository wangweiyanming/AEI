package contract_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/distiller/contract"
	"github.com/aei/aei/internal/expertise/distiller/impl/distiller"
	"github.com/aei/aei/internal/expertise/distiller/impl/memdraft"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

// distArchive 原料库替身（C08 投影）。
type distArchive struct {
	items map[string]contract.RawMaterial
	fail  bool
}

func (a *distArchive) Get(_ context.Context, id string) (contract.RawMaterial, error) {
	if a.fail {
		return contract.RawMaterial{}, errors.Wrap(contract.ErrUnavailable.Code, "原料库不可用", nil)
	}
	m, ok := a.items[id]
	if !ok {
		return contract.RawMaterial{}, errors.Wrap(contract.ErrRawMissing.Code, "原料不存在", nil)
	}
	return m, nil
}

// distModel 模型替身（C01 投影）。
type distModel struct {
	reply string
	err   error
	last  contract.ModelRequest
}

func (m *distModel) Chat(_ context.Context, req contract.ModelRequest) (contract.ModelReply, error) {
	m.last = req
	if m.err != nil {
		return contract.ModelReply{}, m.err
	}
	return contract.ModelReply{Text: m.reply, Model: req.Model, Provider: "test"}, nil
}

// distParser 解析器替身（C05 投影）。
//
// 只做契约里写明的那几项校验：必须有 entries 数组、
// 每条必须有 type / content / source_refs。**失败时 data 恒为 nil**，
// 与 C05 的"绝不给半成品"同口径。
type distParser struct {
	data map[string]any
	err  error
}

func (p *distParser) Parse(_ context.Context, raw string, _ int) (map[string]any, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.data != nil {
		return p.data, nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, errors.Wrap(contract.ErrModelOutput.Code, "JSON 解析失败", err)
	}
	list, ok := out["entries"].([]any)
	if !ok {
		return nil, errors.Wrap(contract.ErrModelOutput.Code, "缺少 entries", nil)
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errors.Wrap(contract.ErrModelOutput.Code, "条目不是对象", nil)
		}
		for _, k := range []string{"type", "content"} {
			if _, ok := m[k]; !ok {
				return nil, errors.Wrap(contract.ErrModelOutput.Code, "条目缺少 "+k, nil)
			}
		}
	}
	return out, nil
}

// distContent 原始内容替身（C25 投影）。
type distContent struct {
	data map[string][]byte
}

func (c *distContent) Get(_ context.Context, ref string) ([]byte, error) {
	b, ok := c.data[ref]
	if !ok {
		return nil, errors.Wrap(contract.ErrUnavailable.Code, "对象不存在："+ref, nil)
	}
	return b, nil
}

// distTarget 固化目标替身（C07 投影）。
type distTarget struct {
	existing []contract.ExistingEntry
	loadErr  error
	commit   contract.CommitRequest
	result   contract.CommitResult
	commitN  int
	commits  int
	fail     bool
}

func (t *distTarget) Load(_ context.Context, _ string) ([]contract.ExistingEntry, error) {
	if t.loadErr != nil {
		return nil, t.loadErr
	}
	return t.existing, nil
}

func (t *distTarget) Commit(_ context.Context, req contract.CommitRequest) (contract.CommitResult, error) {
	t.commits++
	if t.fail {
		return contract.CommitResult{}, errors.Wrap(contract.ErrUnavailable.Code, "固化目标不可用", nil)
	}
	t.commit = req
	out := t.result
	if out.PackageVersion == "" {
		out.PackageVersion = "1.1.0"
	}
	if out.PreviousVersion == "" {
		out.PreviousVersion = "1.0.0"
	}
	if len(out.EntryIDs) == 0 {
		for _, e := range req.Entries {
			out.EntryIDs = append(out.EntryIDs, e.ID)
		}
	}
	return out, nil
}

// distEval 评估器替身（C10 投影）。
type distEval struct {
	passed bool
	reason string
	err    error
}

func (e *distEval) Evaluate(_ context.Context, _ contract.EvaluateRequest) (contract.EvaluateReport, error) {
	if e.err != nil {
		return contract.EvaluateReport{}, e.err
	}
	return contract.EvaluateReport{Passed: e.passed, Reason: e.reason}, nil
}

// distAuthz 确认权判定替身（C26 投影）。
type distAuthz struct {
	allow bool
	err   error
}

func (a *distAuthz) CanConfirm(_ context.Context, _, _, _ string) (bool, string, error) {
	if a.err != nil {
		return false, "", a.err
	}
	return a.allow, "", nil
}

// distAudit 审计替身（C21 投影）。
type distAudit struct {
	events []contract.AuditEvent
}

func (a *distAudit) Emit(_ context.Context, ev contract.AuditEvent) error {
	a.events = append(a.events, ev)
	return nil
}

// distAlerter 告警替身。
type distAlerter struct {
	msgs []string
}

func (a *distAlerter) Alert(_ context.Context, level, message string) {
	a.msgs = append(a.msgs, level+":"+message)
}

// ---------- 装配 ----------

type distFixture struct {
	svc    *distiller.Service
	raw    *distArchive
	model  *distModel
	parser *distParser
	target *distTarget
	audit  *distAudit
	alert  *distAlerter
	store  *memdraft.Memory
	reg    *metrics.Mem
	now    time.Time
	opts   []distiller.Option
}

func newDistiller(t *testing.T, reply string) *distFixture {
	t.Helper()
	f := &distFixture{
		raw:    &distArchive{items: map[string]contract.RawMaterial{}},
		model:  &distModel{reply: reply},
		parser: &distParser{},
		target: &distTarget{},
		audit:  &distAudit{},
		alert:  &distAlerter{},
		store:  memdraft.New(),
		reg:    metrics.NewMem(),
		now:    time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC),
	}
	f.raw.items["raw-1"] = contract.RawMaterial{
		ID: "raw-1", Domain: "industrial_manufacturing", Source: "text",
		Author: "zhang_engineer", Text: "振动超过 4.5mm/s 就要停机检修",
	}
	f.raw.items["raw-2"] = contract.RawMaterial{
		ID: "raw-2", Domain: "industrial_manufacturing", Source: "voice",
		Author: "zhang_engineer", Text: "轴承温度超过 85 度先查润滑",
	}
	f.svc = distiller.New(append([]distiller.Option{
		distiller.WithRawArchive(f.raw),
		distiller.WithModel(f.model),
		distiller.WithParser(f.parser),
		distiller.WithTarget(f.target),
		distiller.WithAudit(f.audit),
		distiller.WithAlerter(f.alert),
		distiller.WithStore(f.store),
		distiller.WithMetrics(f.reg),
		distiller.WithClock(func() time.Time { return f.now }),
		distiller.WithTenant("platform"),
		distiller.WithDefaultModel("dev-echo"),
	}, f.opts...)...)
	return f
}

// ---------- 用例 ----------

func TestDistillerContract(t *testing.T) {
	ctx := context.Background()

	t.Run("萃取产出待确认草稿且绝不自动写入", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[
			{"type":"threshold","content":"振动超过 4.5mm/s 应停机检修",
			 "condition":"vibration > 4.5","conclusion":"停机检修","confidence":0.9,
			 "source_refs":["raw-1"]},
			{"type":"logic","content":"温度高先查润滑",
			 "condition":"bearing_temp > 85","conclusion":"查润滑系统","confidence":0.8,
			 "source_refs":["raw-2"]}]}`)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1", "raw-2"}, TargetPackage: "industrial_manufacturing/compressor",
			Options: contract.DistillOptions{Dedupe: true}, Actor: "zhang_engineer",
		})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if d.Status != contract.StatusDraft {
			t.Fatalf("状态 = %s，期望 draft", d.Status)
		}
		if len(d.Entries) != 2 {
			t.Fatalf("条目 = %d 条，期望 2", len(d.Entries))
		}
		if d.Entries[0].Type != contract.TypeThreshold || d.Entries[0].Confidence != 0.9 {
			t.Fatalf("首条 = %+v", d.Entries[0])
		}
		if d.Fingerprint == "" || d.ID == "" || d.Model != "dev-echo" {
			t.Fatalf("草稿 = %+v", d)
		}
		// **绝不自动写入**：确认之前，固化目标一次都没被调用。
		if f.target.commits != 0 {
			t.Fatal("萃取阶段不得触碰固化目标")
		}
		// 来源必须能追回原料。
		if len(d.Entries[1].SourceRefs) != 1 || d.Entries[1].SourceRefs[0] != "raw-2" {
			t.Fatalf("来源 = %v", d.Entries[1].SourceRefs)
		}
		// 提示词里要带原料编号，否则模型无从填 source_refs。
		if !strings.Contains(f.model.last.User, "raw-1") || !strings.Contains(f.model.last.User, "raw-2") {
			t.Fatalf("用户提示缺少原料编号：%s", f.model.last.User)
		}
		if f.model.last.Temperature != 0 {
			t.Fatalf("萃取温度 = %v，必须为 0（确定性可重放）", f.model.last.Temperature)
		}
	})

	t.Run("原料不存在报 EXT-400-001", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[]}`)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-x"}, TargetPackage: "d/p",
		})
		assertCode(t, err, contract.ErrRawMissing)
	})

	t.Run("语音原料无转写文本按原料不可用处理", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[]}`)
		f.raw.items["raw-3"] = contract.RawMaterial{ID: "raw-3", Source: "voice", Text: "  "}
		_, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-3"}, TargetPackage: "d/p",
		})
		assertCode(t, err, contract.ErrRawMissing)
	})

	t.Run("模型不可用报 EXT-503-007", func(t *testing.T) {
		f := newDistiller(t, "")
		f.model.err = errors.Wrap(contract.ErrUnavailable.Code, "模型网关不可用", nil)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrUnavailable)
		if f.target.commits != 0 {
			t.Fatal("失败路径不得固化")
		}
	})

	t.Run("模型空输出报 EXT-422-006 而非半成品", func(t *testing.T) {
		f := newDistiller(t, "   ")
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("输出不可解析报 EXT-422-006", func(t *testing.T) {
		f := newDistiller(t, "这不是 JSON")
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("来源越界报 EXT-422-006", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-9"]}]}`)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("多条原料时来源缺失报 EXT-422-006", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":[]}]}`)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1", "raw-2"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("单条原料时来源可唯一推断", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电"}]}`)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if len(d.Entries[0].SourceRefs) != 1 || d.Entries[0].SourceRefs[0] != "raw-1" {
			t.Fatalf("来源 = %v，应唯一推断为 raw-1", d.Entries[0].SourceRefs)
		}
	})

	t.Run("文本类原料按引用读回原文", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"阈值 4.5mm/s","source_refs":["raw-4"]}]}`)
		f.raw.items["raw-4"] = contract.RawMaterial{
			ID: "raw-4", Source: "text", SourceRef: "obj://aei/raw/raw-4.txt", Author: "zhang",
		}
		f.svc = distiller.New(append(f.opts,
			distiller.WithRawArchive(f.raw), distiller.WithModel(f.model),
			distiller.WithParser(f.parser), distiller.WithTarget(f.target),
			distiller.WithStore(f.store), distiller.WithAudit(f.audit),
			distiller.WithRawContent(&distContent{data: map[string][]byte{
				"obj://aei/raw/raw-4.txt": []byte("振动超过 4.5mm/s 就要停机检修"),
			}}),
			distiller.WithTenant("platform"), distiller.WithDefaultModel("dev-echo"),
		)...)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-4"}, TargetPackage: "d/p"})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if len(d.Entries) != 1 {
			t.Fatalf("条目 = %d 条", len(d.Entries))
		}
	})

	t.Run("语音无转写不拿原文凑数", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[]}`)
		f.raw.items["raw-5"] = contract.RawMaterial{
			ID: "raw-5", Source: "voice", SourceRef: "obj://aei/raw/raw-5.wav",
		}
		f.svc = distiller.New(append(f.opts,
			distiller.WithRawArchive(f.raw), distiller.WithModel(f.model),
			distiller.WithParser(f.parser), distiller.WithTarget(f.target),
			distiller.WithStore(f.store),
			distiller.WithRawContent(&distContent{data: map[string][]byte{
				"obj://aei/raw/raw-5.wav": []byte("\x00\x01binary"),
			}}),
			distiller.WithTenant("platform"), distiller.WithDefaultModel("dev-echo"),
		)...)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-5"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrRawMissing)
	})

	t.Run("冲突引用不存在的条目报 EXT-422-006", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"阈值应为 5mm/s","source_refs":["raw-1"],
			"conflicts":[{"existing_entry_id":"ghost","reason":"与既有阈值矛盾"}]}]}`)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("零条目报 EXT-422-006", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[]}`)
		_, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		assertCode(t, err, contract.ErrModelOutput)
	})

	t.Run("重复条目被合并且来源并入", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[
			{"type":"threshold","content":"振动超过 4.5mm/s 应停机检修","source_refs":["raw-1"]},
			{"type":"threshold","content":"振动超过 4.5mm/s 应停机检修","source_refs":["raw-2"]}]}`)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1", "raw-2"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{Dedupe: true}})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if len(d.Entries) != 1 {
			t.Fatalf("条目 = %d 条，重复项应被合并", len(d.Entries))
		}
		if len(d.Entries[0].SourceRefs) != 2 {
			t.Fatalf("合并后来源 = %v，被合并者的来源不得丢失", d.Entries[0].SourceRefs)
		}
	})

	t.Run("同一批输入重复萃取结果一致", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		req := contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"}
		first, err := f.svc.Distill(ctx, req)
		if err != nil {
			t.Fatalf("首次萃取失败：%v", err)
		}
		second, err := f.svc.Distill(ctx, req)
		if err != nil {
			t.Fatalf("重放萃取失败：%v", err)
		}
		if second.ID != first.ID || second.Fingerprint != first.Fingerprint {
			t.Fatalf("重放结果不一致：%s / %s", first.ID, second.ID)
		}
		if !second.Replayed {
			t.Fatal("重放应标记 Replayed")
		}
	})

	t.Run("草稿带回发起者且重放保留原发起者", func(t *testing.T) {
		// 交付面（C33）按「发起者 + 租户」判草稿归属，
		// 草稿上没有发起者，归属闸就没有判据——他人的草稿会漏出来。
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		first, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p", Actor: "zhang_engineer"})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if first.Actor != "zhang_engineer" {
			t.Fatalf("发起者 = %q，期望 zhang_engineer", first.Actor)
		}
		// 同一指纹的重复萃取返回**原草稿**：发起者永远是最初那位，
		// 换成另一个人重放也不能把草稿改成他的。
		second, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p", Actor: "li_operator"})
		if err != nil {
			t.Fatalf("重放萃取失败：%v", err)
		}
		if !second.Replayed || second.Actor != "zhang_engineer" {
			t.Fatalf("重放发起者 = %q（Replayed=%v），必须保留原发起者", second.Actor, second.Replayed)
		}
		// 读取路径同样带回。
		got, err := f.svc.GetDraft(ctx, first.ID)
		if err != nil {
			t.Fatalf("取草稿失败：%v", err)
		}
		if got.Actor != "zhang_engineer" {
			t.Fatalf("GetDraft 发起者 = %q", got.Actor)
		}
	})

	t.Run("冲突检测做不了时降级出草稿并告警", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		f.target.loadErr = errors.Wrap(contract.ErrUnavailable.Code, "包仓库不可用", nil)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		if err != nil {
			t.Fatalf("降级后仍应产出草稿：%v", err)
		}
		if len(d.Entries) != 1 {
			t.Fatal("降级不该吞掉条目")
		}
		if len(f.alert.msgs) == 0 {
			t.Fatal("冲突检测缺失必须告警，不能假装检测过")
		}
	})

	t.Run("确认后固化并给出前后版本", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[
			{"type":"threshold","content":"振动超过 4.5mm/s 应停机检修",
			 "condition":"vibration > 4.5","conclusion":"停机检修","confidence":0.9,"source_refs":["raw-1"]}]}`)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "industrial_manufacturing/compressor"})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		res, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k1", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		if err != nil {
			t.Fatalf("确认失败：%v", err)
		}
		if len(res.EntryIDs) != 1 || res.PackageVersion == "" || res.PreviousVersion == "" {
			t.Fatalf("确认结果 = %+v", res)
		}
		if len(f.target.commit.Entries) != 1 || f.target.commit.Entries[0].Condition != "vibration > 4.5" {
			t.Fatalf("固化内容 = %+v", f.target.commit.Entries)
		}
		if f.target.commit.IdempotencyKey != "k1" || f.target.commit.Actor != "zhang_engineer" {
			t.Fatalf("固化请求 = %+v", f.target.commit)
		}
		got, err := f.svc.GetDraft(ctx, d.ID)
		if err != nil {
			t.Fatalf("取草稿失败：%v", err)
		}
		if got.Status != contract.StatusConfirmed || got.ConfirmedBy != "zhang_engineer" {
			t.Fatalf("草稿状态 = %+v", got)
		}
	})

	t.Run("冲突未解决时阻断固化", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"阈值应为 5mm/s","source_refs":["raw-1"],
			"conflicts":[{"existing_entry_id":"e-old","reason":"与既有阈值矛盾","similarity":0.87}]}]}`)
		f.target.existing = []contract.ExistingEntry{{ID: "e-old", Type: contract.TypeThreshold, Content: "阈值为 4.5mm/s"}}
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if !d.Entries[0].HasConflict() {
			t.Fatal("冲突未检出")
		}
		_, err = f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k2", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrConflict)
		if f.target.commits != 0 {
			t.Fatal("冲突未解决不得固化")
		}
		if !hasAction(f.audit, contract.ActionBlocked) {
			t.Fatal("阻断应留痕")
		}
	})

	t.Run("驳回带冲突的条目可放行", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[
			{"type":"threshold","content":"阈值应为 5mm/s","source_refs":["raw-1"],
			 "conflicts":[{"existing_entry_id":"e-old","reason":"与既有阈值矛盾"}]},
			{"type":"pitfall","content":"别只看振动总量，要看频谱","source_refs":["raw-1"]}]}`)
		f.target.existing = []contract.ExistingEntry{{ID: "e-old", Content: "阈值为 4.5mm/s"}}
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		res, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k3", Actor: "zhang_engineer",
			Decisions: []contract.Decision{
				{EntryID: d.Entries[0].ID, Action: contract.ActionReject},
				{EntryID: d.Entries[1].ID, Action: contract.ActionAccept},
			},
		})
		if err != nil {
			t.Fatalf("驳回冲突条目后应放行：%v", err)
		}
		if len(res.EntryIDs) != 1 {
			t.Fatalf("固化的条目 = %v，驳回的不该在其中", res.EntryIDs)
		}
	})

	t.Run("修改后采纳用新正文且条件结论作废", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"振动超过 4.5mm/s 停机",
			"condition":"vibration > 4.5","conclusion":"停机","source_refs":["raw-1"]}]}`)
		d, err := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if _, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k4", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID,
				Action: contract.ActionModify, Content: "振动超过 5mm/s 停机"}},
		}); err != nil {
			t.Fatalf("确认失败：%v", err)
		}
		if f.target.commit.Entries[0].Content != "振动超过 5mm/s 停机" {
			t.Fatalf("正文 = %q", f.target.commit.Entries[0].Content)
		}
		if f.target.commit.Entries[0].Condition != "" || f.target.commit.Entries[0].Conclusion != "" {
			t.Fatal("改过正文后，原条件与结论不再对应，必须作废")
		}
	})

	t.Run("修改后采纳可解决冲突", func(t *testing.T) {
		// 冲突针对的是**模型原来那条表述**。专家把它改写之后，要固化的已经
		// 不是原来那条，冲突自然不再成立——契约卡的「要么 reject 要么 modify，
		// 没有"知道了但照旧"这个选项」说的就是这个：只堵 accept（原样收下），
		// 不堵改写。只堵 accept 是"防覆盖"，连 modify 一起堵就变成了"只能扔掉"，
		// 专家想留一个改过的版本也没有路可走。
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"阈值应为 5mm/s","source_refs":["raw-1"],
			"conflicts":[{"existing_entry_id":"e-old","reason":"与既有阈值矛盾"}]}]}`)
		f.target.existing = []contract.ExistingEntry{{ID: "e-old", Type: contract.TypeThreshold, Content: "阈值为 4.5mm/s"}}
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if !d.Entries[0].HasConflict() {
			t.Fatal("冲突未检出")
		}
		const rewritten = "振动烈度按 5mm/s 停机，与原 4.5mm/s 阈值不并存（后者作废）"
		res, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k4b", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID,
				Action: contract.ActionModify, Content: rewritten}},
		})
		if err != nil {
			t.Fatalf("改写正文应能解决冲突：%v", err)
		}
		if len(res.EntryIDs) != 1 {
			t.Fatalf("固化条目 = %v", res.EntryIDs)
		}
		if f.target.commit.Entries[0].Content != rewritten {
			t.Fatalf("固化正文 = %q", f.target.commit.Entries[0].Content)
		}
	})

	t.Run("确认幂等重放只固化一次", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		req := contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k5", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		}
		first, err := f.svc.Confirm(ctx, req)
		if err != nil {
			t.Fatalf("首次确认失败：%v", err)
		}
		second, err := f.svc.Confirm(ctx, req)
		if err != nil {
			t.Fatalf("重放确认失败：%v", err)
		}
		if !second.Replayed || first.PackageVersion != second.PackageVersion {
			t.Fatalf("重放结果 = %+v / %+v", first, second)
		}
		if f.target.commits != 1 {
			t.Fatalf("固化次数 = %d，幂等重放不得重复写入", f.target.commits)
		}
	})

	t.Run("重复确认报 EXT-409-003", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		if _, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k6", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		}); err != nil {
			t.Fatalf("首次确认失败：%v", err)
		}
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k7", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrAlreadyConfirmed)
	})

	t.Run("草稿不存在报 EXT-404-005", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[]}`)
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: "ghost", IdempotencyKey: "k8", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: "e", Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrNoDraft)
	})

	t.Run("决定项引用不存在的条目报 EXT-400-004", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k9", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: "ghost", Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrBadInput)
	})

	t.Run("全部驳回报 EXT-400-004", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k10", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionReject}},
		})
		assertCode(t, err, contract.ErrBadInput)
		if f.target.commits != 0 {
			t.Fatal("无可固化内容时不得调用固化目标")
		}
	})

	t.Run("modify 不给正文报 EXT-400-004", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k11", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionModify}},
		})
		assertCode(t, err, contract.ErrBadInput)
	})

	t.Run("非本域专家不得确认", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "industrial_manufacturing/compressor"})
		// 授权判定不可用（fail-closed）时同样不得放行。
		f.svc = distiller.New(append(f.opts,
			distiller.WithRawArchive(f.raw), distiller.WithModel(f.model),
			distiller.WithParser(f.parser), distiller.WithTarget(f.target),
			distiller.WithStore(f.store), distiller.WithAudit(f.audit),
			distiller.WithAuthorizer(&distAuthz{err: errors.Wrap(contract.ErrForbidden.Code, "授权不可用", nil)}),
			distiller.WithTenant("platform"), distiller.WithDefaultModel("dev-echo"),
		)...)
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k12", Actor: "someone",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrForbidden)
		if f.target.commits != 0 {
			t.Fatal("无权确认不得固化")
		}
	})

	t.Run("评估未过不得沉淀", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		f.svc = distiller.New(append(f.opts,
			distiller.WithRawArchive(f.raw), distiller.WithModel(f.model),
			distiller.WithParser(f.parser), distiller.WithTarget(f.target),
			distiller.WithStore(f.store), distiller.WithAudit(f.audit),
			distiller.WithEvaluator(&distEval{passed: false, reason: "命中率下降 3%"}),
			distiller.WithTenant("platform"), distiller.WithDefaultModel("dev-echo"),
		)...)
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k13", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrEvalBlocked)
		if f.target.commits != 0 {
			t.Fatal("评估未过不得固化")
		}
	})

	t.Run("评估不可用等同未通过", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		f.svc = distiller.New(append(f.opts,
			distiller.WithRawArchive(f.raw), distiller.WithModel(f.model),
			distiller.WithParser(f.parser), distiller.WithTarget(f.target),
			distiller.WithStore(f.store),
			distiller.WithEvaluator(&distEval{err: errors.Wrap(contract.ErrEvalBlocked.Code, "评估服务不可用", nil)}),
			distiller.WithTenant("platform"), distiller.WithDefaultModel("dev-echo"),
		)...)
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k14", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrEvalBlocked)
	})

	t.Run("固化目标失败报 EXT-503-007", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		f.target.fail = true
		_, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k15", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		})
		assertCode(t, err, contract.ErrUnavailable)
	})

	t.Run("指标与健康态", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"threshold","content":"阈值 4.5","source_refs":["raw-1"],
			"conflicts":[{"existing_entry_id":"e-old","reason":"矛盾"}]}]}`)
		f.target.existing = []contract.ExistingEntry{{ID: "e-old", Content: "阈值 4.0"}}
		d, err := f.svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p",
			Options: contract.DistillOptions{ConflictCheck: true}})
		if err != nil {
			t.Fatalf("萃取失败：%v", err)
		}
		if got := f.reg.Snapshot()[contract.MetricDraft]; got != 1 {
			t.Fatalf("aei_distill_draft_total = %v，期望 1", got)
		}
		if got := f.reg.Snapshot()[contract.MetricConflict]; got != 1 {
			t.Fatalf("aei_distill_conflict_total = %v，期望 1", got)
		}
		if _, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k16", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionReject}},
		}); err == nil {
			t.Fatal("全部驳回应报错")
		}
		if got := f.svc.Health().Status; got != health.Degraded {
			t.Fatalf("健康态 = %s，失败后应为 degraded", got)
		}
		if got := f.svc.Health().Component; got != contract.Component {
			t.Fatalf("组件号 = %q", got)
		}
	})

	t.Run("依赖未装配时健康态为 down", func(t *testing.T) {
		svc := distiller.New()
		if got := svc.Health().Status; got != health.Down {
			t.Fatalf("健康态 = %s，未装配应为 down", got)
		}
		if _, err := svc.Distill(ctx, contract.DistillRequest{
			RawIDs: []string{"raw-1"}, TargetPackage: "d/p"}); err == nil {
			t.Fatal("未装配时萃取应失败")
		}
	})

	t.Run("审计留痕覆盖萃取与确认", func(t *testing.T) {
		f := newDistiller(t, `{"entries":[{"type":"path","content":"先停机再验电","source_refs":["raw-1"]}]}`)
		d, _ := f.svc.Distill(ctx, contract.DistillRequest{RawIDs: []string{"raw-1"}, TargetPackage: "d/p"})
		if _, err := f.svc.Confirm(ctx, contract.ConfirmRequest{
			DraftID: d.ID, IdempotencyKey: "k17", Actor: "zhang_engineer",
			Decisions: []contract.Decision{{EntryID: d.Entries[0].ID, Action: contract.ActionAccept}},
		}); err != nil {
			t.Fatalf("确认失败：%v", err)
		}
		if !hasAction(f.audit, contract.ActionDistill) || !hasAction(f.audit, contract.ActionConfirm) {
			t.Fatalf("审计事件 = %+v", f.audit.events)
		}
	})
}

// ---------- 助手 ----------

func assertCode(t *testing.T, err error, want *errors.Error) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实得 nil", want.Code)
	}
	e, ok := errors.As(err)
	if !ok {
		t.Fatalf("错误未走平台层错误类型：%v", err)
	}
	if e.Code != want.Code {
		t.Fatalf("错误码 = %s，期望 %s（%s）", e.Code, want.Code, e.Message)
	}
}

func hasAction(a *distAudit, action string) bool {
	for _, ev := range a.events {
		if ev.Action == action {
			return true
		}
	}
	return false
}
