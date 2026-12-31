package boot

// 模型配置热重载（Lite）。
//
// 管理台「模型配置」页保存后写盘即换表：重建 C01 的厂商连接表（适配器 /
// 凭据引用 / 顺序）、换掉配置快照、并同步 C09 的默认萃取模型。
//
// 边界：
//   - 覆盖：C01 的厂商连接表、C09 的默认萃取模型、doctor 读到的配置快照（`ModelConfig()`）
//   - 不覆盖：C02 的任务路由表（`policy` 在构造期拿走路由）——路由改动仍需重启

import (
	"context"
	"strings"
	"time"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/logx"
)

// ReloadModelConfig 按磁盘上的 `<data_dir>/config/models.json` 重装运行期配置。
//
// 三种结果严格分开：
//   - 读不懂（语法错 / 未知字段 / 校验不过）：**不换表**，把问题原样交回。
//   - 建不起来（凭据写不进库、适配器构造失败）：不换表，同样如实上抛。
//   - 成功：C01 换表、C09 换默认萃取模型，并留一条审计。
//
// 未装配（维护类命令、单测里的半截系统）直接返回 nil。
func (s *System) ReloadModelConfig(ctx context.Context) error {
	if s == nil || s.L2 == nil || s.L2.Gateway == nil {
		return nil
	}
	// 串行化：两个管理台请求同时保存时，后算出来的那张表才是最后生效的。
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	f, err := loadModelConfig(s.dataDir)
	if err != nil {
		return err
	}
	specs, err := s.buildProviderSpecs(ctx, f)
	if err != nil {
		return err
	}
	// 与 boot 同一顺序：外部厂商在前、dev 在后（见 l2.go 的注释）。
	specs = append(specs, devProviderSpecs()...)

	s.L2.Gateway.ReplaceProviders(specs)
	s.setModelConfig(f)

	distillModel := s.distillModelForRun()
	if s.Expertise != nil && s.Expertise.Distiller != nil {
		s.Expertise.Distiller.SetDefaultModel(distillModel)
	}

	providers := s.L2.Gateway.ProviderIDs()
	s.bootLog(logx.Info, "模型配置已重载：厂商 "+strings.Join(providers, "、")+
		"；萃取模型 "+distillModel, nil)
	s.emitModelReload(ctx, providers, distillModel)
	return nil
}

// applyModelConfig 尽力热重载：失败只告警，不回错。
func (s *System) applyModelConfig(ctx context.Context) {
	err := s.ReloadModelConfig(ctx)
	if err == nil {
		return
	}
	msg := "模型配置已落盘但运行期未生效（重启后生效）：" + err.Error()
	s.bootLog(logx.Warn, msg, nil)
	if s.alerts != nil {
		s.alerts.emit("warn", msg)
	}
}

// emitModelReload 把这次重载写进审计（配了什么、生效了什么）。
func (s *System) emitModelReload(ctx context.Context, providers []string, distillModel string) {
	sink := s.auditOut()
	if sink == nil {
		return
	}
	_ = sink.Emit(ctx, auditcontract.Event{
		ID:       ids.NewV7().String(),
		Ts:       time.Now().UTC(),
		Actor:    "boot",
		Action:   auditcontract.ActionConfigChange,
		Object:   "model-config",
		Result:   auditcontract.ResultSuccess,
		Reason:   "模型配置热重载",
		TenantID: l2Tenant,
		Details: map[string]any{
			"providers":     providers,
			"distill_model": distillModel,
		},
	})
}
