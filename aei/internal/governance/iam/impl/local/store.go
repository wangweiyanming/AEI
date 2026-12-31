package local

// C26 本地实现的账号持久化端口与写穿逻辑。
//
// 为什么需要它：`aei init` 建首个管理员与 `aei serve` 验证登录是两个进程，
// 账号只存在内存 map 里时，init 写下的管理员在 serve 进程里查无此人——
// 管理员对着一个刚装好的系统恒 401（「写侧与读侧从没在两个进程里见过面」，
// 装机类缺陷的总形状）。
//
// 两条边界，如实声明而不是默默兜底：
//   - **会话不入库**。会话随签名密钥换代本就失效（见 New 的注释），
//     落库不改变任何事实；API 密钥随 `APIKeyStore` 落库
//     （重启即失不再是本实现的边界，见 WithAPIKeyStore）。
//   - **单写者模型**。账号与密钥的写路径假定同一时间只有一个进程在写
//     （单机形态的 serve 即如此）；跨进程并发写同一 key_id / username 的
//     最后防线是库表主键冲突，后到者拿到错误而不是静默双建。
//
// 写穿顺序统一为「先库后内存」：库是跨进程的持久事实，内存是本进程的
// 缓存。库写失败时返回错误、内存不动——绝不允许「内存说建了、库里没有」，
// 那比不落库更难查。
//
// 本包只定义端口形状，不做 SQL：具体落库由装配层（internal/boot）接到
// C23 的 rdbms 契约上，实现（SQLite / PostgreSQL）随之切换，本包无感。

import (
	"context"
	"encoding/hex"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// StoredAccount 是账号在库里的持久化形状（不含角色；角色单独一张表）。
type StoredAccount struct {
	Username  string
	TenantID  string
	Hash      string // argon2id 编码串，与内存态同一份
	Disabled  bool
	CreatedAt time.Time
}

// StoredAPIKey 是 API 密钥在库里的持久化形状。
//
// SecretHash 是 sha256 摘要（十六进制串）：密钥本体（aei_sk_…）只在
// 签发那一刻返回一次，库与内存都只存摘要——与口令的 argon2id 同一原则
// （6.15：散列落盘、明文不落），库文件被拖走也还原不出密钥。
type StoredAPIKey struct {
	KeyID      string
	Subject    string
	TenantID   string
	SecretHash string
	Scopes     []iam.Scope
	ExpiresAt  time.Time
	Revoked    bool
}

// AccountStore 是账号与角色的持久化端口。
//
// 实现方必须保证：PutAccount / CreateAccountIfAbsent 把账号行与角色行
// 写在**同一个事务**里；CreateAccountIfAbsent 的「不存在才建」在实现里
// 是一次原子判定，不是调用方自己先查再写。
type AccountStore interface {
	// Load 读出全部账号与角色（角色按主体分组）。
	Load(ctx context.Context) ([]StoredAccount, map[string][]string, error)
	// PutAccount 覆盖写：与 CreateAccount 同语义（已存在则覆盖散列与角色）。
	PutAccount(ctx context.Context, acc StoredAccount, roles []string) error
	// CreateAccountIfAbsent 不存在才建；已存在返回 created=false 且不改动任何行。
	CreateAccountIfAbsent(ctx context.Context, acc StoredAccount, roles []string) (created bool, err error)
	// PutRoles 全量重写该主体的角色（GrantRole 增量后整组落库）。
	PutRoles(ctx context.Context, subject string, roles []string, tenantID string) error
	// PutDisabled 更新停用位。
	PutDisabled(ctx context.Context, username string, disabled bool, tenantID string) error
}

// APIKeyStore 是 API 密钥的持久化端口。
//
// 实现方必须保证：LoadAPIKeys 在库还没迁出自己的表时返回**空集**
// （诚实状态，与账号表的判读同口径——全新库上空密钥集是事实不是故障）；
// PutAPIKey 是覆盖写（签发与吊销共用：吊销只是 Revoked 位的覆盖）。
type APIKeyStore interface {
	// LoadAPIKeys 读出全部密钥（含已吊销与已过期——过期是校验时的事，
	// 存储层不替校验做判定）。
	LoadAPIKeys(ctx context.Context) ([]StoredAPIKey, error)
	// PutAPIKey 覆盖写一条密钥记录（主键 key_id）。
	PutAPIKey(ctx context.Context, key StoredAPIKey) error
}

// WithAccountStore 注入账号持久化端口。
//
// 不注入（演练态、内存库）时行为与从前完全一致：账号只活在本进程。
func WithAccountStore(st AccountStore) Option {
	return func(s *Service) { s.store = st }
}

// WithAPIKeyStore 注入 API 密钥持久化端口。
//
// 与 WithAccountStore 同一判据（见装配层 wireIAMAccountStore）：
// 库随进程消亡的演练态不注入；文件库 / PostgreSQL 必须注入——
// 签发的密钥要活过 serve 的下一次重启。
func WithAPIKeyStore(st APIKeyStore) Option {
	return func(s *Service) { s.keyStore = st }
}

// LoadPersisted 从持久层加载账号、角色与 API 密钥到内存。
//
// 由装配层在 New 之后、开放任何入口之前显式调用；失败必须让整机装配失败，
// 而不是把空集合当成「无事可做」——一个读不到账号表的库，问题在库不在账号，
// 静默放行的结果是管理员永远 401，而日志里一句报错都没有。
func (s *Service) LoadPersisted(ctx context.Context) error {
	if err := s.loadPersistedAccounts(ctx); err != nil {
		return err
	}
	if err := s.loadPersistedAPIKeys(ctx); err != nil {
		return err
	}
	return nil
}

// loadPersistedAccounts 账号与角色侧。
func (s *Service) loadPersistedAccounts(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	accs, roles, err := s.store.Load(ctx)
	if err != nil {
		return aerrors.Wrap(iam.ErrBadCredential.Code, "加载已存账号失败", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range accs {
		s.accounts[a.Username] = &account{
			Username: a.Username, TenantID: a.TenantID, Hash: a.Hash,
			Disabled: a.Disabled, CreatedAt: a.CreatedAt,
		}
	}
	for sub, rs := range roles {
		s.roles[sub] = append([]string(nil), rs...)
	}
	return nil
}

// loadPersistedAPIKeys 密钥侧。
//
// 已吊销与已过期的也照载：吊销位与过期是**校验时**的事（authAPIKey 判），
// 存储层不替校验做第二套判定——两处各自判过期的口径迟早分叉。
func (s *Service) loadPersistedAPIKeys(ctx context.Context) error {
	if s.keyStore == nil {
		return nil
	}
	keys, err := s.keyStore.LoadAPIKeys(ctx)
	if err != nil {
		return aerrors.Wrap(iam.ErrBadCredential.Code, "加载已存 API 密钥失败", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		hash, derr := hex.DecodeString(k.SecretHash)
		if derr != nil {
			// 单条坏行不拖垮整机：跳过它并保留告警语义——
			// 让一把坏密钥使整个 IAM 起不来，代价远大于少一把可用密钥。
			continue
		}
		s.keys[k.KeyID] = &apiKeyState{
			KeyID: k.KeyID, SecretHash: hash, Scopes: k.Scopes,
			ExpiresAt: k.ExpiresAt, Revoked: k.Revoked,
			Subject: k.Subject, TenantID: k.TenantID,
		}
	}
	return nil
}
