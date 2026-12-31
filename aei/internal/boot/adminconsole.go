package boot

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	adcimpl "github.com/aei/aei/internal/delivery/adminconsole/impl/adminconsole"
	adcmem "github.com/aei/aei/internal/delivery/adminconsole/impl/memstore"
	agm "github.com/aei/aei/internal/delivery/agentmgr/contract"
	"github.com/aei/aei/internal/platform/health"
)

// AdminConsole 是 C32 在整机上的落点。
type AdminConsole struct {
	Service *adcimpl.Service
}

// Health 健康报告。
func (c *AdminConsole) Health() health.Report {
	if c == nil || c.Service == nil {
		return health.Report{Component: adc.Component, Status: health.Down}
	}
	return c.Service.Health()
}

func (c *AdminConsole) healthReports() []health.Report {
	if c == nil || c.Service == nil {
		return nil
	}
	return []health.Report{c.Service.Health()}
}

// wireAdminConsole 装配 C32（Lite）。
//
// 管理台保留：健康（指标/审计）、Agent 管理、服务配置（大模型/语音池）、存储配置。
// 旧C38 配置版本库、参数页、资产导入导出与传感器台账已随 Lite 删除。
func (s *System) wireAdminConsole() (*AdminConsole, error) {
	if s.IAM == nil {
		return nil, errors.New("boot: 身份与访问服务（C26）未装配")
	}
	if s.Tenant == nil {
		return nil, errors.New("boot: 租户与组织管理（C27）未装配")
	}
	if s.AgentManager == nil || s.AgentManager.Service == nil {
		return nil, errors.New("boot: Agent 管理器（C31）未装配")
	}
	if s.Audit == nil {
		return nil, errors.New("boot: 审计服务（C21）未装配")
	}
	if s.Localization == nil {
		return nil, errors.New("boot: 多语言与本地化服务（C29）未装配")
	}
	var adcStore adc.Store = adcmem.New()
	if ls := wireAdminConsoleStore(s.storage, s.RDBMS); ls.db != nil {
		adcStore = ls
	}
	opts := []adcimpl.Option{
		adcimpl.WithSessions(s.IAM),
		adcimpl.WithAuthorizer(s.IAM),
		adcimpl.WithTenants(s.Tenant),
		adcimpl.WithRoleBindings(s.IAM),
		adcimpl.WithAgents(adcAgents{sys: s}),
		adcimpl.WithStorageProvisioner(adcStorageProvisioner{sys: s}),
		adcimpl.WithRuntimeServices(adcRuntimeServices{sys: s}),
		adcimpl.WithMetricsSource(adcMetrics{sys: s, started: time.Now().UTC()}),
		adcimpl.WithAuditSearch(s.Audit),
		adcimpl.WithAuditor(ruleAudit{sink: s.auditOut()}),
		adcimpl.WithLocalizer(s.Localization),
		adcimpl.WithStore(adcStore),
		adcimpl.WithMetrics(s.Registry),
	}
	return &AdminConsole{Service: adcimpl.New(opts...)}, nil
}

// ---------- Agent 延迟适配器 ----------

type adcAgents struct{ sys *System }

func (a adcAgents) mgr() (interface {
	Get(context.Context, agm.GetRequest) (agm.AgentDetail, error)
	Retire(context.Context, agm.RetireRequest) (agm.Result, error)
	Transit(context.Context, agm.TransitRequest) (agm.Result, error)
	ListTenant(context.Context, agm.TenantFilter) ([]agm.AgentSummary, error)
	Progress(context.Context, agm.JobRequest) (agm.Progress, error)
}, error) {
	if a.sys == nil || a.sys.AgentManager == nil || a.sys.AgentManager.Service == nil {
		return nil, errors.New("boot: Agent 管理器未就绪")
	}
	return a.sys.AgentManager.Service, nil
}

func (a adcAgents) Get(ctx context.Context, req agm.GetRequest) (agm.AgentDetail, error) {
	m, err := a.mgr()
	if err != nil {
		return agm.AgentDetail{}, err
	}
	return m.Get(ctx, req)
}
func (a adcAgents) Retire(ctx context.Context, req agm.RetireRequest) (agm.Result, error) {
	m, err := a.mgr()
	if err != nil {
		return agm.Result{}, err
	}
	return m.Retire(ctx, req)
}
func (a adcAgents) ListAgents(ctx context.Context, req agm.TenantFilter) ([]agm.AgentSummary, error) {
	m, err := a.mgr()
	if err != nil {
		return nil, err
	}
	return m.ListTenant(ctx, req)
}
func (a adcAgents) Transit(ctx context.Context, req agm.TransitRequest) (agm.Result, error) {
	m, err := a.mgr()
	if err != nil {
		return agm.Result{}, err
	}
	return m.Transit(ctx, req)
}
func (a adcAgents) Progress(ctx context.Context, req agm.JobRequest) (agm.Progress, error) {
	m, err := a.mgr()
	if err != nil {
		return agm.Progress{}, err
	}
	return m.Progress(ctx, req)
}

// ---------- 指标源 ----------

type adcMetrics struct {
	sys     *System
	started time.Time
}

// MetricAgentsOnline 是在线实例计数量（装配层维护的 gauge）。
const MetricAgentsOnline = "aei_system_agents_online"

func (m adcMetrics) Collect(ctx context.Context, window adc.Window, granularity adc.Granularity) (adc.Snapshot, error) {
	if m.sys == nil || m.sys.Registry == nil {
		return adc.Snapshot{}, errors.New("boot: 指标注册中心未就绪")
	}
	snap := m.sys.Registry.Snapshot()
	sum := func(subs ...string) float64 {
		total := 0.0
		for name, v := range snap {
			for _, sub := range subs {
				if strings.Contains(name, sub) {
					total += v
					break
				}
			}
		}
		return total
	}
	requests := snap["aei_apigw_invoke_total"] + snap["aei_gateway_request_total"]
	failures := snap["aei_apigw_auth_fail_total"] + snap["aei_gateway_failover_total"]
	uptime := time.Since(m.started).Seconds()
	if uptime < 1 {
		uptime = 1
	}
	successRate := 0.0
	if requests > 0 {
		successRate = 1 - failures/requests
		if successRate < 0 {
			successRate = 0
		}
	}
	used, err := dirSize(m.sys.dataDir)
	if err != nil {
		return adc.Snapshot{}, err
	}
	degraded := make([]adc.DegradedComponent, 0, 8)
	for _, rep := range m.sys.healthReports() {
		if rep.Status == health.Healthy || strings.TrimSpace(rep.Component) == "" {
			continue
		}
		degraded = append(degraded, adc.DegradedComponent{
			Component:  rep.Component,
			Status:     rep.Status,
			Reason:     rep.Reason,
			Capability: rep.Kind == health.KindCapability,
		})
	}
	sort.SliceStable(degraded, func(a, b int) bool {
		if degraded[a].Capability != degraded[b].Capability {
			return !degraded[a].Capability
		}
		return degraded[a].Component < degraded[b].Component
	})
	return adc.Snapshot{
		Window: window, Granularity: granularity,
		OnlineAgents:       int(snap[MetricAgentsOnline]),
		QPS:                requests / uptime,
		SuccessRate:        successRate,
		TokenTotal:         int64(sum("token_total")),
		ThrottleHits:       int64(sum("throttle")),
		StorageUsedBytes:   used,
		QueueDepth:         int(snap["aei_runtime_active_runs"]),
		DegradedComponents: degraded,
		Since:              m.started,
		WindowApplied:      false,
		CollectedAt:        time.Now().UTC(),
	}, nil
}

func dirSize(root string) (int64, error) {
	if strings.TrimSpace(root) == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	return total, nil
}

var (
	_ adc.Agents        = adcAgents{}
	_ adc.MetricsSource = adcMetrics{}
)
