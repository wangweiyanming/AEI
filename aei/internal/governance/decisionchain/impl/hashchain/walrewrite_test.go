package hashchain

// WAL 收尾重写失败必须可观测。
//
// 缺陷形状：Flush 的收尾重写有两处 `_ = os.WriteFile`——补写成功后
// 把 WAL 清空 / 把失败条目原样写回，写盘失败一律吞掉。后果：已补写
// 进台账的事件仍留在 WAL，下次恢复会重放一遍，而日志里一句报错
// 都没有。
//
// 注入方式：把 WAL 文件设为只读（Windows 上 Go 的 0444 映射只读属性，
// os.Open 只读不受影响、os.WriteFile 截断写被拒）——Flush 的读侧
// 照常、写侧必败，正是「磁盘满 / 权限坏」的最小复现。
//
// 反证锚点：把 werr 处理拆回 `_ =`（纯吞错），两条子用例红在
// 计数器不动 / 告警缺席 / walPending 少报（按磁盘实情该是 ok+failed）。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/health"
)

// newWALFailRecorder 建一个 WAL 重写必败的记录器（文件只读）。
//
// 手动临时目录 + 清理前恢复可写：只读文件会让 t.TempDir 的 RemoveAll
// 在 Windows 上失败（既有形状，见 maskstore_test.go 同款处理）。
func newWALFailRecorder(t *testing.T, seed []byte) (*Recorder, *[]string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "aei-walfail-*")
	if err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(dir, "decision.wal")
	if err := os.WriteFile(walPath, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(walPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(walPath, 0o600)
		_ = os.RemoveAll(dir)
	})
	var alerts []string
	x := New(WithWAL(walPath))
	x.Alerter = func(level, message string) { alerts = append(alerts, level+"："+message) }
	return x, &alerts
}

// TestFlushWALRewriteFailWithPendingKeepsEverythingOnDisk
// 重写失败时待补写量按磁盘实情计：一条坏 JSON 行解不开留在 pending，
// 重写失败后它必然还在盘上——walPending 必须是 1（不是 0），健康面
// degraded，告警点名「WAL 重写失败」并带原始写错。
func TestFlushWALRewriteFailWithPendingKeepsEverythingOnDisk(t *testing.T) {
	x, alerts := newWALFailRecorder(t, []byte("{\"broken\"\n"))
	ok, failed := x.Flush(context.Background())
	if ok != 0 || failed != 1 {
		t.Fatalf("坏行应计失败并留 WAL：ok=%d failed=%d", ok, failed)
	}
	if got := x.reg.Snapshot()[dc.MetricWALRewriteFailTotal]; got != 1 {
		t.Fatalf("WAL 重写失败必须进计数器 aei_decisionchain_wal_rewrite_fail_total，实得 %v", got)
	}
	if len(*alerts) == 0 || !strings.Contains((*alerts)[0], "WAL 重写失败") {
		t.Fatalf("重写失败必须告警，实得 %v", *alerts)
	}
	if x.Health().Status != health.Degraded {
		t.Fatal("重写失败后 WAL 仍有内容，健康面必须 degraded")
	}
}

// TestFlushWALRewriteFailAfterSuccessfulReplayCountsAll
// 成功补写后的清空重写失败：ok=1 进了台账，但盘上那行还在——
// walPending 必须按磁盘实情计 1（0 是替磁盘打掩护），计数器与告警
// 都要在场，下次 Flush 会重放这行（重放对台账幂等，但必须可见）。
func TestFlushWALRewriteFailAfterSuccessfulReplayCountsAll(t *testing.T) {
	line, err := json.Marshal(dc.DecisionEvent{
		TraceID: "t1", AgentID: "a1", Step: dc.StepIngest, Actor: "C26",
		Ts: time.Date(2026, 11, 17, 6, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	x, alerts := newWALFailRecorder(t, append(line, '\n'))
	x.store = &recStore{}
	ok, failed := x.Flush(context.Background())
	if ok != 1 || failed != 0 {
		t.Fatalf("补写应成功：ok=%d failed=%d", ok, failed)
	}
	if got := x.reg.Snapshot()[dc.MetricWALRewriteFailTotal]; got != 1 {
		t.Fatalf("清空重写失败必须进计数器，实得 %v", got)
	}
	if len(*alerts) == 0 || !strings.Contains((*alerts)[0], "WAL 重写失败") {
		t.Fatalf("清空重写失败必须告警，实得 %v", *alerts)
	}
	if got := x.reg.Snapshot()[dc.MetricWALPending]; got != 1 {
		t.Fatalf("清空重写失败时 walPending 必须按磁盘实情计 1（行还在盘上），实得 %v", got)
	}
	if x.Health().Status != health.Degraded {
		t.Fatal("盘上仍有待补写行，健康面必须 degraded")
	}
}
