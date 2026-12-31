// Package envnames 是「部署期配置项对应的环境变量名」的唯一一份。
//
// 为什么单独一个包：这些名字同时被三类代码读——
//   - 组件实现（C23 的连接串、C24 的地址、C25 的端点与凭据）
//   - 平台自检（`preflight` 的探针）
//   - 装配层（`boot` 按「这个变量非空」决定选哪个实现）
//
// 名字写三遍，迟早出现「自检连的是 A、运行时连的是 B」——那比不检查更糟：
// 报告全绿，而服务连不上。
//
// 但**不能让 preflight 去 import 组件实现**：架构门禁禁止直接引用
// 其他组件的 impl，而探针属于平台层。于是把名字下沉到这里：
// 平台层与实现层都只依赖一个不含任何逻辑的常量包。
package envnames

// 外部依赖。
const (
	// RedisAddr 非空即启用 C24 的 Redis 实现；为空用进程内实现。
	RedisAddr = "AEI_REDIS_ADDR"
	// PostgresDSN 非空即启用 C23 的 PostgreSQL 实现；为空用 SQLite。
	PostgresDSN = "AEI_PG_DSN"
	// S3Endpoint 非空即启用 C25 的 S3 兼容实现；为空用本地 fs。
	S3Endpoint = "AEI_S3_ENDPOINT"
	// S3Bucket 只给探针用：判「这个桶在不在」。业务写入的桶由框架决定。
	S3Bucket = "AEI_S3_BUCKET"
	// S3Region 影响 SigV4 的签名范围，不影响连通性。
	S3Region = "AEI_S3_REGION"
	// S3PathStyle 为真时用 `/bucket/key`（自建服务如 MinIO 的常规要求）。
	S3PathStyle = "AEI_S3_PATH_STYLE"
	// S3AccessKey / S3SecretKey 是 S3 形态的凭据；留空表示匿名访问。
	S3AccessKey = "AEI_S3_ACCESS_KEY"
	S3SecretKey = "AEI_S3_SECRET_KEY"
)

// 本地布局与密钥。
const (
	// MigrationsDir 显式指定迁移脚本根目录（方言无关的覆盖）。
	MigrationsDir = "AEI_MIGRATIONS_DIR"
	// DataDir 覆盖默认数据目录 `var/lib/aei`。
	DataDir = "AEI_DATA_DIR"
	// I18nDir 指向外部语言资源目录。
	I18nDir = "AEI_I18N_DIR"
	// MasterKey 覆盖 `<data_dir>/config/master.key`（生产建议由 KMS 注入）。
	MasterKey = "AEI_MASTER_KEY"
	// Offline 为真时禁止任何外网访问（离线部署）。
	Offline = "AEI_OFFLINE"
)
