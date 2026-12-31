package local

// AccountStore 端口的写穿判据。
//
// 这里测的是「内存态与持久态永远一致」的形状，不是 SQL——SQL 落在
// internal/boot 的适配器上，由 boot 的跨实例用例走真库验证。

import (
	"context"
	"testing"
	"time"

	iam "github.com/aei/aei/internal/governance/iam/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// fakeStore 是 AccountStore 的内存替身，可注入失败。
type fakeStore struct {
	fail      bool // 一律写失败
	failLoad  bool // Load 失败
	accounts  map[string]StoredAccount
	roles     map[string][]string
	loadCalls int
}

func newFakeStore() *fakeStore {
	return &fakeStore{accounts: map[string]StoredAccount{}, roles: map[string][]string{}}
}

func (f *fakeStore) Load(ctx context.Context) ([]StoredAccount, map[string][]string, error) {
	f.loadCalls++
	if f.failLoad {
		return nil, nil, aerrors.New(iam.ErrBadCredential.Code, "库不可读")
	}
	accs := make([]StoredAccount, 0, len(f.accounts))
	for _, a := range f.accounts {
		accs = append(accs, a)
	}
	roles := make(map[string][]string, len(f.roles))
	for k, v := range f.roles {
		roles[k] = append([]string(nil), v...)
	}
	return accs, roles, nil
}

func (f *fakeStore) PutAccount(ctx context.Context, acc StoredAccount, roles []string) error {
	if f.fail {
		return aerrors.New(iam.ErrBadCredential.Code, "写失败")
	}
	f.accounts[acc.Username] = acc
	f.roles[acc.Username] = append([]string(nil), roles...)
	return nil
}

func (f *fakeStore) CreateAccountIfAbsent(ctx context.Context, acc StoredAccount, roles []string) (bool, error) {
	if f.fail {
		return false, aerrors.New(iam.ErrBadCredential.Code, "写失败")
	}
	if _, ok := f.accounts[acc.Username]; ok {
		return false, nil
	}
	f.accounts[acc.Username] = acc
	f.roles[acc.Username] = append([]string(nil), roles...)
	return true, nil
}

func (f *fakeStore) PutRoles(ctx context.Context, subject string, roles []string, tenantID string) error {
	if f.fail {
		return aerrors.New(iam.ErrBadCredential.Code, "写失败")
	}
	f.roles[subject] = append([]string(nil), roles...)
	return nil
}

func (f *fakeStore) PutDisabled(ctx context.Context, username string, disabled bool, tenantID string) error {
	if f.fail {
		return aerrors.New(iam.ErrBadCredential.Code, "写失败")
	}
	a, ok := f.accounts[username]
	if !ok {
		return nil
	}
	a.Disabled = disabled
	f.accounts[username] = a
	return nil
}

// TestCreateAccountWritesThrough 覆盖语义写穿：库与内存同有该账号与角色。
func TestCreateAccountWritesThrough(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	s := New(WithAccountStore(f))
	if err := s.CreateAccount(ctx, "admin", "P@ss-1", "default", []string{"tenant_admin"}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	acc, ok := f.accounts["admin"]
	if !ok {
		t.Fatal("写穿失败：库里没有 admin")
	}
	if acc.Disabled || acc.TenantID != "default" || acc.Hash == "" {
		t.Fatalf("落库形状不对：%+v", acc)
	}
	if got := f.roles["admin"]; len(got) != 1 || got[0] != "tenant_admin" {
		t.Fatalf("角色未落库：%v", got)
	}
	if !s.HasAccount("admin") {
		t.Fatal("内存也应有 admin")
	}
}

// TestCreateAccountStoreFailureIsLoud 库写失败时必须报错且内存不动——
// 「内存说建了、库里没有」比不落库更难查。
func TestCreateAccountStoreFailureIsLoud(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	f.fail = true
	s := New(WithAccountStore(f))
	if err := s.CreateAccount(ctx, "admin", "P@ss-1", "default", nil); err == nil {
		t.Fatal("库写失败却报成功")
	}
	if s.HasAccount("admin") {
		t.Fatal("库写失败后内存不得有该账号")
	}
}

// TestRegisterAccountAbsentInStoreOnly 「库说已存在、内存说没有」——
// 另一进程建过。必须如实拒绝而不是覆盖（覆盖属于 CreateAccount）。
func TestRegisterAccountAbsentInStoreOnly(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	if err := f.PutAccount(ctx, StoredAccount{Username: "user01", TenantID: "default",
		Hash: "argon2id$stub", CreatedAt: time.Now().UTC()}, nil); err != nil {
		t.Fatal(err)
	}
	s := New(WithAccountStore(f))
	if err := s.RegisterAccount(ctx, "user01", "P@ss-2", "default", nil); err == nil {
		t.Fatal("库已存在的用户名不应再建")
	} else if e, ok := aerrors.As(err); !ok || e.Code != iam.ErrAccountExists.Code {
		t.Fatalf("应报已存在，实际 %v", err)
	}
	if f.accounts["user01"].Hash != "argon2id$stub" {
		t.Fatal("已存在账号的散列被覆盖了")
	}
}

// TestRegisterAccountWritesThrough 全新注册写穿且库内散列可校验。
func TestRegisterAccountWritesThrough(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	s := New(WithAccountStore(f))
	if err := s.RegisterAccount(ctx, "user01", "P@ss-3", "default", []string{"operator"}); err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}
	acc, ok := f.accounts["user01"]
	if !ok {
		t.Fatal("注册未写穿")
	}
	if !verifyPassword(acc.Hash, "P@ss-3") {
		t.Fatal("落库散列校验不过")
	}
	if got := f.roles["user01"]; len(got) != 1 || got[0] != "operator" {
		t.Fatalf("注册角色未落库：%v", got)
	}
}

// TestGrantRoleRewritesWholeGroup 授予后整组重写，且幂等。
func TestGrantRoleRewritesWholeGroup(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	s := New(WithAccountStore(f))
	_ = s.CreateAccount(ctx, "u", "P@ss-4", "default", []string{"operator"})
	if err := s.GrantRole(ctx, "u", "viewer"); err != nil {
		t.Fatalf("GrantRole: %v", err)
	}
	if got := f.roles["u"]; len(got) != 2 {
		t.Fatalf("整组重写后应有两个角色：%v", got)
	}
	if err := s.GrantRole(ctx, "u", "viewer"); err != nil {
		t.Fatalf("重复授予应幂等：%v", err)
	}
	if got := f.roles["u"]; len(got) != 2 {
		t.Fatalf("重复授予不应加条目：%v", got)
	}
}

// TestDisablePersists 停用先落库再改内存；停用未知主体是 no-op。
func TestDisablePersists(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	s := New(WithAccountStore(f))
	_ = s.CreateAccount(ctx, "u", "P@ss-5", "default", nil)
	if err := s.Disable(ctx, "u"); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if !f.accounts["u"].Disabled {
		t.Fatal("停用未落库")
	}
	if err := s.Disable(ctx, "nobody"); err != nil {
		t.Fatalf("停用未知主体应为 no-op：%v", err)
	}
}

// TestLoadPersistedFillsMemory 加载后账号可认证、角色随行。
func TestLoadPersistedFillsMemory(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	hash, err := hashPassword("P@ss-6")
	if err != nil {
		t.Fatal(err)
	}
	f.accounts["admin"] = StoredAccount{Username: "admin", TenantID: "default", Hash: hash,
		CreatedAt: time.Now().UTC()}
	f.roles["admin"] = []string{"tenant_admin"}
	s := New(WithAccountStore(f))
	if s.HasAccount("admin") {
		t.Fatal("加载前内存不该有 admin")
	}
	if err := s.LoadPersisted(ctx); err != nil {
		t.Fatalf("LoadPersisted: %v", err)
	}
	sess, err := s.Authenticate(ctx, iam.Credential{Type: iam.CredLocal,
		Payload: map[string]string{"username": "admin", "password": "P@ss-6"}})
	if err != nil {
		t.Fatalf("加载后的账号应能认证：%v", err)
	}
	if len(sess.Roles) != 1 || sess.Roles[0] != "tenant_admin" {
		t.Fatalf("角色应随账号加载：%v", sess.Roles)
	}
}

// TestLoadPersistedFailureIsLoud 加载失败必须暴露——静默放行的结果是
// 管理员永远 401 而日志里一句报错都没有。
func TestLoadPersistedFailureIsLoud(t *testing.T) {
	f := newFakeStore()
	f.failLoad = true
	s := New(WithAccountStore(f))
	if err := s.LoadPersisted(context.Background()); err == nil {
		t.Fatal("加载失败被吞了")
	}
	if f.loadCalls != 1 {
		t.Fatalf("Load 应恰好调一次，实际 %d", f.loadCalls)
	}
}

// TestMemoryOnlyUnchanged 未注入 store 时行为与从前一致（演练态回归）。
func TestMemoryOnlyUnchanged(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.LoadPersisted(ctx); err != nil {
		t.Fatalf("演练态 LoadPersisted 应为 no-op：%v", err)
	}
	if err := s.CreateAccount(ctx, "u", "P@ss-7", "default", nil); err != nil {
		t.Fatal(err)
	}
	if !s.HasAccount("u") {
		t.Fatal("内存账号应在")
	}
}
