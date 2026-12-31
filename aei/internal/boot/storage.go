package boot

// 外部存储的实现选择。
//
// 6.2.3 / 6.6.5 承诺「三种形态共用一套配置模型，按形态切换实现」。之前这句话只对 C24（缓存）成立：关系库写死 `rdbsqlite.Open`、对象存储写死
// `objectfs.New`，而 `AEI_PG_DSN` / `AEI_S3_*` 只喂给 `preflight` 的探针。
// 于是出现一种最难查的错——**报告是对的，结论是错的**：
// `doctor` 报 PostgreSQL `ok`（探针真的连上了），业务数据却仍写进 `aei.db`。
//
// 这里把三个选择点摆在同一处，形状与 `openCache` 一致：
//   - 关系库：`AEI_PG_DSN` 非空 → PostgreSQL，否则 SQLite
//   - 对象存储：`AEI_S3_ENDPOINT` 非空 → S3 兼容，否则本地 `fs`
//
// **只做选择，不做连接**：`boot.New` 在任何环境变量缺失或服务不可达时都不能
// 变成网络阻塞点（`aei doctor` 要能照常把外部服务报成 error）。
// 连接失败由第一句真实语句暴露，而 `doctor` 的探针负责提前说清楚。

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/aei/aei/internal/platform/metrics"
	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	objectcontract "github.com/aei/aei/internal/storage/object/contract"
	objectfs "github.com/aei/aei/internal/storage/object/impl/fs"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbmspg "github.com/aei/aei/internal/storage/rdbms/impl/postgres"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// 关系库 / 对象存储的实现标识（供 doctor 与人读）。
const (
	implSQLite   = "sqlite"
	implPostgres = "postgres"
	implFS       = "fs"
	implS3       = "s3"
)

// 装配层的三个判据变量（导出给 `aei doctor`）。
//
// doctor 要判「环境变量说了什么」与「实现选了什么」是否一致，
// 而它是另一个包。让那边写字符串字面量，等于把「名字只有一份」
// 这条要求交给记性——这里导出，编译器替我们记住。
const (
	EnvPostgresDSN = rdbmspg.DSNEnv
	EnvS3Endpoint  = objects3.EndpointEnv
	EnvRedisAddr   = cacheredis.AddrEnv
)

// StorageFacts 记录装配期**实际选中**的存储实现。
//
// 存在的唯一理由：让「配了什么」与「用了什么」在同一行里能对起来。
// 缺陷正是这两者从来没有在同一个地方出现过——
// 探针看环境变量，运行时看代码里写死的那行 `Open`。
type StorageFacts struct {
	RDBMS      string // sqlite / postgres
	RDBMSHint  string // SQLite 文件路径，或 PostgreSQL 的 host/db（**不含口令**）
	RDBMSFrom  string // 依据：环境变量名或「默认」
	Cache      string // memory / redis
	CacheHint  string
	CacheFrom  string
	Object     string // fs / s3
	ObjectHint string // 本地根目录，或 S3 端点
	ObjectFrom string
}

// Storage 返回装配期实际选中的存储实现。
func (s *System) Storage() StorageFacts {
	if s == nil {
		return StorageFacts{}
	}
	return s.storage
}

// BucketPrimary 是业务对象的主桶（经验材料、技能包、输入产物都落这里）。
const BucketPrimary = "aei"

// Buckets 返回框架会写入的全部桶名（Lite 只保留业务主桶）。
func Buckets() []string {
	return []string{BucketPrimary}
}

// EnsureObjectBuckets 在 S3 形态下把全部桶建出来（幂等）。
//
// 非 S3 形态直接返回 nil：本地 fs 没有桶的概念，这里不该假装做了什么。
func EnsureObjectBuckets(ctx context.Context, obj objectcontract.ObjectStore) ([]string, error) {
	s3st, ok := obj.(*objects3.Store)
	if !ok {
		return nil, nil
	}
	created := make([]string, 0, len(Buckets()))
	for _, b := range Buckets() {
		if err := s3st.EnsureBucket(ctx, b); err != nil {
			return created, err
		}
		created = append(created, b)
	}
	return created, nil
}

// openRDBMS 选 C23 的实现：`AEI_PG_DSN` 非空走 PostgreSQL，否则 SQLite
//
// **非空就是承诺**：配置了却悄悄退回 SQLite，等于把「换库」这件事
// 变成一次只有比对数据文件才发现的静默失败。因此这里不设兜底分支。
func openRDBMS(cfg Config, res resolvedStorage) (rdbmscontract.Store, StorageFacts, error) {
	f := StorageFacts{}
	if res.pgDSN != "" {
		st, err := rdbmspg.Open(res.pgDSN)
		if err != nil {
			return nil, f, err
		}
		f.RDBMS = implPostgres
		f.RDBMSHint = sanitizeDSN(res.pgDSN)
		f.RDBMSFrom = res.pgFrom
		return st, f, nil
	}
	st, err := rdbsqlite.Open(cfg.SQLitePath)
	if err != nil {
		return nil, f, err
	}
	f.RDBMS = implSQLite
	f.RDBMSHint = sqliteHint(cfg.SQLitePath)
	f.RDBMSFrom = res.pgFrom
	return st, f, nil
}

// sqliteHint 给出便于辨认的 SQLite 落点（不泄漏完整路径以外的信息）。
func sqliteHint(path string) string {
	if path == "" {
		return "(默认) <data_dir>/aei.db"
	}
	return path
}

// openObject 选 C25 的实现：`AEI_S3_ENDPOINT` 非空走 S3 兼容，否则本地 fs
//
// 凭据在内存里交给实现；**不进日志、不回传**（`Config` 的注释本来就这么
// 要求，这里只是把它接上）。文件来源时凭据允许来自文件或环境变量
// （见 fileS3Config）——「站点配端点、密钥留在部署环境」是合法组合。
func openObject(cfg Config, res resolvedStorage, reg metrics.Registry) (objectcontract.ObjectStore, StorageFacts, error) {
	f := StorageFacts{Object: implFS, ObjectFrom: res.s3From}
	if res.s3Cfg != nil {
		st, err := objects3.New(*res.s3Cfg, reg)
		if err != nil {
			return nil, f, err
		}
		f.Object = implS3
		f.ObjectHint = res.s3Hint
		return st, f, nil
	}
	st, err := objectfs.New(filepath.Join(cfg.DataDir, "objects"), reg)
	if err != nil {
		return nil, f, err
	}
	f.ObjectHint = filepath.Join(cfg.DataDir, "objects")
	return st, f, nil
}

// SanitizeDSN 对外暴露的口令摘除：CLI / 站点视图打印文件里的 DSN 时
// 走这一个入口，而不是各自再写一份「哪段是口令」的判定——
// 判定只要有两份，迟早漏掉一种写法（URL 形态 / key=value 形态）。
func SanitizeDSN(dsn string) string { return sanitizeDSN(dsn) }

// sanitizeDSN 把连接串里的口令摘掉，只留能定位到库的那部分。
//
// doctor 的输出会被贴进工单与聊天窗口；一个带明文口令的 DSN 贴在那种地方，
// 等于把库的写权限散了出去。判据很简单：**这段文本里不能出现口令**。
func sanitizeDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		// 非 URL 形态（`host=... password=...`）也要摘：按空格切成键值对处理。
		return sanitizeKVDSN(dsn)
	}
	if u.User != nil {
		if _, hasPwd := u.User.Password(); hasPwd {
			u.User = url.User(u.User.Username())
		}
	}
	return u.String()
}

// sanitizeKVDSN 处理 `key=value` 形态的连接串。
func sanitizeKVDSN(dsn string) string {
	fields := strings.Fields(dsn)
	for i, f := range fields {
		if k, _, ok := strings.Cut(f, "="); ok && strings.EqualFold(strings.TrimSpace(k), "password") {
			fields[i] = k + "=***"
		}
	}
	return strings.Join(fields, " ")
}

// ModelConfig 返回装配期读到的外部模型配置。
//
// 维护态（Config.Maintenance）恒为 nil——那正是「跳过模型接入」的判据，
// 也是用例能分辨「跳过了」与「读到了但恰好是空的」的唯一方式。
func (s *System) ModelConfig() *ModelConfig {
	if s == nil {
		return nil
	}
	s.modelCfgMu.RLock()
	defer s.modelCfgMu.RUnlock()
	return s.modelCfg
}

// setModelConfig 换掉当前的模型配置。
//
// 只换指针、不就地改：就地改一份正在被读的结构，等于让调用方读到
// 「一半旧一半新」的配置——那种配置过得了任何一次单点校验，却谁也没写过。
func (s *System) setModelConfig(f *ModelConfig) {
	s.modelCfgMu.Lock()
	defer s.modelCfgMu.Unlock()
	s.modelCfg = f
}
