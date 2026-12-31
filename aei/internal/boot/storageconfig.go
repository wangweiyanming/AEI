package boot

// 存储配置文件与三槽合并。
//
// 6.9.9 的口径是「三种形态共用一套配置模型，按形态切换实现」；把
// 三个选择点收到了环境变量上（AEI_PG_DSN / AEI_REDIS_ADDR / AEI_S3_*）。
// 把同一批选择点加一条**文件**来源：`<data_dir>/config/storage.json`，
// 让系统管理员在 C32 管理控制台里完成切换，而不是登录服务器改 systemd 单元。
//
// 双源合并的规则只有三条，按槽（rdbms / cache / object）独立判定：
//   - 环境变量非空 = 该槽被**锁定**：文件同槽也非空且值不同 ⇒ 冲突，启动拒绝；
//     值相同视为同一承诺（环境变量是部署级事实，From 记环境变量名）
//   - 环境变量为空、文件非空 ⇒ 用文件，From 记 `storage.json:<字段>`
//   - 两者皆空 ⇒ 默认实现（SQLite / 进程内 / 本地 fs），From 记「默认」
//
// 冲突**拒启**而不是「环境变量悄悄赢」：两个来源都在说话时静默挑一个，
// 就是把「配了 A 用了 B」这类只有比对数据才发现的事故重新引进来。
// 维护态（Config.Maintenance）例外——doctor 要能在配坏的现场跑起来，
// 冲突时按环境变量解析，文件的问题由 doctor 单独一行报出来。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	cacheredis "github.com/aei/aei/internal/storage/cache/impl/redis"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
)

// StorageConfigRel 是存储配置文件相对数据目录的路径。
const StorageConfigRel = "config/storage.json"

// StorageConfig 是 `<data_dir>/config/storage.json` 的形状。
//
// 三槽独立、全部可选：只配 postgres 就是「换库、其余不动」。
type StorageConfig struct {
	Postgres *StoragePostgres `json:"postgres,omitempty"`
	Redis    *StorageRedis    `json:"redis,omitempty"`
	S3       *StorageS3       `json:"s3,omitempty"`
}

// StoragePostgres 关系库槽。DSN 允许内联口令（与 models.json 的内联密钥
// 同一条先例：明文可落盘 0600、绝不回传、绝不进指纹）。
type StoragePostgres struct {
	DSN string `json:"dsn"`
}

// StorageRedis 缓存与队列槽。
//
// 凭据：口令允许内联落盘（与 postgres.dsn 内联
// 口令同一条先例：明文可落盘 0600、绝不回传、绝不进指纹）；留空时
// 回退读环境变量 AEI_REDIS_USERNAME / AEI_REDIS_PASSWORD——
// 「站点配地址、口令留在部署环境」是合法组合。
type StorageRedis struct {
	Addr     string `json:"addr"`               // host:port
	Username string `json:"username,omitempty"` // Redis 6.0+ ACL 用户名
	Password string `json:"password,omitempty"` // 口令；留空回退环境变量
}

// StorageS3 对象存储槽。密钥留空时回退读环境变量——
// 「站点配端点、密钥留在部署环境」是合法组合，不是兜底分支。
type StorageS3 struct {
	Endpoint  string `json:"endpoint"` // http(s)://host[:port]
	Region    string `json:"region,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
	AccessKey string `json:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty"`
}

// StorageConfigPath 返回存储配置文件的完整路径。
func StorageConfigPath(dataDir string) string {
	return filepath.Join(dataDir, StorageConfigRel)
}

// loadStorageConfig 读文件。文件不存在返回 (nil, nil)——
// 没改过存储配置是开箱形态的常态，不是错误。
func loadStorageConfig(dataDir string) (*StorageConfig, error) {
	path := StorageConfigPath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取存储配置失败（%s）：%w", path, err)
	}
	var f StorageConfig
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("存储配置不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	if problems := f.validateProblems(); len(problems) > 0 {
		return nil, fmt.Errorf("存储配置校验不过（%s）：%s", path, strings.Join(problems, "；"))
	}
	return &f, nil
}

// InspectStorageConfig 读现状 + 校验一次完成（供 C32 管理控制台与 doctor）。
//
// 与 InspectModelConfig 同一分工：文件不存在（nil, nil, nil）是诚实值；
// 语法错 / 未知字段（err）是读不懂；校验不过（problems 非空）是内容矛盾，
// 条目仍原样交回——配置坏了最需要看的就是里面写了什么。
func InspectStorageConfig(dataDir string) (*StorageConfig, []string, error) {
	path := StorageConfigPath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("读取存储配置失败（%s）：%w", path, err)
	}
	var f StorageConfig
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, nil, fmt.Errorf("存储配置不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	return &f, f.validateProblems(), nil
}

// validateProblems 校验内容；问题清单与「读不懂」严格分开。
//
// 这里只判「形状」，不判「能不能用」：DSN 连不连得上、Redis 在不在、
// 端点回不回应，是预检（Apply*）与探针（Test）的职责——形状合格的配置
// 配了一个连不上的目标，是「配了但目标坏了」，该在切换时红出来，
// 而不是让每次启动都替运维背这个锅。
func (f *StorageConfig) validateProblems() []string {
	var problems []string
	if f.Postgres != nil && strings.TrimSpace(f.Postgres.DSN) == "" {
		problems = append(problems, "postgres 槽已声明但 dsn 为空")
	}
	if f.Redis != nil {
		if strings.TrimSpace(f.Redis.Addr) == "" {
			problems = append(problems, "redis 槽已声明但 addr 为空")
		} else if _, _, err := net.SplitHostPort(strings.TrimSpace(f.Redis.Addr)); err != nil {
			problems = append(problems, "redis.addr 不是 host:port 形态："+f.Redis.Addr)
		}
	}
	if f.S3 != nil {
		ep := strings.TrimSpace(f.S3.Endpoint)
		if ep == "" {
			problems = append(problems, "s3 槽已声明但 endpoint 为空（密钥离开端点无处可用）")
		} else if !isHTTPURL(ep) {
			problems = append(problems, "s3.endpoint 不是 http(s)://host[:port] 形态："+ep)
		}
	}
	return problems
}

// validate 把问题清单收敛成单个错误（装配期与 Save 共用同一份判据）。
func (f *StorageConfig) validate() error {
	if problems := f.validateProblems(); len(problems) > 0 {
		return errors.New(strings.Join(problems, "；"))
	}
	return nil
}

// Save 写回配置文件。
//
// 与 ModelConfig.Save 同一条纪律：先写临时文件再改名（写一半被 Ctrl-C
// 掉，下一次启动读到的必须是完整的 JSON）；权限 0600——这个文件里
// 可能躺着带口令的 DSN 与 S3 密钥。
func (f *StorageConfig) Save(dataDir string) error {
	if err := f.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "config"), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	path := StorageConfigPath(dataDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------- 三槽合并 ----------

// From 的三种取值（供 StorageFacts 与站点视图共用， doctor 据此排版）。
const (
	fromDefault = "默认"
	// FromFilePrefix 让「依据」直接说清自己来自文件哪个字段。
	FromFilePrefix = "storage.json:"
)

// resolvedStorage 是装配期三槽解析的**唯一结果**：
// 三个 open* 只认它，谁都不许再各自去读环境变量——三个选择点
// 收在一处（storage.go）的纪律，在双源之后靠这个结构延续。
type resolvedStorage struct {
	// 关系库槽
	pgDSN  string // 空 = SQLite
	pgFrom string
	// 缓存与队列槽
	redisAddr string // 空 = 进程内
	redisFrom string
	redisUser string // ACL 用户名
	redisPass string // 口令：env 优先、文件兜底（S3 密钥同款）；不进 Facts、不进日志
	// 对象存储槽
	s3Cfg  *objects3.Config // nil = 本地 fs
	s3From string
	s3Hint string
}

// resolveStorage 合并环境变量与文件两个来源。
//
// maintenance=true 是维护态的宽容解析：冲突按环境变量走、文件坏按
// 「文件缺席」走——doctor / uninstall 不能死在配置上。
// serve / up 走严格解析（maintenance=false），冲突与坏文件都是启动失败。
func resolveStorage(sc *StorageConfig, maintenance bool) (resolvedStorage, error) {
	var res resolvedStorage

	// 关系库：AEI_PG_DSN vs postgres.dsn
	envDSN := strings.TrimSpace(os.Getenv(EnvPostgresDSN))
	fileDSN := ""
	if sc != nil && sc.Postgres != nil {
		fileDSN = strings.TrimSpace(sc.Postgres.DSN)
	}
	switch {
	case envDSN != "" && fileDSN != "" && envDSN != fileDSN:
		if !maintenance {
			return res, fmt.Errorf("关系库槽两源冲突：%s=%s 而 storage.json:postgres.dsn=%s；"+
				"两个来源各说各话时启动拒绝——请清掉其中一个（改文件后重启，或 unset 环境变量）",
				EnvPostgresDSN, sanitizeDSN(envDSN), sanitizeDSN(fileDSN))
		}
		res.pgDSN, res.pgFrom = envDSN, EnvPostgresDSN
	case envDSN != "":
		res.pgDSN, res.pgFrom = envDSN, EnvPostgresDSN
	case fileDSN != "":
		res.pgDSN, res.pgFrom = fileDSN, FromFilePrefix+"postgres.dsn"
	default:
		res.pgFrom = fromDefault
	}

	// 缓存与队列：AEI_REDIS_ADDR vs redis.addr
	envAddr := strings.TrimSpace(os.Getenv(EnvRedisAddr))
	fileAddr := ""
	if sc != nil && sc.Redis != nil {
		fileAddr = strings.TrimSpace(sc.Redis.Addr)
	}
	switch {
	case envAddr != "" && fileAddr != "" && envAddr != fileAddr:
		if !maintenance {
			return res, fmt.Errorf("缓存槽两源冲突：%s=%s 而 storage.json:redis.addr=%s；"+
				"两个来源各说各话时启动拒绝——请清掉其中一个",
				EnvRedisAddr, envAddr, fileAddr)
		}
		res.redisAddr, res.redisFrom = envAddr, EnvRedisAddr
	case envAddr != "":
		res.redisAddr, res.redisFrom = envAddr, EnvRedisAddr
	case fileAddr != "":
		res.redisAddr, res.redisFrom = fileAddr, FromFilePrefix+"redis.addr"
	default:
		res.redisFrom = fromDefault
	}
	// 凭据：环境变量优先、文件兜底——
	// 与 S3 密钥同一条规则。凭据不参与「两源冲突」判定：addr 才是
	// 槽的身份（谁赢跟谁走已由上面判了），口令是附属于目标的凭据，
	// 两个来源各给一份口令时挑得出一确定值即可，报「冲突拒启」
	// 反而让「环境变量配了口令、文件里躺着旧口令」这种正常迁移
	// 态无法启动。
	if res.redisAddr != "" {
		res.redisUser = strings.TrimSpace(os.Getenv(cacheredis.UsernameEnv))
		res.redisPass = strings.TrimSpace(os.Getenv(cacheredis.PasswordEnv))
		fileUser, filePass := "", ""
		if sc != nil && sc.Redis != nil {
			fileUser, filePass = strings.TrimSpace(sc.Redis.Username), strings.TrimSpace(sc.Redis.Password)
		}
		if res.redisUser == "" {
			res.redisUser = fileUser
		}
		if res.redisPass == "" {
			res.redisPass = filePass
		}
	}

	// 对象存储：AEI_S3_ENDPOINT vs s3.endpoint
	envEP := strings.TrimSpace(os.Getenv(EnvS3Endpoint))
	fileEP := ""
	if sc != nil && sc.S3 != nil {
		fileEP = strings.TrimSpace(sc.S3.Endpoint)
	}
	switch {
	case envEP != "" && fileEP != "" && envEP != fileEP:
		if !maintenance {
			return res, fmt.Errorf("对象存储槽两源冲突：%s=%s 而 storage.json:s3.endpoint=%s；"+
				"两个来源各说各话时启动拒绝——请清掉其中一个",
				EnvS3Endpoint, envEP, fileEP)
		}
		cfg3 := objects3.FromEnv()
		res.s3Cfg, res.s3From = &cfg3, EnvS3Endpoint
		res.s3Hint = envEP
	case envEP != "":
		cfg3 := objects3.FromEnv()
		res.s3Cfg, res.s3From = &cfg3, EnvS3Endpoint
		res.s3Hint = envEP
	case fileEP != "":
		res.s3Cfg, res.s3From = fileS3Config(sc.S3), FromFilePrefix+"s3.endpoint"
		res.s3Hint = fileEP
	default:
		res.s3From = fromDefault
	}
	return res, nil
}

// fileS3Config 把文件的 s3 槽翻译成实现配置。
//
// 密钥留空时回退读环境变量（AEI_S3_ACCESS_KEY / AEI_S3_SECRET_KEY）：
// 「站点配端点、密钥留在部署环境」是真实运维形态——密钥不落盘也是
// 一部分现场的安全要求。区域与访问风格以文件为准，文件没写就留空，
// 由实现按默认兜底（与 FromEnv 的行为一致）。
func fileS3Config(f *StorageS3) *objects3.Config {
	cfg := objects3.Config{
		Endpoint:  strings.TrimSpace(f.Endpoint),
		Region:    strings.TrimSpace(f.Region),
		PathStyle: f.PathStyle,
		AccessKey: strings.TrimSpace(f.AccessKey),
		SecretKey: strings.TrimSpace(f.SecretKey),
		// 健康探测探业务主桶而不是 endpoint 根：真 S3 对根的 HEAD 一律 405，
		// 旧探针把健康端点误报成「凭据被拒」。
		// 运行态健康与切换前探针共用同一落点，两处结论才不会各说各话。
		HealthBucket: BucketPrimary,
	}
	if cfg.AccessKey == "" {
		cfg.AccessKey = strings.TrimSpace(os.Getenv(objects3.AccessKeyEnv))
	}
	if cfg.SecretKey == "" {
		cfg.SecretKey = strings.TrimSpace(os.Getenv(objects3.SecretKeyEnv))
	}
	return &cfg
}

// envSlotLocked 判断某槽是否被环境变量锁定（站点视图与写路径共用同一份判据）。
//
// 锁定 = 环境变量非空：这时站点的任何写操作都会被拒（409），
// 因为写下去也只是与启动来源打架——「配了却不生效」在存储槽上
// 表现为「页面说切好了、数据还在原地」，比写不进去更坏。
func envSlotLocked(slot string) bool {
	switch slot {
	case "postgres":
		return strings.TrimSpace(os.Getenv(EnvPostgresDSN)) != ""
	case "redis":
		return strings.TrimSpace(os.Getenv(EnvRedisAddr)) != ""
	case "s3":
		return strings.TrimSpace(os.Getenv(EnvS3Endpoint)) != ""
	}
	return false
}

// dsnsEqual 供测试与预检判断「两份 DSN 指向同一承诺」。
func dsnsEqual(a, b string) bool {
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}
