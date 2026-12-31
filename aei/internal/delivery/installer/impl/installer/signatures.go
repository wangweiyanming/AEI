package installer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// keyRefPrefix 公钥引用的形态前缀：`ed25519:<hex 公钥>`。
//
// 契约注释里 `KeyRef` 写的是「`vault://…` 或内置信任根标识」——那是两种
// **指路**方式：要么去凭据库里取，要么指向内置信任根。这里选第三种
// **最朴素也最可离线审计**的：公钥直接内嵌在引用里。离线环境拿不到
// vault，而发布方公钥本来就是要公开的——把它藏在引用后面，反而让
// 「验签用的到底是谁的公钥」变成一个需要额外信任才能回答的问题
const keyRefPrefix = "ed25519:"

// bundleSignedPayload 签名覆盖的规范化字节。
//
// 为什么不复用 JSON 字节：JSON 的字段顺序与空白不该决定签名是否通过，
// 否则换一个编码器（或有人对清单做了无害的重排）都会变成「签名校验失败」，
// 而那种失败看起来像篡改。签名覆盖的是**清单的语义内容**——与
// `bundleChecksum` 同一思路，但它不进 hex，直接给签名器
func bundleSignedPayload(b contract.Bundle) []byte {
	var buf bytes.Buffer
	buf.WriteString(b.FormatVersion)
	buf.WriteByte(0)
	buf.WriteString(b.Version)
	buf.WriteByte(0)
	for _, a := range b.Artifacts {
		buf.WriteString(string(a.Kind))
		buf.WriteByte(0)
		buf.WriteString(a.Name)
		buf.WriteByte(0)
		buf.WriteString(a.SHA256)
		buf.WriteByte(0)
	}
	buf.WriteString(b.Checksum)
	buf.WriteByte(0)
	return buf.Bytes()
}

// Ed25519Verifier 是 `contract.Signatures` 的真实现（Ed25519 detached）。
//
// 端口注释里写得很清楚：Authenticode / Developer ID / 仓库 GPG 是
// **发布侧**的密码学，C30 只负责"验一次"。所以这里的算法集是**一个**，
// 不是一排——安装器自己一次都用不到第二次，装一套可插拔算法框架
// 只会给"没验也装作验了"留出下落的缝隙
type Ed25519Verifier struct{}

// NewEd25519Verifier 构造验签器。
func NewEd25519Verifier() *Ed25519Verifier { return &Ed25519Verifier{} }

// Verify 校验一次 detached Ed25519 签名。
//
// 四条全部 fail-closed：引用不认识、公钥不合法、签名不是 base64、
// 验签不过——一律拒绝。**"看着有签名"不能算通过**，那等于把签名
// 降级成一个装饰（端口注释原话）
func (Ed25519Verifier) Verify(ctx context.Context, req contract.VerifyRequest) error {
	_ = ctx
	ref := strings.TrimSpace(req.KeyRef)
	if !strings.HasPrefix(ref, keyRefPrefix) {
		return fmt.Errorf("不支持的公钥引用 %q（应为 %s<hex 公钥>）", trimRef(req.KeyRef), keyRefPrefix)
	}
	rawPub, err := hex.DecodeString(strings.TrimPrefix(ref, keyRefPrefix))
	if err != nil {
		return fmt.Errorf("公钥引用不是合法 hex：%w", err)
	}
	if len(rawPub) != ed25519.PublicKeySize {
		return fmt.Errorf("公钥长度 %d 不是 Ed25519 的 %d 字节", len(rawPub), ed25519.PublicKeySize)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Signature))
	if err != nil {
		return fmt.Errorf("签名不是合法 base64：%w", err)
	}
	if !ed25519.Verify(ed25519.PublicKey(rawPub), req.Payload, sig) {
		return fmt.Errorf("签名校验未通过")
	}
	return nil
}

// trimRef 错误信息里的引用截断（引用可能很长，但错误是给人看的）。
func trimRef(ref string) string {
	if len(ref) > 32 {
		return ref[:32] + "…"
	}
	return ref
}

// WithBundleSigner 注入离线包导出的签名器（可选）。
//
// 签名器只做一件事：给定待签字节，返回签名值与公钥引用。私钥
// **永远不进安装器**——签名是发布侧的动作，安装器只落结果。
// 注入了它，`BundleExport` 导出的清单才带 `Signature`；
// 没注入时导出的包没有签名，导入端要求验签会如实拒绝
func WithBundleSigner(sign func(payload []byte) (signature, keyRef string, err error)) Option {
	return func(s *Service) { s.bundleSigner = sign }
}

// 编译期断言。
var _ contract.Signatures = (*Ed25519Verifier)(nil)
