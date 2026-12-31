package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aei/aei/internal/expertise/trigger/contract"
	"github.com/aei/aei/internal/expertise/trigger/impl/trigger"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

// trgSource 条件来源替身（C11 投影）。
type trgSource struct {
	sets []contract.TriggerSet
	err  error
}

func (s *trgSource) List(context.Context) ([]contract.TriggerSet, error) {
	return s.sets, s.err
}

// trgThrottle 去抖替身（旧C52 投影）。
type trgThrottle struct {
	allow bool
	err   error
}

func (t *trgThrottle) Allow(context.Context, string, time.Time) (bool, error) {
	if t.err != nil {
		return false, t.err
	}
	return t.allow, nil
}

func newTrigger(t *testing.T, sets []contract.TriggerSet, th contract.Throttle) *trigger.Service {
	t.Helper()
	s, err := trigger.New(&trgSource{sets: sets}, th, metrics.NewMem())
	if err != nil {
		t.Fatalf("构造触发器失败：%v", err)
	}
	if err := s.Reload(context.Background()); err != nil {
		t.Fatalf("加载触发条件失败：%v", err)
	}
	return s
}

func trgPkg(ref string, conds ...contract.Condition) contract.TriggerSet {
	return contract.TriggerSet{PackageRef: ref, Version: "1.0.0", Conditions: conds}
}

// TestContractTriggerC17 逐条验 C12 契约卡的字段。
func TestContractTriggerC17(t *testing.T) {
	t.Run("组件编号与错误码域", func(t *testing.T) {
		if contract.Component != "C12" {
			t.Errorf("组件编号应为 C12，实际 %s", contract.Component)
		}
		if contract.Domain != "TRG" {
			t.Errorf("错误码域应为 TRG，实际 %s", contract.Domain)
		}
		for _, c := range []string{"TRG-400-001", "TRG-404-002", "TRG-409-003"} {
			if !strings.HasPrefix(c, contract.Domain+"-") {
				t.Errorf("错误码 %s 不属于域 %s", c, contract.Domain)
			}
		}
	})

	t.Run("判定阈值 50ms 不重试", func(t *testing.T) {
		if contract.EvalBudget != 50*time.Millisecond {
			t.Errorf("判定阈值应为 50ms，实际 %v", contract.EvalBudget)
		}
		// "不重试"落实为：错误码里没有 429，且判定路径不接任何重试包装。
		for _, e := range []*aerrors.Error{
			contract.ErrTriggerInvalid, contract.ErrPackageNotFound,
			contract.ErrConflict, contract.ErrBadRequest, contract.ErrUnavailable,
		} {
			if e.Code.Category() == aerrors.TooManyRequests {
				t.Errorf("%s 不该是 429（本组件不重试）", e.Code)
			}
		}
	})

	t.Run("两类触发条件齐备且分值有序", func(t *testing.T) {
		kinds := []string{contract.KindKeyword, contract.KindEvent}
		for _, k := range kinds {
			if contract.ScoreOf(k) <= 0 {
				t.Errorf("%s 的分值必须为正", k)
			}
		}
		if !(contract.ScoreOf(contract.KindEvent) > contract.ScoreOf(contract.KindKeyword)) {
			t.Error("分值排序应为 事件 > 关键词")
		}
	})

	t.Run("输出 Schema 四个字段齐备", func(t *testing.T) {
		b, err := json.Marshal(contract.TriggerHit{
			PackageRef: "d/n@1", TriggerID: "t0", MatchedOn: "keyword:振动", Score: 0.6,
		})
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"package_ref", "trigger_id", "matched_on", "score"} {
			if _, ok := m[k]; !ok {
				t.Errorf("输出缺少字段 %s", k)
			}
		}
	})

	t.Run("指标名对上契约卡", func(t *testing.T) {
		want := []string{
			"aei_exptrigger_eval_total",
			"aei_exptrigger_hit_total",
			"aei_exptrigger_latency_ms",
		}
		got := []string{
			contract.MetricEvalTotal, contract.MetricHitTotal, contract.MetricLatencyMs,
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("指标名应为 %s，实际 %s", want[i], got[i])
			}
		}
	})
}

// TestContractTriggerEvaluate 验 `Evaluate(context) -> []TriggerHit` 的两类判定。
func TestContractTriggerEvaluate(t *testing.T) {
	s := newTrigger(t, []contract.TriggerSet{
		trgPkg("industrial_manufacturing/predictive_maintenance@1.0.0",
			contract.Condition{Keyword: "振动异常"},
			contract.Condition{Keyword: "温度过高"},
			contract.Condition{APIEvent: "sensor_alert"},
		),
	}, nil)

	t.Run("关键词命中", func(t *testing.T) {
		hits, err := s.Evaluate(context.Background(), contract.Context{Text: "压缩机振动异常"})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 {
			t.Fatalf("应命中 1 条，实际 %d：%+v", len(hits), hits)
		}
		if hits[0].Score != contract.ScoreKeyword {
			t.Errorf("关键词命中分值应为 %v，实际 %v", contract.ScoreKeyword, hits[0].Score)
		}
		if !strings.HasPrefix(hits[0].MatchedOn, "keyword:") {
			t.Errorf("matched_on 应带命中依据，实际 %q", hits[0].MatchedOn)
		}
	})

	t.Run("事件名命中", func(t *testing.T) {
		hits, err := s.Evaluate(context.Background(), contract.Context{
			Events: []string{"sensor_alert"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 || hits[0].Score != contract.ScoreEvent {
			t.Fatalf("事件命中分值应为 %v：%+v", contract.ScoreEvent, hits)
		}
	})

	t.Run("空结果是可空数组不是 nil 语义错误", func(t *testing.T) {
		hits, err := s.Evaluate(context.Background(), contract.Context{Text: "一切正常"})
		if err != nil {
			t.Fatalf("没有包该启用不是错误：%v", err)
		}
		if hits == nil {
			t.Error("空结果应是非 nil 的空切片语义（可为空数组）")
		}
		if len(hits) != 0 {
			t.Errorf("不应命中：%+v", hits)
		}
	})

	t.Run("同一包只出一条且取最高分", func(t *testing.T) {
		hits, err := s.Evaluate(context.Background(), contract.Context{
			Text: "振动异常，温度过高", Events: []string{"sensor_alert"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 {
			t.Fatalf("同一包应只出一条，实际 %d", len(hits))
		}
		if hits[0].Score != contract.ScoreEvent {
			t.Errorf("应取最高分 %v，实际 %v", contract.ScoreEvent, hits[0].Score)
		}
	})
}

// TestContractTriggerErrors 验三个契约错误码各自的触发条件。
func TestContractTriggerErrors(t *testing.T) {
	t.Run("TRG-400-001 定义非法", func(t *testing.T) {
		if err := (contract.Condition{}).Validate(); err == nil {
			t.Fatal("三种触发方式均未给出应报错")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrTriggerInvalid.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrTriggerInvalid.Code, err)
		}
	})

	t.Run("TRG-409-003 条件冲突", func(t *testing.T) {
		err := (contract.Condition{Keyword: "振动", APIEvent: "alert"}).Validate()
		if err == nil {
			t.Fatal("多种触发方式应报冲突")
		}
		if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrConflict.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrConflict.Code, err)
		}
	})

	t.Run("TRG-404-002 目标包不存在", func(t *testing.T) {
		s := newTrigger(t, []contract.TriggerSet{
			trgPkg("d/n@1", contract.Condition{Keyword: "振动"}),
		}, nil)
		_, err := s.Evaluate(context.Background(), contract.Context{
			Packages: []string{"d/missing"}})
		if err == nil {
			t.Fatal("不存在的包应报错")
		}
		if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrPackageNotFound.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrPackageNotFound.Code, err)
		}
	})
}

// TestContractTriggerDegradation 验降级：**不可用→不触发（保守）**。
func TestContractTriggerDegradation(t *testing.T) {
	t.Run("条件未加载时不触发", func(t *testing.T) {
		s, err := trigger.New(&trgSource{}, nil, metrics.NewMem())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"}); err == nil {
			t.Fatal("条件未加载时应报错而不是返回空结果")
		} else if e, ok := aerrors.As(err); !ok || e.Code != contract.ErrUnavailable.Code {
			t.Fatalf("应报 %s，实际 %v", contract.ErrUnavailable.Code, err)
		}
	})

	t.Run("去抖不可用时按不触发处理", func(t *testing.T) {
		s := newTrigger(t, []contract.TriggerSet{
			trgPkg("d/n@1", contract.Condition{Keyword: "振动"}),
		}, &trgThrottle{err: errors.New("去抖服务挂了")})
		hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 0 {
			t.Fatalf("去抖不可用应不触发，实际 %+v", hits)
		}
	})

	t.Run("拉取失败保留旧集合", func(t *testing.T) {
		src := &trgSource{sets: []contract.TriggerSet{
			trgPkg("d/n@1", contract.Condition{Keyword: "振动"})}}
		s, err := trigger.New(src, nil, metrics.NewMem())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
		src.err = errors.New("C11 挂了")
		if err := s.Reload(context.Background()); err == nil {
			t.Fatal("拉取失败应报错")
		}
		// 旧条件继续服务：换成"什么都不触发"会让整条专业技能链停摆。
		hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"})
		if err != nil {
			t.Fatalf("旧条件应继续可用：%v", err)
		}
		if len(hits) != 1 {
			t.Fatalf("旧条件应继续命中，实际 %+v", hits)
		}
	})

	t.Run("宁可漏触发：条件写坏只剔除那一条", func(t *testing.T) {
		s, err := trigger.New(&trgSource{sets: []contract.TriggerSet{
			trgPkg("d/n@1",
				contract.Condition{Keyword: "振动"},
				contract.Condition{Keyword: "a", APIEvent: "b"}, // 冲突
				contract.Condition{},                            // 两种都空 → 非法
			),
		}}, nil, metrics.NewMem())
		if err != nil {
			t.Fatal(err)
		}
		err = s.Reload(context.Background())
		if err == nil {
			t.Fatal("有坏条件应返回错误码告知")
		}
		// 好条件照样生效
		hits, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"})
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != 1 {
			t.Fatalf("好条件应照常命中，实际 %+v", hits)
		}
		if d := s.Dropped(); len(d) != 2 {
			t.Errorf("应剔除 2 条，实际 %d", len(d))
		}
	})
}

// TestContractTriggerUnmatchedReasons 验"记录未命中原因供排查"。
func TestContractTriggerUnmatchedReasons(t *testing.T) {
	s := newTrigger(t, []contract.TriggerSet{
		trgPkg("d/n@1", contract.Condition{Keyword: "振动异常"}),
	}, nil)
	if _, err := s.Evaluate(context.Background(), contract.Context{
		Text: "一切正常"}); err != nil {
		t.Fatal(err)
	}
	m := s.Misses()
	if len(m) != 1 {
		t.Fatalf("应留下 1 条未命中原因，实际 %d", len(m))
	}
	if m[0].PackageRef != "d/n@1" || m[0].TriggerID != "t0" {
		t.Errorf("未命中原因应能回指到包与条件：%+v", m[0])
	}
	if !strings.Contains(m[0].Reason, "关键词未出现") {
		t.Errorf("未命中原因应说明卡在哪，实际 %q", m[0].Reason)
	}
}

// TestContractTriggerNoDownState 验健康态：本组件没有 down 态。
func TestContractTriggerNoDownState(t *testing.T) {
	s := newTrigger(t, []contract.TriggerSet{
		trgPkg("d/n@1", contract.Condition{Keyword: "振动"}),
	}, nil)
	if _, err := s.Evaluate(context.Background(), contract.Context{Text: "振动异常"}); err != nil {
		t.Fatal(err)
	}
	if r := s.Health(); r.Status == health.Down {
		t.Errorf("本组件不应有 down 态，实际 %s", r.Status)
	}
	// 未加载时是 degraded 而不是 down
	s2, err := trigger.New(&trgSource{}, nil, metrics.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	if r := s2.Health(); r.Status != health.Degraded {
		t.Errorf("未加载应 degraded，实际 %s", r.Status)
	}
}

// TestContractTriggerDeterministic 验判定是确定性的：同样的上下文同样的结论。
func TestContractTriggerDeterministic(t *testing.T) {
	s := newTrigger(t, []contract.TriggerSet{
		trgPkg("d/a@1", contract.Condition{Keyword: "振动"}),
		trgPkg("d/b@1", contract.Condition{Keyword: "振动"}),
		trgPkg("d/c@1", contract.Condition{Keyword: "振动"}),
	}, nil)
	first, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 3 {
		t.Fatalf("应命中 3 个包，实际 %d", len(first))
	}
	// 分值相同的包，顺序必须稳定（按包引用升序），不能随 map 遍历漂移。
	for i := 0; i < 20; i++ {
		got, err := s.Evaluate(context.Background(), contract.Context{Text: "振动"})
		if err != nil {
			t.Fatal(err)
		}
		for j := range first {
			if got[j].PackageRef != first[j].PackageRef {
				t.Fatalf("第 %d 次判定顺序漂移：%s != %s",
					i, got[j].PackageRef, first[j].PackageRef)
			}
		}
	}
}
