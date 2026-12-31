package multiprovider

// 降级不得落到内置替身上。
//
// 缺陷原文：「配好真实 DeepSeek 之后，经验萃取仍走 dev 替身，报 EXT-422-006」。
// 不是「配置没生效」——外部厂商确实排在前面、也确实被调用了；问题是它
// 返回 404（native_id 没填，`dev-distill` 这个名字厂商那边不存在），
// 而 C01 的降级链把这次失败转给了内置替身。替身对任何请求都会成功，
// 于是**一次真实失败变成一次成功**：用户看到「模型输出不可用」（那是替身
// 产出解析不出来的结果），操作者看到「保存成功、已生效」。故障被转手两次，
// 最后归因到一个与它无关的组件上。
//
// 这三条判据钉的是同一条规则的两个方向：
//   - 原厂商不是替身、降级目标只有替身 ⇒ 拒绝，并把**内层真实原因**上抛
//   - 降级目标是另一个真实厂商 ⇒ 照旧降级（不是「取消容错」）
//   - 原厂商本来就是替身 ⇒ 允许（单机形态的 dev / dev-distill 之间互兜）
//
// 门禁必须能变红：把 `refuseSubstituteFailover` 的三个调用点任意摘掉一处，
// 对应用例立刻红——第一条会「实得 nil（替身照常返回了内容）」。

import (
	"context"
	"strings"
	"testing"
	"time"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// sfProvider 是「会失败的真实厂商」：404（模型不存在）。
//
// 用 404 而不是 5xx：这正是现场的形状（厂商没有这个模型名），
// 且 404 不是可重试类别，判据不必等退避。
type sfProvider struct {
	id   string
	err  error
	hits int
}

func (p *sfProvider) ID() string { return p.id }

func (p *sfProvider) Chat(context.Context, mgw.ChatRequest) (mgw.Completion, error) {
	p.hits++
	return mgw.Completion{}, p.err
}

func (p *sfProvider) ChatStream(context.Context, mgw.ChatRequest, func(mgw.StreamChunk) error) error {
	p.hits++
	return p.err
}

func (p *sfProvider) Embed(context.Context, mgw.EmbedRequest) (mgw.EmbedResult, error) {
	p.hits++
	return mgw.EmbedResult{}, p.err
}

func (p *sfProvider) Health() health.Report {
	return health.Report{Component: p.id, Status: health.Healthy}
}

// sfSubstitute 是内置替身：**任何请求都成功**，这就是它不能被当成降级目标的原因。
type sfSubstitute struct{ id string }

func (p *sfSubstitute) ID() string         { return p.id }
func (p *sfSubstitute) IsSubstitute() bool { return true }
func (p *sfSubstitute) Health() health.Report {
	return health.Report{Component: p.id, Status: health.Healthy}
}

func (p *sfSubstitute) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	return mgw.Completion{
		Model: req.Model,
		Choices: []mgw.Choice{{
			Index:   0,
			Message: mgw.Message{Role: mgw.RoleAssistant, Content: "【dev-provider】已收到"},
		}},
	}, nil
}

func (p *sfSubstitute) ChatStream(_ context.Context, _ mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	return out(mgw.StreamChunk{Delta: "【dev-provider】", Finish: "stop"})
}

func (p *sfSubstitute) Embed(context.Context, mgw.EmbedRequest) (mgw.EmbedResult, error) {
	return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code, "替身不做向量化", nil)
}

// sfRouter 是 C02 的替身：第一次问就给固定目标。
type sfRouter struct {
	next string
	asks int
}

func (r *sfRouter) Fallback(context.Context, string, string) (string, bool) {
	r.asks++
	if r.next == "" {
		return "", false
	}
	return r.next, true
}

func sfCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := errors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}

func sfDetail(err error, key string) string {
	e, ok := errors.As(err)
	if !ok {
		return ""
	}
	if v, has := e.Details[key]; has {
		return v.(string)
	}
	return ""
}

// TestFailoverRefusesSubstituteTarget：外部 404 + 唯一降级目标是替身 ⇒ 报错，
// 内容是外层说的是什么、以及**内层的 404 得原样上抛**。
func TestFailoverRefusesSubstituteTarget(t *testing.T) {
	external := &sfProvider{id: "deepseek", err: errors.Wrap(
		errors.NewCode(mgw.Domain, errors.NotFound, 9), "模型不存在：dev-distill", nil)}
	sub := &sfSubstitute{id: "dev"}
	router := &sfRouter{next: "dev-echo"}

	svc := New(
		WithProvider(external, []string{"dev-distill"}, ""),
		WithProvider(sub, []string{"dev-echo"}, ""),
		WithRouter(router),
		WithSleeper(func(time.Duration) {}),
	)

	comp, err := svc.Chat(context.Background(), mgw.ChatRequest{
		Model:    "dev-distill",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "把这段散文萃取成条目"}},
	})
	if err == nil {
		t.Fatalf("降级到替身必须报错，实得成功且内容为：%q", comp.Choices[0].Message.Content)
	}
	// 内层码原样上抛：操作者要看到「厂商说没有这个模型」，不是一句笼统的 503。
	if got := sfCode(err); got != "MGW-404-009" {
		t.Fatalf("错误码应保留内层的 MGW-404-009，实得 %s（%v）", got, err)
	}
	if got := sfDetail(err, "substitute"); got != "dev" {
		t.Fatalf("details.substitute 应点名替身厂商 dev，实得 %q", got)
	}
	if got := sfDetail(err, "provider"); got != "deepseek" {
		t.Fatalf("details.provider 应是外部厂商 deepseek，实得 %q", got)
	}
	if !strings.Contains(err.Error(), "伪装成一次成功") {
		t.Fatalf("理由要写清「为什么拒绝」，实得：%s", err.Error())
	}
}

// TestFailoverToRealProviderStillWorks：降级目标是**另一个真实厂商**时照旧降级。
// 没有这一条，「永远不降级」也能让上一条通过——那是把容错拆掉，不是修缺陷。
func TestFailoverToRealProviderStillWorks(t *testing.T) {
	primary := &sfProvider{id: "primary", err: errors.Wrap(
		errors.NewCode(mgw.Domain, errors.NotFound, 9), "模型不存在", nil)}
	// 降级目标是会成功的**真实**厂商（不带 IsSubstitute 标记）。
	ok := &sfOKProvider{id: "backup"}
	router := &sfRouter{next: "backup-model"}

	svc := New(
		WithProvider(primary, []string{"primary-model"}, ""),
		WithProvider(ok, []string{"backup-model"}, ""),
		WithRouter(router),
		WithSleeper(func(time.Duration) {}),
	)

	comp, err := svc.Chat(context.Background(), mgw.ChatRequest{
		Model:    "primary-model",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("降级到真实厂商不应被拒：%v", err)
	}
	if comp.Provider != "backup" {
		t.Fatalf("应由 backup 应答，实得 %q", comp.Provider)
	}
}

// sfOKProvider 是会成功的真实厂商（不带 IsSubstitute）。
type sfOKProvider struct{ id string }

func (p *sfOKProvider) ID() string { return p.id }
func (p *sfOKProvider) Health() health.Report {
	return health.Report{Component: p.id, Status: health.Healthy}
}

func (p *sfOKProvider) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	return mgw.Completion{
		Model: req.Model,
		Choices: []mgw.Choice{{
			Index:   0,
			Message: mgw.Message{Role: mgw.RoleAssistant, Content: "from-" + p.id},
		}},
	}, nil
}

func (p *sfOKProvider) ChatStream(_ context.Context, _ mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	return out(mgw.StreamChunk{Delta: "from-" + p.id, Finish: "stop"})
}

func (p *sfOKProvider) Embed(_ context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	return mgw.EmbedResult{Model: req.Model, Vectors: make([][]float32, len(req.Input))}, nil
}

// TestSubstituteToSubstituteFailoverAllowed：原厂商**本来就是替身**时，
// 替身之间互兜是单机形态的正常行为，不许拦。
//
// （`dev` 与 `dev-distill` 提供不同模型；若把这条也拦掉，单机形态的
// 「没有对话模型就回落 dev-distill」会直接失效。）
func TestSubstituteToSubstituteFailoverAllowed(t *testing.T) {
	// 让「原厂商」被判定为替身：用带标记的类型包一层，并让它失败一次。
	cur := &sfSubstituteFailing{sfSubstitute{id: "dev"}}
	router := &sfRouter{next: "dev-distill"}
	other := &sfSubstitute{id: "dev-distill"}
	// 一个与本次降级无关的真实厂商：证明「放行」不是因为没别的目标可选。
	unused := &sfProvider{id: "unrelated", err: errors.Wrap(
		errors.NewCode(mgw.Domain, errors.NotFound, 9), "不该被用到", nil)}

	svc := New(
		WithProvider(cur, []string{"dev-echo"}, ""),
		WithProvider(other, []string{"dev-distill"}, ""),
		WithProvider(unused, []string{"unrelated-model"}, ""),
		WithRouter(router),
		WithSleeper(func(time.Duration) {}),
	)

	comp, err := svc.Chat(context.Background(), mgw.ChatRequest{
		Model:    "dev-echo",
		Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("替身之间的降级不应被拒：%v", err)
	}
	if comp.Provider != "dev-distill" {
		t.Fatalf("应由 dev-distill 应答，实得 %q", comp.Provider)
	}
}

// sfSubstituteFailing 是「会失败的替身」：模仿单机形态下替身也可能不可用。
type sfSubstituteFailing struct{ sfSubstitute }

func (p *sfSubstituteFailing) Chat(context.Context, mgw.ChatRequest) (mgw.Completion, error) {
	return mgw.Completion{}, errors.Wrap(
		errors.NewCode(mgw.Domain, errors.NotFound, 9), "替身不可用（夹具）", nil)
}

func (p *sfSubstituteFailing) ChatStream(context.Context, mgw.ChatRequest, func(mgw.StreamChunk) error) error {
	return errors.Wrap(errors.NewCode(mgw.Domain, errors.NotFound, 9), "替身不可用（夹具）", nil)
}
