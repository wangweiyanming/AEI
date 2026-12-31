package installer

import (
	"regexp"
	"strings"
	"time"
)

// userinfoRe 匹配 URL 里的 userinfo 部分（`scheme://user:pass@host`）。
var userinfoRe = regexp.MustCompile(`(://)([^/@\s]+)@`)

// secretQueryRe 匹配查询串里的敏感参数（`password=…` 等）。
var secretQueryRe = regexp.MustCompile(`(?i)(password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|sig)=([^&\s]+)`)

// redact 脱敏步骤详情与错误消息。
//
// **真正的防线是"根本不把明文拼进来"**（见契约里 `Step.Detail` 与
// `Result.AdminSecret` 的注释）：首个管理员的初始口令只走一个字段，
// 凭据只写 `vault://` 引用。这个函数只是兜底——而兜底永远不该是唯一防线。
//
// 它要处理的是**上游给回来的**内容：C20 的连接串、C23 的 DSN、
// 对象存储的端点，这些都可能带着口令一路走进安装日志，而安装日志
// 是最容易被整段贴进工单与聊天窗口的东西
func redact(s string) string {
	if s == "" {
		return s
	}
	out := userinfoRe.ReplaceAllString(s, "${1}***@")
	out = secretQueryRe.ReplaceAllString(out, "$1=***")
	return out
}

// elapsedMs 计算两个时刻之间的毫秒数。
func elapsedMs(started, ended time.Time) float64 {
	return float64(ended.Sub(started).Milliseconds())
}

// joinDetail 把若干条说明拼成一句（跳过空串）。
func joinDetail(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "；")
}
