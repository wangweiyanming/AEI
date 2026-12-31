package boot

// C11 → C23：系统专家包库的持久化适配器。

import (
	"context"
	"encoding/json"
	"fmt"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

const modelpkgMigration = "0001"

const (
	tblPkgrepoPkgs    = "pkgrepo_packages"
	tblPkgrepoCurrent = "pkgrepo_current"
)

var errVersionExists = fmt.Errorf("boot: 版本已存在")

type pkgLedgerStore struct{ opsLedger }

var _ pkgSystemBacking = pkgLedgerStore{}

func (s pkgLedgerStore) enabled() bool { return s.db != nil }

// LoadPackages 按写入序读出全部包版本。
func (s pkgLedgerStore) LoadPackages(_ context.Context) ([]pkg.Package, error) {
	rows, err := s.rows(context.Background(),
		"SELECT seq, tenant_id, payload FROM "+tblPkgrepoPkgs+" ORDER BY seq", nil, 0)
	if err != nil {
		return nil, err
	}
	out := make([]pkg.Package, 0, len(rows))
	for _, r := range rows {
		var p pkg.Package
		if err := json.Unmarshal(r.payload, &p); err != nil {
			return nil, fmt.Errorf("C11 专家包反序列化失败：%w", err)
		}
		if p.Domain == "" || p.Name == "" || p.Version == "" {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// LoadCurrent 读出全部当前指针（键为 `domain/name`，与内存侧同一形状）。
func (s pkgLedgerStore) LoadCurrent(_ context.Context) (map[string]string, error) {
	rows, err := s.queryRows(context.Background(),
		"SELECT seq, tenant_id, domain, name, version FROM "+tblPkgrepoCurrent+" ORDER BY seq", nil, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		domain, name, version := cellString(r["domain"]), cellString(r["name"]), cellString(r["version"])
		if name == "" || version == "" {
			continue
		}
		out[pkgKeyOf(domain, name)] = version
	}
	return out, nil
}

// SavePackage 写入一个包版本；同 domain+name+version 已存在即拒。
func (s pkgLedgerStore) SavePackage(_ context.Context, p pkg.Package) error {
	ctx := context.Background()
	rows, err := s.queryRows(ctx,
		"SELECT seq, tenant_id, payload FROM "+tblPkgrepoPkgs+
			" WHERE domain = ? AND name = ? AND version = ?",
		[]any{p.Domain, p.Name, p.Version}, 1)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		return errVersionExists
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpInsert, Table: tblPkgrepoPkgs,
		Values: map[string]any{
			"domain":    p.Domain,
			"name":      p.Name,
			"version":   p.Version,
			"tenant_id": PlatformTenant,
			"payload":   string(b),
		},
	})
}

// SetCurrent 移动当前生效版本指针（回滚走这里）。
func (s pkgLedgerStore) SetCurrent(_ context.Context, domain, name, version string) error {
	ctx := context.Background()
	// 指针表只存"哪一行算当前"，恒落平台租户（`Package` 没有租户维度）。
	// 不走 `tenantFor`：它要读 `payload` 列来沿用旧租户，而指针表没有这一列
	// ——这正好也是个信号：指针不是一份文档，别把它当文档存。
	return s.write(ctx, rdbmscontract.Op{
		Kind: rdbmscontract.OpUpsert, Table: tblPkgrepoCurrent,
		ConflictKeys: []string{"domain", "name"},
		Values: map[string]any{
			"domain":    domain,
			"name":      name,
			"version":   version,
			"tenant_id": PlatformTenant,
		},
	})
}

// wirePkgSystemStore 判定并装配 C11 系统包库落库。
func wirePkgSystemStore(facts StorageFacts, db rdbmscontract.Store) pkgLedgerStore {
	if !storeSurvivesProcess(facts) {
		return pkgLedgerStore{}
	}
	return pkgLedgerStore{opsLedger{db: db, migration: modelpkgMigration}}
}

// modelpkgPresetsRunnable 判定装配期预置能不能写。
//
// `aei init` 的顺序是**先装配、后迁移**：全新库上装配时 0029 的表还不存在，
// 此时拒起等于 `aei init` 永远装不起来。表不存在是**诚实的空态**（迁移完
// 重启就补上），库坏了才是故障——两者必须分开，判据
// `TestBootOnUnmigratedFileDB` 就是在钉这件事。
//
// 注意这里只回答"能不能写预置"，不回答"读能不能用"：读路径由各自的
