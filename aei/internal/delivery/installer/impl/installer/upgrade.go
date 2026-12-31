package installer

import (
	"context"
	"encoding/json"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// versionFile 记录当前生效版本（升级写它，回滚读它）。
const versionFile = "version"

// Upgrade 升级（契约入口三）。
//
// 流程固定：**校验 → 端口 → 实例（404/409）→ 版本（409）→ 预检 → 备份
// → 换版本 → 迁移 → 重注册 → 自检**。
//
// 两处不可挪动的顺序：
//   - **备份必须发生在换版本之前**，且备份失败即中止。不让"备份失败但继续升"，
//     因为那是两个坏结果的组合：升级可能改坏数据，而唯一的退路刚刚没了
//   - **升级路径上没有清除数据的步骤**。这不是靠"实现记得别删"，
//     而是 `StepAllowed(OpUpgrade, StepPurgeData)` 恒为 false——
//     计划里根本造不出那一步
func (s *Service) Upgrade(ctx context.Context, req contract.UpgradeRequest) (contract.Result, error) {
	up := req.Normalize()
	res := contract.Result{Op: contract.OpUpgrade, Version: up.TargetVersion}
	started := s.now()
	s.counter(MetricInstallTotal).Inc()

	err := s.upgrade(ctx, &res, up)
	res.OK = err == nil
	if err != nil {
		s.counter(MetricInstallFailTotal).Inc()
	}
	s.histogram(MetricInstallDurationMs).Observe(elapsedMs(started, s.now()))
	s.audit(ctx, "upgrade", up.DataDir, resultOf(err), reasonOf(err), map[string]any{
		"target_version": up.TargetVersion,
		"backup":         up.BackupEnabled(),
		"rollback_ref":   res.RollbackRef,
	})
	return res, err
}

// upgrade 是升级的主体。
func (s *Service) upgrade(ctx context.Context, res *contract.Result, up contract.UpgradeRequest) (err error) {
	if err := up.Validate(); err != nil {
		return err
	}
	if up.BackupEnabled() {
		if err := s.requirePorts("store", "storage", "schema", "registrar", "backups"); err != nil {
			return err
		}
	} else if err := s.requirePorts("store", "storage", "schema", "registrar"); err != nil {
		return err
	}

	rec, exists, err := s.store.Latest(ctx, up.DataDir)
	if err != nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "store").WithDetail("cause", redact(err.Error()))
	}
	if !exists {
		return contract.ErrInstanceNotFound.
			WithDetail("data_dir", up.DataDir).
			WithDetail("advice", "确认 --data-dir 指向已安装实例的目录；全新安装请用 aei install")
	}
	if rec.State != contract.StateInstalled {
		return contract.ErrInstanceExists.
			WithDetail("state", string(rec.State)).
			WithDetail("advice", existsAdvice(rec.State, rec.Version))
	}
	// 1.0 之前的历史实例在这里拒绝：备份、换二进制、迁移一个都不许开始。
	//
	// **顺序必须先于「同版本」检查**。
	// 反例是「台账写的是目标版本、`<data_dir>/version` 标记还是 1.0 之前」——
	// 手工改过台账、或跨目录拷贝过实例都会这样。若先命中
	// `rec.Version == up.TargetVersion`，回 `INS-409-007`「已经是最新版」，
	// 于是操作者得到一个「无须升级」的结论，而真相是这台实例**根本不能升级**
	// （须导出重装）。两条都是 fail-closed、都零写入，所以不会造成数据损坏；
	// 但错误的结论会让人把一台跨代实例继续当新代用下去。
	if err := s.requireUpgradableGeneration(ctx, rec, up); err != nil {
		return err
	}
	// **同版本不是成功**：报成功会让脚本化的重复部署永远停在这里，
	// 而它以为自己每次都升上去了
	if rec.Version == up.TargetVersion {
		return contract.ErrSameVersion.Clone().WithDetail("version", rec.Version)
	}

	res.Mode = rec.Mode
	plan := []contract.StepName{
		contract.StepPrecheck, contract.StepResolveInstance, contract.StepBackup,
		contract.StepSwapBinary, contract.StepMigrate, contract.StepRegisterService,
		contract.StepDoctor,
	}
	r := s.startRun(ctx, contract.OpUpgrade, plan)
	res.TaskID = r.taskID
	res.RollbackRef = rec.RollbackRef
	defer func() {
		res.Steps = r.stepsDone()
		r.finish(err)
	}()

	rep, perr := s.Precheck(ctx, contract.PrecheckRequest{Mode: rec.Mode, DataDir: up.DataDir})
	switch {
	case perr != nil:
		r.mark(contract.StepPrecheck, contract.StepFailed, redact(perr.Error()))
		return perr
	case rep.Verdict == contract.VerdictBlock:
		s.counter(MetricPrecheckBlock).Inc()
		r.mark(contract.StepPrecheck, contract.StepFailed, summarizeReport(rep))
		return contract.ErrPrecheckBlocked.
			WithDetail("blockers", blockerNames(rep)).
			WithDetail("advice", blockerAdvices(rep))
	default:
		r.mark(contract.StepPrecheck, contract.StepSucceeded, summarizeReport(rep))
	}
	r.mark(contract.StepResolveInstance, contract.StepSucceeded,
		"已安装 "+rec.Version+"，升级到 "+up.TargetVersion)

	// 备份：**失败即中止**。此时还没有任何写入，中止是干净的——
	// 继续升就等于在没有退路的情况下改数据
	backupRef := ""
	if !up.BackupEnabled() {
		r.skip(contract.StepBackup, "调用方显式关闭备份（backup=false）：升级失败将无法自动还原")
	} else {
		err := r.step(contract.StepBackup, func(ctx context.Context) (string, error) {
			out, err := s.backups.Backup(ctx, contract.BackupRequest{
				DataDir: up.DataDir, Reason: "upgrade",
			})
			if err != nil {
				return "", err
			}
			backupRef = out.Ref
			res.RollbackRef = out.Ref
			return "已备份到 " + out.Ref + "（总校验值 " + shortSum(out.Checksum) + "）", nil
		})
		if err != nil {
			return err
		}
	}

	stages := []func(*run) error{
		func(r *run) error { return s.stepSwapBinary(r, up.DataDir, up.TargetVersion) },
		func(r *run) error {
			return r.step(contract.StepMigrate, func(ctx context.Context) (string, error) {
				if err := s.schema.Migrate(ctx, contract.MigrateRequest{
					DataDir: up.DataDir, Mode: rec.Mode, ToVersion: up.TargetVersion,
				}); err != nil {
					return "", err
				}
				return "数据已迁移到 " + up.TargetVersion, nil
			})
		},
		func(r *run) error {
			// 重注册是幂等的：注册项已存在时更新指向，不新增一条
			if s.registrar == nil {
				return contract.ErrPortUnavailable.Clone().WithDetail("port", "registrar")
			}
			if !s.registrar.Supported() {
				r.skip(contract.StepRegisterService, "当前平台不支持服务注册，跳过重注册")
				return nil
			}
			return r.step(contract.StepRegisterService, func(ctx context.Context) (string, error) {
				if err := s.registrar.Register(ctx, contract.ServiceSpec{
					Name:      "aei",
					Binary:    installedBinaryPath(up.DataDir, s.binaryPath),
					Args:      []string{"serve", "--data-dir", up.DataDir},
					DataDir:   up.DataDir,
					Port:      contract.DefaultPort,
					AutoStart: true,
				}); err != nil {
					return "", contract.ErrRegistrationFailed.Clone().WithDetail("cause", redact(err.Error()))
				}
				return "服务注册已更新到新版本", nil
			})
		},
		func(r *run) error {
			return r.step(contract.StepDoctor, func(ctx context.Context) (string, error) {
				rep, err := s.Precheck(ctx, contract.PrecheckRequest{Mode: rec.Mode, DataDir: up.DataDir})
				if err != nil {
					return "", err
				}
				if rep.Verdict == contract.VerdictBlock {
					return "", contract.ErrPrecheckBlocked.
						WithDetail("stage", "doctor").
						WithDetail("blockers", blockerNames(rep)).
						WithDetail("advice", blockerAdvices(rep))
				}
				return "升级后自检通过：" + up.TargetVersion, nil
			})
		},
	}
	for _, st := range stages {
		if err := st(r); err != nil {
			return s.rollbackUpgrade(ctx, r, backupRef, up, rec, err)
		}
	}

	// 升级成功后清掉旧二进制副本（**仅当有备份**：备份目录里已有一份旧的；
	// --no-backup 时 .previous 是唯一退路，留着并在 swap 详情里点名）。
	if backupRef != "" {
		s.dropPreviousBinary(ctx, up.DataDir)
	}
	s.appendRecord(ctx, contract.Record{
		InstanceID:    rec.InstanceID,
		Mode:          rec.Mode,
		Version:       up.TargetVersion,
		DataDir:       up.DataDir,
		State:         contract.StateInstalled,
		InstalledAt:   rec.InstalledAt,
		LastUpgradeAt: s.now(),
		RollbackRef:   backupRef,
		Actor:         contract.Component,
	})
	return nil
}

// rollbackUpgrade 回滚一次失败的升级。
//
// **回滚失败必须盖过原始失败**：用原始错误盖住"还原也没成功"，
// 用户会以为重跑一次就好，而机器停在一个既不新也不旧的中间状态
func (s *Service) rollbackUpgrade(ctx context.Context, r *run, backupRef string, up contract.UpgradeRequest, rec contract.Record, cause error) error {
	s.counter(MetricInstallRollback).Inc()
	rbErr := r.step(contract.StepRollback, func(ctx context.Context) (string, error) {
		// 二进制先退回：即使 --no-backup 让 Restore 走不了，这一处也必须还原，
		// 否则「回滚成功」之后机器上跑的仍是新包。
		binErr := s.restorePreviousBinary(ctx, up.DataDir)
		if backupRef == "" {
			if binErr != nil {
				return "", binErr
			}
			return "", contract.ErrPortUnavailable.Clone().WithDetail("why", "无可用备份，无法自动还原")
		}
		if err := s.backups.Restore(ctx, contract.RestoreRequest{Ref: backupRef, DataDir: up.DataDir}); err != nil {
			return "", err
		}
		if binErr != nil {
			return "", binErr
		}
		return "已从备份 " + backupRef + " 还原（二进制已退回升级前版本）", nil
	})

	state := contract.StateRolledBack
	out := cause
	if rbErr != nil {
		state = contract.StateFailed
		out = contract.ErrRollbackFailed.
			WithDetail("cause", redact(cause.Error())).
			WithDetail("rollback", redact(rbErr.Error()))
	}
	// 版本退回原版本：状态是"回滚成功"，系统里跑的仍然是旧版本。
	// **盘上的 version 标记也要一起退**：stepSwapBinary 把它写成了目标版本，
	// 只改台账不改文件，下一轮启动会读到「已经升上去了」。
	version := up.TargetVersion
	if state == contract.StateRolledBack {
		version = rec.Version
		if err := s.restoreVersionMarker(ctx, up.DataDir, rec.Version); err != nil {
			state = contract.StateFailed
			out = contract.ErrRollbackFailed.Clone().
				WithDetail("cause", redact(cause.Error())).
				WithDetail("rollback", redact(err.Error()))
		}
	}
	s.appendRecord(ctx, contract.Record{
		InstanceID:  rec.InstanceID,
		Mode:        rec.Mode,
		Version:     version,
		DataDir:     up.DataDir,
		State:       state,
		InstalledAt: rec.InstalledAt,
		RollbackRef: backupRef,
		Actor:       contract.Component,
	})
	return out
}

// shortSum 截短校验值用于展示（完整值留在台账与包清单里）。
func shortSum(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "…"
}

// mustJSON 把值序列化成 JSON（失败时返回空字节）。
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
