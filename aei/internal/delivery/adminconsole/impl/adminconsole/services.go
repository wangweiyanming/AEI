// 运行期外部服务配置（大模型 + 语音转写）：读现状、连通性探针、保存并热重载。
//
// 顺序与 StorageTest 同构：校验 → 会话 → 管理员门槛 → 动作级授权 →
// 委派 boot 侧唯一实现 → 留痕。本站不读配置文件、不拼网络请求、
// 也不缓存任何探针结论（配没配对，点一次就真连一次）。
package adminconsole

import (
	"context"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

func (s *Service) Services(ctx context.Context, req contract.AuthRequest) (contract.ServicesView, error) {
	if err := req.Validate(); err != nil {
		return contract.ServicesView{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ServicesView{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ServicesView{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:services"); err != nil {
		return contract.ServicesView{}, err
	}
	if s.runtimeServices == nil {
		return contract.ServicesView{}, missing("services")
	}
	return s.runtimeServices.View(ctx)
}

func (s *Service) ServiceTest(ctx context.Context, req contract.ServiceTestRequest) (contract.ServiceTestResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ServiceTestResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ServiceTestResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ServiceTestResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:services.test"); err != nil {
		return contract.ServiceTestResult{}, err
	}
	if s.runtimeServices == nil {
		return contract.ServiceTestResult{}, missing("services")
	}
	out, err := s.runtimeServices.Test(ctx, req)
	if err != nil {
		return contract.ServiceTestResult{}, downstream("services", err)
	}
	s.emit(ctx, sess, "service_test", string(out.Kind), auditcontract.ResultSuccess, map[string]any{
		"ok": out.Ok,
	})
	return out, nil
}

func (s *Service) ServiceSave(ctx context.Context, req contract.ServiceSaveRequest) (contract.ServiceSaveResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ServiceSaveResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ServiceSaveResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ServiceSaveResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionExecute, "admin:services.save"); err != nil {
		return contract.ServiceSaveResult{}, err
	}
	if s.runtimeServices == nil {
		return contract.ServiceSaveResult{}, missing("services")
	}
	out, err := s.runtimeServices.Save(ctx, req)
	if err != nil {
		s.emit(ctx, sess, "service_save", string(req.Kind), auditcontract.ResultError, map[string]any{
			"reason": req.Reason,
		})
		return contract.ServiceSaveResult{}, downstream("services", err)
	}
	s.emit(ctx, sess, "service_save", string(out.Kind), auditcontract.ResultSuccess, map[string]any{
		"reason": req.Reason,
	})
	return out, nil
}
