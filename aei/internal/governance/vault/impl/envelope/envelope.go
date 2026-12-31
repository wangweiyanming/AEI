// Package envelope 是 C20 的本地信封加密实现。
//
// 信封加密格式（契约 v1 冻结）：
//
//	主密钥（来自环境变量 / 本地密钥文件 / 云 KMS）
//	  └── 每条凭据随机生成 32 字节数据密钥 DK
//	        ├── DK 经主密钥用 AES-256-GCM 加密后随密文存放
//	        └── 明文凭据用 DK 经 AES-256-GCM 加密
//
// 两条契约语义在此落地：
//  1. 后端不可用时解析失败并**阻断依赖它的操作**，绝不降级为明文、空凭据或默认值
//  2. 轮换不可自动重试——须人工确认后重发（本实现不提供任何自动重试路径）
//
// 规模化形态把主密钥源换成 OpenBao / 云 KMS 即可，信封格式不变。
package envelope

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	vault "github.com/aei/aei/internal/governance/vault/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// AuditEvent 一次凭据操作的审计事件。
//
// idemEntry 幂等台账条目：幂等键必须绑定
// 「写到哪、写了什么」——只记版本号判不出「同键换内容」。
type idemEntry struct {
	version string
	ref     string
	sum     [sha256.Size]byte
}

// rotateSum 轮换请求的内容指纹：目标 ref + 策略 + 宽限期——
// 同键重放必须与原请求逐项一致，任何一项不同都是「换内容」。
func rotateSum(req vault.RotateRequest) [sha256.Size]byte {
	return sha256.Sum256([]byte(req.Ref + "\x00" + string(req.Strategy) +
		"\x00" + strconv.FormatInt(int64(req.GracePeriod), 10)))
}

// Actor 与 TenantID 必须由调用处带出来：之前回调只有 action/ref/denied，
// 审计里「谁读了这把凭据」永远记成 C20 自己——审计要回答的恰恰是别人。
type AuditEvent struct {
	Action   string // resolve / rotate / revoke
	Ref      string // 凭据路径（已去掉 vault:// 前缀）
	Actor    string // 判定主体（真发起者；空表示实现自身，如 Rotate）
	TenantID string
	Denied   bool
}

// Vault 本地信封加密凭据库。
type Vault struct {
	mu     sync.RWMutex
	master []byte
	items  map[string]*item
	acl    map[string][]string // ref 前缀 -> 允许访问的组件编号
	idem   map[string]idemEntry
	authz  vault.Authorizer

	// store 凭据台账持久化端口；nil = 纯内存演练态。
	// 注入后先库后内存：库写不进去即失败——凭据是管理动作，不套 WAL 降级。
	store vault.Store

	// BackendFailure 模拟后端 KMS / OpenBao 不可用，用于验证"阻断而非降级"。
	BackendFailure bool
	// Auditor 可选：把解析与轮换计入 C21 审计（运行期交互）。
	Auditor func(ctx context.Context, ev AuditEvent)

	reg        metrics.Registry
	resolveTot metrics.Counter
	deniedTot  metrics.Counter
	rotateTot  metrics.Counter
	renewTot   metrics.Counter
	leaseGauge metrics.Gauge
}

type item struct {
	ref        string
	wrappedDK  []byte
	nonceDK    []byte
	ciphertext []byte
	nonceVal   []byte
	version    string
	metadata   map[string]string
	leaseUntil time.Time
	leaseTTL   time.Duration // 租约窗口：到期续租按它重开；零值回默认
	revoked    bool
	prev       *item // graceful 轮换期内的旧版本
}

// Option 配置凭据库。
type Option func(*Vault)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(v *Vault) { v.reg = r } }

// WithAuditor 注入审计回调。
func WithAuditor(fn func(ctx context.Context, ev AuditEvent)) Option {
	return func(v *Vault) { v.Auditor = fn }
}

// WithAuthorizer 注入凭据读取授权。
//
// **不注入不等于放行**：`Resolve` 会报 `VLT-403-005`。凭据读取是四类
// 必检操作之一（read + vault://），deny 基线匹配所有人——装配位漏了时
// 按拒绝处理，绝不按「没人拦就是可以读」放行
func WithAuthorizer(a vault.Authorizer) Option { return func(v *Vault) { v.authz = a } }

// WithStore 注入凭据台账持久化端口。
// 注入后先库后内存：库写不进去即失败；启动时须调 Load 重建
// 凭据与幂等台账。
func WithStore(st vault.Store) Option { return func(v *Vault) { v.store = st } }

// Load 从台账重建内存态（启动装配时调用；先于任何凭据操作）。
//
// 恢复失败即装配失败——半截凭据台账比空台账更危险：Resolve 对漏掉的
// 凭据一律回「ref 不存在」，调用方无从知道那是台账缺了一半。
// 未注入端口时无事可做。
func (v *Vault) Load(ctx context.Context) error {
	if v.store == nil {
		return nil
	}
	creds, err := v.store.LoadCredentials(ctx)
	if err != nil {
		return err
	}
	idem, err := v.store.LoadIdempotency(ctx)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, c := range creds {
		v.items[c.Ref] = storedToItem(c)
	}
	v.idem = make(map[string]idemEntry, len(idem))
	for k, e := range idem {
		sum, err := hex.DecodeString(e.Sum)
		if err != nil || len(sum) != sha256.Size {
			continue // 指纹坏行跳过：一条坏幂等台账的代价是少一次幂等命中
		}
		var s [sha256.Size]byte
		copy(s[:], sum)
		v.idem[k] = idemEntry{version: e.Version, ref: e.Ref, sum: s}
	}
	return nil
}

// storedToItem 落库条目还原成内存 item（Prev 递归）。
func storedToItem(c vault.StoredCredential) *item {
	it := &item{
		ref: c.Ref, wrappedDK: append([]byte(nil), c.WrappedDK...),
		nonceDK:    append([]byte(nil), c.NonceDK...),
		ciphertext: append([]byte(nil), c.Ciphertext...),
		nonceVal:   append([]byte(nil), c.NonceVal...),
		version:    c.Version, metadata: c.Metadata,
		leaseUntil: c.LeaseUntil, leaseTTL: c.LeaseTTL, revoked: c.Revoked,
	}
	if c.Prev != nil {
		prev := storedToItem(*c.Prev)
		it.prev = prev
	}
	return it
}

// toItem 落库条目视图（Prev 递归）。
func (it *item) toItem() vault.StoredCredential {
	c := vault.StoredCredential{
		Ref: it.ref, WrappedDK: append([]byte(nil), it.wrappedDK...),
		NonceDK:    append([]byte(nil), it.nonceDK...),
		Ciphertext: append([]byte(nil), it.ciphertext...),
		NonceVal:   append([]byte(nil), it.nonceVal...),
		Version:    it.version, Metadata: it.metadata,
		LeaseUntil: it.leaseUntil, LeaseTTL: it.leaseTTL, Revoked: it.revoked,
	}
	if it.prev != nil {
		prev := it.prev.toItem()
		c.Prev = &prev
	}
	return c
}

// New 用主密钥创建凭据库。key 长度必须是 32 字节（AES-256）。
func New(key []byte, opts ...Option) (*Vault, error) {
	if len(key) != 32 {
		return nil, errors.New("envelope: 主密钥必须为 32 字节")
	}
	v := &Vault{
		master: append([]byte(nil), key...),
		items:  map[string]*item{},
		acl:    map[string][]string{},
		idem:   map[string]idemEntry{},
		reg:    metrics.NewMem(),
	}
	for _, o := range opts {
		o(v)
	}
	v.resolveTot = v.reg.Counter(vault.MetricResolveTotal)
	v.deniedTot = v.reg.Counter(vault.MetricResolveDenied)
	v.rotateTot = v.reg.Counter(vault.MetricRotateTotal)
	v.renewTot = v.reg.Counter(vault.MetricLeaseRenewTotal)
	v.leaseGauge = v.reg.Gauge(vault.MetricLeaseActive)
	return v, nil
}

// NewFromEnv 从环境变量 AEI_MASTER_KEY（hex，64 字符）读取主密钥。
func NewFromEnv(opts ...Option) (*Vault, error) {
	raw := os.Getenv("AEI_MASTER_KEY")
	if raw == "" {
		return nil, errors.New("envelope: 环境变量 AEI_MASTER_KEY 未设置")
	}
	key, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, errors.New("envelope: AEI_MASTER_KEY 必须为 hex 编码的 32 字节密钥")
	}
	return New(key, opts...)
}

// Grant 授权某组件访问某路径前缀。未授权一律 VLT-403-002。
func (v *Vault) Grant(prefix string, components ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.acl[prefix] = append(v.acl[prefix], components...)
}

// Store 写入凭据。需幂等键；不自动重试。
func (v *Vault) Store(ctx context.Context, req vault.StoreRequest) (string, error) {
	if !strings.HasPrefix(req.Ref, vault.RefPrefix) {
		return "", aerrors.New(vault.ErrNotFound.Code, "ref 必须以 "+vault.RefPrefix+" 开头")
	}
	if len(req.Value) == 0 {
		return "", aerrors.New(vault.ErrNotFound.Code, "凭据内容不能为空")
	}
	if req.IdempotencyKey == "" {
		return "", aerrors.New(vault.ErrNotFound.Code, "Store 必须携带幂等键（契约：不自动重试）")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.idem[req.IdempotencyKey]; ok {
		// 幂等键必须绑定内容：同键同内容重放；
		// 同键换内容只能报冲突——静默返回旧版本会让调用方以为新内容已生效。
		if e.ref == req.Ref && e.sum == sha256.Sum256(req.Value) {
			return e.version, nil // 幂等命中
		}
		return "", aerrors.New(vault.ErrIdemConflict.Code,
			"幂等键 "+req.IdempotencyKey+" 已用于内容不同的写入（原写入 "+e.ref+"），"+
				"同键同内容才可重放")
	}
	dk := make([]byte, 32)
	if _, err := rand.Read(dk); err != nil {
		return "", aerrors.Wrap(vault.ErrBackendUnavailable.Code, "随机数不可用", err)
	}
	wrapped, nonceDK, err := seal(v.master, dk)
	if err != nil {
		return "", err
	}
	ct, nonceVal, err := seal(dk, req.Value)
	if err != nil {
		return "", err
	}
	lease := vault.DefaultLease
	if req.TTL > 0 {
		lease = req.TTL
	}
	version := ids.NewV7().String()
	it := &item{
		ref: req.Ref, wrappedDK: wrapped, nonceDK: nonceDK,
		ciphertext: ct, nonceVal: nonceVal,
		version: version, metadata: req.Metadata,
		leaseUntil: time.Now().Add(lease).UTC(), leaseTTL: lease,
	}
	// 先库后内存：库写不进去即失败——静默成功的
	// 凭据只活到下一次重启，「配了没生效」比这次失败更难查。凭据行先落、
	// 幂等台账后落：凭据落了而幂等没落是「孤儿凭据」（同键重发会以新
	// 凭据覆盖同 ref，安全）；反过来则会让重放命中一个不存在的版本。
	sum := sha256.Sum256(req.Value)
	if v.store != nil {
		if err := v.store.UpsertCredential(ctx, it.toItem()); err != nil {
			return "", aerrors.Wrap(vault.ErrBackendUnavailable.Code, "凭据台账写入失败", err)
		}
		if err := v.store.SaveIdempotency(ctx, req.IdempotencyKey, vault.IdempotencyEntry{
			Version: version, Ref: req.Ref,
			Sum: hex.EncodeToString(sum[:]),
		}); err != nil {
			return "", aerrors.Wrap(vault.ErrBackendUnavailable.Code, "凭据幂等台账写入失败", err)
		}
	}
	v.items[req.Ref] = it
	v.idem[req.IdempotencyKey] = idemEntry{version: version, ref: req.Ref,
		sum: sum}
	return version, nil
}

// Resolve 解析凭据。
//
// 契约：**后端不可用时解析失败并阻断依赖它的操作**，绝不降级为明文、空凭据或默认值。
// 已租用的凭据在 TTL 内继续可用。
func (v *Vault) Resolve(ctx context.Context, req vault.ResolveRequest) (vault.Handle, error) {
	v.resolveTot.Inc()
	if req.Caller == "" || req.Subject == "" {
		v.deniedTot.Inc()
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.New(vault.ErrUnauthenticated.Code, vault.ErrUnauthenticated.Message)
	}
	if !strings.HasPrefix(req.Ref, vault.RefPrefix) {
		v.deniedTot.Inc()
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.New(vault.ErrNotFound.Code, "ref 格式非法")
	}
	// 主体授权。
	//
	// 与下面的前缀 ACL 是**两个维度**：C26 判「这个主体有没有读凭据的
	// 资格」（deny 基线匹配所有人，运行时组件靠显式策略放行），
	// ACL 判「这类组件能不能碰这条路径」。以前者替代后者会让任何拿到
	// 显式授权的主体横读所有路径；以后者替代前者则回到「组件编号说了算」
	// ——那是本条缺陷本身
	if err := v.authorizeResolve(ctx, req); err != nil {
		v.deniedTot.Inc()
		return vault.Handle{}, err
	}
	if !v.authorized(req.Ref, req.Caller) {
		v.deniedTot.Inc()
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.New(vault.ErrDenied.Code, vault.ErrDenied.Message).
			WithDetail("caller", req.Caller).WithDetail("ref_path", pathOnly(req.Ref))
	}
	v.mu.Lock()
	it, ok := v.items[req.Ref]
	backendDown := v.BackendFailure
	leaseUntil := time.Time{}
	if ok {
		leaseUntil = it.leaseUntil
	}
	v.mu.Unlock()
	if !ok || it.revoked {
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.New(vault.ErrNotFound.Code, vault.ErrNotFound.Message)
	}
	if backendDown {
		// 后端不可用：阻断，绝不降级。
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.New(vault.ErrBackendUnavailable.Code, vault.ErrBackendUnavailable.Message).
			WithDetail("ref_path", pathOnly(req.Ref))
	}
	dk, err := open(v.master, it.wrappedDK, it.nonceDK)
	if err != nil {
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.Wrap(vault.ErrBackendUnavailable.Code, "数据密钥解封失败", err)
	}
	plain, err := open(dk, it.ciphertext, it.nonceVal)
	if err != nil {
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return vault.Handle{}, aerrors.Wrap(vault.ErrBackendUnavailable.Code, "凭据解密失败", err)
	}
	// 租约过期自动续租。
	//
	// 回归形状：幂等键绑内容 + 台账落库，两项正确修复
	// 联合放大——重启后 Load 重建的是过期的 leaseUntil，boot 重新种入
	// 又命中幂等键不重写，租约被钉死在首次种入时刻：15 分钟后全模型
	// 链路断，重启也不恢复。修复口径：租约是**活跃度信号**，不是可用性
	// 开关——未吊销的凭据在被使用时续租一个窗口，不被使用的凭据到期
	// 停发（可观测、可吊销）。吊销态在上面 revoked 分支已拒，走不到这。
	if time.Now().After(leaseUntil) {
		leaseUntil = v.renewLease(ctx, req, it)
	}
	v.leaseGauge.Add(1)
	v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, false)
	return vault.NewHandle(req.Ref, plain, it.version, leaseUntil), nil
}

// Rotate 轮换凭据。**不可自动重试**——本实现不提供重试路径，失败须人工确认后重发。
func (v *Vault) Rotate(ctx context.Context, req vault.RotateRequest) (string, error) {
	if !strings.HasPrefix(req.Ref, vault.RefPrefix) {
		return "", aerrors.New(vault.ErrNotFound.Code, "ref 格式非法")
	}
	if req.IdempotencyKey == "" {
		return "", aerrors.New(vault.ErrNotFound.Code, "Rotate 必须携带幂等键")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.idem[req.IdempotencyKey]; ok {
		// 与 Store 同一口径：同键同请求重放、换内容报冲突。
		if e.ref == req.Ref && e.sum == rotateSum(req) {
			return e.version, nil
		}
		return "", aerrors.New(vault.ErrIdemConflict.Code,
			"幂等键 "+req.IdempotencyKey+" 已用于内容不同的轮换（原目标 "+e.ref+"）")
	}
	old, ok := v.items[req.Ref]
	if !ok {
		return "", aerrors.New(vault.ErrNotFound.Code, vault.ErrNotFound.Message)
	}
	// 原始副本留底：先库后内存的回滚依据（rotateInPlace 直接改内存）。
	orig := *old
	origPrev := old.prev
	if err := v.rotateInPlace(old, req); err != nil {
		v.audit(ctx, "rotate", req.Ref, true)
		return "", err
	}
	// 先库后内存：轮换落不进台账即失败并回滚——
	// 重启后凭据回旧版本而内存是新版本，「配了没生效」比这次失败更难查。
	rsum := rotateSum(req)
	if v.store != nil {
		newVersion := old.version
		if err := v.store.UpsertCredential(ctx, old.toItem()); err != nil {
			*old = orig
			old.prev = origPrev
			return "", aerrors.Wrap(vault.ErrBackendUnavailable.Code, "凭据台账写入失败，轮换未生效", err)
		}
		if err := v.store.SaveIdempotency(ctx, req.IdempotencyKey, vault.IdempotencyEntry{
			Version: newVersion, Ref: req.Ref,
			Sum: hex.EncodeToString(rsum[:]),
		}); err != nil {
			*old = orig
			old.prev = origPrev
			return "", aerrors.Wrap(vault.ErrBackendUnavailable.Code, "轮换幂等台账写入失败", err)
		}
	}
	v.rotateTot.Inc()
	v.idem[req.IdempotencyKey] = idemEntry{version: old.version, ref: req.Ref,
		sum: rsum}
	v.audit(ctx, "rotate", req.Ref, false)
	return old.version, nil
}

// Revoke 吊销凭据。
func (v *Vault) Revoke(ctx context.Context, ref string, idempotencyKey string) error {
	if idempotencyKey == "" {
		return aerrors.New(vault.ErrNotFound.Code, "Revoke 必须携带幂等键")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	it, ok := v.items[ref]
	if !ok {
		return aerrors.New(vault.ErrNotFound.Code, vault.ErrNotFound.Message)
	}
	it.revoked = true
	// 先库后内存：吊销落不进台账即失败并回滚——
	// 重启后凭据复活比吊销失败危险得多。
	if v.store != nil {
		if err := v.store.UpsertCredential(ctx, it.toItem()); err != nil {
			it.revoked = false
			return aerrors.Wrap(vault.ErrBackendUnavailable.Code, "凭据台账写入失败，吊销未生效", err)
		}
	}
	v.audit(ctx, "revoke", ref, false)
	return nil
}

// Health 三态：后端不可用为 down；其余 healthy。
func (v *Vault) Health() health.Report {
	v.mu.RLock()
	down := v.BackendFailure
	total := len(v.items)
	persisted := v.store != nil
	v.mu.RUnlock()
	// backend 行必须说出持久化状态（与 C21/C19/C27/旧C36 同口径）：
	// memory-only 是「配了没生效」的形状——重启后凭据整路消失。
	backendDetail := "items=" + itoa(total)
	if persisted {
		backendDetail += ",persisted"
	}
	checks := []health.Check{
		{Name: "backend", Status: health.Healthy, Detail: backendDetail},
	}
	if down {
		checks[0] = health.Check{Name: "backend", Status: health.Down,
			Detail: "后端不可用；解析失败并阻断依赖操作，绝不降级为明文或空凭据"}
	}
	return health.Aggregate("C20", checks...)
}

// ---------- 内部 ----------

func (v *Vault) authorized(ref, caller string) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	path := pathOnly(ref)
	for prefix, allowed := range v.acl {
		if !strings.HasPrefix(path, prefix) && prefix != "*" {
			continue
		}
		for _, c := range allowed {
			if c == caller || c == "*" {
				return true
			}
		}
	}
	return false
}

func (v *Vault) rotateInPlace(old *item, req vault.RotateRequest) error {
	dk, err := open(v.master, old.wrappedDK, old.nonceDK)
	if err != nil {
		return aerrors.Wrap(vault.ErrBackendUnavailable.Code, "旧数据密钥解封失败", err)
	}
	plain, err := open(dk, old.ciphertext, old.nonceVal)
	if err != nil {
		return aerrors.Wrap(vault.ErrBackendUnavailable.Code, "旧凭据解密失败", err)
	}
	// 轮换生成新数据密钥，明文不变（值由平台侧重新生成后经 Store 写入的场景另走 Store）。
	newDK := make([]byte, 32)
	if _, err := rand.Read(newDK); err != nil {
		return aerrors.Wrap(vault.ErrBackendUnavailable.Code, "随机数不可用", err)
	}
	wrapped, nonceDK, err := seal(v.master, newDK)
	if err != nil {
		return err
	}
	ct, nonceVal, err := seal(newDK, plain)
	if err != nil {
		return err
	}
	newVersion := ids.NewV7().String()
	if req.Strategy == vault.RotateGraceful {
		// 宽限期：保留旧版本，已租用的连接在宽限期内继续可用。
		old.prev = &item{
			ref: old.ref, wrappedDK: append([]byte(nil), old.wrappedDK...),
			nonceDK:    append([]byte(nil), old.nonceDK...),
			ciphertext: append([]byte(nil), old.ciphertext...),
			nonceVal:   append([]byte(nil), old.nonceVal...),
			version:    old.version, leaseUntil: time.Now().Add(req.GracePeriod).UTC(),
		}
	}
	old.wrappedDK, old.nonceDK, old.ciphertext, old.nonceVal = wrapped, nonceDK, ct, nonceVal
	old.version = newVersion
	// 新租约沿用凭据自己的窗口：调用方自定义的长租约
	// 不能在轮换时被悄悄缩回默认值——那会让「续租按 leaseTTL 重开」的
	// 口径在第一次轮换后失效。
	rotLease := old.leaseTTL
	if rotLease <= 0 {
		rotLease = vault.DefaultLease
	}
	old.leaseUntil = time.Now().Add(rotLease).UTC()
	return nil
}

func (v *Vault) audit(ctx context.Context, action, ref string, denied bool) {
	v.auditSubject(ctx, action, ref, "", "", denied)
}

// renewLease 到期自动续租：按凭据自己的租约窗口重开并重写台账。
//
// 台账写失败**不阻断本次解析**：续租是运行期活跃度信号，不是 Store /
// Rotate / Revoke 那类管理动作——「先库后内存即失败」约束的是配置
// 生效性（配了没生效比失败更难查），续租丢一笔写的代价只是「重启后
// 再续一次」，下一次解析会再试；反过来把解析可用性绑在台账健康上，
// 恰好把的 15 分钟断链换成库抖动时的间歇断链。写失败走审计可见。
func (v *Vault) renewLease(ctx context.Context, req vault.ResolveRequest, it *item) time.Time {
	ttl := it.leaseTTL
	if ttl <= 0 {
		ttl = vault.DefaultLease // 及更早的台账行没记窗口：续默认值
	}
	until := time.Now().Add(ttl).UTC()
	v.mu.Lock()
	it.leaseUntil = until
	v.mu.Unlock()
	v.renewTot.Inc()
	v.auditSubject(ctx, "renew", req.Ref, req.Subject, req.TenantID, false)
	if v.store != nil {
		if err := v.store.UpsertCredential(ctx, it.toItem()); err != nil {
			v.auditSubject(ctx, "renew_persist_failed", req.Ref, req.Subject, req.TenantID, false)
		}
	}
	return until
}

// auditSubject 带**真主体**的留痕：审计要回答的
// 是「谁读了这把凭据」，actor 传空时由装配层落到实现自身（C20）。
func (v *Vault) auditSubject(ctx context.Context, action, ref, subject, tenantID string, denied bool) {
	if v.Auditor == nil {
		return
	}
	v.Auditor(ctx, AuditEvent{
		Action: action, Ref: pathOnly(ref), Actor: subject, TenantID: tenantID, Denied: denied,
	})
}

// authorizeResolve 判「这一次读取」的主体授权。
//
// 三个必须做对的事（与通道派发授权同款）：
//  1. authz 未装配即拒（fail-closed）
//  2. 拒绝必须留痕（带真主体）
//  3. 判定出错按拒绝处理——判定器故障不是放行理由
func (v *Vault) authorizeResolve(ctx context.Context, req vault.ResolveRequest) error {
	if v.authz == nil {
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return aerrors.New(vault.ErrUnauthorized.Code,
			"凭据读取授权（C26）未装配——凭据读取是必检操作，取不到判定依据即不发放").
			WithDetail("ref_path", pathOnly(req.Ref))
	}
	d, err := v.authz.Authorize(ctx, iam.AuthorizeRequest{
		Subject:  req.Subject,
		Action:   iam.ActionRead,
		Resource: req.Ref,
		Ctx: iam.AuthzCtx{
			TenantID: req.TenantID,
		},
	})
	if err != nil {
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return aerrors.Wrap(vault.ErrUnauthorized.Code,
			"凭据读取授权判定失败（fail-closed，未发放）："+err.Error(), err).
			WithDetail("ref_path", pathOnly(req.Ref))
	}
	if !d.Allowed {
		why := d.Reason
		if why == "" {
			why = "四类必检操作缺少显式授权"
		}
		v.auditSubject(ctx, "resolve", req.Ref, req.Subject, req.TenantID, true)
		return aerrors.New(vault.ErrUnauthorized.Code, "凭据读取未获主体授权（C26）："+why).
			WithDetail("policy", d.PolicyID).WithDetail("ref_path", pathOnly(req.Ref))
	}
	return nil
}

func seal(key, plain []byte) (ct, nonce []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, aerrors.Wrap(vault.ErrBackendUnavailable.Code, "AES 初始化失败", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, aerrors.Wrap(vault.ErrBackendUnavailable.Code, "GCM 初始化失败", err)
	}
	n := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(n); err != nil {
		return nil, nil, aerrors.Wrap(vault.ErrBackendUnavailable.Code, "随机数不可用", err)
	}
	return gcm.Seal(nil, n, plain, nil), n, nil
}

func open(key, ct, nonce []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, nonce, ct, nil)
}

// pathOnly 去掉 vault:// 前缀，避免把完整引用写进日志与指标。
func pathOnly(ref string) string {
	return strings.TrimPrefix(ref, vault.RefPrefix)
}

// HashRef 用于指标维度：只取路径的哈希，杜绝凭据标识明文进入指标。
func HashRef(ref string) string {
	h := sha256.Sum256([]byte(pathOnly(ref)))
	return hex.EncodeToString(h[:8])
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
