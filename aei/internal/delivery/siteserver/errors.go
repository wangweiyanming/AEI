package siteserver

import (
	"net/http"

	aeierrors "github.com/aei/aei/internal/platform/errors"
)

// errorBody 统一错误结构：契约错误码 + HTTP 类别 + 消息与明细。
// 浏览器侧只按 category 分支处理，不解析 message（与 aei doctor 退出码同一原则）。
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code     string         `json:"code"`
	Category int            `json:"category"`
	Message  string         `json:"message"`
	Details  map[string]any `json:"details,omitempty"`
}

// writeError 把任意错误翻译成 HTTP 响应。
// errors.Category 就是 HTTP 状态码（400/401/403/404/409/413/415/422/429/503）；
// 非 AEI 错误一律 500 通用结构——内部错误细节绝不泄给浏览器。
func writeError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if e, ok := aeierrors.As(err); ok {
		d := errorDetail{
			Code:     string(e.Code),
			Category: int(e.Code.Category()),
			Message:  e.Message,
		}
		if len(e.Details) > 0 {
			d.Details = e.Details
		}
		writeJSON(w, int(e.Code.Category()), errorBody{Error: d})
		return
	}
	writeJSON(w, http.StatusInternalServerError, errorBody{Error: errorDetail{
		Code:     "HTTP-500",
		Category: 500,
		Message:  "内部错误",
	}})
}

// errBadJSON 请求体解析失败——调用方用错接口，不是服务故障。
func errBadJSON(err error) error {
	return aeierrors.New(
		aeierrors.NewCode("HTTP", aeierrors.BadRequest, 1), "请求体不是合法 JSON").
		WithDetail("why", err.Error())
}
