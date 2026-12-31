package adminconsole

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// SetConfig 经 旧C38 通道变更一个配置项。
//
// 顺序：校验（含安全强制项「只可开不可关」的门口判定）→ 会话 → 角色门槛 →
// 动作级授权 → 幂等占用 → 旧C38 通道 → 完成幂等 → 留痕。
// 通道失败即未生效——不存在「改了一半」的配置项；通道内部负责回滚到旧值，
// 本站只把失败如实回给操作者。
func (s *Service) SetConfig(ctx context.Context, req contract.SetConfigRequest) (contract.ConfigResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ConfigResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ConfigResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ConfigResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionConfigure, "admin:config"); err != nil {
		return contract.ConfigResult{}, err
	}
	path := contract.NormalizeConfigPath(req.Path)
	// 目录内的路径按参数形状校验值域：值域只写一次（契约的 ParamSpec），
	// 参数页显示的区间与实际提交的判据因此不可能各说一套。
	if spec, ok := s.paramSpec(ctx, path); ok {
		if err := spec.CheckValue(req.Value); err != nil {
			s.emit(ctx, sess, "set_config", path, auditcontract.ResultDenied, map[string]any{
				"why": "参数值域校验不过",
			})
			return contract.ConfigResult{}, err
		}
	} else if err := configPathDeclared(path); err != nil {
		// 目录外：只有重启族与安全强制项还有落点，其余一律拒。
		s.emit(ctx, sess, "set_config", path, auditcontract.ResultDenied, map[string]any{
			"why": "路径不在已声明的配置面内",
		})
		return contract.ConfigResult{}, err
	}
	fingerprint := contract.Fingerprint(path, req.Value, strings.TrimSpace(req.Reason))
	rec, replay, err := s.claim(ctx, sess, "set_config", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.ConfigResult{}, err
	}
	if replay {
		return contract.ConfigResult{
			Path: path, New: req.Value, Version: rec.RefID,
			RequiresRestart: contract.RequiresRestart(path),
		}, nil
	}
	if s.config == nil {
		s.release(ctx, sess, "set_config", req.IdempotencyKey)
		return contract.ConfigResult{}, missing("config")
	}
	receipt, err := s.config.Apply(ctx, contract.ConfigChange{
		Path: path, Value: req.Value, Reason: strings.TrimSpace(req.Reason),
		Operator: sess.Subject, TenantID: sess.TenantID,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey) + ":c38",
	})
	if err != nil {
		s.release(ctx, sess, "set_config", req.IdempotencyKey)
		// 失败必须留痕：这条路原来直接 `return`，
		// `emit(ResultError)` 在它后面 —— 「配置没改成」这件事在审计里
		// 一行都没有。而配置变更恰恰是最需要回答「谁在什么时候试过改什么、
		// 为什么没改成」的一类操作：成功有痕、失败无痕，等于审计只记好事。
		//
		// 诊断三件事分开给：`path`（哪个配置项）+ `why`（通道原话）+
		// `code`（组件码）。只给 `path` 时，操作者看到「这个路径配不进去」，
		// 而真正的原因（值越界 / 内容已存在 / 库写不进）全被压成一句话。
		var code, why string
		details := map[string]any{"why": "配置通道未接受"}
		var ae *perrors.Error
		if e, ok := perrors.As(err); ok {
			ae = e
			code, why = string(e.Code), e.Message
			details["code"] = code
			if v, has := e.Details["version"]; has {
				// 旧C38 的「同内容已存在」会点名那个版本号，透传出去：
				// 否则操作者只知道自己「重复了」，不知道重复的是哪一版。
				details["version"] = v
			}
		}
		// `denied` 与 `error` 分开：前者是「通道按规则拒了」（改值 / 回滚 /
		// 等灰度，人能做点什么），后者是「通道出了故障」（库写不进、依赖挂了）。
		// 一律记 `error` 会让「配置被拒」与「系统坏了」在审计里长得一样。
		result := auditcontract.ResultError
		if ae != nil {
			switch ae.Code.Category() {
			case perrors.Unprocessable, perrors.Conflict:
				result = auditcontract.ResultDenied
			}
		}
		s.emit(ctx, sess, "set_config", path, result, details)
		if ae != nil {
			switch ae.Code.Category() {
			case perrors.Unprocessable:
				return contract.ConfigResult{}, contract.ErrConfigInvalid.Clone().
					WithDetail("path", path).WithDetail("why", why).WithDetail("code", code)
			case perrors.Conflict:
				// 409 不是「校验不过」：是「你要的状态与现有状态冲突」——
				// 同内容重复发布、灰度进行中、发布通道冻结都落这一支。
				// 报 422 会让人去改值，而正确的动作在别处（回滚 / 等灰度结束）。
				return contract.ConfigResult{}, contract.ErrConflictingState.Clone().
					WithDetail("path", path).WithDetail("why", why).WithDetail("code", code)
			}
		}
		return contract.ConfigResult{}, downstream("config", err)
	}
	if err := s.complete(ctx, sess, "set_config", req.IdempotencyKey, receipt.Version); err != nil {
		return contract.ConfigResult{}, err
	}
	s.meter.Counter(contract.MetricConfigChangeTotal).Inc()
	s.emit(ctx, sess, "set_config", path, auditcontract.ResultSuccess, map[string]any{
		"path": path, "version": receipt.Version,
	})
	return contract.ConfigResult{
		Path: path, Old: receipt.Old, New: receipt.New,
		Fingerprint: receipt.Fingerprint, Version: receipt.Version,
		RequiresRestart: contract.RequiresRestart(path),
	}, nil
}
