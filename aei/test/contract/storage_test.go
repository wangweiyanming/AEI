// C23 / C24 / C25 契约测试：同一套用例跑同一契约的多个 impl。
//
// 依据 5.18：存储三件套只换实现、不改契约（C23 SQLite/PostgreSQL、
// C24 Redis/进程内、C25 S3 兼容服务/本地文件系统），
// 各自的两个实现共用同一张卡与同一套用例——这是 5.1「可替换」原则的落点。
package contract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	aerrors "github.com/aei/aei/internal/platform/errors"
	cachecontract "github.com/aei/aei/internal/storage/cache/contract"
	cachemem "github.com/aei/aei/internal/storage/cache/impl/memory"
	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	objectcontract "github.com/aei/aei/internal/storage/object/contract"
	objectfs "github.com/aei/aei/internal/storage/object/impl/fs"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
	pgstore "github.com/aei/aei/internal/storage/rdbms/impl/postgres"
	rdbsqlcore "github.com/aei/aei/internal/storage/rdbms/impl/sqlcore"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// ---------- C23 ----------

// newSQLite 每次给出干净的内存库，保证用例间互不干扰。
func newSQLite(t *testing.T) rdbms.Store {
	t.Helper()
	// 迁移脚本目录相对仓库根，测试进程的 CWD 是包目录，故显式指定。
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join(repoRoot(t), "migrations", "sqlite"))
	dsn := "file:" + t.Name() + "?mode=memory&cache=shared&_pragma=foreign_keys(1)"
	db, err := rdbsqlite.Open(dsn)
	if err != nil {
		t.Fatalf("打开 SQLite 失败：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestContractRDBMS 是 C23 的契约套件，对 sqlite 与 postgres 两个 impl 各跑一遍。
func TestContractRDBMS(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { runRDBMSContract(t, newSQLite(t)) })
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("AEI_TEST_PG_DSN")
		if dsn == "" {
			t.Skip("未设置 AEI_TEST_PG_DSN，跳过 PostgreSQL 契约用例（与 SQLite 共用同一套）")
		}
		db, err := rdbsqliteOpenPG(dsn)
		if err != nil {
			t.Skip("PostgreSQL 不可用：" + err.Error())
		}
		t.Cleanup(func() { _ = db.Close() })
		runRDBMSContract(t, db)
	})
}

func runRDBMSContract(t *testing.T, store rdbms.Store) {
	ctx := context.Background()
	// 迁移：前向脚本必须执行，且必须带回退脚本引用。
	mig, err := store.Migrate(ctx, rdbms.MigrateRequest{})
	if err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if mig.RollbackScriptRef == "" {
		t.Fatal("迁移结果缺少回滚脚本引用")
	}

	// 业务表写入必须带 tenant_id（约定冻结）。
	_, err = store.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{
		{Kind: rdbms.OpInsert, Table: "audit_events",
			Values: map[string]any{"id": "e1", "ts": "2026-10-27T00:00:00Z", "actor": "tester", "action": "test", "object": "x", "result": "ok"}},
	}})
	e, ok := aerrors.As(err)
	if !ok || e.Code != rdbms.ErrBadStatement.Code {
		t.Fatalf("缺少 tenant_id 应报 RDS-400-001，实际 %v", err)
	}

	// 正常写入与查询。
	if _, err := store.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{
		{Kind: rdbms.OpInsert, Table: "audit_events",
			Values: map[string]any{"id": "e1", "ts": "2026-10-27T00:00:00Z", "actor": "tester", "action": "test", "object": "x", "result": "acme", "tenant_id": "t1"}},
	}}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	rows, err := store.Query(ctx, rdbms.QueryRequest{
		Statement: "SELECT id, result FROM audit_events",
	})
	if err != nil {
		t.Fatalf("查询失败：%v", err)
	}
	if len(rows.Rows) != 1 || rows.Rows[0]["result"] != "acme" {
		t.Fatalf("查询结果不符：%#v", rows.Rows)
	}

	// 禁止拼接 SQL：Query 只放行只读语句。
	if _, err := store.Query(ctx, rdbms.QueryRequest{Statement: "DELETE FROM audit_events"}); err == nil {
		t.Fatal("Query 不应放行写语句")
	}
	// update/delete 必须带 where，禁止全表变更。
	if _, err := store.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{
		{Kind: rdbms.OpDelete, Table: "audit_events"},
	}}); err == nil {
		t.Fatal("无 where 的 delete 应被拦截")
	}

	// 事务原子性：第二个 op 失败则整体回滚。
	before, _ := store.Query(ctx, rdbms.QueryRequest{Statement: "SELECT id FROM audit_events"})
	_, err = store.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{
		{Kind: rdbms.OpInsert, Table: "audit_events",
			Values: map[string]any{"id": "e2", "ts": "2026-10-27T00:00:00Z", "actor": "tester", "action": "test", "object": "x", "result": "beta", "tenant_id": "t2"}},
		{Kind: rdbms.OpInsert, Table: "audit_events", Values: map[string]any{}}, // 非法：空 values
	}})
	if err == nil {
		t.Fatal("空 values 应导致事务失败")
	}
	after, _ := store.Query(ctx, rdbms.QueryRequest{Statement: "SELECT id FROM audit_events"})
	if len(after.Rows) != len(before.Rows) {
		t.Fatalf("事务未回滚：%d -> %d", len(before.Rows), len(after.Rows))
	}

	// upsert 可重复执行，结果一致。
	op := rdbms.Op{Kind: rdbms.OpUpsert, Table: "audit_events",
		Values: map[string]any{"id": "e1", "ts": "2026-10-27T00:00:00Z", "actor": "tester", "action": "test", "object": "x", "result": "acme-2", "tenant_id": "t1"}}
	for i := 0; i < 2; i++ {
		if _, err := store.Tx(ctx, rdbms.TxRequest{Ops: []rdbms.Op{op}}); err != nil {
			t.Fatalf("upsert 失败：%v", err)
		}
	}
	rows, _ = store.Query(ctx, rdbms.QueryRequest{Statement: "SELECT result FROM audit_events WHERE id = ?", Params: []any{"e1"}})
	if len(rows.Rows) != 1 || rows.Rows[0]["result"] != "acme-2" {
		t.Fatalf("upsert 后数据不符：%#v", rows.Rows)
	}

	// 备份与恢复：数据完整。
	snap, err := store.Backup(ctx)
	if err != nil {
		t.Fatalf("备份失败：%v", err)
	}
	if snap.Kind != "logical" || len(snap.Data) == 0 {
		t.Fatalf("快照异常：%#v", snap)
	}
	if err := store.Restore(ctx, snap); err != nil {
		t.Fatalf("恢复失败：%v", err)
	}
	rows, _ = store.Query(ctx, rdbms.QueryRequest{Statement: "SELECT id FROM audit_events"})
	if len(rows.Rows) == 0 {
		t.Fatal("恢复后数据为空")
	}

	// 健康检查必须是三态之一。
	rep := store.Health()
	if rep.Status != "healthy" && rep.Status != "degraded" && rep.Status != "down" {
		t.Fatalf("健康状态非法：%s", rep.Status)
	}
}

// 迁移脚本必须成对；缺 .down.sql 的迁移应被拒绝加载。
func TestContractRDBMSMigrationRequiresRollbackScript(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_x.up.sql"), []byte("CREATE TABLE x (id TEXT);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rdbsqlcore.LoadMigrations(dir); err == nil {
		t.Fatal("缺少回滚脚本的迁移应被拒绝加载")
	}
	// 补上回滚脚本即可加载。
	if err := os.WriteFile(filepath.Join(dir, "0001_x.down.sql"), []byte("DROP TABLE x;"), 0o644); err != nil {
		t.Fatal(err)
	}
	steps, err := rdbsqlcore.LoadMigrations(dir)
	if err != nil || len(steps) != 1 || steps[0].Version != "0001" {
		t.Fatalf("迁移加载失败：%v %#v", err, steps)
	}
}

// ---------- C24 ----------

// TestContractCache 是 C24 的契约套件，对 memory 与 redis 两个 impl 各跑一遍。
//
// redis 子用例默认用进程内 miniredis（与 C23 用内存 SQLite 同理）——契约测试
// 不依赖任何外部服务，CI 每次都能跑。设 AEI_TEST_REDIS_ADDR 时额外对真实
// Redis 再跑一遍同一套，用于验证真实服务端语义（含网络往返与 Lua 脚本）。
func TestContractCache(t *testing.T) {
	t.Run("memory", func(t *testing.T) { runCacheContract(t, cachemem.New(nil)) })
	t.Run("redis", func(t *testing.T) {
		c, err := cacheredis.Open(cacheredis.Options{Addr: miniredisAddr(t)}, nil)
		if err != nil {
			t.Fatalf("连接失败：%v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		runCacheContract(t, c)
	})
	t.Run("redis-real", func(t *testing.T) {
		addr := os.Getenv("AEI_TEST_REDIS_ADDR")
		if addr == "" {
			t.Skip("未设置 AEI_TEST_REDIS_ADDR，跳过真实 Redis 契约用例（miniredis 子用例已跑同一套）")
		}
		c, err := cacheredis.Open(cacheredis.Options{Addr: addr}, nil)
		if err != nil {
			t.Skip("Redis 不可用：" + err.Error())
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := c.FlushDB(context.Background()); err != nil {
			t.Skip("无法清空测试库：" + err.Error())
		}
		runCacheContract(t, c)
	})
}

// miniredisAddr 起一个进程内 Redis 替身并返回其地址。
func miniredisAddr(t *testing.T) string {
	t.Helper()
	srv := miniredis.RunT(t)
	return srv.Addr()
}

func runCacheContract(t *testing.T, c cachecontract.Cache) {
	ctx := context.Background()
	if err := c.Set(ctx, cachecontract.SetRequest{Key: "no-prefix", Value: []byte("x"), TTL: time.Second}); err == nil {
		t.Fatal("key 必须带 aei: 命名空间前缀")
	}
	if err := c.Set(ctx, cachecontract.SetRequest{Key: "aei:t", Value: []byte("x"), TTL: time.Millisecond}); err == nil {
		t.Fatal("TTL 低于下限应报错")
	}
	if err := c.Set(ctx, cachecontract.SetRequest{Key: "aei:t", Value: []byte("x"), TTL: 30 * 24 * time.Hour}); err == nil {
		t.Fatal("TTL 高于上限应报错")
	}
	if err := c.Set(ctx, cachecontract.SetRequest{Key: "aei:t", Value: []byte("v"), TTL: time.Minute}); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	got, err := c.Get(ctx, cachecontract.GetRequest{Key: "aei:t"})
	if err != nil || !got.Hit || string(got.Value) != "v" {
		t.Fatalf("读取失败：%#v err=%v", got, err)
	}
	// NX：已存在时不得覆盖。
	if err := c.Set(ctx, cachecontract.SetRequest{Key: "aei:t", Value: []byte("w"), TTL: time.Minute, NX: true}); err == nil {
		t.Fatal("NX 写入不应覆盖既有 key")
	}
	// 未命中不得返回脏数据或假命中。
	miss, err := c.Get(ctx, cachecontract.GetRequest{Key: "aei:missing"})
	if err != nil || miss.Hit || miss.Value != nil {
		t.Fatalf("未命中结果异常：%#v", miss)
	}
	// 锁：重复获取应冲突且不重试。
	lease, err := c.Acquire(ctx, cachecontract.AcquireRequest{Key: "aei:lock", Owner: "a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("获取锁失败：%v", err)
	}
	_, err = c.Acquire(ctx, cachecontract.AcquireRequest{Key: "aei:lock", Owner: "b", TTL: time.Minute})
	e, ok := aerrors.As(err)
	if !ok || e.Code != cachecontract.ErrLockHeld.Code || e.IsRetryable() {
		t.Fatalf("锁冲突应报 CAC-409-002 且不可重试，实际 %v", err)
	}
	// fencing：错误 token 不得释放他人持有的锁。
	if err := c.Release(ctx, cachecontract.ReleaseRequest{Key: "aei:lock", Token: "wrong"}); err == nil {
		t.Fatal("错误 token 不应释放锁")
	}
	if err := c.Release(ctx, cachecontract.ReleaseRequest{Key: "aei:lock", Token: lease.Token}); err != nil {
		t.Fatalf("持有者应能释放锁：%v", err)
	}
	// 限流：超限时 Limited=true。
	var last cachecontract.IncrResult
	for i := 0; i < 5; i++ {
		last, err = c.Incr(ctx, cachecontract.IncrRequest{Key: "aei:rl", Window: time.Minute, Limit: 3})
		if err != nil {
			t.Fatalf("计数失败：%v", err)
		}
	}
	if !last.Limited {
		t.Fatal("超过限流阈值后应 Limited=true")
	}
	rep := c.Health()
	if rep.Status == "" {
		t.Fatal("健康检查应返回状态")
	}
}

// ---------- C25 ----------

// TestContractObject 是 C25 的契约套件：本地文件系统与 S3 兼容服务共用。
func TestContractObject(t *testing.T) {
	t.Run("fs", func(t *testing.T) {
		st, err := objectfs.New(filepath.Join(t.TempDir(), "objects"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(st.Close)
		runObjectContract(t, st)
	})
	t.Run("s3", func(t *testing.T) {
		if ep := os.Getenv("AEI_TEST_S3_ENDPOINT"); ep != "" {
			// 真服务端点：凭据由环境给出，跑同一套契约用例。
			st, err := objects3.New(objects3.Config{
				Endpoint:  ep,
				Region:    os.Getenv("AEI_TEST_S3_REGION"),
				AccessKey: os.Getenv("AEI_TEST_S3_ACCESS_KEY"),
				SecretKey: os.Getenv("AEI_TEST_S3_SECRET_KEY"),
				PathStyle: true,
			}, nil)
			if err != nil {
				t.Fatalf("连接 S3 端点失败：%v", err)
			}
			t.Cleanup(st.Close)
			runObjectContract(t, st)
			return
		}
		// 缺省：内存版假服务（与 impl 单测同一形态），契约判据照常跑。
		fake := newFakeS3Server()
		srv := httptest.NewServer(fake)
		t.Cleanup(srv.Close)
		st, err := objects3.New(objects3.Config{
			Endpoint: srv.URL, AccessKey: "AKID", SecretKey: "SK", PathStyle: true,
		}, nil)
		if err != nil {
			t.Fatalf("构造 s3 impl 失败：%v", err)
		}
		t.Cleanup(st.Close)
		runObjectContract(t, st)
	})
}

// fakeS3Server 是契约套件用的内存版 S3 兼容假服务（PathStyle 路由）。
type fakeS3Server struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeS3Server() *fakeS3Server { return &fakeS3Server{objects: map[string][]byte{}} }

func (f *fakeS3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := strings.TrimPrefix(r.URL.Path, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.objects[k] = body
		w.Header().Set("ETag", `"fake-etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		body, ok := f.objects[k]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case http.MethodDelete:
		_, ok := f.objects[k]
		delete(f.objects, k)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodHead:
		if k == "" { // 根路径：健康探测
			w.WriteHeader(http.StatusOK)
			return
		}
		if _, ok := f.objects[k]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func runObjectContract(t *testing.T, st objectcontract.ObjectStore) {
	ctx := context.Background()
	body := []byte("hello AEI")
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])

	ref, err := st.Put(ctx, objectcontract.PutRequest{
		Bucket: "docs", Key: "2026/a.txt", Body: bytes.NewReader(body),
		Checksum: hexSum, ContentType: "text/plain",
	})
	if err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if ref.Size != int64(len(body)) || ref.Checksum != hexSum || ref.ETag == "" {
		t.Fatalf("对象引用异常：%#v", ref)
	}

	rc, err := st.Get(ctx, ref)
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	got, _ := readAll(rc)
	if !bytes.Equal(got, body) {
		t.Fatalf("内容不符：%q", got)
	}

	// checksum 不一致：不落库、不产生半成品。
	_, err = st.Put(ctx, objectcontract.PutRequest{
		Bucket: "docs", Key: "2026/bad.txt", Body: bytes.NewReader(body), Checksum: strings.Repeat("0", 64),
	})
	e, ok := aerrors.As(err)
	if !ok || e.Code != objectcontract.ErrChecksum.Code {
		t.Fatalf("checksum 不符应报 OBJ-422-002，实际 %v", err)
	}
	if _, err := st.Get(ctx, objectcontract.ObjectRef{Bucket: "docs", Key: "2026/bad.txt"}); err == nil {
		t.Fatal("校验失败的对象不应落库")
	}

	// 路径越界必须被拒。
	if _, err := st.Put(ctx, objectcontract.PutRequest{
		Bucket: "docs", Key: "../../escape.txt", Body: bytes.NewReader(body),
	}); err == nil {
		t.Fatal("路径越界应被拒绝")
	}

	// 预签名：只支持 read/write，且给出到期时间。
	pr, err := st.Presign(ctx, objectcontract.PresignRequest{Ref: ref, TTL: time.Minute, Mode: "read"})
	if err != nil || pr.URL == "" || pr.ExpiresAt.IsZero() {
		t.Fatalf("预签名异常：%#v err=%v", pr, err)
	}
	if _, err := st.Presign(ctx, objectcontract.PresignRequest{Ref: ref, TTL: time.Minute, Mode: "delete"}); err == nil {
		t.Fatal("非法 mode 应被拒")
	}

	// 删除后不可再读；重复删除报 404。
	if err := st.Delete(ctx, objectcontract.DeleteRequest{Ref: ref, Cascade: true}); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if _, err := st.Get(ctx, ref); err == nil {
		t.Fatal("删除后不应可读")
	}
	if err := st.Delete(ctx, objectcontract.DeleteRequest{Ref: ref}); err == nil {
		t.Fatal("重复删除应报 OBJ-404-001")
	}
}

func readAll(rc io.ReadCloser) ([]byte, error) {
	defer rc.Close()
	return io.ReadAll(rc)
}

// rdbsqliteOpenPG 在测试里按需打开 PostgreSQL；未配 DSN 时用例已跳过。
func rdbsqliteOpenPG(dsn string) (rdbms.Store, error) {
	return pgstore.Open(dsn)
}

// repoRoot 向上找到 go.mod 所在目录。
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("未找到 go.mod")
	return ""
}
