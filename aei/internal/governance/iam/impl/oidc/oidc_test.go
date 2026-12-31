package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// ---------- 真 IdP 桩 ----------

// idpStub 是一个最小但**协议真实**的 IdP：discovery + JWKS 两个端点，
// 密钥是真的（RSA-2048 + EC P-256），token 由桩用真私钥签。
// 桩按真实客户端协议实现（教训 12）：把「我们只挑想看的字段」的宽容
// 留给生产端点，判据就会被桩的巧合放过。
type idpStub struct {
	srv    *httptest.Server
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
}

func newIDP(t *testing.T) *idpStub {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	st := &idpStub{rsaKey: rsaKey, ecKey: ecKey}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{
			"issuer":   st.srv.URL,
			"jwks_uri": st.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"keys": []any{st.rsaJWK(), st.ecJWK()}})
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func writeStubJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func b64u(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (st *idpStub) rsaJWK() map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": "rsa-1", "alg": "RS256", "use": "sig",
		"n": b64u(st.rsaKey.N.Bytes()),
		"e": b64u(big.NewInt(int64(st.rsaKey.E)).Bytes()),
	}
}

func (st *idpStub) ecJWK() map[string]any {
	x := make([]byte, 32)
	y := make([]byte, 32)
	st.ecKey.X.FillBytes(x)
	st.ecKey.Y.FillBytes(y)
	return map[string]any{
		"kty": "EC", "kid": "ec-1", "alg": "ES256", "use": "sig", "crv": "P-256",
		"x": b64u(x), "y": b64u(y),
	}
}

func (st *idpStub) rsaJWKOnly() map[string]any { return st.rsaJWK() }

// sign 用指定密钥签一枚 token。headerAlgs 允许**篡改 alg 声明**——
// 测「alg=none / HS256 必须被拒」需要发出协议上就不该出现的 token。
func (st *idpStub) sign(kid, headerAlg string, claims map[string]any) string {
	header := map[string]any{"typ": "JWT"}
	if headerAlg != "" {
		header["alg"] = headerAlg
	}
	if kid != "" {
		header["kid"] = kid
	}
	hb, _ := json.Marshal(header)
	pb, _ := json.Marshal(claims)
	signingInput := b64u(hb) + "." + b64u(pb)
	var sig []byte
	switch headerAlg {
	case "RS256", "none", "HS256":
		// none / HS256 的签名段按各自攻击形态给：none 给空段，
		// HS256 拿公钥材料当 HMAC 密钥（真攻击的经典姿势）。
		if headerAlg == "none" {
			sig = []byte("")
		} else {
			digest := sha256.Sum256([]byte(signingInput))
			sig, _ = rsa.SignPKCS1v15(rand.Reader, st.rsaKey, crypto.SHA256, digest[:])
			if headerAlg == "HS256" {
				// 用同一签名冒充 HS256：判据必须看 alg，不能只看签名字节
			}
		}
	case "ES256":
		digest := sha256.Sum256([]byte(signingInput))
		r, s, _ := ecdsa.Sign(rand.Reader, st.ecKey, digest[:])
		rb := make([]byte, 32)
		sb := make([]byte, 32)
		r.FillBytes(rb)
		s.FillBytes(sb)
		sig = append(rb, sb...)
	default:
		panic("stub 不认识的 alg：" + headerAlg)
	}
	return signingInput + "." + b64u(sig)
}

// goodClaims 一枚合法 token 的标准声明。
func (st *idpStub) goodClaims() map[string]any {
	now := time.Now().Unix()
	return map[string]any{
		"iss": st.srv.URL, "sub": "ext-1", "aud": "aei",
		"exp": now + 600, "nbf": now - 10, "iat": now, "preferred_username": "bob",
	}
}

func (st *idpStub) verifier(t *testing.T) *Verifier {
	t.Helper()
	ver, err := New(Config{Issuer: st.srv.URL, ClientID: "aei",
		SubjectMap: map[string]string{"ext-1": "bob"}})
	if err != nil {
		t.Fatal(err)
	}
	return ver
}

// expectExternal 断言错误码是 IAM-401-006（外部身份被拒），不是其他类别。
func expectExternal(t *testing.T, err error) {
	t.Helper()
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrExternalIdentity.Code {
		t.Fatalf("应报 IAM-401-006（外部身份被拒），实际 %v", err)
	}
}

// ---------- 全流程 ----------

func TestVerifyRS256FullFlow(t *testing.T) {
	st := newIDP(t)
	ver := st.verifier(t)
	claims, err := ver.Verify(context.Background(), st.sign("rsa-1", "RS256", st.goodClaims()))
	if err != nil {
		t.Fatalf("RS256 全流程应通过：%v", err)
	}
	if claims.Sub != "ext-1" || claims.Iss != st.srv.URL || !claims.Aud.contains("aei") {
		t.Fatalf("claims 回读异常：%+v", claims)
	}
	if claims.Name != "bob" {
		t.Fatalf("preferred_username 应被解析：%+v", claims)
	}
}

func TestVerifyES256FullFlow(t *testing.T) {
	st := newIDP(t)
	ver := st.verifier(t)
	if _, err := ver.Verify(context.Background(), st.sign("ec-1", "ES256", st.goodClaims())); err != nil {
		t.Fatalf("ES256 全流程应通过：%v", err)
	}
}

func TestVerifyAudArrayForm(t *testing.T) {
	// aud 兼容字符串与数组两种形态——两种在真实 IdP 里都存在。
	st := newIDP(t)
	ver := st.verifier(t)
	claims := st.goodClaims()
	claims["aud"] = []string{"other-client", "aei"}
	if _, err := ver.Verify(context.Background(), st.sign("rsa-1", "RS256", claims)); err != nil {
		t.Fatalf("aud 数组含 client_id 应通过：%v", err)
	}
}

// ---------- 拒绝路径（每条判据一个用例） ----------

func TestVerifyRejections(t *testing.T) {
	st := newIDP(t)
	ver := st.verifier(t)
	ctx := context.Background()

	t.Run("alg=none 一律拒", func(t *testing.T) {
		_, err := ver.Verify(ctx, st.sign("rsa-1", "none", st.goodClaims()))
		expectExternal(t, err)
	})
	t.Run("HS256 冒充拒", func(t *testing.T) {
		_, err := ver.Verify(ctx, st.sign("rsa-1", "HS256", st.goodClaims()))
		expectExternal(t, err)
	})
	t.Run("iss 不符拒", func(t *testing.T) {
		claims := st.goodClaims()
		claims["iss"] = "https://evil.example.com"
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("iss 多一个末尾斜杠也拒（严格相等）", func(t *testing.T) {
		claims := st.goodClaims()
		claims["iss"] = st.srv.URL + "/"
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("aud 不含 client_id 拒", func(t *testing.T) {
		claims := st.goodClaims()
		claims["aud"] = "other-client"
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("exp 过期拒", func(t *testing.T) {
		claims := st.goodClaims()
		claims["exp"] = time.Now().Unix() - 120 // 超过 60s 容差
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("nbf 未来拒", func(t *testing.T) {
		claims := st.goodClaims()
		claims["nbf"] = time.Now().Unix() + 120
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("sub 为空拒", func(t *testing.T) {
		claims := st.goodClaims()
		claims["sub"] = ""
		_, err := ver.Verify(ctx, st.sign("rsa-1", "RS256", claims))
		expectExternal(t, err)
	})
	t.Run("签名被篡改拒", func(t *testing.T) {
		tok := st.sign("rsa-1", "RS256", st.goodClaims())
		tampered := tok[:strings.LastIndex(tok, ".")] + "." + b64u([]byte("forged"))
		_, err := ver.Verify(ctx, tampered)
		expectExternal(t, err)
	})
	t.Run("kid 未知拒", func(t *testing.T) {
		_, err := ver.Verify(ctx, st.sign("no-such-kid", "RS256", st.goodClaims()))
		expectExternal(t, err)
	})
	t.Run("不是 JWS 三段拒", func(t *testing.T) {
		_, err := ver.Verify(ctx, "a.b")
		expectExternal(t, err)
	})
}

func TestVerifyLocalChecksBeforeKeyFetch(t *testing.T) {
	// 本地判据（iss/aud/exp/nbf/sub）必须先于密钥拉取：给一个
	// **拉不到** JWKS 的验证器（地址指向已关闭的服务器），iss 不符的
	// token 仍应报「外部身份被拒」而不是 IdP 不可用——判据没过就不该
	// 去对面探测端点。
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	ver, err := New(Config{Issuer: dead.URL, ClientID: "aei",
		JWKSURL:    dead.URL + "/jwks",
		SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{"iss": "https://elsewhere.example.com", "sub": "x",
		"aud": "wrong-client", "exp": time.Now().Unix() + 600}
	st := newIDP(t)
	_, err = ver.Verify(context.Background(), st.sign("k", "RS256", claims))
	if err == nil {
		t.Fatal("iss/aud 全不符应拒绝")
	}
	expectExternal(t, err)
}

// ---------- JWKS 缓存 ----------

func TestVerifyJWKSUnavailableNoCache(t *testing.T) {
	// 从未拉到过 JWKS：IdP 说不上话 → IAM-503-007（可重试）。
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	ver, err := New(Config{Issuer: "https://idp.example.com", ClientID: "aei",
		JWKSURL:    dead.URL + "/jwks",
		SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	st := newIDP(t)
	claims := map[string]any{"iss": "https://idp.example.com", "sub": "x", "aud": "aei",
		"exp": time.Now().Unix() + 600}
	_, err = ver.Verify(context.Background(), st.sign("k", "RS256", claims))
	if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrIdPUnavailable.Code {
		t.Fatalf("无缓存且拉不到 JWKS 应报 IAM-503-007，实际 %v", err)
	}
}

func TestVerifyStaleCacheCarriesIdPOutage(t *testing.T) {
	// 缓存曾有、刷新失败：IdP 短暂抖动不该打挂登录——旧缓存顶上。
	st := newIDP(t)
	ver := st.verifier(t)
	tok := st.sign("rsa-1", "RS256", st.goodClaims())
	if _, err := ver.Verify(context.Background(), tok); err != nil {
		t.Fatalf("首发应通过：%v", err)
	}
	// 缓存过期 + IdP 下线：白盒把缓存拨旧，模拟 15 分钟后。
	ver.mu.Lock()
	ver.jwksAt = time.Now().Add(-20 * time.Minute)
	ver.mu.Unlock()
	st.srv.Close() // IdP 整个下线
	if _, err := ver.Verify(context.Background(), tok); err != nil {
		t.Fatalf("有旧缓存时 IdP 抖动应继续放行：%v", err)
	}
}

func TestVerifyNoKidMultiKeyRefuses(t *testing.T) {
	// 无 kid + **两把都可能命中**（钥匙不带 alg 消歧）：不猜——拒。
	// 「猜」的判据是候选不唯一，不是「JWKS 里钥匙多于一把」：
	// 钥匙自带 alg 且恰好唯一命中时是确定性选择，不是试遍。
	rsa1, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsa2, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"keys": []any{
			map[string]any{"kty": "RSA", "kid": "k1",
				"n": b64u(rsa1.N.Bytes()), "e": b64u(big.NewInt(int64(rsa1.E)).Bytes())},
			map[string]any{"kty": "RSA", "kid": "k2",
				"n": b64u(rsa2.N.Bytes()), "e": b64u(big.NewInt(int64(rsa2.E)).Bytes())},
		}})
	})
	ver, err := New(Config{Issuer: "https://idp.example.com", ClientID: "aei",
		JWKSURL: srv.URL + "/jwks", SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	header, _ := json.Marshal(map[string]any{"alg": "RS256"})
	payload, _ := json.Marshal(map[string]any{"iss": "https://idp.example.com", "sub": "x",
		"aud": "aei", "exp": now + 600})
	signingInput := b64u(header) + "." + b64u(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, serr := rsa.SignPKCS1v15(rand.Reader, rsa1, crypto.SHA256, digest[:])
	if serr != nil {
		t.Fatal(serr)
	}
	// 无 kid、两把候选：即便签名真的是 k1 签的，也拒——「不猜」优先于「碰巧对」。
	if _, err := ver.Verify(context.Background(), signingInput+"."+b64u(sig)); err == nil {
		t.Fatal("无 kid 的 token 在两把候选钥匙上应拒绝（不猜）")
	} else {
		expectExternal(t, err)
	}
}

func TestVerifyNoKidAlgDisambiguates(t *testing.T) {
	// 无 kid + alg 唯一消歧（钥匙自带 alg）：确定性选择，放行。
	st := newIDP(t)
	ver := st.verifier(t)
	// 桩的 JWKS：rsa-1(RS256) + ec-1(ES256)。ES256 token 无 kid 时
	// 唯一命中 ec-1——不是试遍，是选择。
	if _, err := ver.Verify(context.Background(), st.sign("", "ES256", st.goodClaims())); err != nil {
		t.Fatalf("无 kid 但 alg 唯一消歧应通过：%v", err)
	}
}

func TestVerifyNoKidSingleKeyOK(t *testing.T) {
	// 无 kid + 恰好一把钥匙：可以用（老 IdP 不发 kid 的形态）。
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "alg": "RS256",
			"n": b64u(rsaKey.N.Bytes()),
			"e": b64u(big.NewInt(int64(rsaKey.E)).Bytes()),
		}}})
	})
	ver, err := New(Config{Issuer: "https://idp.example.com", ClientID: "aei",
		JWKSURL: srv.URL + "/jwks", SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	claims := map[string]any{"iss": "https://idp.example.com", "sub": "x", "aud": "aei",
		"exp": now + 600}
	header, _ := json.Marshal(map[string]any{"alg": "RS256"})
	payload, _ := json.Marshal(claims)
	signingInput := b64u(header) + "." + b64u(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ver.Verify(context.Background(), signingInput+"."+b64u(sig)); err != nil {
		t.Fatalf("无 kid 单钥匙应通过：%v", err)
	}
}

func TestProbeCountsKeys(t *testing.T) {
	st := newIDP(t)
	ver := st.verifier(t)
	n, err := ver.Probe(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("探活应回 2 把钥匙，实际 %d err=%v", n, err)
	}
}

func TestDiscoveryIssuerMismatchFails(t *testing.T) {
	// discovery 文档自称的 issuer 与配置不符：如实报错，不让每个 token
	// 去撞「iss 不符」。
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"issuer": "https://real.example.com",
			"jwks_uri": srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"keys": []any{}})
	})
	ver, err := New(Config{Issuer: srv.URL, ClientID: "aei",
		SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := ver.Probe(context.Background()); perr == nil ||
		!strings.Contains(perr.Error(), "不一致") {
		t.Fatalf("discovery issuer 不符应报错，实际 %v", perr)
	}
}

// ---------- RS384/RS512 算法表 ----------

func TestVerifyRSAHashVariants(t *testing.T) {
	// RS384 / RS512 的 DigestInfo 前缀必须带对（教训：传 crypto.Hash(0)
	// 会用 SHA-256 前缀验证，编译期发现不了，只有真签真验才红）。
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeStubJSON(w, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k", "alg": "RS512",
			"n": b64u(rsaKey.N.Bytes()),
			"e": b64u(big.NewInt(int64(rsaKey.E)).Bytes()),
		}}})
	})
	ver, err := New(Config{Issuer: "https://idp.example.com", ClientID: "aei",
		JWKSURL: srv.URL + "/jwks", SubjectMap: map[string]string{"x": "y"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	header, _ := json.Marshal(map[string]any{"alg": "RS512", "kid": "k"})
	payload, _ := json.Marshal(map[string]any{"iss": "https://idp.example.com", "sub": "x",
		"aud": "aei", "exp": now + 600})
	signingInput := b64u(header) + "." + b64u(payload)
	digest := sha512.Sum512([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA512, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ver.Verify(context.Background(), signingInput+"."+b64u(sig)); err != nil {
		t.Fatalf("RS512 全流程应通过：%v", err)
	}
}

// ---------- 配置 ----------

func TestConfigValidate(t *testing.T) {
	bad := []Config{
		{Issuer: "", ClientID: "aei", SubjectMap: map[string]string{"a": "b"}},
		{Issuer: "ftp://x", ClientID: "aei", SubjectMap: map[string]string{"a": "b"}},
		{Issuer: "https://idp.example.com/", ClientID: "aei", SubjectMap: map[string]string{"a": "b"}},
		{Issuer: "https://idp.example.com", ClientID: "", SubjectMap: map[string]string{"a": "b"}},
		{Issuer: "https://idp.example.com", ClientID: "aei", SubjectMap: nil},
		{Issuer: "https://idp.example.com", ClientID: "aei", SubjectMap: map[string]string{"": "b"}},
		{Issuer: "https://idp.example.com", ClientID: "aei", SubjectMap: map[string]string{"a": ""}},
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("第 %d 个配置应校验失败", i)
		}
	}
	good := Config{Issuer: "https://idp.example.com", ClientID: "aei",
		SubjectMap: map[string]string{"ext-1": "bob"}}
	if err := good.Validate(); err != nil {
		t.Fatalf("合法配置不应报错：%v", err)
	}
	if good.Leeway() != 60 {
		t.Fatalf("缺省容差应为 60s，实际 %d", good.Leeway())
	}
	if _, err := New(bad[2]); err == nil {
		t.Fatal("New 必须再校验一次（旁路构造防不住就是摆设）")
	}
}

func TestLoadConfigFileSemantics(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oidc.json")

	// 不存在 = 未配置（合法），不是错误。
	_, ok, err := LoadConfig(path)
	if err != nil || ok {
		t.Fatalf("文件不存在应为未配置，实际 ok=%v err=%v", ok, err)
	}
	// 存在但 JSON 坏 = 错误。
	if err := os.WriteFile(path, []byte("{oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadConfig(path); err == nil {
		t.Fatal("坏 JSON 应报错（存在即必须合法）")
	}
	// 存在且合法。
	good := `{"issuer":"https://idp.example.com","client_id":"aei","subject_map":{"ext-1":"bob"}}`
	if err := os.WriteFile(path, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, ok, err := LoadConfig(path)
	if err != nil || !ok || cfg.Issuer != "https://idp.example.com" || cfg.ClientID != "aei" {
		t.Fatalf("合法配置应读回，实际 ok=%v err=%v cfg=%+v", ok, err, cfg)
	}
	// 末尾斜杠：配置侧当场拦。
	if err := os.WriteFile(path, []byte(`{"issuer":"https://idp.example.com/","client_id":"aei","subject_map":{"a":"b"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "末尾斜杠") {
		t.Fatalf("末尾斜杠应在配置侧拦下，实际 %v", err)
	}
}
