package contract

import perrors "github.com/aei/aei/internal/platform/errors"

// codeOf 取契约错误码（Lite 测试公共助手）。
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}
