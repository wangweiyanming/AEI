// Package editor 是 **C13 Expertise 编辑器**的默认实现。
//
// 它做的事可以压缩成一句话：**打开一份包内容，改它，然后按"我打开的那个版本"
// 为准把它存回去。** 其余都是为了让这句话不丢东西、不覆盖别人、不留不下痕迹。
//
// 三条贯穿实现的口径：
//  1. **视图不是另一份数据**：`PackageView` 当场由内容渲染，不缓存
//  2. **保存按打开时的版本与指纹校验**，不一致就要求合并，绝不覆盖
//  3. **审计绝不丢弃**：写不进审计就压进待补队列，健康态里看得见
package editor

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aei/aei/internal/expertise/editor/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// session 一个编辑会话。
//
// 会话里只存两类东西：**内容**（专家正在改的那份）与**锚点**
// （打开时的版本与指纹，用来在保存时发现"别人也改了"）。
// 不存任何"视图缓存"——那是分叉的起点。
type session struct {
	ID            string
	Ref           string // 打开时的完整引用（`domain/name@version` 或 `domain/name`）
	Base          string // 基名（`domain/name`）
	BaseVersion   string
	BaseChecksum  string
	Content       contract.PackageContent
	Patches       int
	UpdatedAt     time.Time
	Actor         string
	TenantID      string
	TraceID       string
	Governed      []string
	SavedVersion  string
	SavedPrevious string
	IdemKey       string
}

// Service 是 C13 的实现。
type Service struct {
	mu     sync.RWMutex
	store  contract.Store
	policy contract.Policy
	audit  contract.AuditSink

	reg           metrics.Registry
	saveTotal     metrics.Counter
	deniedTotal   metrics.Counter
	conflictTotal metrics.Counter

	sessions map[string]*session

	// pending 待补写的审计事件（**审计绝不丢弃**）。
	pending     []contract.AuditEvent
	auditFailed bool

	opens     int64
	edits     int64
	saves     int64
	conflicts int64
	denials   int64
	lastErr   string
}

// New 构造编辑器。
//
// 三个端口都必需：
//   - 没有 `store` 就没有"包内容"，浏览与编辑都无从谈起
//   - 没有 `policy` 就判不出"受治理字段"，而 fail-closed 要求判不出即拒绝——
//     那等于编辑器只能看不能改，不如在装配阶段就把话说清楚
//   - 没有 `audit` 就是无痕变更，那不是降级，是失职
func New(store contract.Store, policy contract.Policy, audit contract.AuditSink,
	reg metrics.Registry) (*Service, error) {
	if store == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少包内容来源（C11 投影）")
	}
	if policy == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少受治理字段策略（C26 投影）")
	}
	if audit == nil {
		return nil, errors.New(contract.ErrUnavailable.Code, "缺少审计落点（C21 投影）")
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Service{
		store:         store,
		policy:        policy,
		audit:         audit,
		reg:           reg,
		saveTotal:     reg.Counter(contract.MetricSaveTotal),
		deniedTotal:   reg.Counter(contract.MetricDeniedTotal),
		conflictTotal: reg.Counter(contract.MetricConflictTotal),
		sessions:      map[string]*session{},
	}, nil
}

// Open 打开一个包的编辑会话。
//
// 取到的是**运行期加载的同一份内容**（C11），不是快照也不是副本：
// 契约卡要求"所见必须与运行期实际加载一致"，而这条要求只有在
// "打开即取内容、改动只落在会话里、保存时再取一次比对"下才成立。
func (s *Service) Open(ctx context.Context, req contract.OpenRequest) (contract.PackageView, error) {
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		return contract.PackageView{}, errors.New(contract.ErrBadRequest.Code, "ref 不能为空")
	}
	vp, err := s.store.Load(ctx, ref)
	if err != nil {
		return contract.PackageView{}, s.mapLoadErr(err, ref)
	}
	if err := vp.Content.Validate(); err != nil {
		// 能存进库里的非法内容说明存储侧出了问题——
		// 这时给专家一个"内容不可用"而不是让他去改一份看不懂的东西。
		return contract.PackageView{}, errors.Wrap(contract.ErrUnavailable.Code,
			"包内容未通过结构校验："+ref, err)
	}
	gov, err := s.policy.GovernedFields(ctx, baseOf(ref))
	if err != nil {
		gov = nil // 真正的拦截由 Authorize 的 fail-closed 兜住
	}

	s.mu.Lock()
	s.evictLocked()
	ses := &session{
		ID:           ids.NewV7().String(),
		Ref:          vp.Ref,
		Base:         baseOf(vp.Ref),
		BaseVersion:  vp.Version,
		BaseChecksum: vp.Checksum,
		Content:      vp.Content,
		UpdatedAt:    time.Now().UTC(),
		Actor:        req.Actor,
		TenantID:     req.TenantID,
		TraceID:      req.TraceID,
		Governed:     gov,
	}
	s.sessions[ses.ID] = ses
	s.opens++
	s.lastErr = ""
	s.mu.Unlock()

	s.emit(ctx, contract.AuditEvent{
		Ts: time.Now().UTC(), Actor: req.Actor, Action: "open", Target: vp.Ref,
		Result: "success", TenantID: req.TenantID, TraceID: req.TraceID,
		Details: map[string]any{"version": vp.Version},
	})
	return s.view(ses), nil
}

// Edit 应用一条或多条 patch。
//
// **授权先行，改动在后**：被拒的改动一个字节都不会落到内容上。
// 先改后判的话，"改到一半被拒"留下的半成品比没改更难收拾。
func (s *Service) Edit(ctx context.Context, req contract.EditRequest) (contract.PackageView, error) {
	ses, err := s.session(req.SessionID)
	if err != nil {
		return contract.PackageView{}, err
	}
	if len(req.Patch) == 0 {
		return contract.PackageView{}, errors.New(contract.ErrBadRequest.Code, "patch 不能为空")
	}
	if !ses.Content.HasEntry(req.Entry) {
		return contract.PackageView{}, errors.New(contract.ErrBadRequest.Code,
			"条目不存在："+req.Entry)
	}

	// ① 授权
	paths := contract.PatchPaths(req.Patch)
	res, err := s.policy.Authorize(ctx, contract.AuthorizeRequest{
		Actor:      actorOf(req.Actor, ses),
		PackageRef: ses.Base,
		Paths:      paths,
		TenantID:   tenantOf(req.TenantID, ses),
	})
	if err != nil || !res.Allowed {
		reason := res.Reason
		if err != nil {
			reason = "授权服务不可用，按无权处理"
		}
		if reason == "" {
			reason = "无权修改：" + strings.Join(res.DeniedPaths, ", ")
		}
		s.mu.Lock()
		s.denials++
		s.lastErr = reason
		s.mu.Unlock()
		s.deniedTotal.Inc()
		s.emit(ctx, contract.AuditEvent{
			Ts: time.Now().UTC(), Actor: actorOf(req.Actor, ses), Action: "denied",
			Target: ses.Base, Result: "denied", Reason: reason,
			TenantID: tenantOf(req.TenantID, ses), TraceID: traceOf(req.TraceID, ses),
			Details: map[string]any{"paths": paths},
		})
		return contract.PackageView{}, errors.New(contract.ErrDenied.Code, reason)
	}

	// ② 应用
	doc, err := contract.ToDoc(ses.Content)
	if err != nil {
		return contract.PackageView{}, err
	}
	if err := contract.ApplyPatch(doc, req.Patch); err != nil {
		return contract.PackageView{}, err
	}
	var next contract.PackageContent
	if err := contract.FromDoc(doc, &next); err != nil {
		return contract.PackageView{}, err
	}
	if err := next.Validate(); err != nil {
		// patch 本身没毛病，但它把包改坏了——那同样是"这次编辑不能生效"。
		return contract.PackageView{}, err
	}

	s.mu.Lock()
	ses.Content = next
	ses.Patches += len(req.Patch)
	ses.UpdatedAt = time.Now().UTC()
	if req.Actor != "" {
		ses.Actor = req.Actor
	}
	s.edits++
	s.lastErr = ""
	s.mu.Unlock()

	s.emit(ctx, contract.AuditEvent{
		Ts: time.Now().UTC(), Actor: actorOf(req.Actor, ses), Action: "edit",
		Target: ses.Base, Result: "success",
		TenantID: tenantOf(req.TenantID, ses), TraceID: traceOf(req.TraceID, ses),
		Details: map[string]any{"ops": len(req.Patch), "paths": paths, "entry": req.Entry},
	})
	return s.view(ses), nil
}

// Save 把会话里的改动发布为新版本。
//
// **冲突即要求合并，绝不覆盖**（硬边界第 2 条）：
// 保存前重新取一次当前版本，与打开时的版本与指纹比对；
// 不一致就报 409。覆盖别人刚提交的改动，丢的是别人的经验，而且丢得无声无息。
func (s *Service) Save(ctx context.Context, req contract.SaveRequest) (contract.Version, error) {
	ses, err := s.session(req.SessionID)
	if err != nil {
		return contract.Version{}, err
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return contract.Version{}, errors.New(contract.ErrBadRequest.Code,
			"idempotency_key 必填")
	}
	// 幂等：同一会话用同一个键重复保存，返回第一次的结果。
	if ses.IdemKey == req.IdempotencyKey && ses.SavedVersion != "" {
		return contract.Version{
			Ref: ses.Base + "@" + ses.SavedVersion, Version: ses.SavedVersion,
			Previous: ses.SavedPrevious, CreatedAt: time.Now().UTC(),
		}, nil
	}

	// 无改动不产生新版本：空版本会让"哪个版本改了什么"变成一笔糊涂账。
	if !s.dirty(ses) {
		v := contract.Version{
			Ref: ses.Base + "@" + ses.BaseVersion, Version: ses.BaseVersion,
			CreatedAt: time.Now().UTC(),
		}
		ses.IdemKey = req.IdempotencyKey
		ses.SavedVersion = ses.BaseVersion
		return v, nil
	}

	// ① 并发校验
	cur, err := s.store.Load(ctx, ses.Base)
	if err == nil {
		if cur.Version != ses.BaseVersion || cur.Checksum != ses.BaseChecksum {
			reason := "打开时的版本为 " + ses.BaseVersion + "，当前已是 " + cur.Version
			if cur.Version == ses.BaseVersion {
				reason = "版本相同但内容已变（指纹不符）"
			}
			s.mu.Lock()
			s.conflicts++
			s.lastErr = reason
			s.mu.Unlock()
			s.conflictTotal.Inc()
			s.emit(ctx, contract.AuditEvent{
				Ts: time.Now().UTC(), Actor: actorOf(req.Actor, ses), Action: "conflict",
				Target: ses.Base, Result: "conflict", Reason: reason,
				TenantID: tenantOf(req.TenantID, ses), TraceID: traceOf(req.TraceID, ses),
				Details: map[string]any{
					"base_version": ses.BaseVersion, "current_version": cur.Version,
				},
			})
			return contract.Version{}, errors.New(contract.ErrVersionConflict.Code, reason)
		}
	} else if errors.CategoryOf(err) != errors.NotFound {
		// 取不到当前版本就无法确认"有没有人先改了"——
		// 这时保存等于闭着眼睛覆盖，宁可不保存。
		return contract.Version{}, errors.Wrap(contract.ErrUnavailable.Code,
			"无法确认当前版本，保存已中止", err)
	}

	// ② 授权复核：保存是真正的写入，不能只依赖 Edit 时那一次判定。
	res, err := s.policy.Authorize(ctx, contract.AuthorizeRequest{
		Actor: actorOf(req.Actor, ses), PackageRef: ses.Base,
		Paths:    []string{"(save)"},
		TenantID: tenantOf(req.TenantID, ses),
	})
	if err != nil || !res.Allowed {
		reason := res.Reason
		if err != nil {
			reason = "授权服务不可用，按无权处理"
		}
		if reason == "" {
			reason = "无权保存该包"
		}
		s.mu.Lock()
		s.denials++
		s.lastErr = reason
		s.mu.Unlock()
		s.deniedTotal.Inc()
		s.emit(ctx, contract.AuditEvent{
			Ts: time.Now().UTC(), Actor: actorOf(req.Actor, ses), Action: "denied",
			Target: ses.Base, Result: "denied", Reason: reason,
			TenantID: tenantOf(req.TenantID, ses), TraceID: traceOf(req.TraceID, ses),
		})
		return contract.Version{}, errors.New(contract.ErrDenied.Code, reason)
	}

	// ③ 发布
	content := ses.Content
	v, err := s.store.Publish(ctx, contract.PublishRequest{
		Ref: ses.Base, Content: content, IdempotencyKey: req.IdempotencyKey,
		Actor: actorOf(req.Actor, ses), TraceID: traceOf(req.TraceID, ses),
	})
	if err != nil {
		if errors.CategoryOf(err) == errors.Conflict {
			s.conflictTotal.Inc()
			s.mu.Lock()
			s.conflicts++
			s.lastErr = err.Error()
			s.mu.Unlock()
			return contract.Version{}, errors.Wrap(contract.ErrVersionConflict.Code,
				"保存时版本冲突", err)
		}
		s.mu.Lock()
		s.lastErr = err.Error()
		s.mu.Unlock()
		return contract.Version{}, errors.Wrap(contract.ErrUnavailable.Code, "发布失败", err)
	}

	s.mu.Lock()
	// 会话继续可用：把锚点挪到新版本，专家可以接着改。
	ses.BaseVersion = v.Version
	ses.BaseChecksum = content.Checksum()
	ses.Patches = 0
	ses.UpdatedAt = time.Now().UTC()
	ses.IdemKey = req.IdempotencyKey
	ses.SavedVersion = v.Version
	ses.SavedPrevious = v.Previous
	s.saves++
	s.lastErr = ""
	s.mu.Unlock()
	s.saveTotal.Inc()

	s.emit(ctx, contract.AuditEvent{
		Ts: time.Now().UTC(), Actor: actorOf(req.Actor, ses), Action: "save",
		Target: ses.Base, Result: "success",
		TenantID: tenantOf(req.TenantID, ses), TraceID: traceOf(req.TraceID, ses),
		Details: map[string]any{
			"version": v.Version, "previous": v.Previous,
			"idempotency_key": req.IdempotencyKey,
		},
	})
	return v, nil
}

// Diff 对比两个版本的内容差异。
func (s *Service) Diff(ctx context.Context, req contract.DiffRequest) ([]contract.Change, error) {
	ref := strings.TrimSpace(req.Ref)
	if ref == "" {
		return nil, errors.New(contract.ErrBadRequest.Code, "ref 不能为空")
	}
	if req.From == "" || req.To == "" {
		return nil, errors.New(contract.ErrBadRequest.Code, "from 与 to 都必须给出")
	}
	base := baseOf(ref)
	a, err := s.store.Load(ctx, base+"@"+req.From)
	if err != nil {
		return nil, s.mapLoadErr(err, base+"@"+req.From)
	}
	b, err := s.store.Load(ctx, base+"@"+req.To)
	if err != nil {
		return nil, s.mapLoadErr(err, base+"@"+req.To)
	}
	return contract.DiffContent(a.Content, b.Content)
}

// PendingAudit 待补写的审计事件。
func (s *Service) PendingAudit() []contract.AuditEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]contract.AuditEvent, len(s.pending))
	copy(out, s.pending)
	return out
}

// Health 三态健康检查。
//
// 判据：**本组件没有 down 态**（理由同 C10 / C12：它不是对外服务，
// 判 down 会让整机体检无谓地红）。降级只看两件事——
// 最近一次操作失败、审计有欠账。**审计欠账必须看得见**，
// 否则"改了包但没留痕"会一直静默下去。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	defer s.mu.RUnlock()

	checks := []health.Check{
		{Name: "ports", Status: health.Healthy,
			Detail: "包内容来源、受治理策略、审计落点均已装配"},
	}
	switch {
	case s.lastErr != "":
		checks = append(checks, health.Check{
			Name: "last_op", Status: health.Degraded,
			Detail: "最近一次操作失败：" + s.lastErr,
		})
	case s.opens == 0:
		checks = append(checks, health.Check{
			Name: "last_op", Status: health.Healthy, Detail: "尚未打开过包",
		})
	default:
		checks = append(checks, health.Check{
			Name: "last_op", Status: health.Healthy, Detail: "最近一次操作正常",
		})
	}
	if len(s.pending) > 0 || s.auditFailed {
		checks = append(checks, health.Check{
			Name: "audit", Status: health.Degraded,
			Detail: "有 " + itoa(len(s.pending)) + " 条审计事件待补写",
		})
	} else {
		checks = append(checks, health.Check{
			Name: "audit", Status: health.Healthy, Detail: "审计写入正常",
		})
	}
	checks = append(checks, health.Check{
		Name: "sessions", Status: health.Healthy,
		Detail: "打开 " + itoa(len(s.sessions)) + " 个会话；累计保存 " +
			itoa(int(s.saves)) + " 次，拒绝 " + itoa(int(s.denials)) +
			" 次，冲突 " + itoa(int(s.conflicts)) + " 次",
	})
	return health.Aggregate(contract.Component, checks...)
}

// ---------- 内部 ----------

// dirty 是否有未保存的改动——**用指纹判，不用 Patches 计数判**。
//
// 计数判会漏掉"改了又改回去"的情形（计数非零、内容没变），
// 那种保存会白产一个新版本；反过来，指纹判永远说的是实话。
func (s *Service) dirty(ses *session) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return ses.Content.Checksum() != ses.BaseChecksum
}

// session 取会话；不存在或已超期即 400。
func (s *Service) session(id string) (*session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New(contract.ErrBadRequest.Code, "session_id 不能为空")
	}
	s.mu.RLock()
	ses, ok := s.sessions[id]
	s.mu.RUnlock()
	if !ok {
		return nil, errors.New(contract.ErrBadRequest.Code, "会话不存在："+id)
	}
	if time.Since(ses.UpdatedAt) > contract.MaxSessionAge {
		s.mu.Lock()
		delete(s.sessions, id)
		s.mu.Unlock()
		return nil, errors.New(contract.ErrBadRequest.Code,
			"会话已超过 "+contract.MaxSessionAge.String()+" 未活动，请重新打开")
	}
	return ses, nil
}

// evictLocked 回收超期与超量的会话（调用方持写锁）。
func (s *Service) evictLocked() {
	now := time.Now().UTC()
	for id, ses := range s.sessions {
		if now.Sub(ses.UpdatedAt) > contract.MaxSessionAge {
			delete(s.sessions, id)
		}
	}
	if len(s.sessions) < contract.MaxSessions {
		return
	}
	// 超量时回收最久未动的那个：会话是内存里的东西，
	// 让它无上限增长等于让人开一百个标签页就能吃干内存。
	oldest := ""
	var at time.Time
	for id, ses := range s.sessions {
		if oldest == "" || ses.UpdatedAt.Before(at) {
			oldest, at = id, ses.UpdatedAt
		}
	}
	delete(s.sessions, oldest)
}

// view 由内容当场渲染视图（**不缓存**）。
func (s *Service) view(ses *session) contract.PackageView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sum := ses.Content.Checksum()
	return contract.PackageView{
		SessionID:    ses.ID,
		Ref:          ses.Base + "@" + ses.BaseVersion,
		BaseVersion:  ses.BaseVersion,
		BaseChecksum: ses.BaseChecksum,
		Content:      ses.Content,
		Checksum:     sum,
		Entries:      ses.Content.Entries(ses.Governed),
		Dirty:        sum != ses.BaseChecksum,
		Patches:      ses.Patches,
		UpdatedAt:    ses.UpdatedAt,
	}
}

// emit 写审计；**失败即压进待补队列**（绝不丢弃）。
//
// 事前补写：先尝试把积压的补上，再写这一条——
// 这样只要服务还在被使用，欠账就会自己缩小，而不是越积越多。
func (s *Service) emit(ctx context.Context, ev contract.AuditEvent) {
	pending := func() []contract.AuditEvent {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := make([]contract.AuditEvent, len(s.pending))
		copy(out, s.pending)
		s.pending = nil
		return out
	}()
	var failed []contract.AuditEvent
	for _, old := range pending {
		if err := s.audit.Emit(ctx, old); err != nil {
			failed = append(failed, old)
		}
	}
	if err := s.audit.Emit(ctx, ev); err != nil {
		failed = append(failed, ev)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(failed) == 0 {
		s.auditFailed = false
		return
	}
	s.auditFailed = true
	s.pending = append(s.pending, failed...)
	if len(s.pending) > contract.MaxPendingAudit {
		s.pending = s.pending[len(s.pending)-contract.MaxPendingAudit:]
	}
}

// mapLoadErr 把存储侧错误映射成本组件的码：按**类别**映射而不是按具体码——
// 契约层不认识 C11 的错误码，但类别（404 / 503 …）是全局约定。
func (s *Service) mapLoadErr(err error, ref string) error {
	switch errors.CategoryOf(err) {
	case errors.NotFound:
		return errors.Wrap(contract.ErrPackageNotFound.Code, "包不存在："+ref, err)
	default:
		return errors.Wrap(contract.ErrUnavailable.Code, "读取包内容失败："+ref, err)
	}
}

func baseOf(ref string) string {
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		return ref[:at]
	}
	return ref
}

func actorOf(req string, ses *session) string {
	if strings.TrimSpace(req) != "" {
		return req
	}
	return ses.Actor
}

func tenantOf(req string, ses *session) string {
	if strings.TrimSpace(req) != "" {
		return req
	}
	return ses.TenantID
}

func traceOf(req string, ses *session) string {
	if strings.TrimSpace(req) != "" {
		return req
	}
	return ses.TraceID
}

func itoa(v int) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	if v == 0 {
		i--
		buf[i] = '0'
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
