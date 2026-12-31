package installer

import (
	"context"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// appendRecord 追加一条安装台账记录。
//
// **写不进只告警，绝不把已经发生的事报成失败**：台账（C23）抖一下，
// 一次已经装成功的安装不该因此被记成失败——那会让用户重装，
// 而重装是这台机器上代价最高的一种"重试"。
//
// 这条与 C16 的"台账写不进只告警"是同一条口径：**旁路记录失败不等于
// 主路径失败**，但也不能静默——健康态会点名 `store`
func (s *Service) appendRecord(ctx context.Context, rec contract.Record) {
	if s.store == nil {
		return
	}
	if rec.RecordID == "" {
		rec.RecordID = s.newID("rec")
	}
	if err := s.store.Append(ctx, rec); err != nil {
		s.warn(ctx, "安装台账写入失败（不影响主流程）",
			"instance", rec.InstanceID, "state", string(rec.State), "cause", redact(err.Error()))
	}
}

// summarizeReport 把报告压成一句摘要。
//
// **五种结论都要出现**（含 0 次跳过），因为"0 项不适用"与"没检查过"
// 在读的人眼里是两件事，而只有把它们写出来才能区分
func summarizeReport(rep contract.Report) string {
	c := rep.CountByLevel()
	parts := []string{
		"通过 " + strconv.Itoa(c[contract.LevelOK]),
		"警告 " + strconv.Itoa(c[contract.LevelWarn]),
		"阻断 " + strconv.Itoa(c[contract.LevelBlock]),
		"不适用 " + strconv.Itoa(c[contract.LevelSkip]),
	}
	return "预检 " + string(rep.Verdict) + "：" + strings.Join(parts, " / ")
}

// blockerNames 取全部阻断项的名字（进错误详情，供调用方按项处理）。
func blockerNames(rep contract.Report) []string {
	bs := rep.Blockers()
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Name)
	}
	return out
}

// blockerAdvices 把各阻断项的修复建议拼成一句。
//
// 6.9.3 要求 doctor 输出**可执行的修复建议**；把建议汇总进错误详情，
// 是为了让"只拿到一个错误码"的调用方也能直接告诉用户该做什么
func blockerAdvices(rep contract.Report) string {
	bs := rep.Blockers()
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		if strings.TrimSpace(b.Advice) == "" {
			continue
		}
		out = append(out, b.Name+"："+b.Advice)
	}
	return strings.Join(out, "；")
}
