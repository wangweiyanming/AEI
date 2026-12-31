// Package multiprovider 是 C01 模型网关的默认实现（多厂商 + 故障转移）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **不得返回空内容伪装成功**——任何一次拿到空 Completion 都按失败处理，
//     继续走降级链；耗尽则 MGW-503-004
//  2. **跨厂商切换同一请求不超过 2 次**——`failovers > MaxFailover` 即停止切换，
//     避免成本放大
//  3. **凭据一律经 C20 引用**——本组件只持有 `vault://` 引用，
//     解析失败即 MGW-401-001；**绝不持有任何密钥**
//  4. **限流与 5xx 才重试**（各 2 次指数退避）；鉴权失败与参数不支持不重试
//     （重试没有意义，只会放大成本）
//
// 厂商适配器只需实现 Provider 端口；换模型 / 换协议都只改配置。
package multiprovider

import (
	"context"
	"sync"
	"time"

	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 模型网关实现。
type Service struct {
	mu sync.Mutex

	// providers[providerID] = 厂商适配器。
	providers map[string]mgw.Provider
	// order 保持注册顺序，保证同一模型多厂商时的选择稳定（可复现）。
	order []string
	// modelProviders[modelID] = 能提供该模型的厂商列表。
	modelProviders map[string][]string

	router  mgw.Router
	vault   mgw.Vault
	auditor mgw.Auditor

	// creds[providerID] = 凭据引用（vault://...）。
	creds map[string]mgw.CredentialRef

	// chatHook 可选的调用前置钩子：让上层实现「多端点可用池 + 请求级故障转移」
	// 而不必改动 C01 契约或逐个改调用点。next 是 C01 原有的 Chat 实现。
	chatHook func(context.Context, mgw.ChatRequest,
		func(context.Context, mgw.ChatRequest) (mgw.Completion, error)) (mgw.Completion, error)

	// sleeper 重试退避钩子（测试注入空实现避免用例变慢）。
	sleeper func(time.Duration)

	// healthSeen[providerID] = 最近一次探测到的健康态与探测时刻。
	//
	// 为什么要缓存：`Health` 由厂商适配器实现，真实厂商那一次是**带 5 秒
	// 超时的 HTTP 探测**（见 openaicompat.Health）。以前 `pickProvider` 在
	// 写锁内对候选厂商逐个调它，于是每一次 Chat / Embed 都在锁上串行等一次
	// 外网往返；厂商 DNS 卡住时，整个网关（所有模型、所有租户）在这把锁上
	// 一起排队五秒。**「一个厂商慢」被放大成「全都停」**，与 C01 的可用性
	// 目标正相反。缓存 + 锁外探测之后，同一条判定路径上最多只有一次探测，
	// 且它不挡任何人。
	healthSeen map[string]healthProbe
	// gen 厂商表代数：`ReplaceProviders` 每换一次加一。
	// 回写缓存前核它——换了表，这批探测结果说的是**旧厂商**，写回去就是
	// 让新厂商继承旧厂商的健康态（热重载后「明明换成了好的还是一直报
	// 不可用」，而且没有任何日志能看出来）。
	gen uint64
	// now 时钟钩子（判据注入用；生产走 time.Now）。
	// 与 `sleeper` 同形：TTL 类判据要能精确推进时间，否则只能靠 sleep 赌。
	now func() time.Time

	reg      metrics.Registry
	reqTot   metrics.Counter
	lat      metrics.Histogram
	failover metrics.Counter
	tokenTot metrics.Counter
}

// healthProbe 一条健康态快照。
type healthProbe struct {
	status health.Status
	at     time.Time
}

// healthTTL 健康态快照的有效期。
//
// 取值的两个边界：比这更短等于没缓存（每请求还是要探测一次，锁外探测虽然
// 不挡别人，但会给厂商打一次不必要的 HTTP）；比这更长，厂商刚挂掉之后
// 会有一段「仍然被选中」的窗口——那段窗口不是错判成本，而是**一次必然
// 失败的真实调用**（失败后由降级链接住，见 Chat 的 failover 循环）。
// 5 秒 ≈ 一次探活周期，与 `aei doctor` 的观感一致。
const healthTTL = 5 * time.Second

// Option 配置网关。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithProvider 注册一个厂商适配器，并声明它能提供哪些模型。
func WithProvider(p mgw.Provider, models []string, cred mgw.CredentialRef) Option {
	return func(s *Service) {
		if p == nil {
			return
		}
		id := p.ID()
		if _, ok := s.providers[id]; !ok {
			s.order = append(s.order, id)
		}
		s.providers[id] = p
		if cred != "" {
			s.creds[id] = cred
		}
		for _, m := range models {
			if !contains(s.modelProviders[m], id) {
				s.modelProviders[m] = append(s.modelProviders[m], id)
			}
		}
	}
}

// ProviderSpec 是一条厂商注册声明：适配器 + 它能提供的模型 + 凭据引用。
//
// 与 `WithProvider` 同形，区别只在「构造期 Option」与「可重新构造的值」：
// 热重载要把整张表换掉，而 Option 只能加、不能减，也没有「换」这个动作。
type ProviderSpec struct {
	Provider   mgw.Provider
	Models     []string
	Credential mgw.CredentialRef
}

// ReplaceProviders 原子替换整张厂商表。
//
// 换的是**指针而不是内容**：先在锁外把新表算完，再一次性换三张 map 与一份
// 顺序表。半张表的中间态永远不会被读到——`providers` 与 `modelProviders`
// 对不上时，选厂与调用会落在不同的版本上，那种错只在并发下出现。
//
// 顺序由调用方给定（外部厂商排在 dev 之前，见 boot/l2.go 的注释），
// 本方法不重排：重排等于把「同名模型谁先被选中」的决定权藏进实现里。
func (s *Service) ReplaceProviders(specs []ProviderSpec) {
	providers := make(map[string]mgw.Provider, len(specs))
	modelProviders := make(map[string][]string, len(specs))
	creds := make(map[string]mgw.CredentialRef, len(specs))
	order := make([]string, 0, len(specs))
	for _, sp := range specs {
		if sp.Provider == nil {
			continue
		}
		id := sp.Provider.ID()
		if id == "" {
			continue
		}
		if _, ok := providers[id]; !ok {
			order = append(order, id)
		}
		providers[id] = sp.Provider
		if sp.Credential != "" {
			creds[id] = sp.Credential
		}
		for _, m := range sp.Models {
			if !contains(modelProviders[m], id) {
				modelProviders[m] = append(modelProviders[m], id)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.providers = providers
	s.modelProviders = modelProviders
	s.creds = creds
	s.order = order
	// 换表即作废健康态快照：新表里的厂商是另一批对象，
	// 沿用旧快照等于让新厂商继承旧厂商的判定。
	s.gen++
	s.healthSeen = map[string]healthProbe{}
}

// ProviderIDs 当前生效的厂商标识，按选择顺序。
//
// 给装配层核验热重载结果用：**「配了没生效」与「配了生效了」在外部看起来
// 一样**，都得有一个能读回来的清单，否则只能靠发一次真请求去猜。
func (s *Service) ProviderIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.order...)
}

// providerOf 取厂商适配器；表被换掉后可能取不到。
func (s *Service) providerOf(id string) (mgw.Provider, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.providers[id]
	return p, ok
}

// WithRouter 注入 C02 路由端口（降级链由它给出）。
func WithRouter(r mgw.Router) Option { return func(s *Service) { s.router = r } }

// WithVault 注入 C20 凭据库端口。
func WithVault(v mgw.Vault) Option { return func(s *Service) { s.vault = v } }

// WithAuditor 注入 C21 留痕回调。
func WithAuditor(a mgw.Auditor) Option { return func(s *Service) { s.auditor = a } }

// WithSleeper 注入重试退避钩子。
func WithSleeper(f func(time.Duration)) Option { return func(s *Service) { s.sleeper = f } }

// WithClock 注入时钟（判据用）。
//
// 生产不注入：这个钩子只服务于「健康态快照过期」这类判据——TTL 判定要能
// 精确推进时间，靠 sleep 赌会得到一条随机红绿的判据。
func WithClock(f func() time.Time) Option { return func(s *Service) { s.now = f } }

// New 构造网关。
func New(opts ...Option) *Service {
	s := &Service{
		providers:      map[string]mgw.Provider{},
		modelProviders: map[string][]string{},
		creds:          map[string]mgw.CredentialRef{},
		healthSeen:     map[string]healthProbe{},
		sleeper:        func(time.Duration) {},
		now:            time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.reqTot = s.reg.Counter(mgw.MetricRequestTotal)
	s.lat = s.reg.Histogram(mgw.MetricLatencyMS)
	s.failover = s.reg.Counter(mgw.MetricFailoverTotal)
	s.tokenTot = s.reg.Counter(mgw.MetricTokenTotal)
	return s
}

// SetChatHook 装配可选的调用前置钩子（nil 清除）。
func (s *Service) SetChatHook(h func(context.Context, mgw.ChatRequest,
	func(context.Context, mgw.ChatRequest) (mgw.Completion, error)) (mgw.Completion, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chatHook = h
}

// Chat 同步对话——按降级链做故障转移，**不得返回空内容伪装成功**。
func (s *Service) Chat(ctx context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	s.mu.Lock()
	hook := s.chatHook
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, req, s.chatInner)
	}
	return s.chatInner(ctx, req)
}

// chatInner C01 原有选厂 / 重试 / 降级链逻辑。
func (s *Service) chatInner(ctx context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	start := time.Now()
	if err := validateChat(req); err != nil {
		return mgw.Completion{}, err
	}

	s.reqTot.Inc()
	model := req.Model
	failovers := 0
	var lastErr error

	for {
		pid, err := s.pickProvider(model)
		if err != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.audit("chat", req, "", "", "rejected", err.Error())
			return mgw.Completion{}, err
		}
		if err := s.resolveCred(ctx, pid); err != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.audit("chat", req, pid, model, "rejected", err.Error())
			return mgw.Completion{}, err
		}

		comp, err := s.callWithRetry(ctx, pid, req)
		if err == nil && !comp.Empty() {
			comp.Provider = pid
			comp.Failovers = failovers
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.tokenTot.Add(float64(comp.Usage.Total()))
			s.audit("chat", req, pid, model, "ok", "")
			return comp, nil
		}
		if err == nil {
			// 拿到空内容：按失败处理，绝不伪装成功。
			err = errors.Wrap(mgw.ErrUnavailable.Code, "厂商返回空内容", nil).
				WithDetail("provider", pid)
		}
		lastErr = err

		// 只有可重试/可转移的错误才继续；鉴权失败与参数不支持直接返回。
		if !transferable(err) {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.audit("chat", req, pid, model, "failed", err.Error())
			return mgw.Completion{}, err
		}

		next, ok := s.nextModel(ctx, model, err.Error())
		if !ok || failovers >= mgw.MaxFailover {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.audit("chat", req, pid, model, "exhausted", err.Error())
			return mgw.Completion{}, errors.Wrap(mgw.ErrUnavailable.Code,
				"全部可用厂商均不可用", lastErr).
				WithDetail("model", model).WithDetail("failovers", failovers)
		}
		if serr := s.refuseSubstituteFailover(pid, next, model, lastErr); serr != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.audit("chat", req, pid, model, "failed", serr.Error())
			return mgw.Completion{}, serr
		}
		failovers++
		s.failover.Inc()
		s.audit("failover", req, pid, model, "failover", model+" → "+next)
		model = next
	}
}

// ChatStream 流式对话——同样按降级链转移；**已发出的帧不回滚**，
// 故流式一旦开始就不允许跨厂商重启（避免输出拼接错乱）。
func (s *Service) ChatStream(ctx context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	start := time.Now()
	if err := validateChat(req); err != nil {
		return err
	}
	if out == nil {
		return errors.Wrap(mgw.ErrUnsupportedParam.Code, "流式输出回调不可为空", nil)
	}

	s.reqTot.Inc()
	pid, err := s.pickProvider(req.Model)
	if err != nil {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		return err
	}
	if err := s.resolveCred(ctx, pid); err != nil {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		return err
	}

	// 流式一旦有帧发出就不得换厂商：输出已经不可撤回。
	started := false
	wrapped := func(c mgw.StreamChunk) error {
		if c.Delta != "" {
			started = true
		}
		c.Provider = pid
		return out(c)
	}
	svc, ok := s.providerOf(pid)
	var cerr error
	if !ok {
		// 选厂与调用之间表被换掉了：按「厂商已下线」报，
		// 交给下面同一套「一帧没发就换厂商」的处理，不另开一条分支。
		cerr = gone(pid)
	} else {
		cerr = svc.ChatStream(ctx, req, wrapped)
	}
	if cerr == nil {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		s.audit("chat_stream", req, pid, req.Model, "ok", "")
		return nil
	}
	if started || !transferable(cerr) {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		s.audit("chat_stream", req, pid, req.Model, "failed", cerr.Error())
		return cerr
	}
	// 一帧都没发出：可以整体换厂商重来。
	next, ok2 := s.nextModel(ctx, req.Model, cerr.Error())
	if !ok2 {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		return errors.Wrap(mgw.ErrUnavailable.Code, "全部可用厂商均不可用", cerr)
	}
	if serr := s.refuseSubstituteFailover(pid, next, req.Model, cerr); serr != nil {
		s.lat.Observe(float64(time.Since(start).Milliseconds()))
		s.audit("chat_stream", req, pid, req.Model, "failed", serr.Error())
		return serr
	}
	s.failover.Inc()
	s.audit("failover", req, pid, req.Model, "failover", req.Model+" → "+next)
	req.Model = next
	return s.ChatStream(ctx, req, out)
}

// Embed 向量化。
func (s *Service) Embed(ctx context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	start := time.Now()
	if req.Model == "" {
		return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code, "model 必填", nil)
	}
	if len(req.Input) == 0 {
		return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code, "input 必填且非空", nil)
	}
	for i, t := range req.Input {
		if t == "" {
			return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"input 第 "+itoa(i+1)+" 条为空", nil)
		}
	}

	s.reqTot.Inc()
	model := req.Model
	failovers := 0
	var lastErr error
	for {
		pid, err := s.pickProvider(model)
		if err != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			return mgw.EmbedResult{}, err
		}
		if err := s.resolveCred(ctx, pid); err != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			return mgw.EmbedResult{}, err
		}
		res, err := s.callEmbedWithRetry(ctx, pid, req)
		if err == nil {
			res.Provider = pid
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			s.tokenTot.Add(float64(res.Usage.Total()))
			s.audit("embed", mgw.ChatRequest{Metadata: req.Metadata}, pid, model, "ok", "")
			return res, nil
		}
		lastErr = err
		if !transferable(err) {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			return mgw.EmbedResult{}, err
		}
		next, ok := s.nextModel(ctx, model, err.Error())
		if !ok || failovers >= mgw.MaxFailover {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			return mgw.EmbedResult{}, errors.Wrap(mgw.ErrUnavailable.Code,
				"全部可用厂商均不可用", lastErr)
		}
		if serr := s.refuseSubstituteFailover(pid, next, model, lastErr); serr != nil {
			s.lat.Observe(float64(time.Since(start).Milliseconds()))
			return mgw.EmbedResult{}, serr
		}
		failovers++
		s.failover.Inc()
		model = next
		req.Model = next
	}
}

// Health 三态健康检查；provider 非空时只查该厂商。
func (s *Service) Health(provider string) health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	if provider != "" {
		p, ok := s.providers[provider]
		if !ok {
			return health.Report{Component: mgw.Component, Status: health.Down,
				Reason: "厂商不存在：" + provider, CheckedAt: time.Now().UTC()}
		}
		return p.Health()
	}
	checks := make([]health.Check, 0, len(s.order)+1)
	if len(s.order) == 0 {
		return health.Report{Component: mgw.Component, Status: health.Down,
			Reason: "未注册任何厂商", CheckedAt: time.Now().UTC()}
	}
	for _, id := range s.order {
		rep := s.providers[id].Health()
		checks = append(checks, health.Check{Name: id, Status: rep.Status, Detail: rep.Reason})
	}
	return health.Aggregate(mgw.Component, checks...)
}

// ---------- 内部实现 ----------

// pickProvider 按注册顺序选第一个「不处于 Down」的厂商。
//
// 判定口径与从前逐字一致（顺序、跳过缺失、全 Down 报 MGW-503-*），
// 变的只是**在哪里探测**：
//
//	① 锁内只做快照：这一轮要判哪几个厂商、谁的健康态还新鲜；
//	② 探测在锁外做——`Health` 是厂商实现的，真实厂商那一次是带 5 秒
//	   超时的 HTTP 往返，持锁调它等于让一个厂商卡住就拖停整个网关；
//	③ 回写缓存与选厂都在锁内，回写要看代数（热重载换过表就丢弃这批结果）。
//
// 缓存带来的唯一语义变化：厂商刚挂掉的 5 秒内仍可能被选中，那次调用会
// 真实失败，然后由 Chat / Embed 的降级链接住——代价是一次失败请求，
// 换回来的是「任何一个厂商慢都不再阻塞其它请求」。
func (s *Service) pickProvider(model string) (string, error) {
	type cand struct {
		id   string
		p    mgw.Provider
		st   health.Status
		seen bool
	}

	// ① 快照。
	s.mu.Lock()
	ids := s.modelProviders[model]
	gen := s.gen
	at := s.now()
	cands := make([]cand, 0, len(ids))
	for _, id := range ids {
		p, ok := s.providers[id]
		if !ok {
			continue
		}
		c := cand{id: id, p: p}
		if e, hit := s.healthSeen[id]; hit && at.Sub(e.at) < healthTTL {
			c.st, c.seen = e.status, true
		}
		cands = append(cands, c)
	}
	s.mu.Unlock()

	// ② 锁外探测。慢的只有这一次探测，其它请求与其它模型照常走。
	fresh := make(map[string]health.Status, len(cands))
	for i := range cands {
		if cands[i].seen {
			continue
		}
		cands[i].st = cands[i].p.Health().Status
		cands[i].seen = true
		fresh[cands[i].id] = cands[i].st
	}
	if len(fresh) > 0 {
		s.mu.Lock()
		if s.gen == gen { // 表没被换掉，这批结果才说的是「现在这些厂商」
			stamp := s.now()
			for id, st := range fresh {
				s.healthSeen[id] = healthProbe{status: st, at: stamp}
			}
		}
		s.mu.Unlock()
	}

	// ③ 选厂：与旧口径逐字一致。
	for _, c := range cands {
		if c.st != health.Down {
			return c.id, nil
		}
	}
	if len(ids) == 0 {
		return "", errors.Wrap(mgw.ErrUnsupportedParam.Code, "没有厂商能提供模型："+model, nil).
			WithDetail("model", model)
	}
	return "", errors.Wrap(mgw.ErrUnavailable.Code, "该模型的所有厂商均不可用："+model, nil).
		WithDetail("model", model)
}

// resolveCred 解析凭据——**本组件不持有密钥，只持有 vault:// 引用**。
func (s *Service) resolveCred(ctx context.Context, providerID string) error {
	s.mu.Lock()
	ref := s.creds[providerID]
	vault := s.vault
	s.mu.Unlock()
	if ref == "" {
		return nil // 本地模型不需要厂商凭据
	}
	if !ref.IsVaultRef() {
		return errors.Wrap(mgw.ErrAuthFailed.Code,
			"凭据必须是 vault:// 引用，本组件不得持有密钥", nil).WithDetail("provider", providerID)
	}
	if vault == nil {
		return errors.Wrap(mgw.ErrAuthFailed.Code, "凭据库 C20 未装配", nil).
			WithDetail("provider", providerID)
	}
	if _, err := vault.Resolve(ctx, ref); err != nil {
		return errors.Wrap(mgw.ErrAuthFailed.Code, "厂商鉴权失败", err).
			WithDetail("provider", providerID)
	}
	return nil
}

// callWithRetry 限流与 5xx 重试 2 次指数退避；其他错误不重试。
func (s *Service) callWithRetry(ctx context.Context, pid string, req mgw.ChatRequest) (mgw.Completion, error) {
	svc, ok := s.providerOf(pid)
	if !ok {
		return mgw.Completion{}, gone(pid)
	}
	var lastErr error
	for attempt := 0; attempt <= mgw.MaxRetries; attempt++ {
		comp, err := svc.Chat(ctx, req)
		if err == nil {
			return comp, nil
		}
		lastErr = err
		if !retryable(err) {
			return mgw.Completion{}, err
		}
		if attempt < mgw.MaxRetries {
			s.sleeper(backoff(attempt))
		}
	}
	return mgw.Completion{}, lastErr
}

func (s *Service) callEmbedWithRetry(ctx context.Context, pid string, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	svc, ok := s.providerOf(pid)
	if !ok {
		return mgw.EmbedResult{}, gone(pid)
	}
	var lastErr error
	for attempt := 0; attempt <= mgw.MaxRetries; attempt++ {
		res, err := svc.Embed(ctx, req)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !retryable(err) {
			return mgw.EmbedResult{}, err
		}
		if attempt < mgw.MaxRetries {
			s.sleeper(backoff(attempt))
		}
	}
	return mgw.EmbedResult{}, lastErr
}

// gone 「选厂之后表被换掉了」——按不可用报，让它走正常的降级/重试语义。
func gone(pid string) error {
	return errors.Wrap(mgw.ErrUnavailable.Code, "厂商已下线："+pid, nil).
		WithDetail("provider", pid)
}

// nextModel 向 C02 要下一个降级目标。
func (s *Service) nextModel(ctx context.Context, model, reason string) (string, bool) {
	s.mu.Lock()
	router := s.router
	s.mu.Unlock()
	if router == nil {
		return "", false
	}
	return router.Fallback(ctx, model, reason)
}

// substituteMarker 由装配层为内置替身厂商实现。
//
// **为什么用可选接口而不是契约字段**：`mgw.Provider` 是冻结的契约面，
// 加一个 `Substitute bool` 要重签一次；而「这个厂商是不是替身」只有装配层
// 知道，C01 不该持有名单（名单一抄就是两份，改一处忘一处）。结构类型断言
// 不改任何既有签名：不实现它的厂商（真实厂商、测试里的假厂商）行为一字不变。
type substituteMarker interface{ IsSubstitute() bool }

func isSubstituteProvider(p mgw.Provider) bool {
	m, ok := p.(substituteMarker)
	return ok && m.IsSubstitute()
}

// providerIsSubstitute 按厂商 id 判定（表可能刚被热重载换掉，所以现查）。
func (s *Service) providerIsSubstitute(pid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return isSubstituteProvider(s.providers[pid])
}

// refuseSubstituteFailover 判定这次降级该不该被拒；该拒则返回要上抛的错误。
//
// **规则**：原厂商不是替身、而下一个降级目标只有替身能提供 ⇒ 拒绝降级。
//
// 为什么这不是"少了一次容错"而是修缺陷：替身**任何调用都会成功**。
// 于是「外部模型配错（native_id 没填 → 厂商 404）」在链路上的表现是
// 「一次成功的调用，内容是替身吐的」——用户看到的是 `EXT-422-006
// 模型输出不可用`（那是替身的产出解析不出来），操作者看到的是「配置生效了」。
// 真实故障被两次转手，最后归因到一个与它无关的组件上。
//
// 反过来，**原厂商本来就是替身**时允许在替身之间降级：那是单机形态的
// 正常兜底（dev 与 dev-distill 提供不同的模型），拦它没有意义。
//
// 错误码取**内层失败**的码（404 / 422 / 429 原样上抛），只把「我们拒绝了
// 降级」这句话说清楚——否则操作者又一次拿到与所做的事无关的结论。
func (s *Service) refuseSubstituteFailover(curPID, next, model string, cause error) error {
	if s.providerIsSubstitute(curPID) {
		return nil
	}
	nextPID, err := s.pickProvider(next)
	if err != nil {
		return nil // 目标也没有可用厂商：交给上层按"降级链耗尽"报
	}
	if !s.providerIsSubstitute(nextPID) {
		return nil
	}
	code := mgw.ErrUnavailable.Code
	if ae, ok := errors.As(cause); ok {
		code = ae.Code
	}
	return errors.Wrap(code,
		"模型 "+model+" 调用失败，而降级目标只有内置替身（"+nextPID+"）：已拒绝降级。"+
			"替身对任何请求都会成功，降级过去会把这次真实失败伪装成一次成功——"+
			"请先修好外部厂商（端点 / 凭据 / native_id / 模型名），或把配置里同名的模型改成不冲突的 ID",
		cause).
		WithDetail("model", model).
		WithDetail("fallback", next).
		WithDetail("substitute", nextPID).
		WithDetail("provider", curPID)
}

// retryable 判定是否值得原地重试（限流与 5xx）。
func retryable(err error) bool {
	ae, ok := errors.As(err)
	if !ok {
		return false
	}
	switch ae.Code.Category() {
	case errors.TooManyRequests, errors.Unavailable:
		return true
	}
	return false
}

// transferable 判定是否值得换厂商（鉴权失败与参数不支持换了也没用）。
func transferable(err error) bool {
	ae, ok := errors.As(err)
	if !ok {
		return false
	}
	switch ae.Code.Category() {
	case errors.Unauthenticated, errors.Unprocessable, errors.BadRequest:
		return false
	}
	return true
}

func backoff(attempt int) time.Duration {
	d := 100 * time.Millisecond
	for i := 0; i < attempt; i++ {
		d *= 2
	}
	return d
}

func (s *Service) audit(action string, req mgw.ChatRequest, provider, model, result, detail string) {
	if s.auditor == nil {
		return
	}
	s.auditor(context.Background(), mgw.AuditEvent{
		Action: action, TraceID: req.Metadata.TraceID, AgentID: req.Metadata.AgentID,
		Provider: provider, Model: model, Result: result, Detail: detail, At: time.Now().UTC(),
	})
}

// validateChat 请求参数校验——不被目标模型支持即 MGW-422-002。
func validateChat(req mgw.ChatRequest) error {
	if req.Model == "" {
		return errors.Wrap(mgw.ErrUnsupportedParam.Code, "model 必填", nil)
	}
	if len(req.Messages) == 0 {
		return errors.Wrap(mgw.ErrUnsupportedParam.Code, "messages 必填且非空", nil)
	}
	for i, m := range req.Messages {
		if !mgw.IsValidRole(m.Role) {
			return errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"第 "+itoa(i+1)+" 条消息的 role 非法："+string(m.Role), nil)
		}
	}
	if req.Temperature != nil && (*req.Temperature < 0 || *req.Temperature > 2) {
		return errors.Wrap(mgw.ErrUnsupportedParam.Code, "temperature 需在 0—2 之间", nil)
	}
	if req.MaxTokens < 0 {
		return errors.Wrap(mgw.ErrUnsupportedParam.Code, "max_tokens 不得为负", nil)
	}
	if req.ResponseFormat != nil {
		switch req.ResponseFormat.Type {
		case "text", "json_object", "json_schema":
		default:
			return errors.Wrap(mgw.ErrUnsupportedParam.Code,
				"response_format.type 不被支持："+req.ResponseFormat.Type, nil)
		}
	}
	if req.Stream && req.IdempotencyKey == "" {
		// 流式不可重放，幂等键对它没有意义——不强制，但也不得据此拒绝。
		_ = req.IdempotencyKey
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
