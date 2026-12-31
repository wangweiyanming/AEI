package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
)

// jwsHeader JWS 保护头。
type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// Claims ID Token 的负载声明（只取判据要用的；未识别声明一律忽略——
// 不解析全部声明再挑，避免 IdP 加个新声明就把本组件升级成不认识就拒）。
type Claims struct {
	Iss string   `json:"iss"`
	Sub string   `json:"sub"`
	Aud audience `json:"aud"`
	Exp int64    `json:"exp"`
	Nbf int64    `json:"nbf"`
	Iat int64    `json:"iat"`
	// Nonce 授权码流里 authorize 请求的 nonce：与回调换回的
	// ID Token 逐字绑定，防把别的登录会话的 token 重放进这条链路。
	Nonce string `json:"nonce,omitempty"`
	Name  string `json:"preferred_username,omitempty"`
}

// audience 兼容 `aud: "x"` 与 `aud: ["x"]` 两种形态，解析后统一成数组。
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*a = []string{s}
		return nil
	}
	var arr []string
	if err := json.Unmarshal(b, &arr); err != nil {
		return err
	}
	*a = arr
	return nil
}

func (a audience) contains(s string) bool {
	for _, v := range a {
		if v == s {
			return true
		}
	}
	return false
}

// Verifier OIDC ID Token 验证器。
//
// 验证器持有 JWKS 缓存：拉取失败但缓存**存在**（新鲜或陈旧）时继续用
// 旧缓存——IdP 短暂抖动不该把所有登录打挂；从未拉到过任何 JWKS
// 才是「IdP 不可用」（ErrIdPUnavailable）。
type Verifier struct {
	cfg    Config
	client *http.Client

	mu        sync.Mutex
	jwksParse parsedJWKS
	jwksAt    time.Time // 上次成功拉取；零值 = 从未成功
}

// New 构造验证器。配置必须已过 Validate（装配层在装配前判，这里再判一次
// 防旁路构造——防御深度不该依赖调用方自觉）。
func New(cfg Config) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Verifier{cfg: cfg}, nil
}

// Config 回配置副本（doctor 探活要读 issuer）。
func (v *Verifier) Config() Config {
	return v.cfg
}

// Probe 探活：走一次 discovery（或显式 jwks_url）+ JWKS 拉取与解析。
// 供 doctor 一类部署前置自检用——「配了但 IdP 探不活」应该在部署时
// 发现，而不是等第一次登录 503。成功回可用密钥数；失败回原因。
//
// 刻意不动缓存（成功也不写回）：Probe 是旁路观察，不该影响下一次
// Verify 的行为——探活进程与 serve 进程本就不是一个进程，写进去的
// 缓存谁也用不到，只会让「Probe 改变行为」这类不可判定的形状出现。
func (v *Verifier) Probe(ctx context.Context) (int, error) {
	url := v.cfg.JWKSURL
	if url == "" {
		var err error
		url, err = v.discover(ctx)
		if err != nil {
			return 0, fmt.Errorf("discovery 探活失败：%w", err)
		}
	}
	raw, err := v.get(ctx, url)
	if err != nil {
		return 0, fmt.Errorf("JWKS 拉取失败：%w", err)
	}
	keys, err := parseJWKS(raw)
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}

// jwksRefresh JWKS 缓存的有效窗：过窗后下一次验证触发重新拉取。
const jwksRefresh = 15 * time.Minute

// httpTimeout discovery / JWKS 拉取的超时。
const httpTimeout = 10 * time.Second

// Verify 验证一枚 ID Token。通过回 Claims；不通过回 ErrExternalIdentity
// （凭据/判据问题）或 ErrIdPUnavailable（IdP 说不上话）。
//
// 判据全部列在这里，没有一条在别处：
//  1. JWS 三段齐、base64url 合法、头与负载是合法 JSON；
//  2. alg 在白名单（RS256/384/512、ES256/384/512），`none` 与 HS* 一律拒；
//  3. iss 与配置严格相等、aud 含配置 client_id、exp/nbf 在容差内、sub 非空
//     ——这些**先于**密钥拉取判：本地判据不必先去 IdP 拉钥匙，
//     也不给对面一个免费探测 JWKS 端点的口子；
//  4. 签名真的用 JWKS 里对应 kid 的公钥验过（kid 缺失时要求 JWKS 恰好
//     只有一把可用钥匙，多把则拒——不猜）。
func (v *Verifier) Verify(ctx context.Context, idToken string) (Claims, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "token 不是合法 JWS 三段结构")
	}
	rawHeader, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "保护头不是合法 base64url")
	}
	var h jwsHeader
	if err := json.Unmarshal(rawHeader, &h); err != nil {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "保护头不是合法 JSON")
	}
	algo, ok := algFor(h.Alg)
	if !ok {
		return Claims{}, iam.ErrExternalIdentity.Clone().
			WithDetail("why", "签名算法不在白名单（只认 RS256/384/512、ES256/384/512）").
			WithDetail("alg", h.Alg)
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "负载不是合法 base64url")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "签名不是合法 base64url")
	}
	var claims Claims
	if err := json.Unmarshal(rawPayload, &claims); err != nil {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "负载不是合法 JSON")
	}
	if claims.Iss != v.cfg.Issuer {
		return Claims{}, iam.ErrExternalIdentity.Clone().
			WithDetail("why", "iss 与配置的 issuer 不符").WithDetail("got", claims.Iss)
	}
	if !claims.Aud.contains(v.cfg.ClientID) {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "aud 不含配置的 client_id")
	}
	now := time.Now().Unix()
	leeway := int64(v.cfg.Leeway())
	if claims.Exp <= now-leeway {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "token 已过期")
	}
	if claims.Nbf > now+leeway {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "token 尚未生效")
	}
	if claims.Sub == "" {
		return Claims{}, iam.ErrExternalIdentity.Clone().WithDetail("why", "sub 为空")
	}
	// 密钥与签名验证（网络只可能在这里发生）。
	digest := hashOf(algo.newHash, []byte(parts[0]+"."+parts[1]))
	if err := v.verifySignature(ctx, h, sig, digest, algo); err != nil {
		return Claims{}, err
	}
	return claims, nil
}

// verifySignature 取密钥并验签。密钥拉不到（从未成功过且本次也失败）
// 回 ErrIdPUnavailable；取到但验不过回 ErrExternalIdentity。
func (v *Verifier) verifySignature(ctx context.Context, h jwsHeader, sig, digest []byte, algo algSpec) error {
	keys, err := v.keysFor(ctx)
	if err != nil {
		return err
	}
	cand := keys.selectFor(h.Kid, h.Alg)
	for _, k := range cand {
		if err := k.verify(algo, digest, sig); err == nil {
			return nil
		}
	}
	return iam.ErrExternalIdentity.Clone().
		WithDetail("why", "签名验证不通过（密钥不匹配或签名损坏）").WithDetail("kid", h.Kid)
}

// keysFor 取可用密钥集：缓存新鲜直接用；过窗或为空则同步拉一次，
// 拉不到但**曾有**缓存则继续用旧缓存（IdP 抖动不该打挂登录）。
func (v *Verifier) keysFor(ctx context.Context) (parsedJWKS, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.jwksParse != nil && time.Since(v.jwksAt) < jwksRefresh {
		return v.jwksParse, nil
	}
	raw, err := v.fetchJWKS(ctx)
	if err != nil {
		if v.jwksParse != nil {
			return v.jwksParse, nil
		}
		return nil, iam.ErrIdPUnavailable.Clone().
			WithDetail("why", "JWKS 拉取失败且无可用缓存："+err.Error())
	}
	parsed, err := parseJWKS(raw)
	if err != nil {
		if v.jwksParse != nil {
			return v.jwksParse, nil
		}
		return nil, iam.ErrIdPUnavailable.Clone().
			WithDetail("why", "JWKS 解析失败且无可用缓存："+err.Error())
	}
	v.jwksParse = parsed
	v.jwksAt = time.Now()
	return parsed, nil
}

// fetchJWKS 取 JWKS 地址并拉取。地址：显式 jwks_url 优先，否则 discovery。
func (v *Verifier) fetchJWKS(ctx context.Context) ([]byte, error) {
	url := v.cfg.JWKSURL
	if url == "" {
		var err error
		url, err = v.discover(ctx)
		if err != nil {
			return nil, err
		}
	}
	return v.get(ctx, url)
}

// discover 从 `{issuer}/.well-known/openid-configuration` 取 jwks_uri。
func (v *Verifier) discover(ctx context.Context) (string, error) {
	body, err := v.get(ctx, v.cfg.Issuer+"/.well-known/openid-configuration")
	if err != nil {
		return "", err
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
		Issuer  string `json:"issuer"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", fmt.Errorf("oidc: discovery 文档不是合法 JSON：%w", err)
	}
	if doc.JWKSURI == "" {
		return "", fmt.Errorf("oidc: discovery 文档缺 jwks_uri")
	}
	// discovery 的 issuer 与配置不一致：**如实报错**。IdP 自己都不认这个
	// issuer 的话，后面签出来的 token 也不会以它为 iss——在这里拦下，
	// 比在每个 token 上撞「iss 不符」要好排查得多。
	if doc.Issuer != "" && doc.Issuer != v.cfg.Issuer {
		return "", fmt.Errorf("oidc: discovery 的 issuer（%s）与配置（%s）不一致", doc.Issuer, v.cfg.Issuer)
	}
	return doc.JWKSURI, nil
}

// get 带超时地 GET 一个 JSON 小文档。
func (v *Verifier) get(ctx context.Context, url string) ([]byte, error) {
	client := v.client
	if client == nil {
		client = &http.Client{Timeout: httpTimeout}
	}
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: GET %s 回 %d", url, resp.StatusCode)
	}
	return readAll(resp.Body, 1<<20)
}

// ---------- 算法表 ----------

// algSpec 一个白名单算法的全部要素。
type algSpec struct {
	newHash func() hash.Hash
	hashID  crypto.Hash // DigestInfo 前缀用（RSA PKCS#1 必须带对）
	ec      bool
	curve   elliptic.Curve // 仅 ES 系
}

// algFor 算法白名单：只认非对称签名（RS* / ES*）。`none` 与 HS* 不在
// 表上——对称密钥意味着「能验证的人就能伪造」，而这里的验证者与
// IdP 不是同一信任方。
func algFor(alg string) (algSpec, bool) {
	switch alg {
	case "RS256":
		return algSpec{newHash: sha256.New, hashID: crypto.SHA256}, true
	case "RS384":
		return algSpec{newHash: sha512.New384, hashID: crypto.SHA384}, true
	case "RS512":
		return algSpec{newHash: sha512.New, hashID: crypto.SHA512}, true
	case "ES256":
		return algSpec{newHash: sha256.New, ec: true, curve: elliptic.P256()}, true
	case "ES384":
		return algSpec{newHash: sha512.New384, ec: true, curve: elliptic.P384()}, true
	case "ES512":
		return algSpec{newHash: sha512.New, ec: true, curve: elliptic.P521()}, true
	default:
		return algSpec{}, false
	}
}

func hashOf(newHash func() hash.Hash, b []byte) []byte {
	h := newHash()
	h.Write(b)
	return h.Sum(nil)
}

// ---------- JWKS ----------

// parsedJWKS 解析后的密钥集。
type parsedJWKS []jwk

// jwk 单把公钥（只支持 RSA 与 EC；其余 kty 跳过——oct 一类对称键
// 本就验不了外部 IdP 的签名，留着只会制造「以为有钥匙」的假象）。
type jwk struct {
	kty string
	kid string
	alg string

	n, e *big.Int // RSA
	crv  string
	x, y *big.Int // EC
}

// parseJWKS 解析 JWKS 文档。
func parseJWKS(raw []byte) (parsedJWKS, error) {
	var doc struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("oidc: JWKS 不是合法 JSON：%w", err)
	}
	if len(doc.Keys) == 0 {
		return nil, fmt.Errorf("oidc: JWKS 不含任何密钥")
	}
	out := make(parsedJWKS, 0, len(doc.Keys))
	for _, k := range doc.Keys {
		switch k.Kty {
		case "RSA":
			n, err := b64Big(k.N)
			if err != nil {
				return nil, fmt.Errorf("oidc: RSA 密钥 %q 的 n 非法：%w", k.Kid, err)
			}
			e, err := b64Big(k.E)
			if err != nil {
				return nil, fmt.Errorf("oidc: RSA 密钥 %q 的 e 非法：%w", k.Kid, err)
			}
			out = append(out, jwk{kty: "RSA", kid: k.Kid, alg: k.Alg, n: n, e: e})
		case "EC":
			x, err := b64Big(k.X)
			if err != nil {
				return nil, fmt.Errorf("oidc: EC 密钥 %q 的 x 非法：%w", k.Kid, err)
			}
			y, err := b64Big(k.Y)
			if err != nil {
				return nil, fmt.Errorf("oidc: EC 密钥 %q 的 y 非法：%w", k.Kid, err)
			}
			out = append(out, jwk{kty: "EC", kid: k.Kid, alg: k.Alg, crv: k.Crv, x: x, y: y})
		default:
			// 未知 kty 跳过：JWKS 是 IdP 的地盘，它放什么我们管不着，
			// 但认不认是我们说了算——不认的就当不存在。
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("oidc: JWKS 没有任何可用的 RSA / EC 密钥")
	}
	return out, nil
}

// selectFor 按 kid 与 alg 候选。kid 为空且只有一把可用钥匙时用它；
// kid 为空且多把钥匙时**不猜**——返回空候选，由调用方报签名不通过。
func (p parsedJWKS) selectFor(kid, alg string) []jwk {
	var out []jwk
	for _, k := range p {
		if kid != "" && k.kid != kid {
			continue
		}
		if k.alg != "" && alg != "" && k.alg != alg {
			continue
		}
		out = append(out, k)
	}
	if kid == "" && len(out) > 1 {
		// 无 kid 的 token 在多钥匙 JWKS 上无法选主：拒绝而不是试遍——
		// 试遍等于把「哪把钥匙能伪造它」这个问题的答案交给对面的 token。
		return nil
	}
	return out
}

// verify 用这把钥匙验签。
func (k jwk) verify(algo algSpec, digest, sig []byte) error {
	switch k.kty {
	case "RSA":
		pub := &rsa.PublicKey{N: k.n, E: int(k.e.Int64())}
		return rsa.VerifyPKCS1v15(pub, algo.hashID, digest, sig)
	case "EC":
		pub := &ecdsa.PublicKey{Curve: algo.curve, X: k.x, Y: k.y}
		// 曲线与坐标必须同族：拿 P-384 的坐标配 ES256 的曲线，
		// ecdsa.Verify 会算出错误结论而不是报错——先自证在曲线上。
		if !algo.curve.IsOnCurve(k.x, k.y) {
			return fmt.Errorf("oidc: 密钥坐标不在 %s 曲线上", strings.ToLower(k.crv))
		}
		size := (algo.curve.Params().BitSize + 7) / 8
		if len(sig) != 2*size {
			return fmt.Errorf("oidc: ECDSA 签名长度 %d 与曲线不符（期望 %d）", len(sig), 2*size)
		}
		r := new(big.Int).SetBytes(sig[:size])
		s := new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(pub, digest, r, s) {
			return fmt.Errorf("oidc: ECDSA 验签不通过")
		}
		return nil
	default:
		return fmt.Errorf("oidc: 不支持的 kty %q", k.kty)
	}
}

// b64Big base64url → big.Int。
func b64Big(s string) (*big.Int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("空值")
	}
	return new(big.Int).SetBytes(b), nil
}
