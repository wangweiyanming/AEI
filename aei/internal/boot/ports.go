// Package boot：开发态端口实现（Lite）。
//
// **这些实现只用于单机 single 形态与测试**——它们把数据放在进程内存里，
// 不持久化、不跨进程共享。生产形态替换为 C23/C25 的真实实现，
// 装配点在 `l2.go`。
package boot

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	mem "github.com/aei/aei/internal/runtime/memory/contract"
)

type devProvider struct{ id string }

func newDevProvider(id string) *devProvider { return &devProvider{id: id} }

func (p *devProvider) ID() string { return p.id }

// IsSubstitute 标记「这是替身，不是模型服务」。
//
// C01 用它决定**能不能降到这个厂商**：降级到替身等于把一次真实失败
// 包装成一次成功——调用方看到有回复，操作者看到"配置生效了"，
// 而真正出事的是外部厂商。接口是可选实现（结构断言），
// 不实现它的厂商（真实厂商、测试替身）行为一字不变，也不需要重签契约。
func (p *devProvider) IsSubstitute() bool { return true }

func (p *devProvider) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	last := lastUserContent(req.Messages)
	content := "【dev-provider】已收到：" + last
	return mgw.Completion{
		ID:       ids.NewV7().String(),
		Model:    req.Model,
		Provider: p.id,
		Choices: []mgw.Choice{{
			Index:        0,
			Message:      mgw.Message{Role: mgw.RoleAssistant, Content: content},
			FinishReason: "stop",
		}},
		Usage: mgw.Usage{PromptTokens: roughTokens(last), CompletionTokens: roughTokens(content)},
	}, nil
}

func (p *devProvider) ChatStream(_ context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	last := lastUserContent(req.Messages)
	id := ids.NewV7().String()
	for _, part := range []string{"【dev-provider】", last} {
		if err := out(mgw.StreamChunk{ID: id, Model: req.Model, Delta: part, Provider: p.id}); err != nil {
			return err
		}
	}
	return out(mgw.StreamChunk{ID: id, Model: req.Model, Finish: "stop", Provider: p.id})
}

func (p *devProvider) Embed(_ context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	vecs := make([][]float32, 0, len(req.Input))
	total := 0
	for _, s := range req.Input {
		vecs = append(vecs, pseudoVector(s, 8))
		total += roughTokens(s)
	}
	return mgw.EmbedResult{
		Model: req.Model, Provider: p.id, Vectors: vecs,
		Usage: mgw.Usage{PromptTokens: total},
	}, nil
}

func (p *devProvider) Health() health.Report {
	return health.Aggregate("dev-provider", health.Check{
		Name: "echo", Status: health.Healthy, Detail: "开发态回显，不调用真实模型",
	})
}

func lastUserContent(msgs []mgw.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == mgw.RoleUser {
			return msgs[i].Content
		}
	}
	if len(msgs) > 0 {
		return msgs[len(msgs)-1].Content
	}
	return ""
}

// pseudoVector 由文本确定性地生成伪向量——同文本必得同向量，
// 保证检索结果可复现（测试需要确定性）。
func pseudoVector(s string, dim int) []float32 {
	out := make([]float32, dim)
	h := fnv.New64a()
	for i := 0; i < len(s); i++ {
		h.Reset()
		_, _ = h.Write([]byte{s[i]})
		out[i%dim] += float32(h.Sum64()%1000) / 1000.0
	}
	return out
}

// ---------- C03 tokenizer（开发态估算） ----------

// devTokenizer 与 C03 内部估算口径一致：中文 1 字 1 token、英文 4 字符 1 token。
type devTokenizer struct{}

func (devTokenizer) Count(text string) int { return roughTokens(text) }

func roughTokens(s string) int {
	runes := 0
	for range s {
		runes++
	}
	by4 := (len(s) + 3) / 4
	if runes > by4 {
		return runes
	}
	return by4
}

// ---------- 旧C7 存储端口 ----------

// modelBacking 是旧C7 模型注册仓的跨进程存储端口。
//
// 三个方法对应「写入一个新版本 / 改一个版本的状态 / 启动载回」：旧C7 的

type pkgSystemBacking interface {
	LoadPackages(ctx context.Context) ([]pkg.Package, error)
	LoadCurrent(ctx context.Context) (map[string]string, error)
	SavePackage(ctx context.Context, p pkg.Package) error
	SetCurrent(ctx context.Context, domain, name, version string) error
}

// pkgSystemStore 是 C11 的 `SystemStore` 端口实现：内存工作集 + 可选落库后端。
//
// 之前它只是 `devPkgSystem`——`aei seed` 投放的系统包重启即空，C04 取不到模板、
// C09 取不到规则，按「包不存在」报错；而 seed 明明成功过。
type pkgSystemStore struct {
	mu      sync.RWMutex
	data    map[string]map[string]pkg.Package
	current map[string]string
	backing pkgSystemBacking
}

func newPkgSystemStore(backing pkgSystemBacking) *pkgSystemStore {
	return &pkgSystemStore{data: map[string]map[string]pkg.Package{}, current: map[string]string{}, backing: backing}
}

// Persisted 报告是否装配了跨进程存储（`aei doctor` 与测试用）。
func (s *pkgSystemStore) Persisted() bool { return s.backing != nil }

// Restore 从 backing 载回包体与当前指针（装配期调用一次）。
func (s *pkgSystemStore) Restore(ctx context.Context) error {
	if s.backing == nil {
		return nil
	}
	pkgs, err := s.backing.LoadPackages(ctx)
	if err != nil {
		return err
	}
	cur, err := s.backing.LoadCurrent(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range pkgs {
		k := pkgKeyOf(p.Domain, p.Name)
		if s.data[k] == nil {
			s.data[k] = map[string]pkg.Package{}
		}
		if _, ok := s.data[k][p.Version]; ok {
			continue
		}
		s.data[k][p.Version] = p
	}
	for k, v := range cur {
		s.current[k] = v
	}
	return nil
}

func pkgKeyOf(domain, name string) string { return domain + "/" + name }

func pkgKey(ref pkg.PackageRef) string { return pkgKeyOf(ref.Domain, ref.Name) }

func (s *pkgSystemStore) Load(_ context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	versions, ok := s.data[pkgKey(ref)]
	if !ok || len(versions) == 0 {
		return pkg.Package{}, errPackageNotFound
	}
	want := ref.Version
	if want == "" || want == pkg.VersionLatest {
		want = s.current[pkgKey(ref)]
		if want == "" {
			keys := make([]string, 0, len(versions))
			for v := range versions {
				keys = append(keys, v)
			}
			sort.Slice(keys, func(i, j int) bool { return pkg.CompareVersion(keys[i], keys[j]) < 0 })
			want = keys[len(keys)-1]
		}
	}
	p, ok := versions[want]
	if !ok {
		return pkg.Package{}, errPackageNotFound
	}
	return p, nil
}

func (s *pkgSystemStore) Save(ctx context.Context, p pkg.Package) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := pkgKeyOf(p.Domain, p.Name)
	if s.data[k] == nil {
		s.data[k] = map[string]pkg.Package{}
	}
	if _, ok := s.data[k][p.Version]; ok {
		return errVersionExists
	}
	// 先库后内存：落库失败时内存里不能多一个"看起来存住了"的版本。
	if s.backing != nil {
		if err := s.backing.SavePackage(ctx, p); err != nil {
			return err
		}
	}
	s.data[k][p.Version] = p
	return nil
}

func (s *pkgSystemStore) List(_ context.Context, domain string) ([]pkg.PackageMeta, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []pkg.PackageMeta
	for k, versions := range s.data {
		p := versions[s.current[k]]
		if p.Name == "" {
			continue
		}
		if domain != "" && p.Domain != domain {
			continue
		}
		out = append(out, pkg.PackageMeta{
			Ref:  pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version},
			Name: p.Name, Domain: p.Domain, Version: p.Version,
			Description: p.Description, Source: pkg.ModeSystem,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Domain != out[j].Domain {
			return out[i].Domain < out[j].Domain
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (s *pkgSystemStore) Versions(_ context.Context, ref pkg.PackageRef) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.data[pkgKey(ref)]))
	for v := range s.data[pkgKey(ref)] {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return pkg.CompareVersion(out[i], out[j]) < 0 })
	return out, nil
}

func (s *pkgSystemStore) SetCurrent(ctx context.Context, ref pkg.PackageRef, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 回滚是"把指针移回去"这件外部可见的事：先落库，落不下去就不许动内存，
	// 否则重启后指针又回到新版本，回滚等于没做。
	if s.backing != nil {
		if err := s.backing.SetCurrent(ctx, ref.Domain, ref.Name, version); err != nil {
			return err
		}
	}
	s.current[pkgKey(ref)] = version
	return nil
}

// ---------- C18 索引端口（内存） ----------

type devMemoryIndex struct {
	mu   sync.RWMutex
	data map[string]mem.Entry // entry_id → entry
}

func newDevMemoryIndex() *devMemoryIndex { return &devMemoryIndex{data: map[string]mem.Entry{}} }

func (i *devMemoryIndex) Upsert(_ context.Context, e mem.Entry) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.data[e.EntryID] = e
	return nil
}

// Delete 物理删除匹配作用域的全部索引——**不留标记**。
func (i *devMemoryIndex) Delete(_ context.Context, scope mem.Scope) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	n := 0
	for id, e := range i.data {
		if scopeMatches(e.Scope, scope) {
			delete(i.data, id)
			n++
		}
	}
	return n, nil
}

func (i *devMemoryIndex) Search(_ context.Context, scope mem.Scope, opts mem.RetrieveOptions) ([]mem.Entry, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	var hits []mem.Entry
	for _, e := range i.data {
		if !scopeMatches(e.Scope, scope) {
			continue // 隔离维度不符的一律不给
		}
		if score := matchScore(opts.Query, e.Content); score > 0 {
			e.Score = score
			hits = append(hits, e)
		}
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Score != hits[b].Score {
			return hits[a].Score > hits[b].Score
		}
		return hits[a].EntryID < hits[b].EntryID
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

// scopeMatches 作用域匹配：主体维度必等，类型与租户按给定值过滤。
func scopeMatches(have, want mem.Scope) bool {
	if want.AgentID != "" && have.AgentID != want.AgentID {
		return false
	}
	if want.UserID != "" && have.UserID != want.UserID {
		return false
	}
	if want.TenantID != "" && have.TenantID != want.TenantID {
		return false
	}
	if want.Kind != "" && have.Kind != want.Kind {
		return false
	}
	if want.SessionID != "" && have.SessionID != want.SessionID {
		return false
	}
	return true
}

// matchScore 开发态相似度：按查询词的命中比例打分。
func matchScore(query, content string) float64 {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return 0
	}
	body := strings.ToLower(content)
	hit := 0
	for _, t := range terms {
		if strings.Contains(body, t) {
			hit++
		}
	}
	if hit == 0 {
		return 0
	}
	return float64(hit) / float64(len(terms))
}

// nowUTC 统一取 UTC 时间——5.14 要求时间一律 RFC3339 + UTC。
func nowUTC() time.Time { return time.Now().UTC() }

// devDistiller 是开发态的**确定性萃取模型**。
//
// 为什么需要它：`devProvider` 只会把最后一条 user 消息回显回来，
// 而 C09 要的是结构化 JSON——回显出来的原文不是萃取结果，C05 解析必然失败。
// 真实形态下这段工作由通用大模型承担，单机形态需要一个可预测的替代品。
//
// 它只认一种写法：原料正文中以类型前缀起头的行，例如
//
//	阈值: 振动总量超过 4.5mm/s 应停机
//	判断逻辑: 2 倍转频分量 > 0.5mm/s 则判不平衡

// **不做任何语义理解**，因此"萃取出什么"完全可预测、可断言。
// 识别不出的行一律不产出——宁可少萃，不可编造。
type devDistiller struct{ id string }

func newDevDistiller(id string) *devDistiller { return &devDistiller{id: id} }

func (p *devDistiller) ID() string { return p.id }

// IsSubstitute 标记替身：理由同 devProvider.IsSubstitute。
//
// 这个厂商尤其要标：它的输出**长得最像真结果**（一批结构正确的条目），
// 于是升到它上面时没人会怀疑——2.94.0 复核里"配了真实 DeepSeek 仍萃取
// 替身条目"正是这条降级路径造成的。
func (p *devDistiller) IsSubstitute() bool { return true }

func (p *devDistiller) Chat(_ context.Context, req mgw.ChatRequest) (mgw.Completion, error) {
	user := lastUserContent(req.Messages)
	text := distillReply(user)
	return mgw.Completion{
		ID:       ids.NewV7().String(),
		Model:    req.Model,
		Provider: p.id,
		Choices: []mgw.Choice{{
			Index:        0,
			Message:      mgw.Message{Role: mgw.RoleAssistant, Content: text},
			FinishReason: "stop",
		}},
		Usage: mgw.Usage{PromptTokens: roughTokens(user), CompletionTokens: roughTokens(text)},
	}, nil
}

func (p *devDistiller) ChatStream(_ context.Context, req mgw.ChatRequest, out func(mgw.StreamChunk) error) error {
	text := distillReply(lastUserContent(req.Messages))
	id := ids.NewV7().String()
	if err := out(mgw.StreamChunk{ID: id, Model: req.Model, Delta: text, Provider: p.id}); err != nil {
		return err
	}
	return out(mgw.StreamChunk{ID: id, Model: req.Model, Finish: "stop", Provider: p.id})
}

func (p *devDistiller) Embed(_ context.Context, req mgw.EmbedRequest) (mgw.EmbedResult, error) {
	vecs := make([][]float32, 0, len(req.Input))
	total := 0
	for _, s := range req.Input {
		vecs = append(vecs, pseudoVector(s, 8))
		total += roughTokens(s)
	}
	return mgw.EmbedResult{Vectors: vecs, Model: req.Model, Provider: p.id, Usage: mgw.Usage{PromptTokens: total}}, nil
}

func (p *devDistiller) Health() health.Report {
	return health.Report{Component: "dev-distill", Status: health.Healthy, CheckedAt: time.Now().UTC()}
}

// distillReply 按行前缀确定性地产出萃取结果 JSON。
func distillReply(user string) string {
	lines := strings.Split(user, "\n")
	// 扫两遍：**先把已有条目收全，再逐条产出**。
	// 只扫一遍的话，原料里第一条要素在"已有条目"被读到之前就已经产出了，
	// 冲突永远检不出来——那会让"冲突检测"变成摆设。
	existing := map[string]string{} // 已有条目 id → 正文
	mode := ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "包内已有条目：") {
			mode = "existing"
			continue
		}
		if strings.HasPrefix(line, "- 编号 ") {
			mode = "raw"
			continue
		}
		if mode != "existing" || !strings.HasPrefix(line, "- ") {
			continue
		}
		// 已有条目块是列表：行形如 `- prompt:entry:xxx（pitfall）：正文`，
		// 标识在 `（` 之前，正文在 `）：` 之后。
		body := strings.TrimPrefix(line, "- ")
		j := strings.Index(body, "（")
		if j <= 0 {
			continue
		}
		eid := strings.TrimSpace(body[:j])
		rest := body[j:]
		k := strings.Index(rest, "）：")
		if k < 0 || eid == "" {
			continue
		}
		if content := strings.TrimSpace(rest[k+len("）："):]); content != "" {
			existing[eid] = content
		}
	}

	entries := []map[string]any{}
	cur := ""
	mode = ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "- 编号 "):
			cur = strings.TrimSpace(strings.TrimPrefix(line, "- 编号 "))
			if i := strings.Index(cur, "（"); i > 0 {
				cur = cur[:i]
			}
			mode = "raw"
			continue
		case strings.HasPrefix(line, "包内已有条目："):
			mode = "existing"
			continue
		case strings.HasPrefix(line, "目标专业技能包："), strings.HasPrefix(line, "原始经验输入："):
			continue
		}
		if line == "" || mode != "raw" {
			continue
		}
		// 原料正文块：整段都是专家的话，**不要求行首是列表符**——
		// 专家不会为了配合解析器去写 Markdown。
		typ, content, ok := splitTypedLine(line)
		if !ok {
			continue
		}
		entry := map[string]any{
			"type":        typ,
			"content":     content,
			"confidence":  0.9,
			"source_refs": []string{cur},
		}
		if typ == "logic" || typ == "threshold" {
			// 只在原文自带"则"这种显式分界时才拆——**不拆就是没拆**，
			// 凭空补一对 condition / conclusion 等于把猜测写成规则。
			if i := strings.Index(content, " 则"); i > 0 {
				entry["condition"] = strings.TrimSpace(content[:i])
				entry["conclusion"] = strings.TrimSpace(content[i+len(" 则"):])
			}
		}
		for eid, ec := range existing {
			if ec == content {
				entry["conflicts"] = []map[string]any{{
					"existing_entry_id": eid,
					"reason":            "与包内已有条目重复",
					"similarity":        1.0,
				}}
				break
			}
		}
		entries = append(entries, entry)
	}
	var buf strings.Builder
	buf.WriteString(`{"entries":[`)
	for i, e := range entries {
		if i > 0 {
			buf.WriteByte(',')
		}
		b, _ := json.Marshal(e)
		buf.Write(b)
	}
	buf.WriteString(`]}`)
	return buf.String()
}

// splitTypedLine 识别 `阈值: xxx` 形式的行，返回类型与正文。
func splitTypedLine(line string) (string, string, bool) {
	prefixes := map[string]string{
		"判断逻辑": "logic", "logic": "logic",
		"阈值": "threshold", "threshold": "threshold",
		"处置路径": "path", "path": "path",
		"误区": "pitfall", "pitfall": "pitfall",
		"例外": "exception", "exception": "exception",
	}
	for _, sep := range []string{":", "："} {
		i := strings.Index(line, sep)
		if i <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:i])
		if typ, ok := prefixes[key]; ok {
			content := strings.TrimSpace(line[i+len(sep):])
			if content == "" {
				return "", "", false
			}
			return typ, content, true
		}
	}
	return "", "", false
}

// splitObjRef 把 `obj://<bucket>/<key>` 拆回桶与键。
func splitObjRef(ref string) (bucket, key string, ok bool) {
	rest, found := strings.CutPrefix(ref, "obj://")
	if !found {
		return "", "", false
	}
	b, k, found := strings.Cut(rest, "/")
	if !found || b == "" || k == "" {
		return "", "", false
	}
	return b, k, true
}
