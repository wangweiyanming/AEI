package boot

// 授权码流的「impl → 传输层」错误映射。
//
// 映射表**只在这里**：siteserver 不 import 组件 impl，也不认识 oidc 的
// 哨兵错误；它只见 (值, status, why)。把分类散到 handler 里，下一次加
// 一条拒因就会有人只改一半——与 C01 三协议同一端口、错误映射表唯一在
// impl/wire 是同一条纪律。
//
// 为什么四类拒因不能合并成一个 503：state 重放是浏览器侧的事（400）、
// nonce/验签不过是从 IdP 换回来的东西不可信（400/401）、token_endpoint
// 说不上话是 IdP 那台机器的事（502）、配置没配齐是本机运维的事（503）。
// 排障要查的不是同一台机器，合成一个 503 等于把线索扔掉。

import (
	"context"
	"errors"
	"net/http"

	"github.com/aei/aei/internal/governance/iam/impl/oidc"
)

// AuthCodeHTTP 把 *oidc.AuthCodeFlow 投影成传输层的 AuthCodeFlow。
type AuthCodeHTTP struct{ flow *oidc.AuthCodeFlow }

// NewAuthCodeHTTP 构造传输层投影。调用方只在流已装配时才调它。
func NewAuthCodeHTTP(f *oidc.AuthCodeFlow) *AuthCodeHTTP {
	return &AuthCodeHTTP{flow: f}
}

// Authorize 返回 IdP 的跳转目标，或一条可直接回浏览器的错误形状。
func (h *AuthCodeHTTP) Authorize(ctx context.Context, redirectURI string) (string, int, string) {
	if h == nil || h.flow == nil {
		return "", http.StatusNotFound, "未启用 OIDC 授权码登录"
	}
	target, err := h.flow.Authorize(ctx, redirectURI)
	if err != nil {
		return "", authCodeStatus(err), authCodeWhy(err)
	}
	return target, 0, ""
}

// Exchange 换回并验完 ID Token 后，把它交给 C33 登录。
func (h *AuthCodeHTTP) Exchange(ctx context.Context, code, state string) (string, int, string) {
	if h == nil || h.flow == nil {
		return "", http.StatusNotFound, "未启用 OIDC 授权码登录"
	}
	idToken, err := h.flow.Exchange(ctx, code, state)
	if err != nil {
		return "", authCodeStatus(err), authCodeWhy(err)
	}
	return idToken, 0, ""
}

// authCodeStatus 拒因 → HTTP 状态码。
func authCodeStatus(err error) int {
	switch {
	case errors.Is(err, oidc.ErrAuthRedirect),
		errors.Is(err, oidc.ErrAuthState),
		errors.Is(err, oidc.ErrAuthNonce):
		return http.StatusBadRequest
	case errors.Is(err, oidc.ErrAuthToken):
		return http.StatusUnauthorized
	case errors.Is(err, oidc.ErrAuthExchange):
		return http.StatusBadGateway
	case errors.Is(err, oidc.ErrAuthBadConfig):
		return http.StatusServiceUnavailable
	default:
		// 未分类的内部故障（随机源不足、台账写失败等）不冒充 IdP 故障，
		// 也不冒充客户端错误：如实 500，细节只进服务端日志。
		return http.StatusInternalServerError
	}
}

// authCodeWhy 给浏览器的简短原因——不含 state / nonce / IdP 响应体。
func authCodeWhy(err error) string {
	switch {
	case errors.Is(err, oidc.ErrAuthRedirect):
		return "回调地址不在白名单"
	case errors.Is(err, oidc.ErrAuthState):
		return "登录请求无效或已过期"
	case errors.Is(err, oidc.ErrAuthNonce):
		return "身份令牌与本次登录不匹配"
	case errors.Is(err, oidc.ErrAuthToken):
		return "身份令牌未通过验证"
	case errors.Is(err, oidc.ErrAuthExchange):
		return "身份提供方暂不可用"
	case errors.Is(err, oidc.ErrAuthBadConfig):
		return "OIDC 授权码登录未正确配置"
	default:
		return "登录发起失败"
	}
}
