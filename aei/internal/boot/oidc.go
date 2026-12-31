package boot

// OIDC 外部身份的装配入口。
//
// 事实清单（与 models.json 同一纪律，二者只有一处不同：models.json 由
// `aei model` 写，而 oidc.json 是运维手写的——手写更配不上就更要当场红）：
//   - 文件**不存在** = 未配置。这是合法形态：本地账号照常，CredOIDC 认证
//     被拒并说明原因（见 impl/local authOIDC）。
//   - 文件**存在但非法**（读不出 / JSON 坏 / 校验不过）= 装配失败。
//     静默当作未配置就是「配了不生效」——坏在排障的人会先怀疑 IdP，
//     而答案就在本地这份文件里。
//   - 语义与判据的真源在 `impl/oidc`（config.go 的 Config 与 Validate）；
//     这里只负责读文件、构造验证器、注入 C26。

import (
	"fmt"
	"path/filepath"

	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// OIDCConfigRel 是 OIDC 配置文件相对 `<data_dir>` 的位置（与 models.json 同处 config/）。
const OIDCConfigRel = "config/oidc.json"

// OIDCConfigPath 返回 OIDC 配置文件路径（doctor 报告用）。
func OIDCConfigPath(dataDir string) string { return filepath.Join(dataDir, OIDCConfigRel) }

// LoadOIDCConfig 读 `<data_dir>/config/oidc.json`。
//
// 返回值三态：ok=false 表示未配置（正常形态，不是错误）；ok=true 配置
// 合法；err 非 nil 表示文件存在但不可用（调用方在严格态直接装配失败）。
// 校验的真源是 oidc.LoadConfig——这里不重复判据，只包一层带路径的报错。
func LoadOIDCConfig(dataDir string) (oidc.Config, bool, error) {
	return oidc.LoadConfig(OIDCConfigPath(dataDir))
}

// NewOIDCVerifier 按配置构造验证器（doctor 探活用；装配线走
// loadOIDCVerifier）。校验真源在 oidc.New——这里只做转发，
// 让 cmd 层不必直接 import impl。
func NewOIDCVerifier(cfg oidc.Config) (*oidc.Verifier, error) {
	return oidc.New(cfg)
}

// loadOIDCVerifier 构造 OIDC 验证器；未配置回 nil（不装配）。
func loadOIDCVerifier(dataDir string) (*oidc.Verifier, error) {
	cfg, ok, err := oidc.LoadConfig(OIDCConfigPath(dataDir))
	if err != nil {
		return nil, fmt.Errorf("OIDC 配置非法（%s）：%w", OIDCConfigPath(dataDir), err)
	}
	if !ok {
		return nil, nil
	}
	ver, err := oidc.New(cfg)
	if err != nil {
		// LoadConfig 已校验过一次，这里再红只能是旁路构造——但装配线
		// 防御深度不靠「不会发生」，靠「发生时拦得住」。
		return nil, fmt.Errorf("OIDC 配置非法（%s）：%w", OIDCConfigPath(dataDir), err)
	}
	return ver, nil
}

// loadAuthCodeFlow 构造授权码 + PKCE 流。
//
// 三点纪律：
//   - **没开就不装配**：AuthCodeEnabled=false 回 nil，站点层据此根本不给
//     /oauth2/* 入口。装一个谁也没配的登录方式，唯一能产生的结果是
//     排障时的困惑（与 subject_map 为空同源）。
//   - **半截配置当场红**：端点缺一、redirect_uri 带 fragment 都在
//     oidc.LoadConfig / NewAuthCodeFlow 里拦下，不等浏览器跳出去才发现
//     换不回 token。配置文件存在但非法同样不允许静默当作未配置。
//   - **生产库必落库**：文件库 / PostgreSQL 注入 0026 的 C23 适配器，
//     演练态内存库退回 impl 的内存实现（库随进程消亡时落库没有意义）。
func loadAuthCodeFlow(dataDir string, ver oidc.TokenVerifier, facts StorageFacts, db rdbmscontract.Store) (*oidc.AuthCodeFlow, error) {
	path := OIDCConfigPath(dataDir)
	cfg, ok, err := oidc.LoadConfig(path)
	if err != nil {
		return nil, fmt.Errorf("OIDC 配置非法（%s）：%w", path, err)
	}
	if !ok || !cfg.AuthCodeEnabled {
		return nil, nil
	}
	if ver == nil {
		return nil, fmt.Errorf("OIDC 授权码流已开启但验证器未装配（%s）", path)
	}
	as := wireAuthCodeStore(facts, db)
	var store oidc.AuthRequestStore
	if as.enabled() {
		store = as
	} else {
		store = oidc.NewMemoryAuthRequestStore()
	}
	flow, err := oidc.NewAuthCodeFlow(cfg, ver, store)
	if err != nil {
		return nil, fmt.Errorf("OIDC 授权码流装配失败（%s）：%w", path, err)
	}
	return flow, nil
}
