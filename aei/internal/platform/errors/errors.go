// Package errors 实现设计文档 5.14「组件接口契约规范」规定的统一错误结构。
//
// 约定（5.14 全局约定表）：
//   - 错误码结构：<组件域>-<类别>-<序号>，如 DC-400-001；域取组件英文名缩写
//   - 类别只允许十种：400/401/403/404/409/413/415/422/429/503，不得自造类别码
//   - 错误响应结构：{ code, message, trace_id, details? }
//     message 面向人、details 面向机器
//   - 任何错误响应都不得携带凭据或敏感字段
//   - 可重试错误默认 3 次指数退避（含抖动），不可重试错误立即失败并留痕
package errors

import (
	stderrors "errors"
	"fmt"
	"strconv"
	"strings"
)

// Category 错误码的类别部分。取值沿用 HTTP 语义，只允许下列十种。
type Category int

const (
	BadRequest       Category = 400 // 参数错误
	Unauthenticated  Category = 401 // 未认证
	Forbidden        Category = 403 // 未授权
	NotFound         Category = 404 // 不存在
	Conflict         Category = 409 // 冲突
	PayloadTooLarge  Category = 413 // 载荷过大
	UnsupportedMedia Category = 415 // 格式或媒体类型不支持
	Unprocessable    Category = 422 // 校验不通过
	TooManyRequests  Category = 429 // 限流
	Unavailable      Category = 503 // 依赖不可用
)

// Valid 报告该类别是否为十种允许取值之一。
func (c Category) Valid() bool {
	switch c {
	case BadRequest, Unauthenticated, Forbidden, NotFound, Conflict,
		PayloadTooLarge, UnsupportedMedia, Unprocessable, TooManyRequests, Unavailable:
		return true
	}
	return false
}

func (c Category) String() string { return strconv.Itoa(int(c)) }

// Retryable 给出该类别的默认可重试性。具体接口可用 Error.AsRetryable 覆盖。
// 429 限流、503 依赖不可用、409 冲突（如事务死锁）默认可重试。
func (c Category) Retryable() bool {
	switch c {
	case Conflict, TooManyRequests, Unavailable:
		return true
	}
	return false
}

// Code 组件错误码，形如 DC-400-001（域-类别-序号）。
type Code string

// NewCode 构造错误码；域为空、类别非法或序号越界时 panic——错误码是编译期常量，
// 构造失败属于编码缺陷，不应在运行期被静默吞掉。
func NewCode(domain string, cat Category, seq int) Code {
	if domain == "" {
		panic("errors: 错误码域不能为空")
	}
	if !cat.Valid() {
		panic(fmt.Sprintf("errors: 非法错误类别 %d（只允许 400/401/403/404/409/413/415/422/429/503）", int(cat)))
	}
	if seq <= 0 || seq > 999 {
		panic(fmt.Sprintf("errors: 错误序号 %d 越界（1—999）", seq))
	}
	return Code(fmt.Sprintf("%s-%d-%03d", domain, int(cat), seq))
}

// Split 拆解错误码；格式不合法时 ok=false。
func (c Code) Split() (domain string, cat Category, seq int, ok bool) {
	parts := strings.Split(string(c), "-")
	if len(parts) != 3 {
		return "", 0, 0, false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, 0, false
	}
	s, err := strconv.Atoi(parts[2])
	if err != nil {
		return "", 0, 0, false
	}
	category := Category(n)
	if !category.Valid() {
		return "", 0, 0, false
	}
	return parts[0], category, s, true
}

// Category 返回错误码类别；非法码返回 0。
func (c Code) Category() Category {
	_, cat, _, ok := c.Split()
	if !ok {
		return 0
	}
	return cat
}

// Domain 返回错误码域；非法码返回空串。
func (c Code) Domain() string {
	d, _, _, _ := c.Split()
	return d
}

// Response 是对外错误响应的统一结构 { code, message, trace_id, details? }。
type Response struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	TraceID   string         `json:"trace_id,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
	Retryable bool           `json:"retryable,omitempty"`
}

// Error 是 AEI 的统一错误类型。组件构造错误时只使用本类型，
// 保证跨组件、跨协议（REST / gRPC / 事件）的错误表达一致。
type Error struct {
	Code      Code           // 组件域错误码
	Message   string         // 面向人的说明
	TraceID   string         // 贯穿全链的追踪标识
	Details   map[string]any // 面向机器的补充信息；禁止放入凭据或敏感字段
	Retryable *bool          // 覆盖类别默认可重试性；nil 表示沿用类别默认
	Cause     error          // 底层原因
}

// New 构造错误。
func New(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// Wrap 用组件错误码包装底层错误。
func Wrap(code Code, message string, cause error) *Error {
	return &Error{Code: code, Message: message, Cause: cause}
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap 暴露底层原因，供 errors.Is / errors.As 使用。
func (e *Error) Unwrap() error { return e.Cause }

// Is 让错误比较以 Code 为准——同一错误码的不同实例视为同一错误。
func (e *Error) Is(target error) bool {
	var t *Error
	if stderrors.As(target, &t) {
		return t.Code == e.Code
	}
	return false
}

// Clone 返回一个独立实例。
//
// 为什么需要它：组件把契约错误声明成**包级变量**（`ErrX = errors.New(...)`），
// 而 `WithDetail` / `WithTraceID` 是就地修改。直接在全局实例上挂详情，
// 等于让两次并发调用共用一个 `Details` 表——它们互相覆盖，
// 而排障时看到的会是"另一个请求的详情挂在这个错误上"。
//
// 用法：`ErrX.Clone().WithDetail(...)`。只读场景（判 `Code` / `IsRetryable`）
// 不需要拷贝。
func (e *Error) Clone() *Error {
	if e == nil {
		return nil
	}
	out := &Error{Code: e.Code, Message: e.Message, TraceID: e.TraceID, Cause: e.Cause}
	if e.Retryable != nil {
		v := *e.Retryable
		out.Retryable = &v
	}
	if len(e.Details) > 0 {
		out.Details = make(map[string]any, len(e.Details))
		for k, v := range e.Details {
			out.Details[k] = v
		}
	}
	return out
}

func (e *Error) WithTraceID(id string) *Error {
	e.TraceID = id
	return e
}

func (e *Error) WithDetail(k string, v any) *Error {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	e.Details[k] = v
	return e
}

// AsRetryable 显式声明该错误实例是否可重试，覆盖类别默认值。
func (e *Error) AsRetryable(v bool) *Error {
	e.Retryable = &v
	return e
}

// IsRetryable 判定该错误是否可重试。
func (e *Error) IsRetryable() bool {
	if e.Retryable != nil {
		return *e.Retryable
	}
	return e.Code.Category().Retryable()
}

// sensitiveKeys 是"绝不能出现在错误响应中"的字段名特征。
// 依据 5.14：任何错误响应都不得携带凭据或敏感字段。
var sensitiveKeys = []string{
	"password", "passwd", "secret", "token", "apikey", "api_key",
	"authorization", "privatekey", "private_key", "credential",
	"accesskey", "access_key", "session", "cookie", "signature_value",
}

func isSensitiveKey(k string) bool {
	lk := strings.ToLower(k)
	for _, s := range sensitiveKeys {
		if strings.Contains(lk, s) {
			return true
		}
	}
	return false
}

// Response 生成对外错误响应，并剔除敏感字段。
func (e *Error) Response() Response {
	details := make(map[string]any, len(e.Details))
	for k, v := range e.Details {
		if isSensitiveKey(k) {
			details[k] = "[redacted]"
			continue
		}
		details[k] = v
	}
	if len(details) == 0 {
		details = nil
	}
	return Response{
		Code:      string(e.Code),
		Message:   e.Message,
		TraceID:   e.TraceID,
		Details:   details,
		Retryable: e.IsRetryable(),
	}
}

// As 提取 *Error；非 AEI 错误返回 nil,false。
func As(err error) (*Error, bool) {
	var e *Error
	if stderrors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// IsRetryable 判定任意错误是否可重试。非 AEI 错误一律不可重试。
func IsRetryable(err error) bool {
	e, ok := As(err)
	if !ok {
		return false
	}
	return e.IsRetryable()
}

// CategoryOf 返回错误的类别；非 AEI 错误或未识别返回 0。
func CategoryOf(err error) Category {
	e, ok := As(err)
	if !ok {
		return 0
	}
	return e.Code.Category()
}
