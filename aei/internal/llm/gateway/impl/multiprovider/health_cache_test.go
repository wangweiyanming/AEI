package multiprovider

// 健康态探测移出锁 + 快照缓存。
//
// 改之前 `pickProvider` 在写锁内对候选厂商逐个调 `Health`；而真实厂商的
// `Health` 是一次带 5 秒超时的 HTTP 往返（openaicompat.Health 实测）。
// 于是每一次 Chat / Embed 都要在锁上串行等一次外网探测，厂商 DNS 卡住时
// 整个网关（所有模型、所有租户）一起排队——「一个厂商慢」被放大成「全都停」。
//
// 四条判据各钉一件事：
//  1. 探测期间锁是空的（别再用锁保护一次网络往返）；
//  2. TTL 内不重复探测（否则缓存只省了「并发」没省「请求」）；
//  3. TTL 过了要重探（否则厂商修好了永远回不来）；
//  4. 热重载要作废快照（否则新厂商继承旧厂商的判定）。
// 外加一条顺序回归：选厂口径与改之前逐字一致。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// hpProvider 的 Health 可计数、可阻塞，用来把「探测发生在锁内还是锁外」变可见。
type hpProvider struct {
	id     string
	status health.Status

	mu    sync.Mutex
	calls int

	entered chan struct{} // 非 nil：每次 Health 先报到，再等 release
	release chan struct{}
}

func (p *hpProvider) ID() string { return p.id }

func (p *hpProvider) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	return mgw.Completion{Model: req.Model, Choices: []mgw.Choice{{
		Index: 0, Message: mgw.Message{Role: mgw.RoleAssistant, Content: "from-" + p.id},
	}}}, nil
}

func (p *hpProvider) ChatStream(_ context.Context, _ mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	return out(mgw.StreamChunk{Delta: "from-" + p.id, Finish: "stop"})
}

func (p *hpProvider) Embed(context.Context, mgw.EmbedRequest) (mgw.EmbedResult, error) {
	return mgw.EmbedResult{}, errors.New("not supported")
}

func (p *hpProvider) Health() health.Report {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if p.entered != nil {
		if n == 1 {
			p.entered <- struct{}{}
		}
		<-p.release
	}
	return health.Report{Component: p.id, Status: p.status}
}

func (p *hpProvider) healthCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestHealthProbeRunsOutsideLock 探测挂在半途时，其它要拿锁的读必须立刻能进。
//
// 反证方式（实测已跑）：把探测搬回 `s.mu.Lock()` 里，本用例在 500ms 上超时变红。
func TestHealthProbeRunsOutsideLock(t *testing.T) {
	p := &hpProvider{id: "slow", status: health.Healthy,
		entered: make(chan struct{}, 1), release: make(chan struct{})}
	svc := New(WithProvider(p, []string{"m"}, ""))

	done := make(chan error, 1)
	go func() {
		_, err := svc.pickProvider("m")
		done <- err
	}()
	select {
	case <-p.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Health 根本没有被调用，用例前提不成立")
	}

	// 此刻探测正卡在 Health 里。任何需要拿锁的读都必须能进——
	// 进不去就说明「一次网络往返」正被锁保护着。
	waitFrom := time.Now()
	got := make(chan []string, 1)
	go func() { got <- svc.ProviderIDs() }()
	select {
	case ids := <-got:
		// 把测到的等待打出来：这是这条判据的量化口径（同环境、同一条等待）。
		// 实测：改后 < 1ms；把探测搬回锁内则直接顶到下面的 500ms 上限。
		t.Logf("探测进行中拿锁耗时 %v", time.Since(waitFrom))
		if len(ids) != 1 || ids[0] != "slow" {
			t.Fatalf("厂商清单异常：%v", ids)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("健康探测期间锁被占着：一个厂商慢会拖停整个网关")
	}

	close(p.release)
	if err := <-done; err != nil {
		t.Fatalf("放行后选厂应成功：%v", err)
	}
}

// TestHealthSnapshotCachedWithinTTL TTL 内多次选厂只探测一次。
func TestHealthSnapshotCachedWithinTTL(t *testing.T) {
	p := &hpProvider{id: "p1", status: health.Healthy}
	svc := New(WithProvider(p, []string{"m"}, ""))
	for i := 0; i < 5; i++ {
		id, err := svc.pickProvider("m")
		if err != nil || id != "p1" {
			t.Fatalf("第 %d 次选厂失败：%v %v", i, id, err)
		}
	}
	if got := p.healthCalls(); got != 1 {
		t.Fatalf("TTL 内应只探测一次，实际探测 %d 次（缓存没生效）", got)
	}
}

// TestHealthSnapshotExpiresAndReprobes TTL 过了必须重探——否则厂商修好了永远回不来。
func TestHealthSnapshotExpiresAndReprobes(t *testing.T) {
	now := time.Now()
	p := &hpProvider{id: "p1", status: health.Healthy}
	svc := New(WithProvider(p, []string{"m"}, ""),
		WithClock(func() time.Time { return now }))

	if _, err := svc.pickProvider("m"); err != nil {
		t.Fatal(err)
	}
	if got := p.healthCalls(); got != 1 {
		t.Fatalf("首次应探测一次，实际 %d", got)
	}
	// TTL 内：复用。
	now = now.Add(healthTTL - time.Second)
	if _, err := svc.pickProvider("m"); err != nil {
		t.Fatal(err)
	}
	if got := p.healthCalls(); got != 1 {
		t.Fatalf("TTL 内不该重探，实际 %d 次", got)
	}
	// 过期：重探。
	now = now.Add(2 * time.Second)
	if _, err := svc.pickProvider("m"); err != nil {
		t.Fatal(err)
	}
	if got := p.healthCalls(); got != 2 {
		t.Fatalf("TTL 过期应重探一次，实际累计 %d 次", got)
	}
}

// TestHealthSnapshotDroppedOnHotReload 热重载换表后，新厂商不得继承旧厂商的健康态。
//
// 反证方式（实测已跑）：去掉 `ReplaceProviders` 里的 `healthSeen = map{}`，
// 本用例变红——新换上的厂商明明是 Healthy，选厂却仍按旧快照报「均不可用」。
// 这种错在真机上的表现是「热重载之后一直说不可用」，日志里一个字都没有。
func TestHealthSnapshotDroppedOnHotReload(t *testing.T) {
	down := &hpProvider{id: "p1", status: health.Down}
	svc := New(WithProvider(down, []string{"m"}, ""))
	if _, err := svc.pickProvider("m"); err == nil {
		t.Fatal("全 Down 时应报错")
	} else if ae, ok := perrors.As(err); !ok || ae.Code != mgw.ErrUnavailable.Code {
		t.Fatalf("全 Down 应报 %s，实际 %v", mgw.ErrUnavailable.Code, err)
	}

	up := &hpProvider{id: "p1", status: health.Healthy}
	svc.ReplaceProviders([]ProviderSpec{{Provider: up, Models: []string{"m"}}})
	id, err := svc.pickProvider("m")
	if err != nil || id != "p1" {
		t.Fatalf("热重载后应按新厂商重探并选中，实得 %q err=%v", id, err)
	}
	if got := up.healthCalls(); got != 1 {
		t.Fatalf("新厂商必须被探一次才能判它，实际 %d 次", got)
	}
}

// TestPickProviderKeepsRegistrationOrder 回归：选厂口径与改之前逐字一致。
func TestPickProviderKeepsRegistrationOrder(t *testing.T) {
	a := &hpProvider{id: "a", status: health.Down}
	b := &hpProvider{id: "b", status: health.Healthy}
	c := &hpProvider{id: "c", status: health.Healthy}
	svc := New(WithProvider(a, []string{"m"}, ""), WithProvider(b, []string{"m"}, ""),
		WithProvider(c, []string{"m"}, ""))

	if id, err := svc.pickProvider("m"); err != nil || id != "b" {
		t.Fatalf("应跳过 Down 的 a 选 b，实得 %q err=%v", id, err)
	}
	// 未知模型：报「没有厂商能提供」而不是「均不可用」——两句话指向不同的排查方向。
	if _, err := svc.pickProvider("nope"); err == nil {
		t.Fatal("未知模型应报错")
	} else if ae, ok := perrors.As(err); !ok || ae.Code != mgw.ErrUnsupportedParam.Code {
		t.Fatalf("未知模型应报 %s，实际 %v", mgw.ErrUnsupportedParam.Code, err)
	}
}
