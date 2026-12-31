package oidc

// OIDC 授权码 + PKCE 重定向流。
//
// 与 「ID Token 提交形态」是两条**可分开验收**的入口：
//   - ID Token 提交：调用方自己去 IdP 拿 token，原样提交给 C26（验签 + 映射）；
//   - 授权码流：本系统把浏览器 302 到 IdP，回调拿 code 换 token，
//     再走**同一个** C26 验签入口，最后复用 C33 的 Login 发本地会话。
//
// 为什么回调换到 token 之后不直接「信它」：code 换回的 ID Token 仍要过
// `Verifier.Verify`（算法白名单、iss/aud/exp/nbf、JWKS 真验签），且 nonce
// 必须与本次 authorize 的那枚逐字相等。少了任何一条，授权码流就退化成
// 「从 IdP 拿回来一句自称」——比 ID Token 提交形态更危险，因为浏览器链路
// 上的中间人多了一跳。
//
// 零契约面：本文件、`Config` 新增字段、`Claims.Nonce` 都在 impl 包内；
// `siteserver` 的两条路由也不是 `contract` 包。业务契约一行未动。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 五条 fail-closed 的拒因。装配层拿它们映射状态码，别把「state 重放」
// 和「IdP 说不上话」混成同一个 503——排障要查的不是同一台机器。
var (
	ErrAuthState     = errors.New("oidc: state 无效、已消费或已过期")
	ErrAuthNonce     = errors.New("oidc: nonce 与 ID Token 不符")
	ErrAuthRedirect  = errors.New("oidc: redirect_uri 不在白名单")
	ErrAuthExchange  = errors.New("oidc: 授权码交换失败")
	ErrAuthToken     = errors.New("oidc: 回调换回的 ID Token 未通过验证")
	ErrAuthBadConfig = errors.New("oidc: 授权码流配置不完整")
)

// AuthRequest 一次授权码事务的短时状态。
//
// **state 一次性 + 短 TTL**：它是登录事务，不是台账。过期行由消费侧判
// （不另起清扫任务——为一条 5 分钟就失效的记录再养一个后台协程，
// 出问题时多一个「到底谁删的」要查）。
type AuthRequest struct {
	State       string `json:"state"`
	Verifier    string `json:"verifier"`
	Nonce       string `json:"nonce"`
	RedirectURI string `json:"redirect_uri"`
	ExpiresAt   int64  `json:"expires_at"`
	Consumed    bool   `json:"consumed"`
}

// AuthRequestStore 授权请求台账（impl 包内工程端口，零契约面）。
//
// Consume **必须原子**：同一 state 被两个回调同时拿去换 token 时，
// 只允许一个成功。这不是「防君子」——授权码重放是浏览器链路最常见的
// 竞态，跨进程（authorize 在节点 A、callback 在节点 B）也必须成立。
// 因此实现要么用条件更新的 Affected，要么用同一把锁包住读-判-写。
type AuthRequestStore interface {
	Put(ctx context.Context, req AuthRequest) error
	Consume(ctx context.Context, state string, now int64) (AuthRequest, bool, error)
}

// authConsumeHook 确定性交错钩子（判据用，教训 13/25）。
//
// 挂起点固定在「关键读已拿到结果之后、条件更新之前」：两个并发消费方
// 都先读到同一份未消费的旧值，再各自去做条件更新。只有 Affected==1
// 的实现能挡掉第二个。真并发跑不出确定性，所以判据用它而不是 sleep。
var authConsumeHook func()

// memoryAuthRequestStore 演练态实现（库随进程消亡时退回内存）。
//
// 两次加锁是刻意的：第一次读把「旧值」交出去（对应 rdbms 的 SELECT），
// 钩子之后第二次加锁做条件更新（对应 UPDATE ... WHERE consumed=0）。
// 把读-判-写一次性锁死会让并发判据永远测不出「拆一半」的缺陷。
type memoryAuthRequestStore struct {
	mu   sync.Mutex
	rows map[string]AuthRequest
}

// NewMemoryAuthRequestStore 构造内存台账（演练态）。
func NewMemoryAuthRequestStore() AuthRequestStore {
	return &memoryAuthRequestStore{rows: map[string]AuthRequest{}}
}

func (s *memoryAuthRequestStore) Put(_ context.Context, req AuthRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[req.State] = req
	return nil
}

func (s *memoryAuthRequestStore) Consume(_ context.Context, state string, now int64) (AuthRequest, bool, error) {
	// 第一次读：把「关键读」拿到手里，结果不在锁内判。
	s.mu.Lock()
	first, _ := s.rows[state]
	s.mu.Unlock()
	if authConsumeHook != nil {
		authConsumeHook()
	}
	// 条件更新：再读当前值，判过条件才写。两个调用方拿的是同一份 first，
	// 但只有一个能在这里把 consumed 从 false 翻成 true。
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.rows[state]
	if !ok || cur.Consumed || cur.ExpiresAt <= now {
		return AuthRequest{}, false, nil
	}
	cur.Consumed = true
	s.rows[state] = cur
	return first, true, nil
}

// TokenVerifier 是 ID Token 验签入口（`*Verifier` 实现它）。
//
// 定义成接口不是为了给测试塞替身——判据一律用真 `*Verifier` + 假 IdP
// （`idpStub`）；接口只让「授权码流」与「ID Token 提交形态」共用同一份
// 验签实现，不复制一套判据。
type TokenVerifier interface {
	Verify(ctx context.Context, idToken string) (Claims, error)
}

// AuthCodeFlow 授权码 + PKCE 流。
type AuthCodeFlow struct {
	cfg      Config
	verifier TokenVerifier
	store    AuthRequestStore
	client   *http.Client
	now      func() time.Time
	entropy  io.Reader
}

// NewAuthCodeFlow 构造授权码流。
//
// 三样缺一不可：配置必须开了授权码流且配齐端点、验签器必须在位、
// 台账必须在位。少任何一个都在**装配时**红，而不是等第一次浏览器跳转
// 才发现「302 出去了但换不回 token」。
func NewAuthCodeFlow(cfg Config, ver TokenVerifier, store AuthRequestStore) (*AuthCodeFlow, error) {
	if !cfg.AuthCodeEnabled {
		return nil, fmt.Errorf("%w: auth_code_enabled 未开启", ErrAuthBadConfig)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAuthBadConfig, err)
	}
	if ver == nil {
		return nil, fmt.Errorf("%w: 验签器未装配", ErrAuthBadConfig)
	}
	if store == nil {
		return nil, fmt.Errorf("%w: 授权请求台账未装配", ErrAuthBadConfig)
	}
	return &AuthCodeFlow{
		cfg: cfg, verifier: ver, store: store,
		client: &http.Client{Timeout: httpTimeout}, now: time.Now, entropy: rand.Reader,
	}, nil
}

// Authorize 生成一次授权请求并返回浏览器要跳转的 URL。
//
// redirectURI 为空时取配置默认；非空时**逐字严格相等**才放行。
// 前缀匹配、忽略大小写、允许 query 追加一律不做——那三种都是开放重定向。
func (f *AuthCodeFlow) Authorize(ctx context.Context, redirectURI string) (string, error) {
	want := f.cfg.RedirectURI
	if redirectURI == "" {
		redirectURI = want
	}
	if redirectURI != want {
		return "", fmt.Errorf("%w: 实得 %q，白名单 %q", ErrAuthRedirect, redirectURI, want)
	}
	state, err := f.random()
	if err != nil {
		return "", err
	}
	nonce, err := f.random()
	if err != nil {
		return "", err
	}
	verifier, err := f.random()
	if err != nil {
		return "", err
	}
	req := AuthRequest{
		State: state, Verifier: verifier, Nonce: nonce, RedirectURI: redirectURI,
		ExpiresAt: f.now().Add(f.cfg.StateTTL()).Unix(),
	}
	if err := f.store.Put(ctx, req); err != nil {
		return "", fmt.Errorf("oidc: 授权请求落台账失败：%w", err)
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", f.cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", f.cfg.ScopesOrOpenID())
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", PKCEChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	sep := "?"
	if strings.Contains(f.cfg.AuthURL, "?") {
		sep = "&"
	}
	return f.cfg.AuthURL + sep + q.Encode(), nil
}

// PKCEChallenge 是 S256 的等价式：BASE64URL(SHA256(verifier))，无填充。
//
// 单独导出为函数，判据可以直接拿它验证 URL 里的 code_challenge，
// 不必从 URL 反推 verifier——「挑战值是不是 S256」必须能独立变红。
func PKCEChallenge(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// Exchange 用 code + state 换回 ID Token 并验完所有判据。
//
// 顺序固定：先原子消费 state（重放/过期在这里死）→ 再去 IdP 换 token
// → 再过 Verifier.Verify → 再比 nonce。**不能先换 token 再消费 state**：
// 那样重放方会拿到一次真实 token 交换的机会，IdP 侧留了一次成功的痕。
func (f *AuthCodeFlow) Exchange(ctx context.Context, code, state string) (string, error) {
	if strings.TrimSpace(code) == "" || strings.TrimSpace(state) == "" {
		return "", fmt.Errorf("%w: code 或 state 为空", ErrAuthState)
	}
	req, ok, err := f.store.Consume(ctx, state, f.now().Unix())
	if err != nil {
		return "", fmt.Errorf("oidc: 授权请求台账不可用：%w", err)
	}
	if !ok {
		return "", ErrAuthState
	}
	idToken, err := f.exchangeCode(ctx, code, req)
	if err != nil {
		return "", err
	}
	claims, err := f.verifier.Verify(ctx, idToken)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuthToken, err)
	}
	if claims.Nonce != req.Nonce {
		return "", fmt.Errorf("%w: token nonce=%q，本次请求 nonce=%q", ErrAuthNonce, claims.Nonce, req.Nonce)
	}
	return idToken, nil
}

// exchangeCode 向 token_endpoint 交换授权码（唯一的出站动作）。
func (f *AuthCodeFlow) exchangeCode(ctx context.Context, code string, req AuthRequest) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", req.RedirectURI)
	form.Set("client_id", f.cfg.ClientID)
	form.Set("code_verifier", req.Verifier)
	if f.cfg.ClientSecret != "" {
		form.Set("client_secret", f.cfg.ClientSecret)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, f.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuthExchange, err)
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrAuthExchange, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: 读响应失败：%v", ErrAuthExchange, err)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%w: token_endpoint HTTP %d", ErrAuthExchange, resp.StatusCode)
	}
	var tr struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("%w: token 响应不是合法 JSON：%v", ErrAuthExchange, err)
	}
	if tr.Error != "" {
		return "", fmt.Errorf("%w: IdP 报 %s", ErrAuthExchange, tr.Error)
	}
	if tr.IDToken == "" {
		return "", fmt.Errorf("%w: token 响应缺 id_token", ErrAuthExchange)
	}
	return tr.IDToken, nil
}

// random 生成一枚不可猜的 base64url 串（state / nonce / verifier 同源）。
func (f *AuthCodeFlow) random() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(f.entropy, b); err != nil {
		return "", fmt.Errorf("oidc: 随机数不足：%w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
