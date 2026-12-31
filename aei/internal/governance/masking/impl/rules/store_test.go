package rules

// C28 脱敏规则台账持久化端口判据。
//
// 缺陷形状：业务侧经 RegisterRule 注册的字段级规则只存进程内——
// serve 重启后配好的脱敏规则全部消失。注入 Store 端口后写路径
// **先库后内存**（库写不进去即失败，规则注册是管理动作不套 WAL
// 降级），启动 Load 重建。
//
// 与 boot 层 maskstore_test.go 的分工：本文件钉**内存层语义**（写路径
// 经端口、失败不提交内存、Load 重建、内置不双份）；跨进程两半
// （规则 + 令牌密钥）由 boot 层钉。判据全部先红后绿：拆 WithStore
// 注入、拆 Load 重建、拆内置过滤，对应用例必须红。

import (
	"context"
	"strings"
	"sync"
	"testing"

	masking "github.com/aei/aei/internal/governance/masking/contract"
	aerrors "github.com/aei/aei/internal/platform/errors"
)

// recStore 记录并按方法名定点失败的持久化替身。
type recStore struct {
	mu     sync.Mutex
	fails  map[string]bool
	saved  []masking.Rule
	loaded []masking.Rule
}

func newRecStore() *recStore {
	return &recStore{fails: map[string]bool{}, loaded: nil}
}

func (r *recStore) SaveRule(_ context.Context, rule masking.Rule) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails["SaveRule"] {
		return aerrors.New(masking.ErrStoreUnavailable.Code, "规则台账写入失败（替身）")
	}
	r.saved = append(r.saved, rule)
	return nil
}

func (r *recStore) LoadRules(context.Context) ([]masking.Rule, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]masking.Rule, len(r.loaded))
	copy(out, r.loaded)
	return out, nil
}

// maskField 取脱敏后 payload 里某字段的字符串值（判据辅助）。
func maskField(t *testing.T, s *Service, field string, level masking.Level) masking.MaskedPayload {
	t.Helper()
	out, err := s.Mask(context.Background(),
		map[string]any{field: "v1234567890", "other": "keep-me"},
		masking.Policy{Level: level, Purpose: masking.PurposeLog})
	if err != nil {
		t.Fatalf("Mask 失败：%v", err)
	}
	return out
}

// TestRegisterRuleWritesThroughPort 判据①：注册经端口整条落库——
// 替身收到的必须是最终形态（ID 已分配、FieldPath / Strategy / Params
// 一致），不是调用方的原始入参。
//
// 反证锚点：把 RegisterRule 的 store 分支删掉，本用例红在替身没收到行。
func TestRegisterRuleWritesThroughPort(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	s := New(WithStore(rs))

	id, err := s.RegisterRule(ctx, masking.Rule{
		FieldPath: "salary",
		Strategy:  masking.StrategyMask,
		Params:    map[string]any{"keep_head": 2, "keep_tail": 2},
	})
	if err != nil {
		t.Fatalf("RegisterRule 失败：%v", err)
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.saved) != 1 {
		t.Fatalf("规则必须经端口落库（先库后内存），实收 %d 条", len(rs.saved))
	}
	got := rs.saved[0]
	if got.ID != id || got.FieldPath != "salary" || got.Strategy != masking.StrategyMask {
		t.Fatalf("落库行必须是最终形态：%+v（want id=%s）", got, id)
	}
	if got.Params["keep_head"] != 2 || got.Params["keep_tail"] != 2 {
		t.Fatalf("Params 必须整份落库：%+v", got.Params)
	}
}

// TestRegisterRuleDBFailureNotCommitted 判据②：库写不进去即失败——
// 内存不提交（IsSensitive 仍回 false、Mask 不脱敏，证明没进 rules）。
//
// 反证锚点：把「先库后内存」改成「先内存后库」（或吞掉库错误），
// 本用例红在规则竟然生效了。
func TestRegisterRuleDBFailureNotCommitted(t *testing.T) {
	ctx := context.Background()
	rs := newRecStore()
	rs.fails["SaveRule"] = true
	s := New(WithStore(rs))

	_, err := s.RegisterRule(ctx, masking.Rule{
		FieldPath: "salary", Strategy: masking.StrategyRedact})
	if err == nil {
		t.Fatal("库失败时 RegisterRule 必须失败（不静默成功）")
	}
	if ae, ok := aerrors.As(err); !ok || ae.Code != masking.ErrStoreUnavailable.Code {
		t.Fatalf("错误码应为 MSK-503-005，实际 %v", err)
	}
	// 内存没提交：敏感判定与脱敏面都看不到这条规则。
	if sens, _ := s.IsSensitive(ctx, "salary"); sens {
		t.Fatal("库失败的注册不得提交内存（IsSensitive 竟然 true）")
	}
	out := maskField(t, s, "salary", masking.LevelPartial)
	m := out.Payload.(map[string]any)
	if m["salary"] != "v1234567890" {
		t.Fatalf("库失败的注册不得提交内存（Mask 竟然脱敏了）：%v", m["salary"])
	}
	// 库恢复后原样重发：必须成功（同 FieldPath 重注册不留残影）。
	rs.mu.Lock()
	rs.fails["SaveRule"] = false
	rs.mu.Unlock()
	if _, err := s.RegisterRule(ctx, masking.Rule{
		FieldPath: "salary", Strategy: masking.StrategyRedact}); err != nil {
		t.Fatalf("库恢复后重发必须成功：%v", err)
	}
	if sens, _ := s.IsSensitive(ctx, "salary"); !sens {
		t.Fatal("重发后规则必须生效")
	}
}

// TestLoadRebuildsFromStore 判据③：Load 从台账重建规则集——冷内存
// 实例必须把前进程注册的规则读回来并真生效；内置前缀行（msk-builtin-*）
// 跳过（内置每次自灌，库里出现只会制造两份真相）；同 ID 重复行不双挂。
//
// 反证锚点：删掉 Load（或其中的重建循环 / 内置过滤 / 重复过滤），
// 本用例对应断言红。
func TestLoadRebuildsFromStore(t *testing.T) {
	ctx := context.Background()
	custom := masking.Rule{
		ID:        "rule-from-prior-process",
		FieldPath: "salary",
		Strategy:  masking.StrategyRedact,
	}
	prior := masking.Rule{
		ID:        "msk-builtin-salary", // 混进台账的内置前缀行
		FieldPath: "salary",
		Strategy:  masking.StrategyRedact,
	}
	rs := newRecStore()
	rs.loaded = []masking.Rule{custom, prior}

	s := New(WithStore(rs))
	if err := s.Load(ctx); err != nil {
		t.Fatalf("Load 重建失败：%v", err)
	}
	// 前进程的规则回来了：敏感判定 + 脱敏面都成立。
	if sens, _ := s.IsSensitive(ctx, "salary"); !sens {
		t.Fatal("Load 必须重建前进程注册的规则（IsSensitive 仍 false）")
	}
	out := maskField(t, s, "salary", masking.LevelPartial)
	if got := out.Payload.(map[string]any)["salary"]; got != "[redacted]" {
		t.Fatalf("重建的规则必须真脱敏，实得 %v", got)
	}
	foundApplied := false
	for _, a := range out.AppliedRules {
		if a.RuleID == custom.ID {
			foundApplied = true
		}
	}
	if !foundApplied {
		t.Fatalf("命中记录必须指向重建的规则，实得 %+v", out.AppliedRules)
	}
	// 内置前缀行没有双份：byPath 上该字段只有一条，msk-builtin- 前缀
	// 行根本不进内存（内置每次自灌，库里出现只会制造两份真相）。
	s.mu.RLock()
	count := len(s.byPath["salary"])
	_, hasBuiltin := s.rules["msk-builtin-salary"]
	s.mu.RUnlock()
	if count != 1 {
		t.Fatalf("salary 字段应只有一条规则（内置前缀行不得入库重建），实得 %d 条", count)
	}
	if hasBuiltin {
		t.Fatal("msk-builtin- 前缀行必须被 Load 过滤")
	}
	// 未注入端口时 Load 无事可做（不 panic、不动规则集）。
	s2 := New()
	if err := s2.Load(ctx); err != nil {
		t.Fatalf("未注入端口的 Load 应为空操作：%v", err)
	}
}

// TestHealthReportsPersisted 判据④：健康面必须说出持久化状态
// （memory-only 是「配了没生效」的形状）。
//
// 反证锚点：删掉 Health 的 persisted 分支，本用例红。
func TestHealthReportsPersisted(t *testing.T) {
	s0 := New()
	detail := healthDetail(s0)
	if detail == "" || strings.HasSuffix(detail, ",persisted") {
		t.Fatalf("未注入 store 不应标 ,persisted，实得 %q", detail)
	}
	s1 := New(WithStore(newRecStore()))
	if d := healthDetail(s1); !strings.HasSuffix(d, ",persisted") {
		t.Fatalf("注入 store 后 rules 行必须标 ,persisted，实得 %q", d)
	}
}

func healthDetail(s *Service) string {
	for _, c := range s.Health().Checks {
		if c.Name == "rules" {
			return c.Detail
		}
	}
	return ""
}
