package local

// C22 实例登记的持久化端口与写穿逻辑。
//
// 为什么端口放在 impl 包而不是 contract 包：C22 的契约面（Isolator
// 四方法）是安全强制项的冻结面，本批只换「装配位」不换「业务契约」。
// 装配层直接持有 *local.Isolator，因此 Store 接口定义在实现包内、
// 经 WithInstanceStore 注入即可，surface_golden.txt 不重签（零契约面）。
//
// 与 C26 AccountStore 同一条纪律：**先库后内存**，库写失败返回错误、
// 内存不动——绝不允许「内存说登记了、库里没有」。判定（Enforce）始终
// 走内存工作集（契约阈值 10ms，不查库）；库只负责让登记活过重启。
//
// 落库后 rehydrateIsolation 退役为幂等重放：创建台账仍是实例
// 事实的唯一权威，C22 这份表只是隔离登记的持久化底座——重启时
// LoadPersisted 自己读得回来，补登记只补台账里多出来的那些，且用
// HasInstance 跳过已登记实例，不重复累加在线计数。

// StoredInstance 是一条实例登记在库里的形状。
//
// PurgePending 与 Deleted 一并落盘：Purge 中断时保留的待清理清单是
// 「残留风险」的唯一凭据，重启后丢了就等于把没清干净报成清干净了。
type StoredInstance struct {
	InstanceID   string   `json:"instance_id"`
	TenantID     string   `json:"tenant_id"`
	Boundary     string   `json:"boundary"`
	Deleted      bool     `json:"deleted"`
	PurgePending []string `json:"purge_pending,omitempty"`
}

// InstanceStore 是 C22 实例登记的持久化端口（impl 层工程端口）。
//
// PutInstance 是覆盖写：RegisterInstance / MarkDeleted / Purge 三条路径
// 共用，实现方须以 instance_id 为唯一键（覆盖写沿用首写 seq）。
type InstanceStore interface {
	LoadInstances() ([]StoredInstance, error)
	PutInstance(v StoredInstance) error
}

// WithInstanceStore 注入实例登记持久化端口。
//
// 不注入（演练态、内存库、单元测试）时行为与从前完全一致：登记只活在本进程。
func WithInstanceStore(st InstanceStore) Option {
	return func(i *Isolator) { i.store = st }
}

// LoadPersisted 从持久层把实例登记读回内存工作集。
//
// 由装配层在 New 之后、开放任何入口之前显式调用；失败必须让整机装配失败，
// 而不是把空集合当成「无事可做」——一个读不到登记表的库，问题在库不在
// C22，静默放行的结果是每个既有 Agent 重启后一律 404（fail-closed 拒绝），
// 而日志里一句报错都没有。
func (i *Isolator) LoadPersisted() error {
	if i.store == nil {
		return nil
	}
	rows, err := i.store.LoadInstances()
	if err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, r := range rows {
		if r.InstanceID == "" {
			continue
		}
		i.instances[r.InstanceID] = instance{
			tenantID: r.TenantID, deleted: r.Deleted, boundary: r.Boundary,
		}
		if len(r.PurgePending) > 0 {
			i.purgePending[r.InstanceID] = append([]string(nil), r.PurgePending...)
		}
	}
	return nil
}

// HasInstance 报告实例是否已在登记工作集里。
//
// 供装配层把启动补登记退役为**幂等重放**：台账重放时已登记的
// 实例不再重复 RegisterInstance，也不再重复累加在线 gauge。
func (i *Isolator) HasInstance(instanceID string) bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	_, ok := i.instances[instanceID]
	return ok
}

// persistLocked 把当前实例状态写穿到库（调用方已持 i.mu 写锁）。
// 先库后内存：库写失败时调用方不得改动内存。
func (i *Isolator) persistLocked(v StoredInstance) error {
	if i.store == nil {
		return nil
	}
	return i.store.PutInstance(v)
}

// snapshotLocked 取一条实例的持久化形状（调用方已持 i.mu 读锁或写锁）。
func (i *Isolator) snapshotLocked(instanceID string) StoredInstance {
	inst := i.instances[instanceID]
	return StoredInstance{
		InstanceID:   instanceID,
		TenantID:     inst.tenantID,
		Boundary:     inst.boundary,
		Deleted:      inst.deleted,
		PurgePending: append([]string(nil), i.purgePending[instanceID]...),
	}
}
