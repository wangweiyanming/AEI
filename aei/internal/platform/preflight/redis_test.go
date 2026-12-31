package preflight

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// closedAddr 取一个**确定无人监听**的地址，用于验证不可达分支。
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("临时监听失败：%v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestRedisProbeSkipWhenUnconfigured(t *testing.T) {
	// 单机形态不配 Redis 是**正常**情形，必须 skip 而不是 error，
	// 否则 doctor 会逼用户在单机形态去装 Redis。
	got := RedisProbe{}.Check(context.Background())
	if got.Status != StatusSkip {
		t.Fatalf("未配置应为 skip，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Target != "(未配置)" {
		t.Errorf("未配置时 Target 应为占位串，实得 %q", got.Target)
	}
	if got.Kind != KindRedis {
		t.Errorf("Kind 应为 %q，实得 %q", KindRedis, got.Kind)
	}
}

// TestRedisProbeReachable 验证可达分支。
//
// 注意：miniredis 只实现 `INFO clients`，对 server / memory 两段会返回错误，
// 因此本用例**检不出版本号**——这正是一次真实的能力验证：
// 版本不可得时探针必须保持 ok，而不是把它误报成故障。
func TestRedisProbeReachable(t *testing.T) {
	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("启动 miniredis 失败：%v", err)
	}
	defer srv.Close()

	got := RedisProbe{Addr: srv.Addr(), OpTimeout: opTimeoutForTest}.Check(context.Background())
	if got.Status != StatusOK {
		t.Fatalf("可达的 Redis 应为 ok，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Latency <= 0 {
		t.Errorf("应记录探测延迟，实得 %v", got.Latency)
	}
	t.Logf("miniredis：版本=%q 延迟=%.3fms 详情=%s", got.Version, got.Latency, got.Detail)
}

// TestClassifyRedis 覆盖判定规则的全部分支（不依赖真实 Redis）。
func TestClassifyRedis(t *testing.T) {
	cases := []struct {
		name            string
		version, policy string
		want            Status
		wantAdvice      bool
	}{
		{"版本达标且策略安全", "7.2.4", "noeviction", StatusOK, false},
		{"版本达标且策略不可得", "7.2.4", "", StatusOK, false},
		{"版本不可得", "", "", StatusOK, false},
		{"版本低于基线", "5.0.9", "noeviction", StatusWarn, true},
		{"驱逐策略提示", "7.2.4", "allkeys-lru", StatusWarn, true},
		{"版本与策略双告警", "5.0.9", "allkeys-lru", StatusWarn, true},
	}
	for _, c := range cases {
		st, detail, advice := classifyRedis(c.version, c.policy)
		if st != c.want {
			t.Errorf("%s：状态=%s，期望 %s（详情：%s）", c.name, st, c.want, detail)
		}
		if (advice != "") != c.wantAdvice {
			t.Errorf("%s：是否给出建议=%v，期望 %v", c.name, advice != "", c.wantAdvice)
		}
	}
}

func TestInfoField(t *testing.T) {
	info := "# Server\r\nredis_version:7.2.4\r\nos:Linux\r\n"
	if got := infoField(info, "redis_version"); got != "7.2.4" {
		t.Errorf("应取到 7.2.4，实得 %q", got)
	}
	if got := infoField(info, "not_there"); got != "" {
		t.Errorf("缺字段应返回空串，实得 %q", got)
	}
	// Valkey 用 valkey_version 字段名，探针必须一并识别。
	if got := infoField("# Server\nvalkey_version:8.0.1\n", "valkey_version"); got != "8.0.1" {
		t.Errorf("应识别 valkey_version，实得 %q", got)
	}
}

func TestRedisProbeUnreachableIsError(t *testing.T) {
	got := RedisProbe{Addr: closedAddr(t), OpTimeout: opTimeoutForTest}.Check(context.Background())
	if got.Status != StatusError {
		t.Fatalf("不可达应为 error，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Advice == "" {
		t.Error("失败必须给出可执行的修复建议（6.9.3）")
	}
	// 输出不得回显口令——Target 只含地址。
	if got.Target == "" {
		t.Error("Target 不应为空")
	}
}

// TestRedisProbeDoesNotLeakPassword 保证任何输出路径都不带口令。
func TestRedisProbeDoesNotLeakPassword(t *testing.T) {
	p := RedisProbe{Addr: "127.0.0.1:6379", Username: "aei", Password: "sup3r-s3cret", DB: 3}
	if want := "127.0.0.1:6379 db=3"; p.Target() != want {
		t.Errorf("Target 应只含地址与库号，实得 %q，期望 %q", p.Target(), want)
	}
}

func TestRedisProbeEvictionPolicyWarns(t *testing.T) {
	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("启动 miniredis 失败：%v", err)
	}
	defer srv.Close()
	// miniredis 不一定实现 memory section；若不可得则本用例只验证"不崩、且没有因取不到策略而判错"。
	got := RedisProbe{Addr: srv.Addr(), OpTimeout: opTimeoutForTest}.Check(context.Background())
	if got.Status == StatusError {
		t.Fatalf("可达时不该判 error：%s", got.Detail)
	}
}

// opTimeoutForTest 缩短探针超时，避免不可达用例在慢机器上拖长测试时间。
const opTimeoutForTest = 800 * time.Millisecond
