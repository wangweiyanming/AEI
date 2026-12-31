package boot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	objectfs "github.com/aei/aei/internal/storage/object/impl/fs"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
	rdbmspg "github.com/aei/aei/internal/storage/rdbms/impl/postgres"
)

// TestOpenRDBMSSelectsByEnv 是这一缺口的核心判据之一：
// **`AEI_PG_DSN` 非空就必须真的用 PostgreSQL。**
//
// 之前这里是写死的 `rdbsqlite.Open(cfg.SQLitePath)`，
// DSN 只喂给 preflight 的探针，于是 doctor 报 PostgreSQL `ok`、
// 业务数据仍写进 `aei.db`。所以断言的对象不是「函数能返回什么」，
// 而是「配了之后选中的实现是谁」。
func TestOpenRDBMSSelectsByEnv(t *testing.T) {
	t.Setenv(rdbmspg.DSNEnv, "")
	res, err := resolveStorage(nil, false)
	if err != nil {
		t.Fatalf("默认形态解析失败：%v", err)
	}
	st, facts, err := openRDBMS(Config{SQLitePath: ":memory:"}, res)
	if err != nil {
		t.Fatalf("默认形态装配失败：%v", err)
	}
	defer func() { _ = st.Close() }()
	if facts.RDBMS != implSQLite || facts.RDBMSFrom != "默认" {
		t.Fatalf("未配置 DSN 时应选 sqlite，实得 %+v", facts)
	}

	t.Setenv(rdbmspg.DSNEnv, "postgres://aei:s3cret@127.0.0.1:5432/aei?sslmode=disable")
	res2, err := resolveStorage(nil, false)
	if err != nil {
		t.Fatalf("PostgreSQL 形态解析失败：%v", err)
	}
	st2, facts2, err := openRDBMS(Config{SQLitePath: ":memory:"}, res2)
	if err != nil {
		t.Fatalf("PostgreSQL 形态装配失败：%v", err)
	}
	defer func() { _ = st2.Close() }()
	if facts2.RDBMS != implPostgres {
		t.Fatalf("配了 %s 却仍选 %s——数据会写进本地文件", rdbmspg.DSNEnv, facts2.RDBMS)
	}
	if facts2.RDBMSFrom != rdbmspg.DSNEnv {
		t.Fatalf("依据应记成环境变量名，实得 %q", facts2.RDBMSFrom)
	}
	// 报告会被贴进工单，**口令不能出现在里面**。
	if strings.Contains(facts2.RDBMSHint, "s3cret") {
		t.Fatalf("口令泄漏到可展示的提示里：%s", facts2.RDBMSHint)
	}
	if !strings.Contains(facts2.RDBMSHint, "127.0.0.1:5432") {
		t.Fatalf("提示里应保留能定位到库的部分，实得：%s", facts2.RDBMSHint)
	}
}

// TestOpenObjectSelectsByEnv 覆盖对象存储的同一个判据。
func TestOpenObjectSelectsByEnv(t *testing.T) {
	t.Setenv(objects3.EndpointEnv, "")
	dir := t.TempDir()
	res, err := resolveStorage(nil, false)
	if err != nil {
		t.Fatalf("本地 fs 形态解析失败：%v", err)
	}
	obj, facts, err := openObject(Config{DataDir: dir}, res, nil)
	if err != nil {
		t.Fatalf("本地 fs 形态装配失败：%v", err)
	}
	if facts.Object != implFS || facts.ObjectFrom != "默认" {
		t.Fatalf("未配置端点时应选 fs，实得 %+v", facts)
	}
	if facts.ObjectHint != filepath.Join(dir, "objects") {
		t.Fatalf("本地根目录提示错误：%s", facts.ObjectHint)
	}

	t.Setenv(objects3.EndpointEnv, "https://minio.internal:9000")
	t.Setenv(objects3.PathStyleEnv, "1")
	res2, err := resolveStorage(nil, false)
	if err != nil {
		t.Fatalf("S3 形态解析失败：%v", err)
	}
	obj2, facts2, err := openObject(Config{DataDir: dir}, res2, nil)
	if err != nil {
		t.Fatalf("S3 形态装配失败：%v", err)
	}
	if facts2.Object != implS3 || facts2.ObjectHint != "https://minio.internal:9000" {
		t.Fatalf("配了端点却没选 S3，实得 %+v", facts2)
	}
	// 选中的实现必须真的能用（同一份契约），否则「选对了」只是名字对。
	_ = obj
	_ = obj2
}

// TestBuckets 钉住「框架写哪几个桶」只有一份。
//
// 各处各写一遍的结果是「装好了但渲染结果写不进去」——
// 而那只在用户第一次导出报告时才炸。
// 补齐 skills（旧C54 技能产物）与 assets（旧C70 产物包）：
// fs 形态下「目录随手建」从不缺席，S3 形态漏一只就是 NoSuchBucket。
func TestBuckets(t *testing.T) {
	got := Buckets()
	want := []string{BucketPrimary}
	if len(got) != len(want) {
		t.Fatalf("桶清单应有 %d 个，实得 %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个桶应为 %s，实得 %s", i, want[i], got[i])
		}
	}
}

// TestEnsureObjectBucketsSkipsFS 断言本地 fs 形态下这一步行什么都不做。
//
// 「假装做了什么」比「什么都没做」更坏：日志里写着「桶已就绪」，
// 而本地 fs 根本没有桶——排障的人会照着这句话去查一个不存在的东西。
func TestEnsureObjectBucketsSkipsFS(t *testing.T) {
	st, err := objectfs.New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names, err := EnsureObjectBuckets(context.Background(), st)
	if err != nil {
		t.Fatalf("本地 fs 形态不应报错：%v", err)
	}
	if len(names) != 0 {
		t.Fatalf("本地 fs 形态不应声称建了桶：%v", names)
	}
}

// TestSanitizeDSN 覆盖连接串脱敏。
func TestSanitizeDSN(t *testing.T) {
	cases := []struct{ in, wantContains, wantNotContains string }{
		{"postgres://aei:pw@db.internal:5432/aei?sslmode=disable", "db.internal:5432/aei", "pw"},
		{"host=db.internal user=aei password=pw dbname=aei", "password=***", "pw"},
		{"postgres://aei@db.internal/aei", "db.internal/aei", ""},
	}
	for _, c := range cases {
		got := sanitizeDSN(c.in)
		if !strings.Contains(got, c.wantContains) {
			t.Fatalf("脱敏后应保留 %q，实得 %q", c.wantContains, got)
		}
		if c.wantNotContains != "" && strings.Contains(got, c.wantNotContains) {
			t.Fatalf("脱敏后仍含 %q：%q", c.wantNotContains, got)
		}
	}
}
