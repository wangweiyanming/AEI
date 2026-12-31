package installer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// ---------- 夹具 ----------

// fixtureSigner 生成一对测试密钥与配套签名器（与 aesign 工具同一格式约定：
// 签名值 base64、公钥引用 ed25519:<hex>）。
//
// 测试密钥只在测试进程内生成与消亡——「本仓库没有也不该有证书与密钥」
func fixtureSigner(t *testing.T) (func([]byte) (string, string, error), ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败：%v", err)
	}
	sign := func(payload []byte) (string, string, error) {
		return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, payload)),
			keyRefPrefix + hex.EncodeToString(pub), nil
	}
	return sign, pub
}

// ---------- 判据 ----------

// TestEd25519VerifierAcceptsToolFormat 验签器必须认 aesign 工具的签名格式。
//
// 这是「工具签、安装器验」的两面镜：发布侧与安装侧各自实现，
// 靠这份判据钉住**格式约定不漂移**——任何一侧单方面改格式，
// 这条判据都会红
func TestEd25519VerifierAcceptsToolFormat(t *testing.T) {
	sign, pub := fixtureSigner(t)
	payload := []byte("被签的清单内容")
	sig, keyRef, err := sign(payload)
	if err != nil {
		t.Fatalf("签名失败：%v", err)
	}
	v := NewEd25519Verifier()
	if err := v.Verify(context.Background(), contract.VerifyRequest{Payload: payload, Signature: sig, KeyRef: keyRef}); err != nil {
		t.Fatalf("工具格式的签名必须能通过安装器验签：%v", err)
	}
	_ = pub
}

// TestEd25519VerifierFailClosed 四路全拒：引用不认识 / 公钥不合法 /
// 签名不是 base64 / 验签不过。「看着有签名」不能算通过。
func TestEd25519VerifierFailClosed(t *testing.T) {
	sign, _ := fixtureSigner(t)
	payload := []byte("payload")
	sig, keyRef, _ := sign(payload)
	v := NewEd25519Verifier()
	ctx := context.Background()

	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: sig, KeyRef: "vault://not-supported"}); err == nil {
		t.Error("不认识的公钥引用必须拒绝")
	}
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: sig, KeyRef: keyRefPrefix + "zzzz"}); err == nil {
		t.Error("坏 hex 公钥必须拒绝")
	}
	short := keyRefPrefix + hex.EncodeToString(make([]byte, 8))
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: sig, KeyRef: short}); err == nil {
		t.Error("长度不对的公钥必须拒绝")
	}
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: "!!!not-base64!!!", KeyRef: keyRef}); err == nil {
		t.Error("坏 base64 签名必须拒绝")
	}
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: []byte("tampered"), Signature: sig, KeyRef: keyRef}); err == nil {
		t.Error("被篡改的内容必须验不过")
	}
	other, _ := fixtureSigner(t)
	otherSig, otherRef, _ := other(payload)
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: otherSig, KeyRef: keyRef}); err == nil {
		t.Error("别人的钥匙签的必须拒绝")
	}
	if err := v.Verify(ctx, contract.VerifyRequest{Payload: payload, Signature: otherSig, KeyRef: otherRef}); err != nil {
		t.Errorf("第二把钥匙签自己的内容应通过（多发布方是合法形态）：%v", err)
	}
}

// TestBundleExportSignsAndImportVerifies 带签名导出的包，要求验签的导入必须过。
func TestBundleExportSignsAndImportVerifies(t *testing.T) {
	e := newInsEnv(t)
	sign, _ := fixtureSigner(t)
	e.svc = New(append(e.opts(),
		WithSignatures(NewEd25519Verifier()),
		WithBundleSigner(sign),
	)...)
	if err := e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("binary-body"), 0o755); err != nil {
		t.Fatalf("铺底失败：%v", err)
	}
	b, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out"), IncludeDocs: true})
	if err != nil {
		t.Fatalf("导出应成功：%v", err)
	}
	if strings.TrimSpace(b.Signature) == "" || strings.TrimSpace(b.SignatureKeyRef) == "" {
		t.Fatalf("注入签名器后导出必须带签名：%+v", b)
	}
	res, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{
		Path: insPath("/tmp/out"), VerifySignature: true,
	})
	if err != nil {
		t.Fatalf("验签导入应成功：%v", err)
	}
	if !res.OK {
		t.Error("导入成功时 Result.OK 必须为真")
	}
	// 关掉验签也仍应能导入（离线环境没有发布方公钥是正常形态）
	if _, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{Path: insPath("/tmp/out")}); err != nil {
		t.Fatalf("不验签的导入也应成功：%v", err)
	}
}

// TestBundleImportRejectsTamperedSignature 篡改清单里的签名值必须被拒。
//
// 校验值拦不住这一层：`Signature` 不参与 `bundleChecksum`（签名不能
// 签自己），所以这份篡改会一路走到验签端口——它必须在那儿被拦下
func TestBundleImportRejectsTamperedSignature(t *testing.T) {
	e := newInsEnv(t)
	sign, _ := fixtureSigner(t)
	e.svc = New(append(e.opts(),
		WithSignatures(NewEd25519Verifier()),
		WithBundleSigner(sign),
	)...)
	_ = e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("binary-body"), 0o755)
	if _, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out")}); err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	// 改写清单：只动 Signature 字段，校验值与其余字段原样保留
	manPath := insPath(insPath("/tmp/out"), "manifest.json")
	raw := e.storage.files[manPath]
	var mf contract.Bundle
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("清单解析失败：%v", err)
	}
	mf.Signature = base64.StdEncoding.EncodeToString(make([]byte, 64))
	if err := e.storage.WriteFile(context.Background(), manPath, mustJSON(bundleManifestOf(mf)), 0o644); err != nil {
		t.Fatalf("改写清单失败：%v", err)
	}
	_, err := e.svc.BundleImport(context.Background(), contract.BundleImportRequest{
		Path: insPath("/tmp/out"), VerifySignature: true,
	})
	insFail(t, err, "INS-404-004")
	if v, ok := insDetail(err, "why"); !ok || !strings.Contains(fmt.Sprint(v), "签名") {
		t.Errorf("应点名签名校验失败，实得：%v", err)
	}
}

// TestBundleImportUnsignedBundleRejectedAsksVerify 没有签名器的导出
// （离线包本来就没有签名），要求验签的导入必须如实拒绝。
func TestBundleImportUnsignedBundleRejectedAsksVerify(t *testing.T) {
	e := newInsEnv(t)
	e.svc = New(append(e.opts(), WithSignatures(NewEd25519Verifier()))...)
	_ = e.storage.WriteFile(context.Background(), "/usr/local/bin/aei", []byte("binary-body"), 0o755)
	b, err := e.svc.BundleExport(context.Background(), contract.BundleRequest{Dest: insPath("/tmp/out")})
	if err != nil {
		t.Fatalf("导出失败：%v", err)
	}
	if b.Signature != "" {
		t.Fatal("无签名器的导出不得带签名值")
	}
	_, err = e.svc.BundleImport(context.Background(), contract.BundleImportRequest{
		Path: insPath("/tmp/out"), VerifySignature: true,
	})
	insFail(t, err, "INS-404-004")
	if v, ok := insDetail(err, "why"); !ok || !strings.Contains(fmt.Sprint(v), "没有签名") {
		t.Errorf("应点名包内没有签名，实得：%v", err)
	}
}
