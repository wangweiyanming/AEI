package multiprovider

// 厂商表热替换。
//
// 这条判据盯的是「换表换得干不干净」：`providers`、`modelProviders`、`creds`、
// `order` 四份状态必须一起换。只换一半的表现是「模型还在表里、厂商却调不到」
// ——那种错在真机上以「第一次请求打到已下线的厂商」出现，事后从日志里
// 看不出是重载留下的。
//
// 门禁必须能变红：把 ReplaceProviders 里任意一行赋值删掉（例如不换 order 或
// 不换 creds），下面三条用例各自会红。

import (
	"context"
	"errors"
	"testing"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
)

// rpProvider 是可辨认的厂商替身：ID 与回复内容都带自己的名字。
type rpProvider struct {
	id   string
	down bool
}

func (p *rpProvider) ID() string { return p.id }

func (p *rpProvider) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	return mgw.Completion{
		Model: req.Model,
		Choices: []mgw.Choice{{
			Index:   0,
			Message: mgw.Message{Role: mgw.RoleAssistant, Content: "from-" + p.id},
		}},
	}, nil
}

func (p *rpProvider) ChatStream(_ context.Context, _ mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	return out(mgw.StreamChunk{Delta: "from-" + p.id, Finish: "stop"})
}

func (p *rpProvider) Embed(context.Context, mgw.EmbedRequest) (mgw.EmbedResult, error) {
	return mgw.EmbedResult{}, errors.New("not supported")
}

func (p *rpProvider) Health() health.Report {
	st := health.Healthy
	if p.down {
		st = health.Down
	}
	return health.Report{Component: p.id, Status: st}
}

func rpChat(t *testing.T, svc *Service, model string) (mgw.Completion, error) {
	t.Helper()
	return svc.Chat(context.Background(), mgw.ChatRequest{
		Model: model, Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	})
}

// TestReplaceProvidersSwapsWholeTable 换表之后：新厂商可选、旧厂商不再在册、
// 顺序与声明一致、凭据引用跟着换。
func TestReplaceProvidersSwapsWholeTable(t *testing.T) {
	svc := New(WithProvider(&rpProvider{id: "old"}, []string{"m1"}, "vault://llm/old"))

	first := &rpProvider{id: "first"}
	second := &rpProvider{id: "second"}
	svc.ReplaceProviders([]ProviderSpec{
		{Provider: first, Models: []string{"m1", "m2"}, Credential: "vault://llm/first"},
		{Provider: second, Models: []string{"m2"}, Credential: "vault://llm/second"},
	})

	if got := svc.ProviderIDs(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("顺序须与声明一致：%v", got)
	}
	// 凭据引用必须一起换：只换 providers 不换 creds 时，请求会拿着旧引用去
	// 取密钥——在真机上表现为「鉴权失败」，而配的是对的。
	svc.mu.Lock()
	creds := map[string]mgw.CredentialRef{}
	for k, v := range svc.creds {
		creds[k] = v
	}
	svc.mu.Unlock()
	if _, stale := creds["old"]; stale {
		t.Fatal("换表后旧厂商的凭据引用必须消失")
	}
	if creds["first"] != "vault://llm/first" || creds["second"] != "vault://llm/second" {
		t.Fatalf("凭据引用没有跟着换：%v", creds)
	}
}

// TestReplaceProvidersRoutesToNewProvider 换表之后请求真的打到新厂商，
// 且 m2 有两个厂商时选中声明在前的那个（顺序即优先级）。
func TestReplaceProvidersRoutesToNewProvider(t *testing.T) {
	svc := New(WithProvider(&rpProvider{id: "old"}, []string{"m1"}, ""))
	svc.ReplaceProviders([]ProviderSpec{
		{Provider: &rpProvider{id: "first"}, Models: []string{"m1", "m2"}},
		{Provider: &rpProvider{id: "second"}, Models: []string{"m2"}},
	})

	comp, err := rpChat(t, svc, "m1")
	if err != nil {
		t.Fatalf("换表后新厂商应可路由：%v", err)
	}
	if comp.Provider != "first" || comp.Choices[0].Message.Content != "from-first" {
		t.Fatalf("路由到了错的厂商：%+v", comp)
	}
	// 旧厂商必须彻底消失：既不在册，也不能再被选中。
	if _, ok := svc.providerOf("old"); ok {
		t.Fatal("换表后旧厂商必须不在册（只换一半＝运行期打到一个已下线的厂商）")
	}
	comp2, err := rpChat(t, svc, "m2")
	if err != nil || comp2.Provider != "first" {
		t.Fatalf("同模型多厂商时选声明在前的：provider=%q err=%v", comp2.Provider, err)
	}
}

// TestReplaceProvidersDropsModelWithItsProvider 某个模型只由被换掉的厂商提供时，
// 换表之后对该模型的请求必须**明确报错**，不得回落到别的厂商。
func TestReplaceProvidersDropsModelWithItsProvider(t *testing.T) {
	svc := New(WithProvider(&rpProvider{id: "a"}, []string{"only-a"}, ""))
	svc.ReplaceProviders([]ProviderSpec{
		{Provider: &rpProvider{id: "b"}, Models: []string{"only-b"}},
	})
	_, err := rpChat(t, svc, "only-a")
	if err == nil {
		t.Fatal("模型随厂商一起下线后，请求必须失败")
	}
	ae, ok := perrors.As(err)
	if !ok {
		t.Fatalf("必须是 AEI 错误：%v", err)
	}
	if ae.Code != mgw.ErrUnsupportedParam.Code {
		t.Fatalf("没有厂商能提供该模型应为 %s，实得 %s", mgw.ErrUnsupportedParam.Code, ae.Code)
	}
}

// TestReplaceProvidersEmptyKeepsGatewayHonest 清空表不是「正常运行」：
// 健康态必须 Down，且不能返回空内容伪装成功。
func TestReplaceProvidersEmptyKeepsGatewayHonest(t *testing.T) {
	svc := New(WithProvider(&rpProvider{id: "a"}, []string{"m1"}, ""))
	svc.ReplaceProviders(nil)
	if got := svc.ProviderIDs(); len(got) != 0 {
		t.Fatalf("清空后不应还有厂商：%v", got)
	}
	if svc.Health("").Status != health.Down {
		t.Fatal("一个厂商都没有时必须如实报 Down")
	}
	if _, err := rpChat(t, svc, "m1"); err == nil {
		t.Fatal("表空了还拿到内容＝伪装成功")
	}
}

// TestReplaceProvidersMidFlight 选厂与调用之间表被换掉：
// 该请求按「厂商已下线」失败，不得 panic、不得返回空内容。
func TestReplaceProvidersMidFlight(t *testing.T) {
	svc := New(WithProvider(&rpProvider{id: "a"}, []string{"m1"}, ""))
	svc.ReplaceProviders([]ProviderSpec{{Provider: &rpProvider{id: "b"}, Models: []string{"m2"}}})
	// 直接按旧 pid 走内部调用路径，模拟「pickProvider 已经返回、表随后被换」。
	if _, err := svc.callWithRetry(context.Background(), "a", mgw.ChatRequest{
		Model: "m1", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}); err == nil {
		t.Fatal("厂商已下线时必须报错")
	}
	if err := svc.ChatStream(context.Background(), mgw.ChatRequest{
		Model: "m1", Messages: []mgw.Message{{Role: mgw.RoleUser, Content: "hi"}},
	}, func(mgw.StreamChunk) error { return nil }); err == nil {
		t.Fatal("流式同样不得对已下线的厂商静默成功")
	}
}
