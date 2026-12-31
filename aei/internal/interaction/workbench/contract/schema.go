package contract

import (
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/recovery"
)

// ---------- 请求校验 ----------

// Normalize 归一化提问请求。
func (r *AskRequest) Normalize() {
	r.Subject = strings.TrimSpace(r.Subject)
	r.AgentID = strings.TrimSpace(r.AgentID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.Question = strings.TrimSpace(r.Question)
	r.TraceID = strings.TrimSpace(r.TraceID)
	if r.Surface == "" {
		r.Surface = SurfaceWeb
	}
}

// Validate 校验提问请求。
func (r AskRequest) Validate() error {
	switch {
	case r.Subject == "":
		return bad("subject 必填")
	case r.AgentID == "":
		return bad("agent_id 必填")
	case r.TenantID == "":
		return bad("tenant_id 必填（隔离维度）")
	case r.Question == "":
		return bad("question 必填")
	case len(r.Question) > MaxQuestionLen:
		return bad("question 超过上限")
	case !r.Surface.Valid():
		return bad("surface 取值非法")
	}
	return nil
}

// Normalize 归一化查任务请求。
func (r *GetTaskRequest) Normalize() {
	r.Subject = strings.TrimSpace(r.Subject)
	r.TaskID = strings.TrimSpace(r.TaskID)
	r.TenantID = strings.TrimSpace(r.TenantID)
	if r.Surface == "" {
		r.Surface = SurfaceWeb
	}
}

// Validate 校验查任务请求。
func (r GetTaskRequest) Validate() error {
	switch {
	case r.Subject == "":
		return bad("subject 必填")
	case r.TaskID == "":
		return bad("task_id 必填")
	case r.TenantID == "":
		return bad("tenant_id 必填（隔离维度）")
	case !r.Surface.Valid():
		return bad("surface 取值非法")
	}
	return nil
}

// bad 统一构造「请求非法」错误（`Wrap` 的首参是 Code 不是 *Error）。
func bad(msg string) error {
	return errors.Wrap(ErrBadRequest.Code, "请求非法："+msg, nil)
}

// ---------- 台账与工具 ----------

// NewTaskRecord 生成一条任务台账记录。
func NewTaskRecord(taskID string, req AskRequest, now time.Time) TaskRecord {
	trace := req.TraceID
	if trace == "" {
		trace = TraceKeyOf(taskID)
	}
	return TaskRecord{
		Task: TaskHandle{
			TaskID:    taskID,
			AgentID:   req.AgentID,
			State:     StateQueued,
			UpdatedAt: now,
		},
		Subject:   req.Subject,
		TenantID:  req.TenantID,
		Question:  req.Question,
		TraceID:   trace,
		CreatedAt: now,
	}
}

// TraceKeyOf 生成缺省追踪标识。
func TraceKeyOf(taskID string) string { return "portal:" + taskID }

// RecoveryKeyFor 给出「某个码 + 界面形态 + 原因类别」对应的自助恢复指引词条键。
//
// 为什么键里要带原因：同一个对外码底下压着处置相反的
// 原因——`WBP-503-004` 既可能是「厂商凭据没配」（该去补，重试没用），也可能是
// 「后端真的没响应」（该等一会儿重试）。按码建键，这两件事只能说同一句话，
// 而那句话必然对其中一半人是错的。
func RecoveryKeyFor(code string, surface Surface, cause recovery.Cause) string {
	s := string(surface)
	if !surface.Valid() {
		s = string(SurfaceWeb)
	}
	if cause == "" {
		cause = recovery.CauseUnknown
	}
	return "portal.recovery." + strings.ReplaceAll(strings.ToLower(code), "-", "_") + "." + s + "." + string(cause)
}

// RecoveryKeyOf 是「原因未分类」的简写。
//
// 保留它是因为有些位置确实没有原因可判（例如「未登录」只有一个原因）；
// 它等价于 `RecoveryKeyFor(code, surface, recovery.CauseUnknown)`，
// 而不是另一套键——**两套键会让词表里出现永远没人取的那一半**。
func RecoveryKeyOf(code string, surface Surface) string {
	return RecoveryKeyFor(code, surface, recovery.CauseUnknown)
}

// itoa 小整数转字符串（避免为一次格式化引入 strconv 依赖的额外分配）。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
