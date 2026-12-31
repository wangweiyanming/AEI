// Package wire 是 C01 三个厂商适配器（openai 兼容 / anthropic / gemini）共用的 HTTP 底座。
//
// 为什么要有这一层：三个协议**只在线上格式上不同**——路径、鉴权头、请求体、
// 响应体各不相同；而**错误语义必须完全相同**：401/403 是鉴权失败（不可转移）、
// 429 是限流（可转移）、400/422 是参数不被接受（换厂商重试也没用）、
// 其余 5xx 与网络错误才是不可用。这条映射表若在三个包里各写一遍，
// 迟早有一个包把 401 报成"不可用"——而 C01 的降级链会对着一个密钥错了的
// 厂商反复重试，把一次配置错误放大成 N 次告警。
//
// 三个协议共用的还有两件小事，都放这里：
//   - **厂商专有参数合入**（`Metadata.Extra`）：撞标准键一律报错，不静默覆盖。
//     静默覆盖意味着 Extra 里那个值永远不生效，而调用方还以为在用。
//   - **错误的可读化**（一行化、只截前 300 字）：不把整段上游原文塞进日志。
package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// MaxResponseBytes 单次响应体上限；超过按解析失败处理，不把内存吃光。
const MaxResponseBytes = 32 * 1024 * 1024

// Caller 是「一个厂商连接」的 HTTP 侧：客户端、取密钥的函数、以及
// **密钥怎么放到请求上**（三个协议各不相同）。
type Caller struct {
	// Provider 厂商标识，只用于错误详情与日志（不说清是哪个厂商的错误，
	// 运维要在三个端点之间猜）。
	Provider string
	// Client 单次请求共用的 HTTP 客户端（带超时）。
	Client *http.Client
	// Key 现取密钥。**不缓存**：换掉密钥之后下一次请求就该用新的。
	// 为 nil 表示该厂商不需要密钥（内网自测）。
	Key func(ctx context.Context) (string, error)
	// Auth 把密钥放到请求上：openai 是 `Authorization: Bearer`，
	// anthropic 是 `x-api-key`，gemini 是 `x-goog-api-key`。
	Auth func(req *http.Request, key string)
}

// Do 发一次请求，并把非 2xx 映射成 C01 的错误类目。
//
// headers 里放协议固定头（如 anthropic-version）；Content-Type 由本函数按
// 「有没有请求体」自动设，避免某个适配器忘了设而拿到一个 415。
func (c *Caller) Do(ctx context.Context, method, url string, body any, headers map[string]string) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code, "请求体无法序列化", err).
				WithDetail("provider", c.Provider)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, errors.Wrap(mgw.ErrUnavailable.Code, "构造厂商请求失败", err).
			WithDetail("provider", c.Provider)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c.Key != nil {
		key, err := c.Key(ctx)
		if err != nil {
			// 取不到密钥是**鉴权失败**，不是不可用：换厂商重试是对的，
			// 在同一个厂商上重试只会把一次凭据故障放大成 N 次。
			return nil, errors.Wrap(mgw.ErrAuthFailed.Code, "凭据取用失败", err).
				WithDetail("provider", c.Provider)
		}
		if key != "" && c.Auth != nil {
			c.Auth(req, key)
		}
	}

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, errors.Wrap(mgw.ErrUnavailable.Code, "厂商不可达："+OneLine(err.Error()), err).
			WithDetail("provider", c.Provider)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	detail := Snippet(resp)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, errors.Wrap(mgw.ErrAuthFailed.Code,
			fmt.Sprintf("厂商返回 %d：%s", resp.StatusCode, detail), nil).
			WithDetail("provider", c.Provider).WithDetail("status", resp.Status)
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, errors.Wrap(mgw.ErrRateLimited.Code,
			"厂商返回 429："+detail, nil).
			WithDetail("provider", c.Provider).WithDetail("status", resp.Status)
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		return nil, errors.Wrap(mgw.ErrUnsupportedParam.Code,
			fmt.Sprintf("厂商返回 %d：%s", resp.StatusCode, detail), nil).
			WithDetail("provider", c.Provider).WithDetail("status", resp.Status)
	default:
		return nil, errors.Wrap(mgw.ErrUnavailable.Code,
			fmt.Sprintf("厂商返回 %d：%s", resp.StatusCode, detail), nil).
			WithDetail("provider", c.Provider).WithDetail("status", resp.Status)
	}
}

// JSON 发一次请求并把 2xx 的响应解进 out。
func (c *Caller) JSON(ctx context.Context, method, url string, body, out any, headers map[string]string) error {
	resp, err := c.Do(ctx, method, url, body, headers)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxResponseBytes)).Decode(out); err != nil {
		return errors.Wrap(mgw.ErrUnavailable.Code, "厂商响应无法解析", err).
			WithDetail("provider", c.Provider).WithDetail("path", url)
	}
	return nil
}

// MergeExtra 把厂商专有参数合入请求体顶层。
//
// 契约注释一直承诺「厂商专有能力通过 Metadata.Extra 扩展」；与已设键冲突时
// **报错而不是静默覆盖**——静默覆盖意味着 Extra 里那个值永远不生效，
// 而调用方还以为自己在用它。
func MergeExtra(body map[string]any, extra map[string]any, provider string) error {
	for k, v := range extra {
		if _, taken := body[k]; taken {
			return errors.Wrap(mgw.ErrUnsupportedParam.Code,
				fmt.Sprintf("厂商专有参数与标准参数冲突：extra 键 %q 与标准参数冲突，请改用对应的标准字段设置", k), nil).
				WithDetail("provider", provider)
		}
		body[k] = v
	}
	return nil
}

// Snippet 读一小段响应体用于错误信息（不把整段上游原文塞进日志）。
func Snippet(resp *http.Response) string {
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return OneLine(string(b))
}

// OneLine 把多行文本压成一行并截断，供错误信息使用。
func OneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}
