package boot

// 模型接入的外部配置入口（Lite）。
//
// Lite 只保留 LLM 模块（C01 模型网关、C02 路由器、C03 上下文管理器、C04 提示词、
// C05 输出解析、C06 内容安全），因此模型配置只支持两类走网关的模型：
// chat（对话）与 embedding（向量化）。其余专用模型（asr / ocr / video /
// detect / signal / forecast / control）及其执行器已随 ML 模块删除。
//
// 一份声明式配置文件 `<data_dir>/config/models.json`，由 `aei model` 子命令
// 或管理台「模型配置」页写、由装配期读：
//   - C20：每个 provider 的密钥存成 `vault://llm/<provider>`
//   - C01：每个 provider 登记成一条厂商连接声明（含协议、端点、模型清单）

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	vaultcontract "github.com/aei/aei/internal/governance/vault/contract"
	mgw "github.com/aei/aei/internal/llm/gateway/contract"
	"github.com/aei/aei/internal/llm/gateway/impl/anthropic"
	"github.com/aei/aei/internal/llm/gateway/impl/gemini"
	multiprovider "github.com/aei/aei/internal/llm/gateway/impl/multiprovider"
	openaicompat "github.com/aei/aei/internal/llm/gateway/impl/openaicompat"
	"github.com/aei/aei/internal/platform/logx"
)

// ModelConfigRel 是模型配置文件相对 `<data_dir>` 的位置（与 `aei.yaml` 同处 config/）。
const ModelConfigRel = "config/models.json"

// 模型种类：只保留走 C01 网关的两类。
const (
	ModelKindChat      = "chat"
	ModelKindEmbedding = "embedding"
)

// ModelKinds 返回配置里允许出现的全部 kind（顺序即文案与下拉的顺序）。
func ModelKinds() []string {
	return []string{ModelKindChat, ModelKindEmbedding}
}

// 厂商协议种类（三种，冻结）。
//
// **协议不是厂商**：同一个厂商可以有两个连接（一个走 OpenAI 兼容网关、
// 一个走原生端点），选哪个由改配置的人决定。这里只声明"这条连接说哪种线上格式"。
const (
	// providerKindOpenAI OpenAI 兼容协议（`/chat/completions`、`/embeddings`）。
	providerKindOpenAI = "openai"
	// providerKindAnthropic Anthropic Messages 协议（`/v1/messages`）。
	providerKindAnthropic = "anthropic"
	// providerKindGemini Google Gemini 协议（`generateContent`）。
	providerKindGemini = "gemini"
)

// IsProviderKind 判定一个协议种类是否受支持。
func IsProviderKind(k string) bool {
	switch k {
	case providerKindOpenAI, providerKindAnthropic, providerKindGemini:
		return true
	}
	return false
}

// providerKindOrDefault 把「未声明」收敛成默认协议（openai 兼容）。
func providerKindOrDefault(k string) string {
	if k = strings.TrimSpace(k); k == "" {
		return providerKindOpenAI
	}
	return k
}

// ProviderKinds 返回全部协议种类。
func ProviderKinds() []string {
	return []string{providerKindOpenAI, providerKindAnthropic, providerKindGemini}
}

// ModelConfig 是 `models.json` 的磁盘结构。
//
// 字段名一律下划线小写：这份文件是**给人手写**的，键名与文档里的表格一一对应。
type ModelConfig struct {
	Providers []ModelProvider `json:"providers"`
	Models    []ModelEndpoint `json:"models"`
	Routes    []ModelRoute    `json:"routes"`
}

type ModelProvider struct {
	ID       string `json:"id"`
	Kind     string `json:"kind,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// APIKeyEnv 指向一个环境变量名；**优先于** APIKey。
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// APIKey 是明文兜底（单机 / 内网自测）。文件权限由 `aei model add` 管到 0600。
	APIKey         string `json:"api_key,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

type ModelEndpoint struct {
	ID       string `json:"id"`
	Version  string `json:"version,omitempty"`
	Provider string `json:"provider"`
	// NativeID 发给厂商的原生模型名；为空时用 ID。
	NativeID      string `json:"native_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	ContextLength int    `json:"context_length,omitempty"`
	FunctionCall  bool   `json:"function_call,omitempty"`
	// Vision 该对话模型是否接受视觉输入（仅对 chat 有意义）。
	Vision bool `json:"vision,omitempty"`
	// IOSchema 形状契约覆盖（nil = 未覆盖）。
	IOSchema *ModelIOSchema `json:"io_schema,omitempty"`
}

// ModelIOSchema 保留为外部配置的形状覆盖结构（Lite 仍允许声明，但不做投影消费）。
type ModelIOSchema struct {
	Input  map[string]any `json:"input"`
	Output map[string]any `json:"output"`
}

type ModelRoute struct {
	Task           string `json:"task"`
	Model          string `json:"model"`
	Version        string `json:"version,omitempty"`
	Priority       int    `json:"priority,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// loadModelConfig 读 `<data_dir>/config/models.json`。
//
// 文件不存在是**正常情形**（单机形态开箱可用），返回 (nil, nil)。
// 存在但读不懂则一律报错。
func loadModelConfig(dataDir string) (*ModelConfig, error) {
	path := filepath.Join(dataDir, ModelConfigRel)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取模型配置失败（%s）：%w", path, err)
	}
	var f ModelConfig
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	// 不认识的键直接报错：`apiKey` 与 `api_key` 都接受的解析器，
	// 会让运维以为自己配上了，而实现读的是另一个。
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("模型配置不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	if err := f.validate(); err != nil {
		return nil, fmt.Errorf("模型配置校验失败（%s）：%w", path, err)
	}
	return &f, nil
}

// validate 一次性把所有错误都查出来（而不是发现第一条就返回）。
func (f *ModelConfig) validate() error {
	problems := f.validateProblems()
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("共 %d 处问题：%s", len(problems), strings.Join(problems, "；"))
}

// validateProblems 把校验问题以清单形式交回。
//
// 判据仍只有这一份：`validate` 与 `InspectModelConfig` 都从这里取结果——
// CLI 的报错文本、控制台页面上列的问题、装配期的拒绝，三者永不分叉。
func (f *ModelConfig) validateProblems() []string {
	var problems []string
	provs := map[string]bool{}
	provKinds := map[string]string{}
	for i, p := range f.Providers {
		where := fmt.Sprintf("providers[%d]", i)
		if strings.TrimSpace(p.ID) == "" {
			problems = append(problems, where+".id 不能为空")
			continue
		}
		if provs[p.ID] {
			problems = append(problems, where+".id 重复："+p.ID)
		}
		provs[p.ID] = true
		if k := strings.TrimSpace(p.Kind); k != "" && !IsProviderKind(k) {
			problems = append(problems, where+".kind 不支持："+k+"（可选：openai / anthropic / gemini）")
		}
		provKinds[p.ID] = providerKindOrDefault(p.Kind)
		if strings.TrimSpace(p.Endpoint) == "" {
			problems = append(problems, where+".endpoint 不能为空")
		}
		if p.APIKeyEnv != "" && p.APIKey != "" {
			problems = append(problems, where+"：api_key_env 与 api_key 只能给一个（环境变量优先，同时给会让人搞不清用的是哪一份）")
		}
		if p.TimeoutSeconds != 0 && (p.TimeoutSeconds < 1 || p.TimeoutSeconds > 600) {
			problems = append(problems, where+".timeout_seconds 越界（允许 1—600 秒）")
		}
	}

	models := map[string]bool{}
	for i, m := range f.Models {
		where := fmt.Sprintf("models[%d]", i)
		if strings.TrimSpace(m.ID) == "" {
			problems = append(problems, where+".id 不能为空")
			continue
		}
		if models[m.ID] {
			problems = append(problems, where+".id 重复："+m.ID)
		}
		models[m.ID] = true
		if m.Provider == "" {
			problems = append(problems, where+"：对话/向量化模型必须指定 provider")
		} else if !provs[m.Provider] {
			problems = append(problems, where+".provider 没有对应条目："+m.Provider)
		}
		if m.Kind == ModelKindEmbedding && m.Provider != "" {
			if provKinds[m.Provider] == providerKindAnthropic {
				problems = append(problems, where+"：anthropic 协议不提供向量化接口，embedding 模型请指向 openai 兼容或 gemini 厂商")
			}
		}
		switch m.Kind {
		case ModelKindChat, ModelKindEmbedding:
		case "":
			problems = append(problems, where+".kind 不能为空（"+strings.Join(ModelKinds(), " / ")+"）")
		default:
			problems = append(problems, where+".kind 不支持："+m.Kind+"（可选："+strings.Join(ModelKinds(), " / ")+"）")
		}
		if v := strings.TrimSpace(m.Version); v != "" && !isValidVersion(v) {
			problems = append(problems, where+".version 须为点分数字："+v)
		}
		if m.Vision && m.Kind != ModelKindChat {
			problems = append(problems, where+"：vision 只对 chat 模型有意义")
		}
	}

	for i, r := range f.Routes {
		where := fmt.Sprintf("routes[%d]", i)
		if strings.TrimSpace(r.Task) == "" {
			problems = append(problems, where+".task 不能为空")
		}
		if r.Model == "" {
			problems = append(problems, where+".model 不能为空")
		} else if !models[r.Model] {
			problems = append(problems, where+".model 没有对应条目："+r.Model)
		}
		if r.TimeoutSeconds < 0 || r.TimeoutSeconds > 60 {
			problems = append(problems, where+".timeout_seconds 越界（允许 1—60 秒）")
		}
	}
	return problems
}

// isValidVersion 判定点分数字版本。
func isValidVersion(v string) bool {
	if v == "" {
		return false
	}
	for _, seg := range strings.Split(v, ".") {
		if seg == "" || len(seg) > 9 {
			return false
		}
		for _, c := range seg {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

// credentialRef 给出某个 provider 的凭据引用。
func credentialRef(providerID string) string { return "vault://llm/" + providerID }

// secretOf 取该 provider 的密钥原文；没有配置时返回空串与 nil。
func (p ModelProvider) secretOf() (string, error) {
	if p.APIKeyEnv != "" {
		v := os.Getenv(p.APIKeyEnv)
		if v == "" {
			return "", fmt.Errorf("环境变量 %s 为空（%s 的密钥取自它）", p.APIKeyEnv, p.ID)
		}
		return v, nil
	}
	return strings.TrimSpace(p.APIKey), nil
}

// routes 把配置翻译成（任务类型 → 路由）的覆盖表。
func (f *ModelConfig) routes(base []ModelRoute) []ModelRoute {
	byTask := map[string][]ModelRoute{}
	for _, r := range base {
		byTask[r.Task] = append(byTask[r.Task], r)
	}
	taken := map[string]bool{}
	for _, r := range f.Routes {
		if !taken[r.Task] {
			byTask[r.Task] = nil
			taken[r.Task] = true
		}
		byTask[r.Task] = append(byTask[r.Task], ModelRoute{
			Task:           r.Task,
			Model:          r.Model,
			Version:        r.Version,
			Priority:       r.Priority,
			TimeoutSeconds: r.TimeoutSeconds,
		})
	}
	tasks := make([]string, 0, len(byTask))
	for t := range byTask {
		tasks = append(tasks, t)
	}
	sort.Strings(tasks)
	out := make([]ModelRoute, 0, len(base))
	for _, t := range tasks {
		out = append(out, byTask[t]...)
	}
	return out
}

// buildModelProviders 落凭据、建 provider 适配器。
func (s *System) buildModelProviders(ctx context.Context) ([]multiprovider.Option, error) {
	f := s.ModelConfig()
	specs, err := s.buildProviderSpecs(ctx, f)
	if err != nil {
		return nil, err
	}
	return providerSpecOptions(specs), nil
}

// providerSpecOptions 把声明翻成构造期 Option（装配用）。
func providerSpecOptions(specs []multiprovider.ProviderSpec) []multiprovider.Option {
	opts := make([]multiprovider.Option, 0, len(specs))
	for _, sp := range specs {
		opts = append(opts, multiprovider.WithProvider(sp.Provider, sp.Models, sp.Credential))
	}
	return opts
}

// devProviderSpecs 单机形态的内置厂商：回显与确定性萃取两个替身。
//
// 与热重载共用同一份清单——两处各写一份的结果是「重载一次 dev 就没了」。
func devProviderSpecs() []multiprovider.ProviderSpec {
	return []multiprovider.ProviderSpec{
		{
			Provider:   newDevProvider("dev"),
			Models:     []string{devModelEcho, devModelEmbed},
			Credential: "vault://llm/dev",
		},
		// 萃取模型单独一个 provider：它要产出结构化 JSON，
		// 与"回显原文"的 devProvider 是两回事，混在一起会让 C05 永远解析失败。
		{
			Provider:   newDevDistiller("dev-distill"),
			Models:     []string{devModelDistill},
			Credential: "vault://llm/dev",
		},
	}
}

// noteShadowedSubstitutes 记录「外部配置用了内置替身占着的模型 ID」。
func (s *System) noteShadowedSubstitutes(f *ModelConfig) {
	if f == nil || len(f.Models) == 0 {
		return
	}
	devIDs := map[string]string{}
	for _, sp := range devProviderSpecs() {
		if sp.Provider == nil {
			continue
		}
		for _, id := range sp.Models {
			devIDs[id] = sp.Provider.ID()
		}
	}
	for _, m := range f.Models {
		subID, ok := devIDs[m.ID]
		if !ok {
			continue
		}
		s.noteDevSub(DevSubstitute{
			Key: "c01.model-shadow:" + m.ID,
			Component: "C01 模型网关（模型 " + m.ID + " 同时由内置替身 " + subID +
				" 与外部厂商 " + m.Provider + " 声明）",
			Consequence: "这个 ID 的调用会先走外部厂商（外部排在 dev 之前），但内置替身仍占着同一个 ID：" +
				"两者在厂商表里是两行同名模型，看清单分不出谁在应答；" +
				"外部失败时 C01 拒绝降级到替身，所以报错会是外部的真实原因，而不是替身的产出",
			ReplaceAt: "要彻底分开：把外部模型的 id 改成不冲突的名字（如 deepseek-distill），" +
				"或确认 native_id 指到厂商真正的模型名",
		})
	}
}

// buildProviderSpecs 落凭据并建适配器，交出 C01 的注册声明（外部厂商，按配置序）。
func (s *System) buildProviderSpecs(ctx context.Context, f *ModelConfig) ([]multiprovider.ProviderSpec, error) {
	s.noteShadowedSubstitutes(f)
	if f == nil || (len(f.Providers) == 0 && len(f.Models) == 0) {
		return nil, nil
	}

	// C20：C01 读 `llm/` 前缀下的凭据。
	s.Vault.Grant("llm/", mgw.Component)

	specs := make([]multiprovider.ProviderSpec, 0, len(f.Providers))
	for _, p := range f.Providers {
		secret, err := p.secretOf()
		if err != nil {
			return nil, err
		}
		ref := ""
		if secret != "" {
			ref = credentialRef(p.ID)
			// 幂等键绑**内容指纹**：厂商密钥随配置文件变更是合法轮换——
			// 同内容→同键→重放即原版本；换密钥→新键→Store 覆盖同 ref（轮换）。
			secSum := sha256.Sum256([]byte(secret))
			if _, err := s.Vault.Store(ctx, vaultcontract.StoreRequest{
				Ref:            ref,
				Value:          []byte(secret),
				IdempotencyKey: "boot-vault-" + p.ID + "-" + hex.EncodeToString(secSum[:8]),
			}); err != nil {
				if !vaultUnmigrated(err) {
					return nil, fmt.Errorf("凭据写入失败（provider=%s）：%w", p.ID, err)
				}
				// 未迁移窗口（aei init 先装配后迁移）：该厂商在窗口内
				// 不可用，迁移后的下一次 serve 把密钥落库——诚实降级
				// 且可观测，绝不拒起。
				s.bootLog(logx.Warn, "厂商密钥未持久化（库未迁移，aei init 后重启自动落库）：provider="+p.ID, nil)
			}
		}

		// 三种协议各建各的适配器：它们共用 C01 的 Provider 端口、共用 wire 的
		// 错误映射表，但线上格式完全独立。
		var svc mgw.Provider
		switch providerKindOrDefault(p.Kind) {
		case providerKindAnthropic:
			svc, err = anthropic.New(anthropic.Config{
				ID:      p.ID,
				BaseURL: p.Endpoint,
				Timeout: time.Duration(p.TimeoutSeconds) * time.Second,
				APIKey:  s.modelKeyFunc(ref),
				Models:  f.nativeNames(p.ID),
			})
		case providerKindGemini:
			svc, err = gemini.New(gemini.Config{
				ID:      p.ID,
				BaseURL: p.Endpoint,
				Timeout: time.Duration(p.TimeoutSeconds) * time.Second,
				APIKey:  s.modelKeyFunc(ref),
				Models:  f.nativeNames(p.ID),
			})
		default:
			svc, err = openaicompat.New(openaicompat.Config{
				ID:      p.ID,
				BaseURL: p.Endpoint,
				Timeout: time.Duration(p.TimeoutSeconds) * time.Second,
				APIKey:  s.modelKeyFunc(ref),
				Models:  f.nativeNames(p.ID),
			})
		}
		if err != nil {
			return nil, err
		}
		ids := f.modelIDsOf(p.ID)
		if len(ids) == 0 {
			// 声明了 provider 却没有模型：不装。装一个没有任何模型指向的
			// 适配器，只会在 C01 的降级链首页留一个永远不被选中的条目。
			continue
		}
		specs = append(specs, multiprovider.ProviderSpec{
			Provider: svc, Models: ids, Credential: mgw.CredentialRef(ref),
		})
	}
	return specs, nil
}

// modelKeyFunc 返回「按需取密钥」的函数；ref 为空时返回空密钥。
func (s *System) modelKeyFunc(ref string) func(ctx context.Context) (string, error) {
	if ref == "" {
		return func(context.Context) (string, error) { return "", nil }
	}
	ad := vaultAdapter{v: s.Vault}
	return func(ctx context.Context) (string, error) {
		return ad.Resolve(ctx, mgw.CredentialRef(ref))
	}
}

// ---------- 默认值 ----------

func defaultVersion(v string) string {
	if strings.TrimSpace(v) == "" {
		return "1.0"
	}
	return v
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// nativeNames 返回「注册中心 id → 厂商原生名」，只含属于该 provider 的模型。
func (f *ModelConfig) nativeNames(providerID string) map[string]string {
	out := map[string]string{}
	for _, m := range f.Models {
		if m.Provider != providerID {
			continue
		}
		if m.Kind != ModelKindChat && m.Kind != ModelKindEmbedding {
			continue
		}
		native := m.NativeID
		if native == "" {
			native = m.ID
		}
		out[m.ID] = native
	}
	return out
}

// modelIDsOf 返回某 provider 提供的模型 id（只算走 C01 的两类）。
func (f *ModelConfig) modelIDsOf(providerID string) []string {
	out := make([]string, 0, len(f.Models))
	for _, m := range f.Models {
		if m.Provider != providerID {
			continue
		}
		if m.Kind == ModelKindChat || m.Kind == ModelKindEmbedding {
			out = append(out, m.ID)
		}
	}
	return out
}

// ---------- 供 `aei model` 子命令与 C32 管理控制台使用 ----------

// 写路径的「查无此物」哨兵：CLI 与 C32 适配器都要把「没有这个条目」与
// 「写失败」分开——前者是操作对象给错了（4xx），后者是系统故障（5xx）。
var (
	ErrModelNotFound    = errors.New("没有这个模型")
	ErrProviderNotFound = errors.New("没有这个厂商")
)

// ModelConfigPath 返回模型配置文件的完整路径。
func ModelConfigPath(dataDir string) string {
	return filepath.Join(dataDir, ModelConfigRel)
}

// LoadModelConfig 读配置；文件不存在时返回**空结构**而不是 nil。
func LoadModelConfig(dataDir string) (*ModelConfig, error) {
	f, err := loadModelConfig(dataDir)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return &ModelConfig{}, nil
	}
	return f, nil
}

// InspectModelConfig 读现状 + 校验一次完成（供 C32 管理控制台）。
func InspectModelConfig(dataDir string) (*ModelConfig, []string, error) {
	path := filepath.Join(dataDir, ModelConfigRel)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("读取模型配置失败（%s）：%w", path, err)
	}
	var f ModelConfig
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, nil, fmt.Errorf("模型配置不是合法 JSON 或含未知字段（%s）：%w", path, err)
	}
	return &f, f.validateProblems(), nil
}

// Save 写回配置文件。
func (f *ModelConfig) Save(dataDir string) error {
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
	path := ModelConfigPath(dataDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ProviderKindOf 返回已配厂商的生效协议；该厂商不存在时 ok=false。
func (f *ModelConfig) ProviderKindOf(id string) (string, bool) {
	for i := range f.Providers {
		if f.Providers[i].ID == id {
			return providerKindOrDefault(f.Providers[i].Kind), true
		}
	}
	return "", false
}

// UpsertProvider 新增或替换一个厂商连接。
func (f *ModelConfig) UpsertProvider(p ModelProvider) {
	for i := range f.Providers {
		if f.Providers[i].ID == p.ID {
			f.Providers[i] = p
			return
		}
	}
	f.Providers = append(f.Providers, p)
}

// UpsertModel 新增或替换一个模型条目。
func (f *ModelConfig) UpsertModel(m ModelEndpoint) {
	for i := range f.Models {
		if f.Models[i].ID == m.ID {
			f.Models[i] = m
			return
		}
	}
	f.Models = append(f.Models, m)
}

// RemoveModel 删掉一个模型，并**连带清掉指向它的路由**。
func (f *ModelConfig) RemoveModel(id string) bool {
	found := false
	kept := f.Models[:0]
	for _, m := range f.Models {
		if m.ID == id {
			found = true
			continue
		}
		kept = append(kept, m)
	}
	f.Models = kept
	if !found {
		return false
	}
	routes := f.Routes[:0]
	for _, r := range f.Routes {
		if r.Model != id {
			routes = append(routes, r)
		}
	}
	f.Routes = routes
	return true
}

// RemoveProvider 删除一个厂商连接。
func (f *ModelConfig) RemoveProvider(id string) error {
	for _, m := range f.Models {
		if m.Provider == id {
			return fmt.Errorf("厂商 %s 仍被模型 %s 引用，先删模型再删厂商", id, m.ID)
		}
	}
	kept := f.Providers[:0]
	found := false
	for _, p := range f.Providers {
		if p.ID == id {
			found = true
			continue
		}
		kept = append(kept, p)
	}
	f.Providers = kept
	if !found {
		return fmt.Errorf("%w：%s", ErrProviderNotFound, id)
	}
	return nil
}

// UpsertRoute 新增或替换「某任务类型的某一路」。
func (f *ModelConfig) UpsertRoute(r ModelRoute) {
	for i := range f.Routes {
		if f.Routes[i].Task == r.Task && f.Routes[i].Model == r.Model {
			f.Routes[i] = r
			return
		}
	}
	f.Routes = append(f.Routes, r)
}

// RemoveRoute 删掉某个任务类型的**全部**路由，返回删掉的条数。
func (f *ModelConfig) RemoveRoute(task string) int {
	kept := f.Routes[:0]
	n := 0
	for _, r := range f.Routes {
		if r.Task == task {
			n++
			continue
		}
		kept = append(kept, r)
	}
	f.Routes = kept
	return n
}

// ---------- 执行形态 ----------

// ModelForm 一个模型当前由哪种执行器承载。
type ModelForm struct {
	// ModelID 模型标识。
	ModelID string
	// Version 版本。
	Version string
	// Endpoint 端点。
	Endpoint string
	// Runner 执行形态：`dev`（进程内替身）/ `http`（远端厂商）。
	Runner string
}

// ModelForms 列出当前在用的模型及其执行形态：内置 dev 替身 + 外部配置模型。
func (s *System) ModelForms(ctx context.Context) ([]ModelForm, error) {
	if s == nil {
		return nil, nil
	}
	out := []ModelForm{
		{ModelID: devModelEcho, Version: "1.0", Endpoint: "inline://dev", Runner: "dev"},
		{ModelID: devModelEmbed, Version: "1.0", Endpoint: "inline://dev", Runner: "dev"},
		{ModelID: devModelDistill, Version: "1.0", Endpoint: "inline://dev", Runner: "dev"},
	}
	f := s.ModelConfig()
	if f == nil {
		return out, nil
	}
	for _, m := range f.Models {
		out = append(out, ModelForm{
			ModelID:  m.ID,
			Version:  defaultVersion(m.Version),
			Endpoint: "http://" + m.Provider,
			Runner:   "http",
		})
	}
	return out, nil
}
