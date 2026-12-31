package boot

// C32 存储配置写路径在整机上的投影。
//
// 端口后面就是 `<data_dir>/config/storage.json`——CLI `aei storage` 与
// C32 管理控制台共用同一份读写函数（storageconfig.go），判据只有一份。
// 与模型接入的不同点全在**预检**：切换存储是整个部署的数据落点变化，
// 写盘之前必须把「重启后真的能用」先证一遍——
//   - pg_set：连目标库 → 跑迁移 → 建首管理员（口令只回一次）
//   - redis_set：PING 通才写
//   - s3_set：连端点 → 三个桶就绪才写
// 预检失败不落盘：半份配置落盘，下一次重启就会把全站锁在门外。

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	adc "github.com/aei/aei/internal/delivery/adminconsole/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	iamlocal "github.com/aei/aei/internal/governance/iam/impl/local"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/preflight"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbmspg "github.com/aei/aei/internal/storage/rdbms/impl/postgres"
)

// 预检的超时上限：装配层拦一道，不让一次对不可达主机的连接把
// HTTP 请求拖到网关超时——预检红得快，操作者改得才快。
const storagePrecheckTimeout = 30 * time.Second

// adcStorageProvisioner 是存储配置写路径与预检的端口实现。
type adcStorageProvisioner struct{ sys *System }

var _ adc.StorageProvisioner = adcStorageProvisioner{}

// Inspect 读现状 + 校验一次完成。运行时三槽取装配期 StorageFacts——
// 「站点说的」与「装配选的」是同一份事实，不在这再造第二份判据。
func (p adcStorageProvisioner) Inspect(_ context.Context) (adc.StorageView, error) {
	f, problems, err := InspectStorageConfig(p.sys.dataDir)
	if err != nil {
		return adc.StorageView{}, adc.ErrDependencyUnavailable.Clone().
			WithDetail("port", "storage").WithDetail("why", err.Error())
	}
	file := adc.StorageFileView{
		Path:     StorageConfigPath(p.sys.dataDir),
		Exists:   f != nil,
		Problems: problems,
	}
	if f != nil {
		if f.Postgres != nil {
			file.Postgres = &adc.StoragePGView{
				DSNHint:       sanitizeDSN(f.Postgres.DSN),
				HasInlineCred: dsnHasPassword(f.Postgres.DSN),
			}
		}
		if f.Redis != nil {
			file.Redis = &adc.StorageRedisView{
				Addr: f.Redis.Addr,
				// 凭据只报事实：明文不出本站。
				UsernameSet: f.Redis.Username != "",
				PasswordSet: f.Redis.Password != "",
			}
		}
		if f.S3 != nil {
			file.S3 = &adc.StorageS3View{
				Endpoint: f.S3.Endpoint, Region: f.S3.Region, PathStyle: f.S3.PathStyle,
				AccessKeySet: f.S3.AccessKey != "", SecretKeySet: f.S3.SecretKey != "",
			}
		}
	}
	facts := p.sys.Storage()
	pending := func(fileSet bool, locked bool, impl, want string) bool {
		return fileSet && !locked && impl != want
	}
	slots := []adc.StorageSlotView{
		{
			Slot: "rdbms", Impl: facts.RDBMS, Hint: facts.RDBMSHint, From: facts.RDBMSFrom,
			EnvLocked: envSlotLocked("postgres"),
			Pending:   pending(f != nil && f.Postgres != nil, envSlotLocked("postgres"), facts.RDBMS, implPostgres),
		},
		{
			Slot: "cache", Impl: facts.Cache, Hint: facts.CacheHint, From: facts.CacheFrom,
			EnvLocked: envSlotLocked("redis"),
			Pending:   pending(f != nil && f.Redis != nil, envSlotLocked("redis"), facts.Cache, "redis"),
		},
		{
			Slot: "object", Impl: facts.Object, Hint: facts.ObjectHint, From: facts.ObjectFrom,
			EnvLocked: envSlotLocked("s3"),
			Pending:   pending(f != nil && f.S3 != nil, envSlotLocked("s3"), facts.Object, implS3),
		},
	}
	return adc.StorageView{File: file, Slots: slots}, nil
}

// Test 连接探针：只读、按参数、不落盘。
//
// pg / redis 直接复用 preflight 的探针——doctor 的「外部服务」段用的就是
// 同一份探针，两边结论不会各说各话；s3 用实现自己的签名 HEAD（匿名探针
// 对「凭据对不对」给不出结论，而切换恰恰最需要知道凭据那一步）。
func (p adcStorageProvisioner) Test(ctx context.Context, req adc.StorageTestRequest) (adc.StorageTestResult, error) {
	switch {
	case req.Postgres != nil:
		dsn := strings.TrimSpace(req.Postgres.DSN)
		res := preflight.SQLProbe{Driver: "postgres", DSN: dsn}.Check(ctx)
		return adc.StorageTestResult{
			Slot: "postgres", Ok: res.Status == preflight.StatusOK,
			Detail: probeDetail(res),
		}, nil
	case req.Redis != nil:
		addr := strings.TrimSpace(req.Redis.Addr)
		// 探针带上操作者给的凭据：带口令的 Redis
		// 用匿名 PING 只会得到 NOAUTH，探出「不可用」而真相是「没给口令」。
		res := preflight.RedisProbe{
			Addr:     addr,
			Username: strings.TrimSpace(req.Redis.Username),
			Password: strings.TrimSpace(req.Redis.Password),
		}.Check(ctx)
		return adc.StorageTestResult{
			Slot: "redis", Ok: res.Status == preflight.StatusOK,
			Detail: probeDetail(res),
		}, nil
	default:
		cfg := s3CfgFromInput(*req.S3)
		st, err := objects3.New(cfg, nil)
		if err != nil {
			return adc.StorageTestResult{Slot: "s3", Ok: false,
				Detail: "构造端点客户端失败：" + err.Error()}, nil
		}
		rep := st.Health()
		ok := rep.Status == health.Healthy
		detail := ""
		if len(rep.Checks) > 0 {
			detail = rep.Checks[0].Detail
		}
		switch {
		case rep.Status == health.Healthy:
			// 200：桶在、签名过。
		case rep.Status == health.Degraded && strings.HasPrefix(detail, "404"):
			// 探测桶尚未创建：签名已通过校验（凭据错会回 403 而不是 404），
			// 建桶发生在切换动作里（EnsureObjectBuckets 幂等）——这一步
			// 对「凭据对不对」已有结论，按通过交回并如实说明桶态。
			// Detail 的 "404 " 前缀来自 Health 落桶形态回写的 resp.Status，
			// 两处同一份文件里改，形状不会被第三方悄悄换掉。
			ok = true
			detail = "端点可达、签名校验通过（探测桶尚未创建，执行切换时会幂等建桶）：" + detail
		case rep.Status == health.Degraded:
			detail = "端点可达但请求被拒（多半是凭据或权限）：" + detail
		default:
			if detail == "" {
				detail = "端点探测失败"
			}
		}
		return adc.StorageTestResult{Slot: "s3", Ok: ok, Detail: detail}, nil
	}
}

// probeDetail 把 preflight 的结论拼成一句话（探针失败是结果，不是错误）。
func probeDetail(res preflight.Result) string {
	if res.Status == preflight.StatusOK {
		return res.Detail
	}
	detail := res.Detail
	if res.Advice != "" {
		detail += "；建议：" + res.Advice
	}
	return detail
}

// load 读出可写的配置。**拒绝在坏配置上继续写**（与模型写路径同一条纪律）：
// 语法错是 503（机器/文件的事），校验不过是 422（内容的事，清单原样交回）。
func (p adcStorageProvisioner) load() (*StorageConfig, error) {
	f, _, err := InspectStorageConfig(p.sys.dataDir)
	if err != nil {
		return nil, adc.ErrDependencyUnavailable.Clone().
			WithDetail("port", "storage").WithDetail("why", err.Error())
	}
	if f == nil {
		return &StorageConfig{}, nil
	}
	if problems := f.validateProblems(); len(problems) > 0 {
		return nil, adc.ErrConfigInvalid.Clone().
			WithDetail("why", "文件里已有一份过不了校验的配置，先修复再变更：").
			WithDetail("problems", strings.Join(problems, "；"))
	}
	return f, nil
}

// save 校验与落盘分开报：校验错误是 422（操作者改内容能解决），
// 磁盘故障是 503（得去修机器）。
func (p adcStorageProvisioner) save(f *StorageConfig) error {
	if err := f.validate(); err != nil {
		return adc.ErrConfigInvalid.Clone().WithDetail("why", err.Error())
	}
	if err := f.Save(p.sys.dataDir); err != nil {
		return adc.ErrDependencyUnavailable.Clone().
			WithDetail("port", "storage").WithDetail("why", err.Error())
	}
	return nil
}

// requireNotLocked 环境变量锁定的槽一律拒写（409）。
//
// 这不是「配了却不生效」的防护性提示，而是把它掐死在写之前：允许写下去，
// 下一次重启就会撞上「两源冲突、启动拒绝」——把整个站锁在门外。
func requireNotLocked(slot, envName string) error {
	if envSlotLocked(slot) {
		return adc.ErrConflictingState.Clone().
			WithDetail("why", "该槽已被环境变量 "+envName+" 锁定：改环境变量或 unset 后重启，"+
				"站点的写操作才会被接受（写了也只是与启动来源打架）")
	}
	return nil
}

// ApplyPG 预检并写关系库槽。
//
// 预检三步缺一不可，顺序也是刻意的：
//  1. 连目标库并迁移到当前版本——连不上的库**现在**红，而不是重启后
//  2. 建首管理员——新库没有 iam_accounts，切过去管理员就登不进控制台，
//     那是「把自己锁在门外」的标准形状；口令只随本次回执传出一次
//  3. 三步全过才落盘
func (p adcStorageProvisioner) ApplyPG(ctx context.Context, in adc.StoragePGInput) (adc.StorageApplyOutcome, error) {
	var zero adc.StorageApplyOutcome
	if err := requireNotLocked("postgres", EnvPostgresDSN); err != nil {
		return zero, err
	}
	f, err := p.load()
	if err != nil {
		return zero, err
	}
	dsn := strings.TrimSpace(in.DSN)
	if dsn == "" {
		return zero, adc.ErrConfigInvalid.Clone().WithDetail("field", "postgres.dsn")
	}
	cctx, cancel := context.WithTimeout(ctx, storagePrecheckTimeout)
	defer cancel()

	// ① 连目标库并迁移（sql.Open 是惰性的，Migrate 才是真连接）
	st, err := rdbmspg.Open(dsn)
	if err != nil {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "目标库打开失败（检查 DSN 语法与驱动）："+err.Error())
	}
	defer st.Close()
	mig, err := st.Migrate(cctx, rdbmscontract.MigrateRequest{TargetVersion: instVersion})
	if err != nil {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "目标库迁移失败（库未就绪或权限不足）："+err.Error())
	}

	// ② 首管理员 + **用读路径与登录路径各证一次**
	created, secret, err := pgEnsureLoginable(cctx, st)
	if err != nil {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "目标库上准备登录账号失败："+err.Error())
	}

	// ③ 落盘
	f.Postgres = &StoragePostgres{DSN: dsn}
	if err := p.save(f); err != nil {
		return zero, err
	}
	// 回执的每一句都要能被验证。
	//
	// 原来写的是「目标库已迁移到 0031」——这句话在运维读来是「数据搬过去了」，
	// 于是切库后看不见旧账号就被当成缺陷报上来。实际做的只有两件事：
	// 建表结构、建首管理员。**账号与业务数据一条都不搬**，所以回执必须先说这句，
	// 而不是把「schema 迁移」写成「迁移」。
	//
	// 文案抽成函数：判据要能直接调它验三件事（说了什么 / 没说什么 / 版本号是否
	// 来自当次迁移结果而不是硬编码）。写在 return 里就没法单独喂假值。
	return adc.StorageApplyOutcome{
		Message:      pgSetReceipt(mig.To, created),
		MigratedTo:   mig.To,
		AdminCreated: created,
		AdminSecret:  secret,
	}, nil
}

// pgSetReceipt 生成 pg_set 的回执文案。
//
// 三条纪律：
//  1. **先说不做什么**——「原有账号与业务数据不搬迁」放在最前。回执是操作者
//     唯一的依据，而「迁移」这个词天然被读成搬数据；不说这句，切库后看不见
//     旧账号就会被当成缺陷。
//  2. **版本号必须由调用方传进来**（`mig.To`），不许在文案里写死。写死的数字
//     会在下一次迁移之后变成一句谎话，而且没人会回头改它。
//  3. **不许说「用原口令」**。原话是「新库中首个管理员 admin
//     已存在（未重置口令，用原口令登录）」——「原口令」在操作者读来就是
//     「我现在用的这个」，而它指的是**那个库当初设的口令**，两者毫无关系。
//     同事真机上就是这样登不进去、又不知道该怎么办，最后靠删 storage.json
//     回滚才恢复。缺的从来不是「提没提」，是「说不说得清」。
func pgSetReceipt(to string, created bool) string {
	msg := "预检通过：schema 已迁移到 " + to + "（只建表结构；原有账号与业务数据不搬迁）；"
	if created {
		msg += "首个管理员 admin 已在新库创建并当场验证过登录——" +
			"初始口令仅本次显示，登录后请立刻修改；SQLite 侧账号与口令从此不再生效"
		return msg
	}
	msg += "新库里已有一个 admin 账号，本次未重置口令、也没有验证过它——" +
		"它的口令不在这台机器上，与你现在用的那个不是同一个。" +
		"切过去之后请用那个库当初设定的口令登录；不知道它的话有两条出路：" +
		"在目标库清空 iam_accounts 后重新执行 pg_set（会新建并只显示一次口令），" +
		"或删掉 config/storage.json 回滚到 SQLite"
	return msg
}

// RemovePG 清关系库槽（重启后回 SQLite）。
//
// 回退后的管理员口令回到 SQLite 里的旧账号——回执靠前端文案说清
// （契约的 RemovePG 只报错误，这条须知不占错误通道）。
func (p adcStorageProvisioner) RemovePG(_ context.Context) error {
	if err := requireNotLocked("postgres", EnvPostgresDSN); err != nil {
		return err
	}
	f, err := p.load()
	if err != nil {
		return err
	}
	if f.Postgres == nil {
		return adc.ErrTargetNotFound.Clone().
			WithDetail("field", "postgres").WithDetail("why", "关系库槽本来就没有配置过")
	}
	f.Postgres = nil
	return p.save(f)
}

// ApplyRedis 预检（PING）并写缓存槽。
func (p adcStorageProvisioner) ApplyRedis(ctx context.Context, in adc.StorageRedisInput) (adc.StorageApplyOutcome, error) {
	var zero adc.StorageApplyOutcome
	if err := requireNotLocked("redis", EnvRedisAddr); err != nil {
		return zero, err
	}
	f, err := p.load()
	if err != nil {
		return zero, err
	}
	addr := strings.TrimSpace(in.Addr)
	if addr == "" {
		return zero, adc.ErrConfigInvalid.Clone().WithDetail("field", "redis.addr")
	}
	user := strings.TrimSpace(in.Username)
	pass := strings.TrimSpace(in.Password)
	cctx, cancel := context.WithTimeout(ctx, storagePrecheckTimeout)
	defer cancel()
	// 预检凭据必须与运行时同判：带口令的 Redis
	// 用匿名 PING 过不了——预检红在写盘之前，而不是重启后全站锁在门外。
	res := preflight.RedisProbe{Addr: addr, Username: user, Password: pass}.Check(cctx)
	if res.Status != preflight.StatusOK {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "Redis 预检失败："+probeDetail(res))
	}
	f.Redis = &StorageRedis{Addr: addr, Username: user, Password: pass}
	if err := p.save(f); err != nil {
		return zero, err
	}
	msg := "预检通过：Redis 在 " + addr + " 响应 PING"
	if pass != "" {
		msg += "（口令已随本次切换落盘，0600）"
	}
	return adc.StorageApplyOutcome{Message: msg}, nil
}

// RemoveRedis 清缓存槽（重启后回进程内缓存）。
func (p adcStorageProvisioner) RemoveRedis(_ context.Context) error {
	if err := requireNotLocked("redis", EnvRedisAddr); err != nil {
		return err
	}
	f, err := p.load()
	if err != nil {
		return err
	}
	if f.Redis == nil {
		return adc.ErrTargetNotFound.Clone().
			WithDetail("field", "redis").WithDetail("why", "缓存槽本来就没有配置过")
	}
	f.Redis = nil
	return p.save(f)
}

// ApplyObject 预检（连端点 + 三桶就绪）并写对象存储槽。
//
// 建桶发生在预检里而不是切换后第一次写入时——「装好了但渲染结果
// 写不进去」只有在用户第一次导出报告时才会炸，那是把安装期的债
// 挪到了最难定位的时点（Buckets/EnsureObjectBuckets 注释的初衷）。
func (p adcStorageProvisioner) ApplyObject(ctx context.Context, in adc.StorageS3Input) (adc.StorageApplyOutcome, error) {
	var zero adc.StorageApplyOutcome
	if err := requireNotLocked("s3", EnvS3Endpoint); err != nil {
		return zero, err
	}
	f, err := p.load()
	if err != nil {
		return zero, err
	}
	cfg := s3CfgFromInput(in)
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return zero, adc.ErrConfigInvalid.Clone().WithDetail("field", "s3.endpoint")
	}
	cctx, cancel := context.WithTimeout(ctx, storagePrecheckTimeout)
	defer cancel()
	st, err := objects3.New(cfg, nil)
	if err != nil {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "构造端点客户端失败："+err.Error())
	}
	defer st.Close()
	buckets, err := EnsureObjectBuckets(cctx, st)
	if err != nil {
		return zero, adc.ErrDependencyUnavailable.Clone().
			WithDetail("why", "对象存储预检失败（端点不可达或无建桶权限；自建服务通常需要 path_style=true）："+err.Error())
	}
	f.S3 = &StorageS3{
		Endpoint:  strings.TrimSpace(in.Endpoint),
		Region:    strings.TrimSpace(in.Region),
		PathStyle: in.PathStyle,
		AccessKey: strings.TrimSpace(in.AccessKey),
		SecretKey: strings.TrimSpace(in.SecretKey),
	}
	if err := p.save(f); err != nil {
		return zero, err
	}
	return adc.StorageApplyOutcome{
		Message: fmt.Sprintf("预检通过：对象存储可达，%d 个桶已就绪（已存在的不重复建）", len(buckets)),
		Buckets: buckets,
	}, nil
}

// RemoveObject 清对象存储槽（重启后回本地 fs）。
func (p adcStorageProvisioner) RemoveObject(_ context.Context) error {
	if err := requireNotLocked("s3", EnvS3Endpoint); err != nil {
		return err
	}
	f, err := p.load()
	if err != nil {
		return err
	}
	if f.S3 == nil {
		return adc.ErrTargetNotFound.Clone().
			WithDetail("field", "s3").WithDetail("why", "对象存储槽本来就没有配置过")
	}
	f.S3 = nil
	return p.save(f)
}

// s3CfgFromInput 把写入口翻成实现配置；密钥留空回退读环境变量
// （与 fileS3Config 同一条规则——探针与预检要和运行时同一套判据）。
func s3CfgFromInput(in adc.StorageS3Input) objects3.Config {
	f := StorageS3{
		Endpoint: in.Endpoint, Region: in.Region,
		PathStyle: in.PathStyle, AccessKey: in.AccessKey, SecretKey: in.SecretKey,
	}
	return *fileS3Config(&f)
}

// pgFirstAdmin 在目标库上补首个管理员（幂等：已存在不重置）。
//
// 与 instAccounts.CreateFirstAdmin 同一逻辑的另一处执行点：那边在
// `aei init` 的安装链里，这边在切换目标库的预检里。iamAccountStore /
// defaultAdminUser / defaultTenant / randomPassword 都是同一份——
// 「切换过去的管理员」与「安装出来的管理员」必须是同一形状。
func pgFirstAdmin(ctx context.Context, db rdbmscontract.Store) (created bool, secret string, err error) {
	svc := iamlocal.New(iamlocal.WithAccountStore(iamAccountStore{db: db}))
	if err := svc.LoadPersisted(ctx); err != nil {
		return false, "", err
	}
	if svc.HasAccount(defaultAdminUser) {
		return false, "", nil
	}
	pwd, err := randomPassword()
	if err != nil {
		return false, "", err
	}
	if err := svc.CreateAccount(ctx, defaultAdminUser, pwd, defaultTenant, []string{"tenant_admin"}); err != nil {
		return false, "", err
	}
	return true, pwd, nil
}

// pgEnsureLoginable 保证「切过去之后至少有一个能登录的管理员」，且这个事实
// 是用**重启后会走的那两条路径**证明的。
//
// 这一形状此前出现过：两条路各判一半。预检这边用**内存里的**服务对象
// （写完就在内存里 `HasAccount` 为真），重启那边用 **Load** 把账号从库里读回来
// 再 `Authenticate`。前一半永远为真，后一半才是操作者遇到的那一半——于是
// 「预检通过、回执确认、health 200」与「重启后 admin 登录 401」可以同时成立。
//
// 所以这里补两刀，都在落盘之前：
//   - 读路径：**换一个全新的服务实例**，只靠 `LoadPersisted` 读回来，`admin` 必须仍在；
//   - 登录路径：若本次新建了账号，用**刚生成的那串口令**在同一个实例上走
//     `Authenticate`（站点登录调的就是它）。口令验不过就不许落盘——否则回执里
//     给出去的那串口令是一句谎话。
//
// 已有 admin 的那条支路没法验口令（口令不在这台机器上，也不该重置——目标库可能
// 还有别的部署在用），它靠回执把话说清楚（见 pgSetReceipt），不靠判据。
func pgEnsureLoginable(ctx context.Context, db rdbmscontract.Store) (created bool, secret string, err error) {
	created, secret, err = pgFirstAdmin(ctx, db)
	if err != nil {
		return false, "", err
	}

	// 读路径：另起一个实例，只信库。
	fresh := iamlocal.New(iamlocal.WithAccountStore(iamAccountStore{db: db}))
	if lerr := fresh.LoadPersisted(ctx); lerr != nil {
		return false, "", fmt.Errorf("目标库账号重新加载失败（重启后同样读不到）：%w", lerr)
	}
	if !fresh.HasAccount(defaultAdminUser) {
		return false, "", fmt.Errorf(
			"目标库写入后重新加载读不到 admin（重启后登录会 401，本机账号不搬迁）——" +
				"本次已取消，config/storage.json 未改动")
	}
	if created {
		// 登录路径：与站点同一个入口。
		if _, aerr := fresh.Authenticate(ctx, iam.Credential{
			Type:    iam.CredLocal,
			Payload: map[string]string{"username": defaultAdminUser, "password": secret},
		}); aerr != nil {
			return false, "", fmt.Errorf(
				"新库上用刚创建的口令登录失败（重启后同样会失败，站点的 401 就是这么来的）：%w", aerr)
		}
	}
	return created, secret, nil
}

// dsnHasPassword 判断 DSN 是否内联了口令（视图只报事实，不出口令）。
func dsnHasPassword(dsn string) bool {
	if u, err := url.Parse(strings.TrimSpace(dsn)); err == nil && u.Host != "" {
		_, has := u.User.Password()
		return has
	}
	for _, f := range strings.Fields(strings.TrimSpace(dsn)) {
		if k, _, ok := strings.Cut(f, "="); ok && strings.EqualFold(strings.TrimSpace(k), "password") {
			return true
		}
	}
	return false
}
