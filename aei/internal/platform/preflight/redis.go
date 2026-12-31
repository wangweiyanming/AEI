package preflight

import (
	"context"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// KindRedis 是缓存与队列服务的检查类型。
const KindRedis = "redis"

// RedisProbe 检查 Redis（或其协议兼容服务）的连通性与版本。
//
// **兼容服务同样适用**：Valkey、阿里云 Tair、AWS ElastiCache 都实现 Redis 协议，
// 本探针不区分实现，只看协议——与 6.6.5「切换不改代码、只改连接配置」一致。
// 版本检查因此对"不暴露 redis_version 的实现"退化为 skip，而不是报错。
type RedisProbe struct {
	Addr        string        // host:port；为空表示未配置（单机形态），报 skip
	Username    string        // Redis 6.0+ ACL 用户名（C24 Options.Username）
	Password    string        // 口令；**只在本进程内使用，任何输出都不回显**
	DB          int           //
	DialTimeout time.Duration // 为空取 DefaultDialTimeout
	OpTimeout   time.Duration // 单次 PING / INFO 的超时；为空取 DefaultOpTimeout
}

// DefaultDialTimeout 与 DefaultOpTimeout 是探针的默认超时。
//
// 前置自检必须在**秒级**内给出结论——doctor 会被安装器同步调用，
// 一个探针卡住几十秒会让人以为安装器死了。
const (
	DefaultDialTimeout = 2 * time.Second
	DefaultOpTimeout   = 2 * time.Second
)

// Kind 返回检查类型。
func (p RedisProbe) Kind() string { return KindRedis }

// Name 返回展示名。
func (p RedisProbe) Name() string { return "Redis 缓存与队列（C24）" }

// Target 返回**已脱敏**的目标地址（只含 host:port，绝不含口令）。
func (p RedisProbe) Target() string {
	if p.Addr == "" {
		return "(未配置)"
	}
	if p.DB != 0 {
		return p.Addr + " db=" + strconv.Itoa(p.DB)
	}
	return p.Addr
}

// Check 执行一次连通性与版本检查。
func (p RedisProbe) Check(ctx context.Context) Result {
	if p.Addr == "" {
		return skipped(KindRedis, p.Name(), p.Target(),
			"未配置 Redis 地址——单机（single）形态由进程内实现承担缓存与队列，属正常情形")
	}

	dial := p.DialTimeout
	if dial <= 0 {
		dial = DefaultDialTimeout
	}
	op := p.OpTimeout
	if op <= 0 {
		op = DefaultOpTimeout
	}

	cli := goredis.NewClient(&goredis.Options{
		Addr:         p.Addr,
		Username:     p.Username,
		Password:     p.Password,
		DB:           p.DB,
		DialTimeout:  dial,
		ReadTimeout:  op,
		WriteTimeout: op,
	})
	defer func() { _ = cli.Close() }()

	opCtx, cancel := context.WithTimeout(ctx, op)
	defer cancel()

	start := time.Now()
	if err := cli.Ping(opCtx).Err(); err != nil {
		return Result{
			Kind:    KindRedis,
			Name:    p.Name(),
			Target:  p.Target(),
			Status:  StatusError,
			Latency: ms(time.Since(start)),
			Detail:  "PING 失败：" + oneLine(err.Error()),
			Advice: "① 确认 Redis 已启动且地址端口正确（当前 " + p.Target() + "）；" +
				"② 检查防火墙 / 安全组与 TLS 配置；③ 若口令或 ACL 用户名有误也会在此失败，" +
				"请核对凭据引用；④ 如本意就是单机形态，请清空 AEI_REDIS_ADDR 以回落进程内实现",
		}
	}
	pingCost := time.Since(start)

	// INFO 取版本与内存策略。分两段取：兼容实现（Valkey 等）未必实现全部 section，
	// 取不到就当"不可得"，不因此判失败。
	version := ""
	policy := ""
	if info, err := cli.Info(opCtx, "server").Result(); err == nil {
		version = infoField(info, "redis_version")
		if version == "" {
			version = infoField(info, "valkey_version")
		}
	}
	if info, err := cli.Info(opCtx, "memory").Result(); err == nil {
		policy = infoField(info, "maxmemory_policy")
	}

	st, vDetail, advice := classifyRedis(version, policy)
	res := Result{
		Kind:    KindRedis,
		Name:    p.Name(),
		Target:  p.Target(),
		Status:  st,
		Version: version,
		Latency: ms(pingCost),
		Detail:  "PING 通：" + vDetail,
		Advice:  advice,
	}
	return res
}

// classifyRedis 把 INFO 取到的版本与内存策略映射为结论、说明与建议。
//
// **为什么抽成纯函数**：判定规则（版本基线、驱逐策略）是这个探针真正的价值所在，
// 而 INFO 在测试替身（miniredis 只实现 clients section）与部分兼容实现上拿不到。
// 把判定与 I/O 分开，规则就能被完整覆盖，不必依赖一个会说话的 Redis。
func classifyRedis(version, policy string) (Status, string, string) {
	vStatus, vDetail := CheckVersion(KindRedis, version)
	// 连通已确证；版本不可得时保持 ok（详见 worstStatus 注释）。
	st := worstStatus(StatusOK, vStatus)
	detail := vDetail
	var advice string

	// maxmemory-policy 若为驱逐策略（noeviction 除外），会在内存压力下**提前淘汰未过期的键**。
	// 这让 C24 的"命中即有效"语义退化成"命中可能有效"——不阻断启动，但必须提示。
	if policy != "" && policy != "noeviction" {
		st = worstStatus(st, StatusWarn)
		detail += "；内存策略 " + policy + " 会驱逐未过期键"
		advice = "当前 maxmemory-policy=" + policy + "，内存压力下会驱逐未过期键，" +
			"使缓存命中语义不再可靠。建议设为 noeviction（内存不足时让写入报错，由调用方降级），" +
			"或调大 maxmemory 并确认业务可接受驱逐"
		return st, detail, advice
	}
	if vStatus == StatusWarn {
		advice = "升级 Redis 到 " + MinVersions[KindRedis] + " 及以上；" +
			"若使用 Valkey 等兼容服务且版本字段不可得，可忽略本条"
	}
	return st, detail, advice
}

// infoField 从 INFO 输出中取字段值。
func infoField(info, key string) string {
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimRight(line, "\r")
		if i := strings.IndexByte(line, ':'); i > 0 {
			if line[:i] == key {
				return strings.TrimSpace(line[i+1:])
			}
		}
	}
	return ""
}

// oneLine 把可能多行的错误压成一行，避免 doctor 的表格输出被撑乱。
func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}
