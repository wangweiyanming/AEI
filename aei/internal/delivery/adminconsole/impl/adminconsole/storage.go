package adminconsole

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// Storage 读存储配置现状。
//
// 只读视图。文件投影里的 Problems 与运行时三槽
// 同一份事实来源（装配层），本站不做第二份判据。
func (s *Service) Storage(ctx context.Context, req contract.AuthRequest) (contract.StorageView, error) {
	if err := req.Validate(); err != nil {
		return contract.StorageView{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.StorageView{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.StorageView{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:storage"); err != nil {
		return contract.StorageView{}, err
	}
	if s.storage == nil {
		return contract.StorageView{}, missing("storage")
	}
	view, err := s.storage.Inspect(ctx)
	if err != nil {
		return contract.StorageView{}, downstream("storage", err)
	}
	return view, nil
}

// StorageConfirm 为高危存储操作签发单次确认令牌。
//
// 与 Confirm 同一套机制（同一 Store、同一 TTL、同一单次语义），
// 目录在 StorageOp 命名空间——存储切换全部高危（目录内 HighRisk 恒真），
// 不存在「不用确认就执行」的存储写操作。
func (s *Service) StorageConfirm(ctx context.Context, req contract.StorageConfirmRequest) (contract.StorageConfirmGrant, error) {
	if err := req.Validate(); err != nil {
		return contract.StorageConfirmGrant{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.StorageConfirmGrant{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.StorageConfirmGrant{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:"+string(req.Op)); err != nil {
		return contract.StorageConfirmGrant{}, err
	}
	if s.store == nil {
		return contract.StorageConfirmGrant{}, missing("store")
	}
	raw, err := s.newToken()
	if err != nil {
		return contract.StorageConfirmGrant{}, unavailable("store")
	}
	grant := contract.StorageConfirmGrant{
		Token: raw, Op: req.Op,
		ExpiresAt: s.now().Add(contract.ConfirmTokenTTL),
	}
	if err := s.store.PutConfirmToken(ctx, contract.ConfirmToken{
		Hash: contract.Fingerprint(raw), Op: string(req.Op), Target: storageSlotOf(req.Op),
		Fingerprint: contract.StorageFingerprint(req.Op, req.Postgres, req.Redis, req.S3),
		Subject:     sess.Subject, TenantID: sess.TenantID,
		ExpiresAt: grant.ExpiresAt, CreatedAt: s.now(),
	}); err != nil {
		return contract.StorageConfirmGrant{}, unavailable("store")
	}
	s.emit(ctx, sess, "storage_confirm", string(req.Op), auditcontract.ResultSuccess, map[string]any{
		"op": string(req.Op),
	})
	return grant, nil
}

// StorageTest 连接探针。
//
// 探针主动触碰外部服务，与纯读视图不同类——按动作留痕（不带参数值，
// 只带槽名与结论）。探针失败是**结果**不是错误：Result.Ok=false 原样交回，
// 让操作者改完参数再试，而不是对着一个 503 猜哪里不对。
func (s *Service) StorageTest(ctx context.Context, req contract.StorageTestRequest) (contract.StorageTestResult, error) {
	if err := req.Validate(); err != nil {
		return contract.StorageTestResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.StorageTestResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.StorageTestResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:storage.test"); err != nil {
		return contract.StorageTestResult{}, err
	}
	if s.storage == nil {
		return contract.StorageTestResult{}, missing("storage")
	}
	out, err := s.storage.Test(ctx, req)
	if err != nil {
		return contract.StorageTestResult{}, downstream("storage", err)
	}
	s.emit(ctx, sess, "storage_test", out.Slot, auditcontract.ResultSuccess, map[string]any{
		"ok": out.Ok,
	})
	return out, nil
}

// StorageAct 执行一个存储写操作。
//
// 顺序与 Act 同构：校验 → 会话 → 角色门槛 → 动作级授权 →
// 高危核销令牌（存储目录恒高危，一律核销）→ 幂等占用 → 预检 + 写文件 →
// 完成幂等 → 留痕。回执带 RestartRequired 与预检结论；pg_set 新建
// 首管理员时的一次性口令只随本次回执传出。
func (s *Service) StorageAct(ctx context.Context, req contract.StorageActRequest) (contract.StorageActResult, error) {
	if err := req.Validate(); err != nil {
		return contract.StorageActResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.StorageActResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.StorageActResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:"+string(req.Op)); err != nil {
		return contract.StorageActResult{}, err
	}
	if err := s.consumeStorageConfirm(ctx, sess, req); err != nil {
		return contract.StorageActResult{}, err
	}
	op := string(req.Op)
	fingerprint := contract.StorageFingerprint(req.Op, req.Postgres, req.Redis, req.S3)
	_, replay, err := s.claim(ctx, sess, op, req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.StorageActResult{}, err
	}
	if replay {
		return contract.StorageActResult{
			Op: req.Op, Outcome: "replayed",
			Message: "同一提交已完成，未重复执行", At: s.now(), RestartRequired: true,
		}, nil
	}
	outcome, err := s.executeStorageOp(ctx, req)
	if err != nil {
		s.release(ctx, sess, op, req.IdempotencyKey)
		s.emit(ctx, sess, "storage_act", op, auditcontract.ResultError, map[string]any{
			"op": op,
		})
		return contract.StorageActResult{}, err
	}
	// 幂等完成记录的引用：槽名。一次存储写只有一个槽，槽名就是它的标识。
	if err := s.complete(ctx, sess, op, req.IdempotencyKey, storageSlotOf(req.Op)); err != nil {
		return contract.StorageActResult{}, err
	}
	s.meter.Counter(contract.MetricActionTotal).Inc()
	s.emit(ctx, sess, "storage_act", op, auditcontract.ResultSuccess, map[string]any{
		"op": op, "reason": strings.TrimSpace(req.Reason),
	})
	return contract.StorageActResult{
		Op: req.Op, Outcome: op + "_done",
		Message:         outcome.Message,
		AdminSecret:     outcome.AdminSecret,
		At:              s.now(),
		RestartRequired: true,
	}, nil
}

// consumeStorageConfirm 原子核销存储操作的确认令牌。
//
// 与 consumeConfirm 同判：不存在 / 已用 / 过期 / 绑定不匹配同码不同因。
// 经典动作令牌的 Action 字段在这里恒为空，两个命名空间互不认领对方的令牌。
func (s *Service) consumeStorageConfirm(ctx context.Context, sess iam.Session, req contract.StorageActRequest) error {
	if s.store == nil {
		return missing("store")
	}
	hash := contract.Fingerprint(strings.TrimSpace(req.ConfirmToken))
	rec, ok, err := s.store.ConsumeConfirmToken(ctx, hash)
	if err != nil {
		return unavailable("store")
	}
	if !ok {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌不存在或已使用")
	}
	if !rec.ExpiresAt.After(s.now()) {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌已过期")
	}
	if rec.Op != string(req.Op) || rec.Target != storageSlotOf(req.Op) ||
		rec.Fingerprint != contract.StorageFingerprint(req.Op, req.Postgres, req.Redis, req.S3) ||
		rec.Subject != sess.Subject {
		return contract.ErrConfirmInvalid.Clone().WithDetail("why", "确认令牌与操作、目标或参数不匹配")
	}
	return nil
}

// executeStorageOp 按操作目录分发到写路径端口。
// 预检判定全在端口那侧；本站不持有第二套存储判据。
func (s *Service) executeStorageOp(ctx context.Context, req contract.StorageActRequest) (contract.StorageApplyOutcome, error) {
	if s.storage == nil {
		return contract.StorageApplyOutcome{}, missing("storage")
	}
	var (
		out contract.StorageApplyOutcome
		err error
	)
	switch req.Op {
	case contract.StorageOpPGSet:
		out, err = s.storage.ApplyPG(ctx, *req.Postgres)
	case contract.StorageOpPGRemove:
		err = s.storage.RemovePG(ctx)
	case contract.StorageOpRedisSet:
		out, err = s.storage.ApplyRedis(ctx, *req.Redis)
	case contract.StorageOpRedisRemove:
		err = s.storage.RemoveRedis(ctx)
	case contract.StorageOpObjectSet:
		out, err = s.storage.ApplyObject(ctx, *req.S3)
	case contract.StorageOpObjectRemove:
		err = s.storage.RemoveObject(ctx)
	default:
		return contract.StorageApplyOutcome{}, contract.ErrBadRequest.Clone().WithDetail("field", "op")
	}
	return out, downstream("storage", err)
}

// storageSlotOf 操作名到槽名的唯一映射。
// 确认令牌的 Target 字段用槽名——「这次要动的是哪个槽」就是操作的全部范围。
func storageSlotOf(op contract.StorageOp) string {
	switch op {
	case contract.StorageOpPGSet, contract.StorageOpPGRemove:
		return "postgres"
	case contract.StorageOpRedisSet, contract.StorageOpRedisRemove:
		return "redis"
	case contract.StorageOpObjectSet, contract.StorageOpObjectRemove:
		return "s3"
	}
	return string(op)
}
