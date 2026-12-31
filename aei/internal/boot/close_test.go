package boot

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aei/aei/internal/platform/logx"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
)

// ---------- 关机失败可见性 ----------

// failCloseStore 只让 Close 失败的存储替身（其余方法在关机路径上不会被调到）。
type failCloseStore struct {
	rdbmscontract.Store // 嵌接口：占住类型，其余方法保持零值即可
}

func (f failCloseStore) Close() error { return errors.New("connection pool destroyed") }

// TestCloseSurfacesShutdownFailures 关机失败必须留下声音。
//
// Close 没有错误通道，旧实现在这里把每个 `_ =` 吞得干干净净：
// 库关不上、欠账补写失败，「回执绝不丢弃」破了功而日志里一句没有。
// 判据从 RDBMS 这条真实路径驱动一次关机失败，断言两路出口
// （alertSink 供 doctor、Logger 走运维日志）都点名了失败环节。
func TestCloseSurfacesShutdownFailures(t *testing.T) {
	var buf bytes.Buffer
	s := &System{
		alerts: &alertSink{},
		Logger: logx.New("boot", &buf),
		RDBMS:  failCloseStore{},
	}
	s.Close()

	if s.alerts.Count() != 1 {
		t.Fatalf("关机失败应告警 1 次，实得 %d（最后：%s）", s.alerts.Count(), s.alerts.Last())
	}
	if !strings.Contains(s.alerts.Last(), "rdbms") {
		t.Fatalf("告警应点名失败环节 rdbms，实得：%s", s.alerts.Last())
	}
	if !strings.Contains(s.alerts.Last(), "connection pool destroyed") {
		t.Fatalf("告警应带上失败原因，实得：%s", s.alerts.Last())
	}
	if !strings.Contains(buf.String(), "rdbms") {
		t.Fatalf("Logger 也应记录失败环节，实得：%s", buf.String())
	}
}

// TestCloseQuietWhenAllSucceed 关机一切顺利时不告警——
// 告警出口被正常关机淹没，和没有一样。
func TestCloseQuietWhenAllSucceed(t *testing.T) {
	s := &System{alerts: &alertSink{}}
	s.Close()
	if s.alerts.Count() != 0 {
		t.Fatalf("顺利关机不该告警，实得 %d 次（最后：%s）", s.alerts.Count(), s.alerts.Last())
	}
}

// TestCloseFailHelperNilErrorNoop closeFail(nil) 必须是零动作。
func TestCloseFailHelperNilErrorNoop(t *testing.T) {
	s := &System{alerts: &alertSink{}, Logger: logx.New("boot", &bytes.Buffer{})}
	s.closeFail("audit", nil)
	if s.alerts.Count() != 0 {
		t.Fatalf("nil 错误不该产生告警，实得 %d 次", s.alerts.Count())
	}
}
