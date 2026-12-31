package boot

// OIDC 授权码事务的 C23 落库适配器。
//
// 授权请求不是台账，是**一次性短时凭据**：state 只允许被消费一次，
// 且必须跨进程成立（authorize 落在节点 A、callback 落到节点 B 是多节点
// 部署的常规形态）。因此 Consume 不靠 Go 侧锁，靠 SQL 条件更新
// UPDATE ... WHERE consumed = 0 的 Affected 判定；读-判-写刻意拆成两步，
// 并在中间留确定性交错钩子（教训 13/25），让判据能证明
// Affected==0 那一支不是摆设。
//
// 零契约面：AuthRequestStore 接口定义在 impl/oidc 包内，本适配器只实现
// 它，业务契约一行未动；siteserver 的两条路由也不在 contract 包。
//
// 未迁移到 0026 的库（演练态内存库）不注入本适配器，退回 impl 包的
// 内存实现——与前六组台账同款：库随进程消亡时落库没有意义，但生产
// 文件库 / PostgreSQL 必须落，否则换节点即登录失败。

import (
	"context"
	"fmt"

	"github.com/aei/aei/internal/governance/iam/impl/oidc"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// authCodeMigration 是授权请求表进入迁移序列的版本号（0026 建的一张表）。
const authCodeMigration = "0001"

// tblOIDCAuthRequests 是 0026 的唯一表名。
const tblOIDCAuthRequests = "oidc_auth_requests"

// authCodeTenantTables 是 C27 租户硬删按 tenant_id 列真删的第七组台账表。
// 本表恒落平台租户（登录之前还不知道主体属于哪个租户），按业务租户删
// 时删不到是诚实的 0、不是漏删；列入清单是为了「全量表清单」不缺项，
// 语义与 旧C41 三表 / 旧C43 装配期预置行同款。
var authCodeTenantTables = []string{tblOIDCAuthRequests}

// authCodeConsumeHook 确定性交错钩子（仅判据使用）。
// 挂起点固定在「关键读已拿到结果之后、条件更新之前」：两个并发消费方
// 都先读到同一份未消费的旧值，再各自去做条件更新。生产路径恒 nil。
var authCodeConsumeHook func()

// authCodeStore 实现 impl/oidc 的 AuthRequestStore。
type authCodeStore struct{ ledger opsLedger }

// wireAuthCodeStore 判定并装配授权请求台账持久化。
func wireAuthCodeStore(facts StorageFacts, db rdbmscontract.Store) authCodeStore {
	if storeSurvivesProcess(facts) {
		return authCodeStore{ledger: opsLedger{db: db, migration: authCodeMigration}}
	}
	return authCodeStore{}
}

func (s authCodeStore) enabled() bool { return s.ledger.db != nil }

// Put 落一条授权请求。state 是主键，重复写同一 state 直接上抛——
// 随机源正常时不会发生，静默吞掉等于把「随机数退化」藏起来。
func (s authCodeStore) Put(ctx context.Context, req oidc.AuthRequest) error {
	if !s.enabled() {
		return fmt.Errorf("oidc: 授权请求台账未落库")
	}
	return s.ledger.write(ctx, rdbmscontract.Op{
		Kind:  rdbmscontract.OpInsert,
		Table: tblOIDCAuthRequests,
		Values: map[string]any{
			"state":        req.State,
			"tenant_id":    PlatformTenant,
			"verifier":     req.Verifier,
			"nonce":        req.Nonce,
			"redirect_uri": req.RedirectURI,
			"expires_at":   req.ExpiresAt,
			"consumed":     0,
		},
	})
}

// Consume 原子消费一枚 state。
//
// 顺序固定：先读旧值 → 判过期/已消费 → 条件更新 → Affected 判定。
// **不能先更新再读**：那样读到的可能是别的并发方已经改过的行；
// 也不能只靠读到的 consumed=0 就放行，那是「替身接过的动作等于没测」
// 的同款错误（教训 3/25）。
func (s authCodeStore) Consume(ctx context.Context, state string, now int64) (oidc.AuthRequest, bool, error) {
	if !s.enabled() {
		return oidc.AuthRequest{}, false, fmt.Errorf("oidc: 授权请求台账未落库")
	}
	rows, err := s.ledger.queryRows(ctx,
		"SELECT state, verifier, nonce, redirect_uri, expires_at, consumed FROM "+tblOIDCAuthRequests+" WHERE state = ?",
		[]any{state}, 1)
	if err != nil {
		return oidc.AuthRequest{}, false, err
	}
	if len(rows) == 0 {
		return oidc.AuthRequest{}, false, nil
	}
	row := rows[0]
	req := oidc.AuthRequest{
		State:       cellString(row["state"]),
		Verifier:    cellString(row["verifier"]),
		Nonce:       cellString(row["nonce"]),
		RedirectURI: cellString(row["redirect_uri"]),
	}
	expires, ok := cellNumber(row["expires_at"])
	if !ok {
		return oidc.AuthRequest{}, false, fmt.Errorf("oidc: 授权请求 expires_at 不是整数")
	}
	req.ExpiresAt = int64(expires)

	// 关键读已拿到结果，条件更新之前——确定性交错挂起点。
	if authCodeConsumeHook != nil {
		authCodeConsumeHook()
	}
	consumed, _ := cellNumber(row["consumed"])
	if consumed != 0 || int64(expires) <= now {
		return oidc.AuthRequest{}, false, nil
	}
	affected, err := s.markConsumed(ctx, state)
	if err != nil {
		return oidc.AuthRequest{}, false, err
	}
	if affected == 0 {
		return oidc.AuthRequest{}, false, nil
	}
	return req, true, nil
}

// markConsumed 单步条件更新并回读 Affected。Where 带 consumed = 0：
// 两个进程同时消费同一 state 时，只有一个能拿到 Affected == 1。
// 这是 0026 把 consumed 单列（而不是塞进 payload）的全部理由。
func (s authCodeStore) markConsumed(ctx context.Context, state string) (int64, error) {
	if err := storeNeedsMigration(ctx, s.ledger.db, s.ledger.version()); err != nil {
		return 0, err
	}
	res, err := s.ledger.db.Tx(ctx, rdbmscontract.TxRequest{Ops: []rdbmscontract.Op{{
		Kind:   rdbmscontract.OpUpdate,
		Table:  tblOIDCAuthRequests,
		Values: map[string]any{"consumed": 1},
		Where:  map[string]any{"state": state, "consumed": 0},
	}}})
	if err != nil {
		return 0, err
	}
	return res.Affected, nil
}
