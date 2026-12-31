// Package oidc 是 C26 的 OIDC ID Token 验证器。
//
// 第一版的形态与边界，先写在最前面：
//
//  1. **ID Token 提交形态**：调用方从 IdP 拿到 ID Token 后原样提交，
//     这里只做「验签 + 判据 + 映射」三件事。授权码重定向流（浏览器 SSO
//     跳转、回调路由、前端会话衔接）不在这一版——它是交互形态的改造，
//     与「验签与映射」是两个可分开验收的题，混在一起哪一块都验不干净。
//  2. **discovery 自动取**：配 issuer 即可，JWKS 地址从
//     `{issuer}/.well-known/openid-configuration` 取；也给 `jwks_url`
//     显式覆盖位——IdP 关 discovery、或走私有端点时它就是唯一入口。
//  3. **映射是预配的，不自动建号**：`sub → 本地账号`写在配置里。
//     自动建号会把「谁能进来」的决定权交给 IdP 侧的注册策略，
//     而本系统的角色与租户（授权面）没人批过——「谁批的」那一栏
//     填不出来，与投放侧不代造规则集是同一条纪律。
//  4. **验签算法只认非对称签名**：RS256/384/512 与 ES256/384/512。
//     `none` 与 HS* 一律拒——对称密钥意味着「能验证的人就能伪造」，
//     而这里的验证者与 IdP 不是同一信任方。
package oidc

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Config OIDC 验证器的部署配置（`<data_dir>/config/oidc.json`）。
//
// 文件**不存在** = 未配置（OIDC 不启用，本地账号照常——这是合法形态）；
// 文件**存在但非法** = 装配失败（fail-closed）：静默当作未配置是
// 「配了不生效」——比配不上更坏，坏在排障的人会先怀疑 IdP 而不是本地。
type Config struct {
	// Issuer IdP 的签发者标识。必须与 ID Token 的 iss 声明**严格相等**
	//（含末尾斜杠——RFC 3986 规范化不在这一版做，分毫不等就是判据）。
	Issuer string `json:"issuer"`
	// ClientID 本系统在 IdP 登记的受众。ID Token 的 aud 必须包含它。
	ClientID string `json:"client_id"`
	// JWKSURL 显式 JWKS 地址；空则走 discovery 自动取。
	JWKSURL string `json:"jwks_url,omitempty"`
	// SubjectMap 预配映射：IdP 的 sub → 本地账号名。
	// 映射指向的账号必须已存在且未停用——存在性在认证时判，不在这里判
	//（账号可能先建映射后建，也可能是先映射后停用）。
	SubjectMap map[string]string `json:"subject_map"`
	// LeewaySeconds 时钟偏移容差（秒，缺省 60）。exp / nbf 判据用它；
	// iss / aud **不用**容差——那两个不是时间问题，是身份问题。
	LeewaySeconds int `json:"leeway_seconds,omitempty"`
	// ---- 授权码 + PKCE 重定向流（默认关闭）----
	// AuthCodeEnabled 没打开就不给 /oauth2/* 入口：装一个谁也没配的登录方式，
	// 唯一能产生的结果是排障时的困惑（与 subject_map 为空同源）。
	AuthCodeEnabled bool `json:"auth_code_enabled,omitempty"`
	// AuthURL IdP 的 authorization_endpoint（浏览器 302 的目标）。
	AuthURL string `json:"auth_url,omitempty"`
	// TokenURL IdP 的 token_endpoint（服务端用 code + code_verifier 换 token）。
	TokenURL string `json:"token_url,omitempty"`
	// RedirectURI 本系统回调地址，**严格白名单**：authorize 带的 redirect_uri
	// 必须与它逐字相等，前缀匹配会放行钓鱼域名（开放重定向）。
	RedirectURI string `json:"redirect_uri,omitempty"`
	// ClientSecret 机密客户端密钥；PKCE 公共客户端留空（不写进 URL）。
	ClientSecret string `json:"client_secret,omitempty"`
	// Scopes 请求的 scope，缺省 openid。
	Scopes string `json:"scopes,omitempty"`
	// StateTTLSeconds state 有效期（秒，缺省 300）；短时事务，不留长期台账。
	StateTTLSeconds int `json:"state_ttl_seconds,omitempty"`
}

// Validate 校验配置自身（不含任何网络动作）。
func (c Config) Validate() error {
	if strings.TrimSpace(c.Issuer) == "" {
		return fmt.Errorf("oidc: issuer 为空")
	}
	if !strings.HasPrefix(c.Issuer, "https://") && !strings.HasPrefix(c.Issuer, "http://") {
		return fmt.Errorf("oidc: issuer %q 不是 http(s) URL", c.Issuer)
	}
	if c.Issuer[len(c.Issuer)-1] == '/' {
		// 判据是**严格相等**：IdP 的 iss 声明与这里必须一字不差。
		// 末尾斜杠是这类分叉里最容易踩的一种（Keycloak 一类配错就差一个），
		// 在配置侧当场拦下，而不是让排障的人去 IdP 的 token 里逐字对。
		return fmt.Errorf("oidc: issuer 不得带末尾斜杠（判据是与 iss 声明严格相等）")
	}
	if c.ClientID == "" {
		return fmt.Errorf("oidc: client_id 为空")
	}
	if len(c.SubjectMap) == 0 {
		// 允许空映射吗？不允许：配了 OIDC 却没有任何映射，等于装了个
		// 谁也过不去的登录方式——它唯一能产生的结果是排障时的困惑。
		return fmt.Errorf("oidc: subject_map 为空——没有任何预配映射，OIDC 登录将无人能通过")
	}
	for sub, acc := range c.SubjectMap {
		if sub == "" || acc == "" {
			return fmt.Errorf("oidc: subject_map 含空键或空账号（sub=%q acc=%q）", sub, acc)
		}
	}
	// 授权码流：**开了就必须配齐**。半截配置（有 auth_url 没 token_url）
	// 会让浏览器跳出去、回调却换不到 token，报错指向 IdP 而不是这份文件
	if c.AuthCodeEnabled {
		for _, f := range []struct{ name, val string }{
			{"auth_url", c.AuthURL}, {"token_url", c.TokenURL}, {"redirect_uri", c.RedirectURI},
		} {
			if strings.TrimSpace(f.val) == "" {
				return fmt.Errorf("oidc: 授权码流已开启但 %s 为空", f.name)
			}
			if !strings.HasPrefix(f.val, "https://") && !strings.HasPrefix(f.val, "http://") {
				return fmt.Errorf("oidc: %s %q 不是 http(s) URL", f.name, f.val)
			}
		}
		// 回调地址带 fragment 时 IdP 会按 RFC 6749 拒绝，且把 state 拼到
		// fragment 后面会破坏严格比对——在配置侧当场拦下
		if strings.Contains(c.RedirectURI, "#") {
			return fmt.Errorf("oidc: redirect_uri 不得带 fragment")
		}
		if c.StateTTLSeconds < 0 {
			return fmt.Errorf("oidc: state_ttl_seconds 不得为负")
		}
	}
	return nil
}

// StateTTL state 有效期；零值 / 负值取 5 分钟。
func (c Config) StateTTL() time.Duration {
	if c.StateTTLSeconds <= 0 {
		return 5 * time.Minute
	}
	return time.Duration(c.StateTTLSeconds) * time.Second
}

// ScopesOrOpenID 请求的 scope；空则 openid。
func (c Config) ScopesOrOpenID() string {
	if strings.TrimSpace(c.Scopes) == "" {
		return "openid"
	}
	return c.Scopes
}

// Leeway 时钟偏移容差（秒），零值取 60。
func (c Config) Leeway() int {
	if c.LeewaySeconds <= 0 {
		return 60
	}
	return c.LeewaySeconds
}

// LoadConfig 从文件读配置并校验。文件不存在回 ok=false（调用方按
// 「未配置」处置，这不是错误）；存在但读不出 / 解析失败 / 校验不过
// 都回 error——**存在即必须合法**。
func LoadConfig(path string) (Config, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Config{}, false, nil
		}
		return Config{}, true, err
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return Config{}, true, fmt.Errorf("oidc: %s 不是合法 JSON：%w", path, err)
	}
	// 未知字段不拒（json.Unmarshal 宽松）：配置是运维手写的，
	// 拼错字段名在 Validate 里以「缺必填」的形态暴露。
	if err := cfg.Validate(); err != nil {
		return Config{}, true, err
	}
	return cfg, true, nil
}

// readAll 限制大小地读 HTTP 响应体（discovery / JWKS 都是小 JSON，
// 给个上限防配置错指到流式端点上把内存吃穿）。
func readAll(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}
