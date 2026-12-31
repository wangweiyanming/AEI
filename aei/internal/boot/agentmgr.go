package boot

import (
	"context"
	"errors"

	agmc "github.com/aei/aei/internal/delivery/agentmgr/contract"
	agmimpl "github.com/aei/aei/internal/delivery/agentmgr/impl/agentmgr"
	agmmem "github.com/aei/aei/internal/delivery/agentmgr/impl/memstore"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	isoc "github.com/aei/aei/internal/governance/isolation/contract"
	isolationlocal "github.com/aei/aei/internal/governance/isolation/impl/local"
	tenantmem "github.com/aei/aei/internal/governance/tenant/impl/memory"
	cre "github.com/aei/aei/internal/interaction/creator/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// AgentManager 是 C31 在整机上的落点。
type AgentManager struct {
	Service *agmimpl.Service
}

// Health 健康报告。
func (a *AgentManager) Health() health.Report {
	if a == nil || a.Service == nil {
		return health.Report{Component: agmc.Component, Status: health.Down}
	}
	return a.Service.Health()
}

func (a *AgentManager) healthReports() []health.Report {
	if a == nil || a.Service == nil {
		return nil
	}
	return []health.Report{a.Service.Health()}
}

// wireAgentManager 装配 C31。
//
// 排在 旧C70 之后（B8 第三段）。它与 C14 的分工是「管多个」vs「建一个」：
// 创建与状态转换都委派给 C14，本组件只做清单、改名、复制、切版本与退役。
//
// **同层依赖全部走延迟适配器**（C14 与 C31 同为 L5）：这里只持 `*System`，
// 调用时才解析——否则 L5 内部就出现了编译期回边。
func (s *System) wireAgentManager() (*AgentManager, error) {
	if s.Creator == nil || s.Creator.Service == nil {
		return nil, errors.New("boot: Agent 创建代理（C14）未装配")
	}
	if s.Isolation == nil {
		return nil, errors.New("boot: 隔离器（C22）未装配")
	}
	if s.IAM == nil {
		return nil, errors.New("boot: 身份与访问服务（C26）未装配")
	}

	// C31 台账持久化：Profile 与任务进度此前只存进程内
	// ——重启后名称判重基线消失、任务进度清零。库随进程消亡的演练态
	// 保持 agmmem；0016 表见 migrations。
	agmStoreOpt := agmimpl.WithStore(agmmem.New())
	if ls := wireAgmStore(s.storage, s.RDBMS); ls.db != nil {
		agmStoreOpt = agmimpl.WithStore(ls)
	}
	opts := []agmimpl.Option{
		agmimpl.WithCreators(agmCreators{sys: s}),
		agmimpl.WithInstances(agmInstances{sys: s}),
		agmStoreOpt,
		// 旧C38 / C22 / C26 的签名与本组件的端口一致，直接复用整机上的实现，
		// 不另包一层：包一层只会多一处可能漏改的地方
		agmimpl.WithIsolator(s.Isolation),
		agmimpl.WithAuthorizer(s.IAM),
		agmimpl.WithMetrics(s.Registry),
	}
	if s.Audit != nil {
		opts = append(opts, agmimpl.WithAuditor(ruleAudit{sink: s.auditOut()}))
	}
	if s.Localization != nil {
		opts = append(opts, agmimpl.WithLocalizer(s.Localization))
	}
	return &AgentManager{Service: agmimpl.New(opts...)}, nil
}

// agmCreators 把 C14 接进来（**延迟适配器**：只持 `*System`）。
//
// 四个方法都是"转交"，一个判定都不做：一旦这里开始判（比如"这个状态能不能转"），
// 系统里就有了第二张状态机表，而它与 C14 那张不一致的方向一定是更松。
type agmCreators struct {
	sys *System
}

func (a agmCreators) Start(ctx context.Context, req cre.StartRequest) (cre.Session, cre.Question, error) {
	if a.sys == nil {
		return cre.Session{}, cre.Question{}, errors.New("boot: 整机未就绪")
	}
	return a.sys.CreatorStart(ctx, req)
}

func (a agmCreators) Transit(ctx context.Context, req cre.TransitRequest) (cre.AgentInstance, error) {
	if a.sys == nil {
		return cre.AgentInstance{}, errors.New("boot: 整机未就绪")
	}
	return a.sys.CreatorTransit(ctx, req)
}

func (a agmCreators) Snapshot(ctx context.Context, agentID string) (cre.Snapshot, error) {
	if a.sys == nil {
		return cre.Snapshot{}, errors.New("boot: 整机未就绪")
	}
	return a.sys.CreatorSnapshot(ctx, agentID)
}

// agmInstances 把 C14 的读能力接进来。
//
// **`GetAgent` 的"没找到"要翻译成 `(zero, false, nil)`**：C14 把它报成一个
// 错误（`CRE-404`），而本组件的端口约定是布尔位。不翻译的话，
// "这个 Agent 不存在"会变成一个 500 级的失败——用户看到的是"系统出错"，
// 而真相只是"没有这个东西"。
//
// 按**错误码**判而不是按错误文本判：文本可以改（改一个标点就会让判定失效），
// 而码是契约的一部分。
type agmInstances struct {
	sys *System
}

func (a agmInstances) GetAgent(ctx context.Context, agentID string) (cre.AgentInstance, bool, error) {
	if a.sys == nil {
		return cre.AgentInstance{}, false, errors.New("boot: 整机未就绪")
	}
	inst, err := a.sys.CreatorGetAgent(ctx, agentID)
	if err != nil {
		if e, ok := perrors.As(err); ok && e.Code == cre.ErrAgentNotFound.Code {
			return cre.AgentInstance{}, false, nil
		}
		return cre.AgentInstance{}, false, err
	}
	return inst, true, nil
}

func (a agmInstances) ListAgents(ctx context.Context, userID string, limit int) ([]cre.AgentInstance, error) {
	if a.sys == nil {
		return nil, errors.New("boot: 整机未就绪")
	}
	return a.sys.CreatorListAgents(ctx, cre.ListRequest{UserID: userID, Limit: limit})
}

// ListAgentsByTenant 按租户列实例。
func (a agmInstances) ListAgentsByTenant(ctx context.Context, tenantID string, limit int) ([]cre.AgentInstance, error) {
	if a.sys == nil {
		return nil, errors.New("boot: 整机未就绪")
	}
	return a.sys.CreatorListAgentsByTenant(ctx, cre.ListTenantRequest{TenantID: tenantID, Limit: limit})
}

// 编译期断言：适配器与整机上的实现都满足契约要求的形状。
var (
	_ agmc.Creators   = agmCreators{}
	_ agmc.Instances  = agmInstances{}
	_ agmc.Isolator   = (*isolationlocal.Isolator)(nil)
	_ agmc.Authorizer = (*iamlocal.Service)(nil)
	_ agmc.Auditor    = ruleAudit{}
)

// wirePurgeHooks 注入 C22 / C27 的真实清理实现。
//
// 以前 boot 从不注入，默认钩子 fail-loud 拒签——现在把真实现接上。
//
// C22（Agent 实例退役）六类逐类盘定（按实例维度）：
//
//   - memory（C18）：经 C18 的 PurgeAgent **真删**（条目与索引先库
//     后内存、计数真实）
//   - connection（旧C20）：租户级资产，不随实例删——0 诚实
//   - credential（C20）：凭据按 ref 键（vault://kind/name）封存、
//     不归实例——0 诚实
//   - document（旧C43）：文档归用户（user 维度），且旧C43 未落库——
//     0 诚实（旧C43 落库后按用户维度另接）
//   - expertise（C11）：专家包按 name@version 平台级共享——0 诚实
//   - decision_chain（C19）：按 trace 的哈希链**不可分段删**（删行
//     断链）；退役实例的链事件作为历史留痕保留——0 是语义性不删
//
// C27（租户硬删）五类逐类盘定（按租户维度）：
//
//   - agents：真删 memory_entries（记忆表 tenant_id 按真实业务租户
//     拆列）+ C14/C31 实例台账行+ C15 工作台三表
//
//   - 旧C30—旧C33 四通道
//     十二表
//
//   - 旧C59/旧C65 五表
//
//   - connections：真删 conn_registry / conn_refs / conn_idempotency
//     三表（一个事务，防「连接没了、引用还在」）
//
//   - documents：旧C43 五表 0021 落库后按业务租户写列 → 按列真删
//
//   - expertise（平台级共享）/ audit_refs（治理留痕按只增语义保留，
//     与决策链同口径）：0 诚实或语义性不删
//
// 更正：`expertise` 维度不再整体 0——C08 原始经验库两表 0027 落库后
// 按业务租户写列，硬删必须带上（否则重启后待补写队列会把已删租户的记录
// 重新写回主库）。C11 专家包仍按平台级共享 0 诚实。
//
// DeletedCounts 的口径不变：钩子说几条就是几条，0 也是诚实的 0。
func (s *System) wirePurgeHooks() {
	isolationlocal.SetPurgeHook(func(kind, instanceID string) (int, error) {
		if isoc.ResourceType(kind) == isoc.ResourceMemory {
			return s.L2.Memory.PurgeAgent(context.Background(), instanceID)
		}
		return 0, nil
	})
	tenantmem.SetPurgeHook(func(kind, tenantID string) (int, error) {
		ctx := context.Background()
		switch kind {
		case "agents":
			mem, err := s.purgeTenantMemoryEntries(ctx, tenantID)
			if err != nil {
				return int(mem), err
			}
			ledgers, err := s.purgeTenantAgentLedgers(ctx, tenantID)
			if err != nil {
				return int(mem + ledgers), err
			}
			wb, err := s.purgeTenantWorkbenchLedgers(ctx, tenantID)
			if err != nil {
				return int(mem + ledgers + wb), err
			}
			drt, err := s.purgeTenantDataLedgers(ctx, tenantID)
			if err != nil {
				return int(mem + ledgers + wb + drt), err
			}
			auth, err := s.purgeTenantAuthCodeRequests(ctx, tenantID)
			return int(mem + ledgers + wb + drt + auth), err
		case "expertise":
			n, err := s.purgeTenantRawexpLedgers(ctx, tenantID)
			return int(n), err
		default:
			return 0, nil
		}
	})
}
