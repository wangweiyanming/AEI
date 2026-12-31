package installer

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// Uninstall 卸载（契约入口四）。
//
// **默认保留数据**：`purge_data=false` 时只注销服务、不动目录。
// 要清除数据必须同时满足两个条件——`purge_data=true` 且
// `confirm_token` 等于 `PurgeToken(实例, 目录)`。
//
// 判定顺序：**目录非空 → 端口 → 实例（404）→ 二次确认（400）→ 步骤**。
// 二次确认排在步骤之前，且在任何删除动作之前：一旦走到清除那一步，
// 回滚能救回来的只是"没删完"，删掉的部分回不来
func (s *Service) Uninstall(ctx context.Context, req contract.UninstallRequest) (contract.Result, error) {
	res := contract.Result{Op: contract.OpUninstall}
	started := s.now()
	s.counter(MetricInstallTotal).Inc()

	err := s.uninstall(ctx, &res, req)
	res.OK = err == nil
	if err != nil {
		s.counter(MetricInstallFailTotal).Inc()
	}
	s.histogram(MetricInstallDurationMs).Observe(elapsedMs(started, s.now()))
	s.audit(ctx, "uninstall", strings.TrimSpace(req.DataDir), resultOf(err), reasonOf(err), map[string]any{
		"purge_data": req.PurgeData,
	})
	return res, err
}

// uninstall 是卸载的主体。
func (s *Service) uninstall(ctx context.Context, res *contract.Result, req contract.UninstallRequest) (err error) {
	if strings.TrimSpace(req.DataDir) == "" {
		return contract.ErrBadTarget.Clone().WithDetail("field", "data_dir")
	}
	if err := s.requirePorts("store", "storage", "registrar"); err != nil {
		return err
	}

	rec, exists, err := s.store.Latest(ctx, req.DataDir)
	if err != nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "store").WithDetail("cause", redact(err.Error()))
	}
	if !exists {
		return contract.ErrInstanceNotFound.
			WithDetail("data_dir", req.DataDir).
			WithDetail("advice", "确认 --data-dir 指向已安装实例的目录")
	}
	// 二次确认：令牌由**实例标识 + 数据目录**共同派生，
	// 因此它证明的是"我知道我在删哪一份数据"，而不是"我很确定"
	if err := req.Validate(rec.InstanceID); err != nil {
		return err
	}

	res.Mode = rec.Mode
	res.Version = rec.Version
	plan := []contract.StepName{
		contract.StepResolveInstance, contract.StepUnregisterService, contract.StepPurgeData,
	}
	r := s.startRun(ctx, contract.OpUninstall, plan)
	res.TaskID = r.taskID
	res.RollbackRef = rec.RollbackRef
	defer func() {
		res.Steps = r.stepsDone()
		r.finish(err)
	}()

	r.mark(contract.StepResolveInstance, contract.StepSucceeded,
		"已安装 "+rec.Version+"（"+string(rec.State)+"），数据目录 "+req.DataDir)

	if s.registrar == nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "registrar")
	}
	if !s.registrar.Supported() {
		r.skip(contract.StepUnregisterService, "当前平台不支持服务注册，无需注销")
	} else {
		// 注销是幂等的：注册项本来就不存在时不算失败
		if err := r.step(contract.StepUnregisterService, func(ctx context.Context) (string, error) {
			if err := s.registrar.Unregister(ctx, "aei"); err != nil {
				return "", err
			}
			return "服务已注销（开机自启已移除）", nil
		}); err != nil {
			return err
		}
	}

	if !req.PurgeData {
		r.skip(contract.StepPurgeData, "默认保留数据：数据目录与库均未改动（如需清除请用 --purge 并附确认令牌）")
		s.appendRecord(ctx, contract.Record{
			InstanceID:    rec.InstanceID,
			Mode:          rec.Mode,
			Version:       rec.Version,
			DataDir:       req.DataDir,
			State:         contract.StateAbsent,
			InstalledAt:   rec.InstalledAt,
			LastUpgradeAt: rec.LastUpgradeAt,
			Actor:         contract.Component,
		})
		return nil
	}

	// 清数据：**先落审计再删**，因为删完就再也查不到"谁清掉了哪个目录"。
	// 台账同理——先记 absent 再删，删失败再记一条 failed，
	// 让下一次 `Latest` 看到的是"需要人工介入"而不是"装好的"
	s.audit(ctx, "uninstall_purge", req.DataDir, "success", "按确认令牌清除数据", map[string]any{
		"instance_id": rec.InstanceID,
		"version":     rec.Version,
	})
	s.appendRecord(ctx, contract.Record{
		InstanceID:  rec.InstanceID,
		Mode:        rec.Mode,
		Version:     rec.Version,
		DataDir:     req.DataDir,
		State:       contract.StateAbsent,
		InstalledAt: rec.InstalledAt,
		Actor:       contract.Component,
	})

	if err := r.step(contract.StepPurgeData, func(ctx context.Context) (string, error) {
		if err := s.storage.Remove(ctx, req.DataDir); err != nil {
			return "", err
		}
		return "数据目录已清除：" + req.DataDir, nil
	}); err != nil {
		// 删了一半没法回滚：这不是"装失败"，是"停在半删状态，须人工清理"
		s.appendRecord(ctx, contract.Record{
			InstanceID:  rec.InstanceID,
			Mode:        rec.Mode,
			Version:     rec.Version,
			DataDir:     req.DataDir,
			State:       contract.StateFailed,
			InstalledAt: rec.InstalledAt,
			Actor:       contract.Component,
		})
		return contract.ErrRollbackFailed.
			WithDetail("cause", redact(err.Error())).
			WithDetail("advice", "数据目录删除未完成，请人工核对该目录后清理")
	}
	return nil
}
