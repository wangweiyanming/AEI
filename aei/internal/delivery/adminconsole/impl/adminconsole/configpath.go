package adminconsole

import (
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
)

// configPathDeclared 判定「这个路径是不是一个已声明的配置项」。
//
// 已声明的配置面一共三张表，都可枚举、都在契约里：
//
//  1. **参数目录**（`ParamSpec` 各项）：每一条都回答「谁读它」，值域也在那儿
//     ——由调用方先查，命中就直接按值域判，走不到这里；
//  2. **重启族** `server.` / `network.` / `storage.` / `queue.`：重启后生效的
//     四个子系统（`contract.RequiresRestart` 的同一份冻结前缀表）；
//  3. **安全强制项** `safety.*`（十二项）：只可开不可关，值本身不对外解释
//     （`contract.SafetyLockedPaths`）。
//
// 三者之外，**没有任何组件读那个键**。写进去的结果是页面显示「已保存」、
// 版本号跳一格、而运行期什么都不变——项目自己那条判断是「配了不生效比配不上
// 更坏」：后者有报错，前者只有页面上一个看起来正常的数字，且下次排障时
// 没人会想到问题出在一个根本不存在的配置项上。
//
// 为什么这条判据必须落在写侧：参数页（`PublishParams`）早就只收目录内的项，
// 通行表单这条路径却什么都收。同一个语义两个口径，等于给自己留了一扇侧门；
// 而设计文档里那句「不留『先发布、再发现有模块读不了』的窗口」说的是整条
// 配置通道，不是只有参数页。
//
// 报 422 而不是 400：路径形状（至少两段、字符集）是对的，坏的是「这次改动
// 没有落点」这件事本身。`details` 里给三张表的说明，操作者才走得出去。
func configPathDeclared(path string) error {
	if contract.RequiresRestart(path) || contract.IsSafetyLocked(path) {
		return nil
	}
	return contract.ErrConfigInvalid.Clone().
		WithDetail("path", path).
		WithDetail("why", "这个路径没有任何组件读它，也不在重启族或安全强制项里——"+
			"写进去只会得到一个「看起来改成功了」的页面，运行期什么都不变").
		WithDetail("hint", "可写的路径只有三类："+strings.Join(configPathFamilies(), "；"))
}

// configPathFamilies 是给操作者看的三类落点说明。
//
// 单独成一个函数只为一件事：写死的句子在参数目录变化之后会变成谎话，而
// 这里至少把「目录」说成它真正的位置（`GET /api/admin/params`），不是一份
// 会漂移的清单——清单本身就在那个接口里，读一次就有。
func configPathFamilies() []string {
	return []string{
		"参数目录里的项（GET /api/admin/params 列出的全部，改完热生效）",
		"server. / network. / storage. / queue. 四族（重启后生效）",
		"safety.* 安全强制项（只可开不可关）",
	}
}
