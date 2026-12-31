// Package rules 是 C28 的字段级规则脱敏实现。
//
// 契约的核心要求：
//
//	规则加载失败 → **按 `full` 最严策略处理并告警**，绝不失效为"不脱敏"
//
// 因此本实现的 RulesUnavailable 开关置位时，Mask 依然会脱敏（按 full），
// 只是把 Degraded 置 true 并计入 aei_mask_degrade_total。
package rules

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	masking "github.com/aei/aei/internal/governance/masking/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/ids"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 规则脱敏实现。
type Service struct {
	mu       sync.RWMutex
	rules    map[string]masking.Rule // ruleID -> rule
	byPath   map[string][]string     // fieldPath -> ruleIDs
	tokenKey []byte
	store    masking.Store // 持久化端口（余件）；nil 即纯内存
	// RulesUnavailable 模拟规则集加载失败，用于验证"按 full 最严处理"。
	RulesUnavailable bool

	reg     metrics.Registry
	applied metrics.Counter
	miss    metrics.Counter
	latency metrics.Histogram
	degrade metrics.Counter
}

// Option 配置脱敏服务。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithTokenKey 注入 tokenize / hash 用的 HMAC 密钥。未注入时用确定性
// 兜底密钥（**极简演练态专用**：可推导、跨实例共享，不构成安全边界；
// serve 装配必须注入经 loadOrCreateMaskingKey 落盘的真随机密钥，否则
// hash 的「可比对」只是弱密钥撞巧——与 旧C36/C20 的「密钥半」同一条
// 铁律，见 Store 端口注释）。
func WithTokenKey(k []byte) Option { return func(s *Service) { s.tokenKey = k } }

// WithStore 注入脱敏规则台账持久化端口。
// 注入后 RegisterRule 先库后内存（库写不进去即失败）；启动时须调
// Load 重建规则集。
func WithStore(st masking.Store) Option { return func(s *Service) { s.store = st } }

// builtinPrefix 内置规则 ID 前缀——内置每次启动自灌、静态幂等，不落库。
const builtinPrefix = "msk-builtin-"

// New 创建脱敏服务。
func New(opts ...Option) *Service {
	s := &Service{
		rules:  map[string]masking.Rule{},
		byPath: map[string][]string{},
		reg:    metrics.NewMem(),
	}
	for _, o := range opts {
		o(s)
	}
	if len(s.tokenKey) == 0 {
		s.tokenKey = make([]byte, 32)
		for i := range s.tokenKey {
			s.tokenKey[i] = byte(i * 7)
		}
	}
	s.applied = s.reg.Counter(masking.MetricAppliedTotal)
	s.miss = s.reg.Counter(masking.MetricRuleMiss)
	s.latency = s.reg.Histogram(masking.MetricLatencyMS)
	s.degrade = s.reg.Counter(masking.MetricDegradeTotal)
	s.seedBuiltin()
	return s
}

// seedBuiltin 内置基础规则：身份证、手机号、金额、银行卡。
// 与 3.5.3「脱敏规则」配置项同源，业务侧可经 RegisterRule 覆盖。
func (s *Service) seedBuiltin() {
	builtin := []masking.Rule{
		{FieldPath: "id_card", Strategy: masking.StrategyMask, Params: map[string]any{"keep_head": 6, "keep_tail": 0}},
		{FieldPath: "idcard", Strategy: masking.StrategyMask, Params: map[string]any{"keep_head": 6, "keep_tail": 0}},
		{FieldPath: "phone", Strategy: masking.StrategyMask, Params: map[string]any{"keep_head": 3, "keep_tail": 4}},
		{FieldPath: "mobile", Strategy: masking.StrategyMask, Params: map[string]any{"keep_head": 3, "keep_tail": 4}},
		{FieldPath: "bank_card", Strategy: masking.StrategyMask, Params: map[string]any{"keep_head": 0, "keep_tail": 4}},
		{FieldPath: "amount", Strategy: masking.StrategyHash},
		{FieldPath: "secret", Strategy: masking.StrategyRedact},
		{FieldPath: "password", Strategy: masking.StrategyRedact},
		{FieldPath: "token", Strategy: masking.StrategyRedact},
		{FieldPath: "private_key", Strategy: masking.StrategyRedact},
		{FieldPath: "credential", Strategy: masking.StrategyRedact},
		{FieldPath: "access_key", Strategy: masking.StrategyRedact},
	}
	for _, r := range builtin {
		id := "msk-builtin-" + r.FieldPath
		r.ID = id
		s.rules[id] = r
		s.byPath[r.FieldPath] = []string{id}
	}
}

// RegisterRule 注册字段级规则。同一字段已存在规则且策略不同即 MSK-422-004。
func (s *Service) RegisterRule(ctx context.Context, r masking.Rule) (string, error) {
	if r.FieldPath == "" {
		return "", aerrors.New(masking.ErrBadPolicy.Code, "field_path 不能为空")
	}
	switch r.Strategy {
	case masking.StrategyMask, masking.StrategyHash, masking.StrategyRedact, masking.StrategyTokenize:
	default:
		return "", aerrors.New(masking.ErrBadPolicy.Code, "未知脱敏策略："+string(r.Strategy))
	}
	if r.Pattern != "" {
		if _, err := regexp.Compile(r.Pattern); err != nil {
			return "", aerrors.Wrap(masking.ErrBadPolicy.Code, "pattern 非法", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ids2, ok := s.byPath[r.FieldPath]; ok {
		for _, id := range ids2 {
			exist := s.rules[id]
			if exist.Strategy != r.Strategy && (exist.Pattern == "" || r.Pattern == "") {
				return "", aerrors.New(masking.ErrRuleConflict.Code, masking.ErrRuleConflict.Message).
					WithDetail("field_path", r.FieldPath)
			}
		}
	}
	id := r.ID
	if id == "" {
		id = ids.NewV7().String()
	}
	r.ID = id
	// 先库后内存：库写不进去即失败——静默成功
	// 的规则只活到下一次重启，「配了没生效」比这次失败更难查。规则
	// 注册是管理动作，不套 WAL 降级；调用方修好库后原样重发即可
	// （同 ruleID 覆盖，不会重复）。
	if s.store != nil {
		if err := s.store.SaveRule(ctx, r); err != nil {
			return "", aerrors.Wrap(masking.ErrStoreUnavailable.Code, "脱敏规则台账写入失败", err)
		}
	}
	s.rules[id] = r
	s.byPath[r.FieldPath] = append(s.byPath[r.FieldPath], id)
	return id, nil
}

// Load 从台账重建规则集（启动装配时调用；先于任何 Mask / IsSensitive）。
//
// 恢复失败即装配失败——半截规则集比空规则集更危险：脱敏面按「漏掉的
// 规则不脱敏」静默失效，而契约要求规则加载失败按 full 最严处理，
// 那是 RulesUnavailable 的降级语义，不是台账读坏一半该有的形状。
// 内置前缀行（msk-builtin-*）跳过：内置每次启动自灌，库里出现内置
// 前缀行只会制造两份真相。
// 未注入端口时无事可做。
func (s *Service) Load(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	rules, err := s.store.LoadRules(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rules {
		if r.ID == "" || strings.HasPrefix(r.ID, builtinPrefix) ||
			r.FieldPath == "" || strings.HasPrefix(r.ID, "msk-fallback-full") {
			continue // 坏行 / 内置前缀行跳过，不是拒起的理由
		}
		if _, exists := s.rules[r.ID]; exists {
			continue // 同 ID 重复行：内存已有的胜出，不重复挂 byPath
		}
		s.rules[r.ID] = r
		s.byPath[r.FieldPath] = append(s.byPath[r.FieldPath], r.ID)
	}
	return nil
}

// IsSensitive 判定字段是否敏感。规则不可用时一律按敏感处理（fail-safe）。
func (s *Service) IsSensitive(ctx context.Context, fieldPath string) (bool, error) {
	if fieldPath == "" {
		return false, aerrors.New(masking.ErrBadPolicy.Code, "field_path 不能为空")
	}
	s.mu.RLock()
	unavailable := s.RulesUnavailable
	_, ok := s.byPath[leafKey(fieldPath)]
	s.mu.RUnlock()
	if unavailable {
		return true, nil
	}
	return ok, nil
}

// Mask 脱敏。规则不可用时按 full 最严策略处理并告警，绝不失效为"不脱敏"。
func (s *Service) Mask(ctx context.Context, payload any, p masking.Policy) (masking.MaskedPayload, error) {
	start := time.Now()
	if p.Level == "" {
		p.Level = masking.LevelPartial
	}
	switch p.Level {
	case masking.LevelNone, masking.LevelPartial, masking.LevelFull:
	default:
		return masking.MaskedPayload{}, aerrors.New(masking.ErrBadPolicy.Code, "未知脱敏强度："+string(p.Level))
	}
	s.mu.RLock()
	unavailable := s.RulesUnavailable
	rules := make(map[string]masking.Rule, len(s.rules))
	for k, v := range s.rules {
		rules[k] = v
	}
	byPath := make(map[string][]string, len(s.byPath))
	for k, v := range s.byPath {
		byPath[k] = append([]string(nil), v...)
	}
	s.mu.RUnlock()

	effective := p.Level
	degraded := false
	if unavailable {
		// 降级语义：按 full 最严策略处理并告警。
		effective = masking.LevelFull
		degraded = true
		s.degrade.Inc()
	}
	var out masking.MaskedPayload
	out.Payload = apply(payload, "", effective, p, rules, byPath, s.tokenKey, &out)
	out.Degraded = degraded
	if len(out.AppliedRules) == 0 {
		out.AppliedRules = nil
	}
	s.latency.Observe(float64(time.Since(start).Milliseconds()))
	return out, nil
}

// Health 三态：规则不可用为 degraded（仍按 full 脱敏）；其余 healthy。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	unavailable := s.RulesUnavailable
	total := len(s.rules)
	persisted := s.store != nil
	s.mu.RUnlock()
	// rules 行必须说出持久化状态（与 C21/C19/C27/旧C36/C20 同口径）：
	// memory-only 是「配了没生效」的形状——重启后规则集整路消失。
	detail := "rules=" + itoa(total)
	if persisted {
		detail += ",persisted"
	}
	checks := []health.Check{
		{Name: "rules", Status: health.Healthy, Detail: detail},
	}
	if unavailable {
		checks[0] = health.Check{Name: "rules", Status: health.Degraded,
			Detail: "规则集加载失败，已按 full 最严策略处理并告警"}
	}
	return health.Aggregate("C28", checks...)
}

// ---------- 内部：递归应用 ----------

// apply 递归遍历 payload（map / slice / 标量），对命中的字段值执行策略。
// 结构保持不变——契约要求"payload 结构不变，字段值按策略处理"。
func apply(v any, path string, level masking.Level, p masking.Policy,
	rules map[string]masking.Rule, byPath map[string][]string, key []byte, out *masking.MaskedPayload) any {
	switch t := v.(type) {
	case map[string]any:
		res := make(map[string]any, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := path
			if child == "" {
				child = k
			} else {
				child = child + "." + k
			}
			res[k] = apply(t[k], child, level, p, rules, byPath, key, out)
		}
		return res
	case []any:
		res := make([]any, len(t))
		for i, item := range t {
			res[i] = apply(item, path, level, p, rules, byPath, key, out)
		}
		return res
	case map[any]any:
		res := map[string]any{}
		for k, val := range t {
			ks, _ := k.(string)
			child := path
			if child == "" {
				child = ks
			} else {
				child = child + "." + ks
			}
			res[ks] = apply(val, child, level, p, rules, byPath, key, out)
		}
		return res
	default:
		return scalar(v, path, level, p, rules, byPath, key, out)
	}
}

func scalar(v any, path string, level masking.Level, p masking.Policy,
	rules map[string]masking.Rule, byPath map[string][]string, key []byte, out *masking.MaskedPayload) any {
	if level == masking.LevelNone {
		return v
	}
	leaf := leafKey(path)
	ids2, ok := byPath[leaf]
	if !ok && level != masking.LevelFull {
		return v
	}
	if len(ids2) == 0 {
		// full 且无规则：把所有字符串值按最严处理（redact），绝不漏脱敏。
		if s, isStr := v.(string); isStr {
			out.AppliedRules = append(out.AppliedRules, masking.Applied{
				RuleID: "msk-fallback-full", FieldPath: path, Strategy: masking.StrategyRedact})
			return redact(s)
		}
		return v
	}
	cur := v
	for _, id := range ids2 {
		r := rules[id]
		if r.Pattern != "" {
			s, isStr := cur.(string)
			if !isStr {
				continue
			}
			matched, err := regexp.MatchString(r.Pattern, s)
			if err != nil || !matched {
				continue
			}
		}
		cur = execute(cur, r, level, p, key)
		out.AppliedRules = append(out.AppliedRules, masking.Applied{
			RuleID: r.ID, FieldPath: path, Strategy: r.Strategy})
	}
	return cur
}

func execute(v any, r masking.Rule, level masking.Level, p masking.Policy, key []byte) any {
	// full 强度下：mask 与 tokenize 一律升级为 redact，hash 保留（本就不可逆）。
	strategy := r.Strategy
	if level == masking.LevelFull && (strategy == masking.StrategyMask || strategy == masking.StrategyTokenize) {
		strategy = masking.StrategyRedact
	}
	s := toString(v)
	switch strategy {
	case masking.StrategyRedact:
		return redact(s)
	case masking.StrategyHash:
		return hashValue(s, key, p)
	case masking.StrategyTokenize:
		return tokenize(s, key)
	default: // mask
		head, tail := keepParams(r.Params)
		return maskString(s, head, tail)
	}
}

func keepParams(params map[string]any) (int, int) {
	head, tail := 0, 0
	if v, ok := params["keep_head"]; ok {
		head = toInt(v)
	}
	if v, ok := params["keep_tail"]; ok {
		tail = toInt(v)
	}
	return head, tail
}

func maskString(s string, head, tail int) string {
	runes := []rune(s)
	n := len(runes)
	if n == 0 {
		return ""
	}
	if head+tail >= n {
		return strings.Repeat("*", n)
	}
	var b strings.Builder
	b.WriteString(string(runes[:head]))
	b.WriteString(strings.Repeat("*", n-head-tail))
	b.WriteString(string(runes[n-tail:]))
	return b.String()
}

func redact(s string) string {
	if s == "" {
		return ""
	}
	return "[redacted]"
}

func hashValue(s string, key []byte, p masking.Policy) string {
	// 带密钥的 HMAC：保留可比对性（同一值同一用途得到同一摘要），不可逆。
	m := hmac.New(sha256.New, key)
	m.Write([]byte(string(p.Purpose) + "|" + s))
	return "msk_" + hex.EncodeToString(m.Sum(nil))[:16]
}

func tokenize(s string, key []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("tok|" + s))
	return "tok_" + hex.EncodeToString(m.Sum(nil))[:16]
}

func leafKey(path string) string {
	// 支持 a.b.c 与 a.*.c：取最后一段；* 通配段保留原形以便注册 a.*.c 之类的规则。
	if path == "" {
		return ""
	}
	parts := strings.Split(path, ".")
	return parts[len(parts)-1]
}

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

func toInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case float64:
		return int(t)
	case json.Number:
		n, _ := t.Int64()
		return int(n)
	case string:
		n := 0
		for _, c := range t {
			if c < '0' || c > '9' {
				return 0
			}
			n = n*10 + int(c-'0')
		}
		return n
	}
	return 0
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
