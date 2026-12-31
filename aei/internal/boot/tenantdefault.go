package boot

import (
	"context"
	"errors"
	"fmt"

	tenant "github.com/aei/aei/internal/governance/tenant/contract"
	tenantmem "github.com/aei/aei/internal/governance/tenant/impl/memory"
)

// DefaultTenantID 单机形态的默认租户标识。
//
// 它与 `installer.go` 里的 `defaultTenant` 是同一个值，但**含义不同**：
// 那个是「IAM 账号挂在哪个租户」，这个是「C27 租户表里那个租户的标识」。
// 两处一直各说各的——账号挂在 `default`，租户表里却没有这一行，
// 于是站点上 `member.add target=tenant:default` 回「租户不存在」，
// 而那个租户的账号明明能登录。
//
// 导出给两类调用方：站点侧（注册落哪个租户、回执怎么写）与 e2e 夹具
// （自报的 `tenant_id` 会被忽略，夹具必须按这个值建 Agent，否则撞 C22）。
const DefaultTenantID = "default"

// defaultTenantID 包内沿用的小写名，与导出的那个是同一个值——避免两处字符串。
const defaultTenantID = DefaultTenantID

// ensureDefaultTenant 在装配期把默认租户登记进 C27（幂等）。
//
// 为什么放在装配期而不是只放 `aei init`：存量安装是**升级**上来的，
// 它们的 C27 里本来就没有这一行；只在 init 里补，等于只修新装的机器。
// 每启动一次查一次是最便宜的幂等（C27 的租户表在内存里，List 是 O(n)）。
//
// **库还没迁移到 0006 时不登记**（返回 `errDefaultTenantDeferred`）：
// `aei init` 是「先装配、后迁移」，全新库在这一刻根本没有租户表；
// 让装配在这里失败等于新装的机器连 init 都跑不起来。同一个窗口在
// 标准模板投放、内置模型预置、C20 凭据台账三处都是「告警继续，
// 迁移后重启补上」——这里照同一条规矩办。迁移完成之后的下一次
// 启动（`serve`）就会把它补上，因此窗口是自愈的。
//
// 除这个窗口之外，任何失败都让装配失败：
// 默认租户登记不上，站点上的成员与授权两条链在这一版里就仍然是断的，
// 带着它起服务只是把「配了不生效」换成「看起来配上了」。
func ensureDefaultTenant(ctx context.Context, mgr *tenantmem.Manager) error {
	views, err := mgr.ListTenants(ctx)
	if err != nil {
		return fmt.Errorf("列租户：%w", err)
	}
	for _, v := range views {
		if v.ID == defaultTenantID {
			return nil
		}
	}
	// 名字被别的租户占了：不抢名，也不静默——静默的后果是默认租户永远
	// 登记不上，而每一次启动都"成功"。
	for _, v := range views {
		if v.Name == "默认租户" || v.Name == defaultTenantID {
			return fmt.Errorf("默认租户登记不了：租户名已被 %s（%s）占用", v.Name, v.ID)
		}
	}
	if _, err := mgr.CreateTenant(ctx, tenant.Tenant{
		ID:             defaultTenantID,
		Name:           "默认租户",
		DisplayName:    "默认租户",
		IdempotencyKey: "boot:default-tenant",
	}, "admin"); err != nil {
		var unmigrated errUnmigratedDB
		if errors.As(err, &unmigrated) {
			return fmt.Errorf("%w: %v", errDefaultTenantDeferred, err)
		}
		return fmt.Errorf("登记默认租户：%w", err)
	}
	return nil
}

// errDefaultTenantDeferred 库未迁移到 0006，默认租户留到迁移后的那次启动补。
//
// 单独一个哨兵而不是直接透传 `errUnmigratedDB`：调用方要能把
// 「诚实窗口」与「库真坏」分开处置（前者告警继续、后者拒起），
// 而两者都会带 `errUnmigratedDB` 的文本，靠字符串判会分错。
var errDefaultTenantDeferred = errors.New("默认租户登记推迟（库未迁移）")
