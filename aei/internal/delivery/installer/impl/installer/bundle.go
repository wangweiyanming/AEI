package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// bundleFormatVersion 离线包格式版本。
//
// **读取方先判版本再解析**（与 旧C70 的 `.aei` 包同一约定）：先解析再判版本，
// 会在解析阶段就崩掉，而报出来的错误与"版本不支持"毫无关系
const bundleFormatVersion = "1"

// manifestName 包清单文件名。
const manifestName = "manifest.json"

// sbomName SBOM 文件名。
const sbomName = "sbom.json"

// BundleExport 导出离线交付包。
//
// 产物是**交付包**不是安装包：`ArtifactKind` 六值里没有 `deb` / `msi` / `pkg`，
// 因此"在运行时打一个平台安装包"不是被禁止，而是**没有类型可以表达**
// （6.1 明文：C30 的打包工具链在构建期，不进运行时）。
func (s *Service) BundleExport(ctx context.Context, req contract.BundleRequest) (contract.Bundle, error) {
	out := contract.Bundle{FormatVersion: bundleFormatVersion, Version: s.version}
	dest := strings.TrimSpace(req.Dest)
	if dest == "" {
		return out, contract.ErrBadTarget.Clone().WithDetail("field", "dest")
	}
	if err := s.requirePorts("storage"); err != nil {
		return out, err
	}
	// 没有可执行文件路径就算不出二进制的校验值，那样导出的包是**残缺的**：
	// 它看起来完整，但装上去之后没有任何东西能证明二进制没被换过
	if strings.TrimSpace(s.binaryPath) == "" {
		return out, contract.ErrBadTarget.
			WithDetail("field", "binary").
			WithDetail("why", "未能定位当前可执行文件，无法计算离线包校验值")
	}
	if err := s.storage.EnsureDir(ctx, dest, 0o750); err != nil {
		return out, err
	}

	bin, err := s.storage.ReadFile(ctx, s.binaryPath)
	if err != nil {
		return out, contract.ErrBundleInvalid.Clone().WithDetail("path", s.binaryPath).WithDetail("cause", redact(err.Error()))
	}
	binName := filepath.Base(s.binaryPath)
	if err := s.storage.WriteFile(ctx, filepath.Join(dest, binName), bin, 0o755); err != nil {
		return out, err
	}
	out.Artifacts = append(out.Artifacts, contract.Artifact{
		Kind:   contract.ArtifactBinary,
		Name:   binName,
		Size:   int64(len(bin)),
		SHA256: sum(bin),
	})

	if req.IncludeDocs {
		// **登记进清单的东西必须真的在包里**：只登记不写文件，接收方
		// 导入时会去读一个不存在的制品，于是任何一个带 SBOM 的包都导不进来——
		// 而报出来的错是"制品缺失"，与"导出写漏了"毫无关系
		sbom := []byte(`{"format":"aei-sbom/1","components":[]}` + "\n")
		if err := s.storage.WriteFile(ctx, filepath.Join(dest, sbomName), sbom, 0o644); err != nil {
			return out, err
		}
		out.Artifacts = append(out.Artifacts, contract.Artifact{
			Kind: contract.ArtifactSBOM, Name: sbomName, Size: int64(len(sbom)), SHA256: sum(sbom),
		})
	}
	for _, a := range out.Artifacts {
		if !a.Kind.Valid() {
			// 防御性：枚举之外的制品一律拒绝导出——
			// 这条在未来有人往枚举里加了平台包格式时会立刻变红
			return out, contract.ErrBadTarget.Clone().WithDetail("field", "artifact.kind").WithDetail("value", string(a.Kind))
		}
		out.Bytes += a.Size
	}

	out.Checksum = bundleChecksum(out)
	// 导出侧签名（可选端口）：签的是清单的**语义内容**（规范字节），
	// 不是 JSON 字节——签 JSON 会把编码器的字段顺序变成签名的一部分。
	// 签出来的值连同公钥引用一起落进清单，导入端 `VerifySignature=true`
	// 时按同一规范化字节验
	if s.bundleSigner != nil {
		sig, keyRef, err := s.bundleSigner(bundleSignedPayload(out))
		if err != nil {
			return out, contract.ErrBundleInvalid.
				WithDetail("why", "离线包签名失败").
				WithDetail("cause", redact(err.Error()))
		}
		out.Signature = sig
		out.SignatureKeyRef = keyRef
	}
	out.Path = dest
	if b := mustJSON(bundleManifestOf(out)); b != nil {
		if err := s.storage.WriteFile(ctx, filepath.Join(dest, manifestName), b, 0o644); err != nil {
			return out, err
		}
	}
	s.counter(MetricInstallBundleByte).Add(float64(out.Bytes))
	s.audit(ctx, "bundle_export", dest, "success", "", map[string]any{
		"version": out.Version, "bytes": out.Bytes, "artifacts": len(out.Artifacts),
	})
	return out, nil
}

// BundleImport 导入离线交付包（契约入口六）。
//
// **校验值永远要验，签名才是可选的**。`VerifySignature=false` 只放弃签名
// （离线环境未必有发布方公钥），**不放弃校验值**——把两者合成一个开关
// 是最自然的误读，而那个误读正好等于 6.9.7 明令禁止的那个降级选项。
//
// 导入**不自动启动服务**（需再执行 `aei up` 或 `helm install`）；
// 失败不留半解包状态。
func (s *Service) BundleImport(ctx context.Context, req contract.BundleImportRequest) (contract.Result, error) {
	res := contract.Result{Op: contract.OpBundleImport}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		return res, contract.ErrBadTarget.Clone().WithDetail("field", "path")
	}
	if err := s.requirePorts("storage"); err != nil {
		return res, err
	}
	// 要验签就必须真验。没有验签端口时**拒绝**，而不是"看着有签名就算过"——
	// 后者把签名降级成一个装饰
	if req.VerifySignature && s.signatures == nil {
		return res, contract.ErrPortUnavailable.
			WithDetail("port", "signatures").
			WithDetail("advice", "离线环境可传 verify_signature=false；校验值仍会被验证")
	}

	_, exists, err := s.storage.Stat(ctx, path)
	if err != nil {
		return res, contract.ErrPortUnavailable.Clone().WithDetail("port", "storage").WithDetail("cause", redact(err.Error()))
	}
	if !exists {
		return res, contract.ErrBundleInvalid.Clone().WithDetail("path", path).WithDetail("why", "离线包不存在")
	}

	raw, err := s.storage.ReadFile(ctx, filepath.Join(path, manifestName))
	if err != nil {
		return res, contract.ErrBundleInvalid.Clone().WithDetail("path", path).WithDetail("why", "清单缺失")
	}
	var mf contract.Bundle
	if err := json.Unmarshal(raw, &mf); err != nil {
		return res, contract.ErrBundleInvalid.Clone().WithDetail("path", path).WithDetail("why", "清单无法解析")
	}
	// **先判格式版本**：不支持就停在这里，不进入任何解析与解包
	if mf.FormatVersion != bundleFormatVersion {
		return res, contract.ErrBundleInvalid.
			WithDetail("format_version", mf.FormatVersion).
			WithDetail("supported", bundleFormatVersion)
	}
	// 校验值：**不受 VerifySignature 影响**
	if !strings.EqualFold(bundleChecksum(mf), mf.Checksum) {
		return res, contract.ErrBundleInvalid.Clone().WithDetail("path", path).WithDetail("why", "清单总校验值不符")
	}
	for _, a := range mf.Artifacts {
		if !a.Kind.Valid() {
			return res, contract.ErrBundleInvalid.Clone().WithDetail("kind", string(a.Kind)).WithDetail("why", "制品类型不在冻结枚举内")
		}
		body, err := s.storage.ReadFile(ctx, filepath.Join(path, a.Name))
		if err != nil {
			return res, contract.ErrBundleInvalid.Clone().WithDetail("artifact", a.Name).WithDetail("why", "制品缺失")
		}
		if !strings.EqualFold(sum(body), a.SHA256) {
			return res, contract.ErrBundleInvalid.Clone().WithDetail("artifact", a.Name).WithDetail("why", "制品校验值不符")
		}
	}

	if req.VerifySignature {
		if strings.TrimSpace(mf.Signature) == "" {
			return res, contract.ErrBundleInvalid.Clone().WithDetail("why", "要求验签但包内没有签名")
		}
		// 验签对象与导出侧签名对象是同一份规范化字节（`bundleSignedPayload`）。
		// 此刻清单总校验值已过（上面的 EqualFold），语义内容没被改过，
		// 所以按 mf 重建的规范字节与发布方签的那份逐字节一致
		if err := s.signatures.Verify(ctx, contract.VerifyRequest{
			Payload: bundleSignedPayload(mf), Signature: mf.Signature, KeyRef: mf.SignatureKeyRef,
		}); err != nil {
			return res, contract.ErrBundleInvalid.Clone().WithDetail("why", "签名校验失败").WithDetail("cause", redact(err.Error()))
		}
	}

	res.Version = mf.Version
	res.Mode = contract.DefaultMode
	res.OK = true
	r := s.startRun(ctx, contract.OpBundleImport, nil)
	res.TaskID = r.taskID
	r.finish(nil)
	s.counter(MetricInstallBundleByte).Add(float64(mf.Bytes))
	s.audit(ctx, "bundle_import", path, "success", "", map[string]any{
		"version": mf.Version, "artifacts": len(mf.Artifacts), "verified_signature": req.VerifySignature,
	})
	return res, nil
}

// bundleManifestOf 生成包清单（只保留随包写盘的那几个字段）。
func bundleManifestOf(b contract.Bundle) contract.Bundle {
	return contract.Bundle{
		FormatVersion:   b.FormatVersion,
		Version:         b.Version,
		Artifacts:       b.Artifacts,
		Checksum:        b.Checksum,
		Signature:       b.Signature,
		SignatureKeyRef: b.SignatureKeyRef,
		Bytes:           b.Bytes,
	}
}

// bundleChecksum 计算包清单的总校验值。
//
// 参与计算的是**清单的语义内容**而不是 JSON 字节：JSON 的字段顺序与空白
// 不该改变校验值，否则换个编码器就对不上，而那种对不上看起来像篡改
func bundleChecksum(b contract.Bundle) string {
	h := sha256.New()
	h.Write([]byte(b.FormatVersion))
	h.Write([]byte{0})
	h.Write([]byte(b.Version))
	h.Write([]byte{0})
	for _, a := range b.Artifacts {
		h.Write([]byte(string(a.Kind)))
		h.Write([]byte{0})
		h.Write([]byte(a.Name))
		h.Write([]byte{0})
		h.Write([]byte(a.SHA256))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sum 计算 sha256 的十六进制串。
func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// executablePath 取当前可执行文件路径（装配层用，失败时返回空串）。
func executablePath() string {
	if p, err := os.Executable(); err == nil {
		return p
	}
	return ""
}
