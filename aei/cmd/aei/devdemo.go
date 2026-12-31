package main

// 演示数据开关。
//
// `AEI_DEV_DEMO=1` 让装配层投放一条演示链路：两条内存连接（ERP / 资产）、
// 五条演示记录、两枚开发凭据。缺省**关**——一套真装起来的系统里不该出现
// 「ERP 有 3 条订单」这种台账是真的、数据是编的东西。
//
// 为什么不给命令行加一个 `--dev-demo` 参数：
// 它是**部署形态**的决定，不是单次命令的选项。`serve` / `up` / `seed` /
// `doctor` 四个入口必须看到同一个值，否则 doctor 报「没有连接」而 serve
// 里明明有两条——那正是那类「报告是对的、结论是错的」。
// 环境变量是这套系统既有的形态开关（`AEI_PG_DSN` / `AEI_S3_ENDPOINT` / `AEI_CACHE_REDIS`
// 都在同一层），这里沿用同一层，不新开一种。

import (
	"os"
	"strings"
)

// devDemoOn 读 `AEI_DEV_DEMO`：1 / true / yes / on 视为开，其余（含未设）为关。
//
// 只认这几个正面值、不做模糊匹配：`AEI_DEV_DEMO=0` 与 `AEI_DEV_DEMO=false`
// 都必须真的是关——把 "false" 当成非空字符串就打开，是这类开关最经典的错。
func devDemoOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AEI_DEV_DEMO"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
