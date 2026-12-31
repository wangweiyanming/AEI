package boot

import (
	"context"
	"errors"
	"strings"
	"testing"

	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
)

// ---------- 审计出口的失败观测 ----------

// failEmitSink 永远写不进去的审计替身。
type failEmitSink struct{}

func (f failEmitSink) Emit(_ context.Context, _ auditcontract.Event) error {
	return errors.New("wal broken")
}

// okEmitSink 总能写进去的审计替身。
type okEmitSink struct{}

func (o okEmitSink) Emit(_ context.Context, _ auditcontract.Event) error { return nil }

// TestObservedAuditAlertsOnEmitFailure 装配层审计出口必须把留痕失败折进告警
//
// 适配器回调大多是 void 签名——错误没有回传通道，此前 `_ = sink.Emit(...)`
// 把失败整个吞掉。包装层是失败在装配层最后剩下的那条声音：
// 写不进去必须出现在 alertSink 里（doctor 可见），写进去不告警。
func TestObservedAuditAlertsOnEmitFailure(t *testing.T) {
	alerts := &alertSink{}
	ev := auditcontract.Event{Action: auditcontract.ActionConfigChange, Object: "doc:d-1"}

	o := observedAudit{inner: failEmitSink{}, alert: alerts.emit}
	if err := o.Emit(context.Background(), ev); err == nil {
		t.Fatal("内层失败必须原样交回调用方")
	}
	if alerts.Count() != 1 {
		t.Fatalf("留痕失败应告警 1 次，实得 %d", alerts.Count())
	}
	if !strings.Contains(alerts.Last(), "审计留痕写入失败") {
		t.Fatalf("告警应点名「审计留痕写入失败」，实得：%s", alerts.Last())
	}
	if !strings.Contains(alerts.Last(), "doc:d-1") {
		t.Fatalf("告警应带上失败事件的对象（定位到装配点），实得：%s", alerts.Last())
	}

	// 成功路径不得告警——告警出口被正常流量淹没，和没有一样
	ok := observedAudit{inner: okEmitSink{}, alert: alerts.emit}
	if err := ok.Emit(context.Background(), ev); err != nil {
		t.Fatalf("成功路径不该报错：%v", err)
	}
	if alerts.Count() != 1 {
		t.Fatalf("成功留痕不该告警，实得 %d 次", alerts.Count())
	}
}

// TestObservedAuditAlertsWhenAuditMissing 审计未装配时包装层 fail-loud：
// 不装配也比「以为留了痕」强。
func TestObservedAuditAlertsWhenAuditMissing(t *testing.T) {
	alerts := &alertSink{}
	o := observedAudit{alert: alerts.emit}
	err := o.Emit(context.Background(), auditcontract.Event{Object: "doc:d-2"})
	if err == nil {
		t.Fatal("审计未装配必须报错：静默返回 nil 等于留了个假痕")
	}
	if alerts.Count() != 1 || !strings.Contains(alerts.Last(), "无处可去") {
		t.Fatalf("审计未装配应告警点名，实得 %d 次：%s", alerts.Count(), alerts.Last())
	}
}
