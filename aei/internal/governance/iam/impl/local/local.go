// Package local 是 C26 的本地实现（本地账号 + RBAC/ABAC 策略 + 短期令牌）。
//
// 契约的两条降级语义：
//  1. IdP 不可用→已有会话在 TTL 内继续有效，新认证失败并给出明确提示
//     ——本实现天然满足：会话独立校验，与外部 IdP 无关
//  2. **授权判定不可降级，判定失败即拒绝**
//     ——Authorize 的任何异常路径都返回 Denied
//
// 口令散列用 Argon2id（golang.org/x/crypto/argon2，BSD-3-Clause，在 6.10 允许清单内），
// 契约卡要求"本地账号口令为 Argon2id 散列且不明文落盘"。
package local

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ident"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 本地身份与访问服务。
//
// accounts / roles 在注入持久化端口（WithAccountStore）后为「先库后内存」
// 的写穿缓存，由装配层在 New 后调 LoadPersisted 预热；未注入时只活在本
// 进程（演练态）。keys 同理；sessions 仍只在
// 内存——会话随签名密钥换代本就失效，落库不改变任何事实（见 store.go）。
type Service struct {
	mu       sync.RWMutex
	accounts map[string]*account // username -> account
	roles    map[string][]string // subject -> roles
	policies []Policy
	sessions map[string]*sessionState
	keys     map[string]*apiKeyState
	signKey  []byte
	store    AccountStore   // 持久化端口；nil = 演练态（内存即全部）
	keyStore APIKeyStore    // 密钥持久化端口；nil = 演练态
	oidcVer  *oidc.Verifier // OIDC 验证器；nil = 未配置（本地账号照常）

	// IdPFailure 模拟外部 IdP 不可用；置 true 时 oidc/saml/ldap 认证一律失败。
	IdPFailure bool

	reg       metrics.Registry
	authTot   metrics.Counter
	authFail  metrics.Counter
	denyTot   metrics.Counter
	sessGauge metrics.Gauge
	authzLat  metrics.Histogram
}

type account struct {
	Username  string
	TenantID  string
	Hash      string // argon2id 编码串
	Disabled  bool
	CreatedAt time.Time
}

type sessionState struct {
	Subject   string
	TenantID  string
	Roles     []string
	ExpiresAt time.Time
}

type apiKeyState struct {
	KeyID      string
	SecretHash []byte
	Scopes     []iam.Scope
	ExpiresAt  time.Time
	Revoked    bool
	// Subject 这把密钥**代表谁**。
	//
	// 签发时记下来，校验时直接用：去别处再查一次「KeyID → 主体」的话，
	// 两份映射不同步的那天，一把已吊销的密钥会在另一份里继续有效
	Subject string
	// TenantID 签发时该主体所属租户（快照）。
	TenantID string
}

// Policy 是一条 ABAC 策略：命中 subject/action/resource 前缀即按 Effect 判定。
type Policy struct {
	ID             string
	Roles          []string // RBAC：主体需具备其中任一角色
	Actions        []iam.Action
	ResourcePrefix string
	Effect         string // allow | deny
	// Channel 为空表示不限通道；用于"通道派发"这类带通道属性的必检项。
	Channel string
}

// Option 配置服务。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithSigningKey 注入令牌签名密钥（生产环境应来自 C20 凭据库）。
func WithSigningKey(k []byte) Option { return func(s *Service) { s.signKey = k } }

// WithOIDC 注入 OIDC ID Token 验证器。不注入 = OIDC 未配置：
// CredOIDC 认证被拒（ErrExternalIdentity），本地账号照常——这是合法形态，
// 与 `<data_dir>/config/oidc.json` 不存在的语义一致。
func WithOIDC(v *oidc.Verifier) Option { return func(s *Service) { s.oidcVer = v } }

// New 创建服务。未注入签名密钥时随机生成——重启后旧令牌失效，单机形态可接受。
func New(opts ...Option) *Service {
	s := &Service{
		accounts: map[string]*account{},
		roles:    map[string][]string{},
		sessions: map[string]*sessionState{},
		keys:     map[string]*apiKeyState{},
		reg:      metrics.NewMem(),
	}
	for _, o := range opts {
		o(s)
	}
	if len(s.signKey) == 0 {
		s.signKey = make([]byte, 32)
		_, _ = rand.Read(s.signKey)
	}
	s.authTot = s.reg.Counter(iam.MetricAuthTotal)
	s.authFail = s.reg.Counter(iam.MetricAuthFailedTotal)
	s.denyTot = s.reg.Counter(iam.MetricDenyTotal)
	s.sessGauge = s.reg.Gauge(iam.MetricSessionActive)
	s.authzLat = s.reg.Histogram(iam.MetricAuthorizeLatMS)
	s.policies = DefaultPolicies()
	return s
}

// RoleCredentialRuntime 运行时组件的凭据读取角色。
//
// 只由装配层授予那几个**必须**读部署资产凭据的组件主体（C01 / 旧C19 / C16 /
// 内置推理执行器），人不授予——见 `iam:runtime-credential` 策略的说明。
const RoleCredentialRuntime = "credential_runtime"

// RoleConnSeeder 装配期台账预置主体的写入角色。
//
// 旧C20 的登记/变更/删除是 configure 必检项：deny 基线匹配所有人，
// 连 boot 在装配期预置开发台账也不例外。这个角色只授予装配期的
// 预置主体（boot），**每次装配重授**（结构性事实，与
// `credential_runtime` 同一手法）；人不授予——人要管连接资产走
// 管理站，以自己的会话主体按 iam:admin 判定。
const RoleConnSeeder = "conn_seeder"

// DefaultPolicies 内置策略：RBAC 基线 + 四类必检操作的硬编码过检项。
func DefaultPolicies() []Policy {
	return []Policy{
		{ID: "iam:admin", Roles: []string{"tenant_admin", "security_admin"}, Effect: "allow", ResourcePrefix: ""},
		{ID: "iam:operator", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionRead, iam.ActionCreate, iam.ActionWrite}, Effect: "allow", ResourcePrefix: ""},
		{ID: "iam:viewer", Roles: []string{"viewer"}, Actions: []iam.Action{iam.ActionRead}, Effect: "allow", ResourcePrefix: ""},
		// operator（专家用户）对本领域经验条目的确认与编辑权——
		// 萃取确认（C09，资源 expertise:<domain>）与技能包编辑（C13，资源
		// expertise:<domain/name>）都是 configure 必检项；没有这条显式授权，
		// 站点注册的唯一角色（operator）永远走不完「录入 → 萃取 → 确认」，
		// 经验链对它的目标用户就是断的。前缀限定 expertise:，满足必检项的
		// 显式授权判据；其余 configure 仍须管理员级授权，deny 基线不变。
		{ID: "iam:operator-expertise", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionConfigure}, Effect: "allow", ResourcePrefix: "expertise:"},
		// operator（专家用户）对自己名下 Agent 的生命周期操作权——
		// 启动 / 停用（C31 Transit，资源 agent:<id>）是 configure 必检项；
		// 没有这条显式授权，站点注册的唯一角色（operator）建得出 Agent
		// 却永远启不动 / 停不掉，生命周期链对它的目标用户就是断的。
		// 前缀限定 agent:，满足必检项的显式授权判据；「只能动自己的」
		// 由 C31 的存在性与归属判定把守，这一层不重复判；其余 configure
		// 仍须管理员级授权，deny 基线不变。
		{ID: "iam:operator-agent", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionConfigure}, Effect: "allow", ResourcePrefix: "agent:"},
		// operator（专家用户）的通道派发权——
		// 通道派发（execute，资源 channel:<name>：device / human / software /
		// document）是必检项；没有这条显式授权，站点注册的唯一角色（operator）
		// 在流程里永远走不完任何 dispatch 节点——装配得出、跑起来必被拒，
		// 看起来还像「流程配错了」。前缀限定 channel:，满足必检项的显式授权
		// 判据；收得更窄的部署（如只许 human）另配显式策略即可，deny 基线
		// 对其余通道仍然生效。定时触发没有发起主体、拿 AgentID 去判 ⇒ 判
		// 不通过，这正是 fail-closed 的期望行为，不是这条策略的缺口。
		{ID: "iam:operator-dispatch", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionExecute}, Effect: "allow", ResourcePrefix: "channel:"},
		// operator（专家用户）**使用** Agent 的权——向 Agent 请教是 execute 必检项，
		// 资源 agent:<id>。上面那条 dispatch 只覆盖 channel: 前缀，
		// 「使用」则一个 agent 资源都命中不了 deny 基线之外的东西，
		// 于是站点注册的唯一角色**建得出 Agent、启得动、派发得了，
		// 就是用不了**（实测 WBP-403-002）——比建不出来更坏：
		// 用户会以为是自己没权限创建，而权限其实卡在最后一公里。
		//
		// 为什么可以与 configure（iam:operator-agent）分开：停用/启动是
		// 治理动作，求教是业务动作，两条策略各自可收窄——只许用不许停的
		// 部署（只留这条）与只许停不许用的部署（只留那条）都配得出来。
		// 「只能动自己的」由 C22 隔离与 C14 台账存在性把守，这一层不重复判；
		// 前缀限定 agent:，deny 基线对其余资源不变。
		{ID: "iam:operator-agent-use", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionExecute}, Effect: "allow", ResourcePrefix: "agent:"},
		// operator（专家用户）的**工具调用**权——旧C51 的每次工具调用是 execute 必检项，
		// 资源 `tool:<权限项>`。上面四条把「问得进去」铺完了：入口（agent:）、
		// 派发（channel:）、生命周期（configure agent:）都放了行，
		// 唯独流程真正跑到工具节点时一个 `tool:` 资源都命中不了——
		// 于是 operator 建得出、启得动、问得进去，**任务执行到一半被拒**
		// （REG-403-003 权限判定失败 → IAM-403-002 未授权），而报文看起来
		// 像流程配错了。这与 「用不了」是同一形状的第七处。
		//
		// 前缀限定 `tool:`，满足必检项的显式授权判据（动作 + 资源前缀），
		// deny 基线对其余资源不变；**具体能调哪些工具仍由装配决定**——
		// `Bindings.Tools` 在创建期就定死了节点上的 `tool_ref`，这条策略
		// 只回答「跑这个 Agent 的人能不能调它自己装的那几个工具」。
		{ID: "iam:operator-tool-use", Roles: []string{"operator"}, Actions: []iam.Action{
			iam.ActionExecute}, Effect: "allow", ResourcePrefix: "tool:"},
		// 运行时组件的凭据读取权——凭据读取
		// （read，资源 vault://…）是必检项；deny 基线匹配所有人，而
		// C01（模型网关）/ 旧C19（数据摄入）/ C16（回调网关）/ 内置推理执行器
		// 在履行传输与签名计算时**必须**读部署资产（模型 API key、外部系统
		// 连接凭据）——6.5.4 的形状本来就是「明文只进那一层、用完即弃」。
		// 没有这条显式授权，装配出来能跑、第一次模型调用 / 外部连接就被
		// 判未授权。角色由装配层只授予那几个组件主体（见 boot 的
		// credentialRuntimeSubjects）；**人不授予**——人不需要也不应该读凭据，
		// 需要管理凭据走 C32 的管理动作（configure，另判）。
		// 前缀限定 vault://，满足必检项的显式授权判据；deny 基线对其余
		// 主体不变
		{ID: "iam:runtime-credential", Roles: []string{RoleCredentialRuntime}, Actions: []iam.Action{
			iam.ActionRead}, Effect: "allow", ResourcePrefix: "vault://"},
		// 装配期台账预置的写入权——连接台账的登记是
		// configure 必检项（资源 conn:<system_id>），deny 基线匹配所有人。
		// 装配层预置开发台账（boot 主体，Actor 由装配代码写死）必须先有
		// 这条显式授权，否则 fail-closed 一落地预置就全灭、取数链路在
		// 解析时报查无此台账。角色只授予 boot 预置主体（见
		// boot 的 grantConnSeederRoles），**人不授予**；人管连接走管理站
		// 的会话主体按 iam:admin 判定。前缀限定 conn:，deny 基线对其余
		// 主体不变
		{ID: "iam:boot-connection", Roles: []string{RoleConnSeeder}, Actions: []iam.Action{
			iam.ActionConfigure}, Effect: "allow", ResourcePrefix: "conn:"},
		// 四类必检操作：通道派发（execute，资源 channel:device|human|software|document）、凭据读取、配置变更、数据导出。
		{ID: "iam:mustcheck-dispatch", Actions: []iam.Action{iam.ActionExecute}, Effect: "deny", ResourcePrefix: ""},
		{ID: "iam:mustcheck-credential", Actions: []iam.Action{iam.ActionRead}, Effect: "deny", ResourcePrefix: "vault://"},
		{ID: "iam:mustcheck-config", Actions: []iam.Action{iam.ActionConfigure}, Effect: "deny", ResourcePrefix: ""},
		{ID: "iam:mustcheck-export", Actions: []iam.Action{iam.ActionExport}, Effect: "deny", ResourcePrefix: ""},
	}
}

// validateAccountName 是「账号标识形态」的纵深闸门。
//
// 判据本身在 platform/ident，这里只做映射；为什么这条闸要放在铸造口而不仅
// 放在站点那一层：账号是在 C26 铸出来的，站点只是第一个调用方。入口不止
// 一个时，只挡前门的那道闸等于没挡（安装器建管理员、将来的 CLI 都是入口）。
//
// **用什么码**：复用 `ErrBadCredential`，与上面那条「不能为空」的判断同一口径。
// IAM 的错误码表里没有 BadRequest 一类，加一个会动 6,120 行冻结接口面；
// 而对外口径不在这儿——C33 的 `Validate` 回 `USP-400-006`、安装器回它自己的
// 回执。这一道只负责「拦住」，不负责「怎么对用户说」。
func validateAccountName(username string) error {
	if err := ident.AccountName(username); err != nil {
		return aerrors.New(iam.ErrBadCredential.Code, err.Error())
	}
	return nil
}

// CreateAccount 创建本地账号，口令以 Argon2id 散列存储（不明文落盘）。
//
// 覆盖语义：已存在则直接覆盖散列与角色（安装器的「不重置口令」靠
// HasAccount 判定后不走这条路径，见 installer.go）。
func (s *Service) CreateAccount(ctx context.Context, username, password, tenantID string, roles []string) error {
	if username == "" || password == "" || tenantID == "" {
		return aerrors.New(iam.ErrBadCredential.Code, "用户名、口令与租户不能为空")
	}
	if err := validateAccountName(username); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 先库后内存：库写失败时账号状态不变。锁内做 I/O 是刻意的——
	// 存在性判定与写入必须互斥，见 RegisterAccount 的注释。
	if s.store != nil {
		if err := s.store.PutAccount(ctx, StoredAccount{
			Username: username, TenantID: tenantID, Hash: hash, CreatedAt: time.Now().UTC(),
		}, roles); err != nil {
			return err
		}
	}
	s.accounts[username] = &account{Username: username, TenantID: tenantID, Hash: hash, CreatedAt: time.Now().UTC()}
	s.roles[username] = roles
	return nil
}

// RegisterAccount 原子地「不存在才创建」本地账号。
//
// 与 CreateAccount 的覆盖语义刻意分开：它服务于用户自助注册，两个并发请求
// 不能都先看到不存在、再分别覆盖口令。散列在锁外计算；存在性检查与写入
// 在同一把锁内，且持久化时由库端主键再做最后一道原子判定（跨进程并发的
// 后到者拿到错误，而不是静默双建）。
func (s *Service) RegisterAccount(ctx context.Context, username, password, tenantID string, roles []string) error {
	if username == "" || password == "" || tenantID == "" {
		return aerrors.New(iam.ErrBadCredential.Code, "用户名、口令与租户不能为空")
	}
	// 形态闸排在最前面：散列要花 CPU，锁要抢占，都不该为一个不成立的名字付出。
	if err := validateAccountName(username); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[username]; ok {
		return aerrors.New(iam.ErrAccountExists.Code, iam.ErrAccountExists.Message)
	}
	created := true
	if s.store != nil {
		created, err = s.store.CreateAccountIfAbsent(ctx, StoredAccount{
			Username: username, TenantID: tenantID, Hash: hash, CreatedAt: time.Now().UTC(),
		}, roles)
		if err != nil {
			return err
		}
		if !created {
			// 库说已存在而内存没有：另一进程建过。**不补内存、不覆盖**，如实拒绝。
			//
			// 不补的理由：
			// 本地这份散列是按**本次请求的口令**算的，与库里那一份不是同一个
			// 口令。补进内存就是让本进程认一个库里不存在的凭据——读写两侧从此
			// 对不上，而且对得上号的那一刻没人看得见（教训 4）。真值在库；
			// 本进程要拿到它只能走 LoadPersisted（下次装配）。
			// 覆盖语义属于 CreateAccount。
			return aerrors.New(iam.ErrAccountExists.Code, iam.ErrAccountExists.Message)
		}
	}
	s.accounts[username] = &account{Username: username, TenantID: tenantID, Hash: hash, CreatedAt: time.Now().UTC()}
	s.roles[username] = append([]string(nil), roles...)
	return nil
}

// HasAccount 该用户名是否已存在。
//
// 为什么需要这个口子：C30 的安装器要在"重复安装"时**不重置**首个管理员的
// 口令（重装是为了修别的问题，结果把自己锁在门外是最容易发生的一类破坏）。
// 而 `CreateAccount` 是**覆盖语义**——它不报"已存在"，直接覆盖散列。
// 没有这个只读判定，安装器只能靠"先试再覆盖"去猜，而猜错一次的代价
// 就是用户再也登不进去。
//
// 它只判存在性、不泄露任何账号信息（没有口令、没有角色、没有租户），
// 因此不构成一条枚举口子。
func (s *Service) HasAccount(username string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.accounts[username]
	return ok
}

// GrantRole 授予角色。
//
// 库侧按「全量重写」落：增量条目与全量重写在单行表上代价一致，
// 而全量重写让内存与库始终是同一组角色，不需要两边对账。
func (s *Service) GrantRole(ctx context.Context, subject string, role string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := appendUnique(append([]string(nil), s.roles[subject]...), role)
	tenant := ""
	if a, ok := s.accounts[subject]; ok {
		tenant = a.TenantID
	}
	if s.store != nil {
		if err := s.store.PutRoles(ctx, subject, next, tenant); err != nil {
			return err
		}
	}
	s.roles[subject] = next
	return nil
}

// GrantStructuralRole 装配期结构性角色授予。
//
// 与 `GrantRole` 的区别只在持久化：结构性角色（运行时组件读部署资产
// 凭据的 `credential_runtime`）的授权事实由**装配物自身**保证——每次
// 装配都会重授。给它落库反而制造一个可被单独改动、与装配真相脱钩的
// 副本（在库里删掉 C01 的角色既不会生效、也说不清该不该生效）；更要
// 命的是装配可能发生在未迁移的库上（`aei init` 先装配后迁移），写穿
// 语义会让装配本身死在「no such table」。因此本方法只写内存。
//
// 用户角色的授予**不走这里**：`GrantRole` 的「先库后内存」语义不变，
// 那是给人用的，失败了要让人看见。
func (s *Service) GrantStructuralRole(subject string, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles[subject] = appendUnique(append([]string(nil), s.roles[subject]...), role)
}

// Disable 停用主体。
//
// 账号不存在时是 no-op（与从前一致）；停用先落库再改内存。
func (s *Service) Disable(ctx context.Context, username string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accounts[username]
	if !ok {
		return nil
	}
	if s.store != nil {
		if err := s.store.PutDisabled(ctx, username, true, a.TenantID); err != nil {
			return err
		}
	}
	a.Disabled = true
	return nil
}

// ValidateSession 校验并读取既有会话，不轮换令牌。
// 过期、已注销或主体已停用一律按未认证处理；读取成功不改变会话 TTL。
func (s *Service) ValidateSession(_ context.Context, token string) (iam.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[token]
	if !ok || time.Now().After(st.ExpiresAt) {
		if ok {
			delete(s.sessions, token)
			s.sessGauge.Set(float64(len(s.sessions)))
		}
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, iam.ErrBadCredential.Message)
	}
	if acc, exists := s.accounts[st.Subject]; exists && acc.Disabled {
		delete(s.sessions, token)
		s.sessGauge.Set(float64(len(s.sessions)))
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, "主体已停用，会话失效")
	}
	return iam.Session{
		Subject: st.Subject, TenantID: st.TenantID, Roles: append([]string(nil), st.Roles...),
		ExpiresAt: st.ExpiresAt, Token: token,
	}, nil
}

// Authenticate 认证。外部 IdP 不可用时（IdPFailure）新认证失败并给出明确提示，
// 已有会话在 TTL 内继续有效——契约降级第 1 条。
func (s *Service) Authenticate(ctx context.Context, c iam.Credential) (iam.Session, error) {
	s.authTot.Inc()
	ctx, cancel := context.WithTimeout(ctx, iam.TimeoutAuthenticate)
	defer cancel()

	switch c.Type {
	case iam.CredLocal:
		return s.authLocal(ctx, c)
	case iam.CredAPIKey:
		return s.authAPIKey(ctx, c)
	case iam.CredOIDC:
		return s.authOIDC(ctx, c)
	case iam.CredSAML, iam.CredLDAP:
		if s.IdPFailure {
			s.authFail.Inc()
			return iam.Session{}, iam.ErrIdPUnavailable.Clone()
		}
		// SAML / LDAP 仍未接入：
		// 对接点在 6.7.1，接入后走同一 Session 结构。
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrExternalIdentity.Code,
			"该认证方式尚未接入（当前已实现 local / api_key / oidc）")
	default:
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, "未知认证方式")
	}
}

func (s *Service) authLocal(ctx context.Context, c iam.Credential) (iam.Session, error) {
	username := c.Payload["username"]
	password := c.Payload["password"]
	if username == "" || password == "" {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, "缺少用户名或口令")
	}
	s.mu.RLock()
	acc, ok := s.accounts[username]
	roles := append([]string(nil), s.roles[username]...)
	s.mu.RUnlock()
	if !ok {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, iam.ErrBadCredential.Message)
	}
	if acc.Disabled {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrDisabled.Code, iam.ErrDisabled.Message)
	}
	if !verifyPassword(acc.Hash, password) {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, iam.ErrBadCredential.Message)
	}
	now := time.Now().UTC()
	exp := now.Add(iam.DefaultSessionTTL)
	token, err := s.mintToken(username, acc.TenantID, exp)
	if err != nil {
		return iam.Session{}, err
	}
	s.mu.Lock()
	s.sessions[token] = &sessionState{Subject: username, TenantID: acc.TenantID, Roles: roles, ExpiresAt: exp}
	s.sessGauge.Set(float64(len(s.sessions)))
	s.mu.Unlock()
	return iam.Session{Subject: username, TenantID: acc.TenantID, Roles: roles, ExpiresAt: exp, Token: token}, nil
}

// authAPIKey 用一把 API 密钥换成会话。
//
// 这条路径以前是缺的：`IssueAPIKey` 会把散列存下来，却没有任何入口
// 能把它换成主体——**签发出去用不了**。开放接口网关（C16）是第一个
// 需要它的组件：外部系统拿的只能是密钥，而密钥的「签发」与「认账」
// 必须落在同一个组件里，否则吊销之后还认的那一边就是后门。
//
// 三条判定都返回同一个 `ErrBadCredential` 与同一句提示：
// 「密钥不存在」「已吊销」「已过期」对外是同一件事——都不可用。
// 分开报会让一把密钥变成可试探的探针（先问出「这把存在」）。
func (s *Service) authAPIKey(ctx context.Context, c iam.Credential) (iam.Session, error) {
	secret := strings.TrimSpace(c.Payload["api_key"])
	if secret == "" {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, "缺少 API 密钥")
	}
	sum := sha256.Sum256([]byte(secret))
	now := time.Now().UTC()

	s.mu.RLock()
	var subject, tenantID string
	var roles []string
	found := false
	for _, k := range s.keys {
		if k == nil || k.Revoked || now.After(k.ExpiresAt) {
			continue
		}
		// 常量时间比较：提前按前缀返回，等于把密钥变成可逐字节试探的
		if subtle.ConstantTimeCompare(k.SecretHash, sum[:]) == 1 {
			subject, tenantID = k.Subject, k.TenantID
			roles = append([]string(nil), s.roles[subject]...)
			found = true
			break
		}
	}
	s.mu.RUnlock()
	if !found {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, iam.ErrBadCredential.Message)
	}

	exp := now.Add(iam.DefaultSessionTTL)
	token, err := s.mintToken(subject, tenantID, exp)
	if err != nil {
		return iam.Session{}, err
	}
	s.mu.Lock()
	s.sessions[token] = &sessionState{Subject: subject, TenantID: tenantID, Roles: roles, ExpiresAt: exp}
	s.sessGauge.Set(float64(len(s.sessions)))
	s.mu.Unlock()
	return iam.Session{Subject: subject, TenantID: tenantID, Roles: roles, ExpiresAt: exp, Token: token}, nil
}

// authOIDC 用一枚 IdP 签发的 ID Token 换本地会话。
//
// 形态是 **ID Token 提交**（见 impl/oidc 包头）：调用方从 IdP 拿到 token
// 后经 Payload["id_token"] 原样提交，这里做「验签 → 映射 → 签发」。
// 映射是**预配**的（SubjectMap：IdP sub → 本地账号），不自动建号——
// 自动建号会把「谁能进来」交给 IdP 侧注册策略，而角色与租户（授权面）
// 没人批过。四条失败路径分开可观测，但对外语义统一收在 ErrExternalIdentity：
//
//	未配置 / 缺 token / 验签不过 / 未映射 / 账号不存在 → 身份被拒
//	IdP 拉不到 JWKS 且无缓存 → ErrIdPUnavailable（可重试）
//	映射指向的账号已停用 → ErrDisabled（与本地口令登录同一口径）
func (s *Service) authOIDC(ctx context.Context, c iam.Credential) (iam.Session, error) {
	if s.oidcVer == nil {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrExternalIdentity.Code,
			"OIDC 未配置（config/oidc.json 不存在）；本地账号登录可用")
	}
	if s.IdPFailure {
		s.authFail.Inc()
		return iam.Session{}, iam.ErrIdPUnavailable.Clone()
	}
	token := strings.TrimSpace(c.Payload["id_token"])
	if token == "" {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrExternalIdentity.Code, "缺少 id_token")
	}
	claims, err := s.oidcVer.Verify(ctx, token)
	if err != nil {
		s.authFail.Inc()
		return iam.Session{}, err
	}
	// 验签过了才谈映射：映射读取与账号存在性在同一把读锁里取，
	// 停用判定用快照——不存在「读到映射后账号被并发删除」之外的第二种分叉。
	s.mu.RLock()
	local, mapped := s.oidcVer.Config().SubjectMap[claims.Sub]
	acc, exists := s.accounts[local]
	roles := append([]string(nil), s.roles[local]...)
	s.mu.RUnlock()
	if !mapped {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrExternalIdentity.Code, "外部身份未映射到本地账号")
	}
	if !exists {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrExternalIdentity.Code,
			"映射指向的本地账号不存在")
	}
	if acc.Disabled {
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrDisabled.Code, iam.ErrDisabled.Message)
	}
	now := time.Now().UTC()
	exp := now.Add(iam.DefaultSessionTTL)
	minted, err := s.mintToken(local, acc.TenantID, exp)
	if err != nil {
		return iam.Session{}, err
	}
	s.mu.Lock()
	s.sessions[minted] = &sessionState{Subject: local, TenantID: acc.TenantID, Roles: roles, ExpiresAt: exp}
	s.sessGauge.Set(float64(len(s.sessions)))
	s.mu.Unlock()
	return iam.Session{Subject: local, TenantID: acc.TenantID, Roles: roles, ExpiresAt: exp, Token: minted}, nil
}

// Authorize 授权判定。**判定失败即拒绝**，绝不因策略缺失或异常而放行。
func (s *Service) Authorize(ctx context.Context, req iam.AuthorizeRequest) (iam.Decision, error) {
	start := time.Now()
	decision, err := s.authorize(req)
	s.authzLat.Observe(float64(time.Since(start).Microseconds()) / 1000.0)
	if !decision.Allowed {
		s.denyTot.Inc()
	}
	if err != nil {
		return decision, err
	}
	return decision, nil
}

func (s *Service) authorize(req iam.AuthorizeRequest) (iam.Decision, error) {
	if req.Subject == "" || req.Action == "" || req.Resource == "" {
		return denied("iam:missing-input", "授权请求缺少 subject/action/resource"),
			aerrors.New(iam.ErrDenied.Code, "授权请求缺少必填项")
	}
	if req.Ctx.TenantID == "" {
		return denied("iam:missing-tenant", "缺少 tenant_id"),
			aerrors.New(iam.ErrDenied.Code, "缺少 tenant_id")
	}
	s.mu.RLock()
	roles := append([]string(nil), s.roles[req.Subject]...)
	policies := append([]Policy(nil), s.policies...)
	s.mu.RUnlock()

	// 四类必检操作：先过 deny 基线，必须有显式 allow 才能放行。
	mustCheck := isMustCheck(req)
	// ① 必检项：只有"显式授权"才能放行。契约要求四类必检项在策略中不可被绕过，
	// 因此通用业务角色的泛化 allow 不足以放行，否则 deny 基线会被顺序靠前的 allow 吃掉（fail-open）。
	if mustCheck {
		for _, p := range policies {
			if p.Effect != "allow" || !matchPolicy(p, req, roles) {
				continue
			}
			if explicitForMustCheck(p, req) {
				return iam.Decision{Allowed: true, PolicyID: p.ID}, nil
			}
		}
	}
	// ② deny 顺序无关地优先：先扫一遍全部命中策略，任何显式 deny 都不可被 allow 覆盖。
	allowed := false
	policyID := "iam:default-deny"
	for _, p := range policies {
		if !matchPolicy(p, req, roles) {
			continue
		}
		if p.Effect == "allow" {
			if !allowed {
				allowed = true
				policyID = p.ID
			}
			continue
		}
		return denied(p.ID, "命中拒绝策略"), aerrors.New(iam.ErrDenied.Code, iam.ErrDenied.Message).
			WithDetail("policy", p.ID).WithDetail("action", string(req.Action))
	}
	if !allowed {
		if mustCheck {
			return denied(policyID, "四类必检操作缺少显式授权，一律拒绝"),
				aerrors.New(iam.ErrDenied.Code, "必检操作未获显式授权").WithDetail("action", string(req.Action))
		}
		return denied(policyID, "默认拒绝"), aerrors.New(iam.ErrDenied.Code, iam.ErrDenied.Message)
	}
	return iam.Decision{Allowed: true, PolicyID: policyID}, nil
}

// explicitForMustCheck 判定一条 allow 策略是否构成对必检操作的**显式授权**。
//
// 契约：四类必检项"在策略中不可被绕过"。因此只有两类策略算显式授权：
//  1. 不限动作的管理员级授权（Actions 为空）——例如 tenant_admin / security_admin；
//  2. 针对该必检场景**专门声明**的授权——显式限定资源前缀或通道。
//
// 通用业务角色（如 operator 的 read/create/write）属泛化授权，不足以放行必检操作。
func explicitForMustCheck(p Policy, req iam.AuthorizeRequest) bool {
	if len(p.Actions) == 0 {
		return true
	}
	if !containsAction(p.Actions, req.Action) {
		return false
	}
	return p.ResourcePrefix != "" || p.Channel != ""
}

// IssueAPIKey 签发 API 密钥。Secret 仅此一次返回。
func (s *Service) IssueAPIKey(ctx context.Context, req iam.APIKeyRequest) (iam.APIKey, error) {
	if req.Subject == "" || len(req.Scopes) == 0 {
		return iam.APIKey{}, aerrors.New(iam.ErrBadCredential.Code, "缺少 subject 或 scopes")
	}
	ttl := req.TTL
	if ttl <= 0 {
		ttl = 90 * 24 * time.Hour
	}
	keyID := ids.NewV7().String()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return iam.APIKey{}, aerrors.Wrap(iam.ErrBadCredential.Code, "随机数不可用", err)
	}
	secret := "aei_sk_" + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(secret))
	// 主体与租户在**签发时**就固定在密钥上：校验时不再去别处查一遍，
	// 两份映射不同步的那天，一把已吊销的密钥会在另一份里继续有效
	tenantID := ""
	s.mu.Lock()
	if acc, ok := s.accounts[req.Subject]; ok {
		tenantID = acc.TenantID
	}
	st := &apiKeyState{KeyID: keyID, SecretHash: sum[:], Scopes: req.Scopes,
		ExpiresAt: time.Now().Add(ttl).UTC(), Subject: req.Subject, TenantID: tenantID}
	// 写穿：**先库后内存**——库写失败时返回错误、
	// 内存不动，绝不允许「内存说签发了、库里没有」：那种状态比不落库更难查，
	// 重启后密钥凭空消失，接入方拿着打印过一次的密钥换来恒 401。
	if s.keyStore != nil {
		if err := s.keyStore.PutAPIKey(ctx, StoredAPIKey{
			KeyID: st.KeyID, Subject: st.Subject, TenantID: st.TenantID,
			SecretHash: hex.EncodeToString(st.SecretHash), Scopes: st.Scopes,
			ExpiresAt: st.ExpiresAt, Revoked: st.Revoked,
		}); err != nil {
			s.mu.Unlock()
			return iam.APIKey{}, aerrors.Wrap(iam.ErrBadCredential.Code, "密钥落库失败", err)
		}
	}
	s.keys[keyID] = st
	s.mu.Unlock()
	return iam.APIKey{KeyID: keyID, Secret: secret, Scopes: req.Scopes, ExpiresAt: st.ExpiresAt}, nil
}

// Revoke 吊销令牌或密钥。
func (s *Service) Revoke(ctx context.Context, tokenOrKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, tokenOrKey)
	for id, k := range s.keys {
		if id == tokenOrKey {
			// 吊销是长效凭据的终态：只改内存不落库的话，
			// 重启后这把密钥会带着 Revoked=false 回来——吊销必须活过重启，
			// 否则「已吊销」只是一个进程内的说法。
			k.Revoked = true
			if s.keyStore != nil {
				if err := s.keyStore.PutAPIKey(ctx, StoredAPIKey{
					KeyID: k.KeyID, Subject: k.Subject, TenantID: k.TenantID,
					SecretHash: hex.EncodeToString(k.SecretHash), Scopes: k.Scopes,
					ExpiresAt: k.ExpiresAt, Revoked: true,
				}); err != nil {
					// 回滚内存位：落库失败时吊销不生效——「内存说吊了、库说没吊」
					// 的分叉比这次调用失败本身危险得多（重启即复活）。
					k.Revoked = false
					return aerrors.Wrap(iam.ErrBadCredential.Code, "吊销落库失败", err)
				}
			}
		}
	}
	s.sessGauge.Set(float64(len(s.sessions)))
	return nil
}

// APIKeyView API 密钥的管理视图（给 CLI / 控制台列出用，不含散列）。
type APIKeyView struct {
	KeyID     string
	Subject   string
	TenantID  string
	Scopes    []iam.Scope
	ExpiresAt time.Time
	Revoked   bool
}

// ListAPIKeys 列出全部密钥（含已吊销与已过期——「有哪些」是管理视图，
// 「还能不能用」是校验的事，两问不混）。
func (s *Service) ListAPIKeys() []APIKeyView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]APIKeyView, 0, len(s.keys))
	for _, k := range s.keys {
		scopes := append([]iam.Scope(nil), k.Scopes...)
		out = append(out, APIKeyView{
			KeyID: k.KeyID, Subject: k.Subject, TenantID: k.TenantID,
			Scopes: scopes, ExpiresAt: k.ExpiresAt, Revoked: k.Revoked,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KeyID < out[j].KeyID })
	return out
}

// Refresh 刷新会话。过期令牌一律拒绝（不做宽限放行）。
func (s *Service) Refresh(ctx context.Context, token string) (iam.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[token]
	if !ok || time.Now().After(st.ExpiresAt) {
		delete(s.sessions, token)
		s.authFail.Inc()
		return iam.Session{}, aerrors.New(iam.ErrBadCredential.Code, iam.ErrBadCredential.Message)
	}
	exp := time.Now().Add(iam.DefaultSessionTTL).UTC()
	st.ExpiresAt = exp
	newToken, err := s.mintToken(st.Subject, st.TenantID, exp)
	if err != nil {
		return iam.Session{}, err
	}
	delete(s.sessions, token)
	s.sessions[newToken] = st
	s.sessGauge.Set(float64(len(s.sessions)))
	return iam.Session{Subject: st.Subject, TenantID: st.TenantID, Roles: st.Roles,
		ExpiresAt: exp, Token: newToken}, nil
}

// Health 三态：IdP 不可用为 degraded（已有会话仍有效）；其余 healthy。
//
// store 一行把持久化状态说出来：装配期注入了持久化端口却没有落库成功，
// 是「配了却不生效」的形状——健康态里看得见，才不用等管理员 401 才发现。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	sessions := len(s.sessions)
	accounts := len(s.accounts)
	s.mu.RUnlock()
	detail := "accounts=" + itoa(accounts) + " sessions=" + itoa(sessions)
	if s.store != nil {
		detail += " persisted"
	} else {
		detail += " memory-only"
	}
	checks := []health.Check{
		{Name: "store", Status: health.Healthy, Detail: detail},
		{Name: "idp", Status: health.Healthy},
	}
	if s.oidcVer != nil {
		cfg := s.oidcVer.Config()
		checks[1] = health.Check{Name: "idp", Status: health.Healthy,
			Detail: "oidc 配置就绪（issuer=" + cfg.Issuer + "，映射 " + itoa(len(cfg.SubjectMap)) + " 条）"}
	} else {
		checks[1] = health.Check{Name: "idp", Status: health.Healthy, Detail: "oidc 未配置（本地账号可用）"}
	}
	if s.IdPFailure {
		checks[1] = health.Check{Name: "idp", Status: health.Degraded,
			Detail: "外部身份提供方不可用；已有会话在 TTL 内继续有效，新认证失败"}
	}
	return health.Aggregate("C26", checks...)
}

// ---------- 内部 ----------

func (s *Service) mintToken(subject, tenantID string, exp time.Time) (string, error) {
	payload, err := json.Marshal(map[string]any{
		"sub": subject, "tid": tenantID, "exp": exp.Unix(), "jti": ids.NewV7().String(),
	})
	if err != nil {
		return "", aerrors.Wrap(iam.ErrBadCredential.Code, "令牌载荷序列化失败", err)
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, s.signKey)
	mac.Write([]byte(body))
	return body + "." + hex.EncodeToString(mac.Sum(nil)), nil
}

func (s *Service) verifyToken(token string) (sessionState, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return sessionState{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return sessionState{}, false
	}
	mac := hmac.New(sha256.New, s.signKey)
	mac.Write([]byte(parts[0]))
	expect := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(expect), []byte(parts[1])) != 1 {
		return sessionState{}, false
	}
	var claims struct {
		Sub string `json:"sub"`
		Tid string `json:"tid"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return sessionState{}, false
	}
	if time.Now().Unix() > claims.Exp {
		return sessionState{}, false
	}
	return sessionState{Subject: claims.Sub, TenantID: claims.Tid, ExpiresAt: time.Unix(claims.Exp, 0)}, true
}

func matchPolicy(p Policy, req iam.AuthorizeRequest, roles []string) bool {
	if p.ResourcePrefix != "" && !strings.HasPrefix(req.Resource, p.ResourcePrefix) {
		return false
	}
	if len(p.Actions) > 0 && !containsAction(p.Actions, req.Action) {
		return false
	}
	if p.Channel != "" && req.Ctx.Channel != p.Channel {
		return false
	}
	if len(p.Roles) == 0 {
		return true
	}
	for _, want := range p.Roles {
		for _, have := range roles {
			if want == have {
				return true
			}
		}
	}
	return false
}

func isMustCheck(req iam.AuthorizeRequest) bool {
	for _, a := range iam.MustCheckAction {
		if a == req.Action {
			if a == iam.ActionRead && !strings.HasPrefix(req.Resource, "vault://") {
				continue
			}
			return true
		}
	}
	return false
}

func containsAction(list []iam.Action, a iam.Action) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// Argon2id 参数（OWASP 建议量级）：19MiB 内存、2 轮、并行度 1。
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32
)

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", aerrors.Wrap(iam.ErrBadCredential.Code, "随机数不可用", err)
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return "argon2id$" + itoa(argonTime) + "$" + itoa(argonMemory) + "$" + itoa(argonThreads) + "$" +
		base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(key), nil
}

func verifyPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "argon2id" {
		return false
	}
	t, m, th := atoi(parts[1]), atoi(parts[2]), atoi(parts[3])
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, uint32(t), uint32(m), uint8(th), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func denied(policyID, reason string) iam.Decision {
	return iam.Decision{Allowed: false, Reason: reason, PolicyID: policyID}
}

// ErrNoSigningKey 供装配层识别签名密钥缺失。
var ErrNoSigningKey = errors.New("iam: 缺少令牌签名密钥")

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
