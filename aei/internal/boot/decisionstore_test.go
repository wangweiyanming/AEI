package boot

// C19 决策链跨装配实例持久化的端到端判据。
//
// 缺陷形状：决策链只存进程内——serve 重启后链史清零，Verify 在空链上
// 恒过（缺证据长得跟没发生过一模一样）。与 auditstore_test 同一条纪律：
// 同一个库文件装配两个 System 实例替代「两个进程」；库由真迁移脚本建出。
// 核心判据是**跨进程 hash 复算**：payload（含大整数与注入样串）经
// 库往返后 Verify 必须一字不差地过——canonical 存规范形、UseNumber
// 读回数字字面量，两个条件缺一不可。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	rdbmscontract "github.com/aei/aei/internal/storage/rdbms/contract"
	rdbsqlite "github.com/aei/aei/internal/storage/rdbms/impl/sqlite"
)

// openMigratedDecisionDB 建一个已迁移到 0007 的库文件（对应 aei init）。
func openMigratedDecisionDB(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	t.Setenv("AEI_MIGRATIONS_DIR", filepath.Join("..", "..", "migrations", "sqlite"))
	st, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("打开库失败：%v", err)
	}
	if _, err := st.Migrate(context.Background(), rdbmscontract.MigrateRequest{}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("关库失败：%v", err)
	}
}

// chainHealthDetail 取 C19 健康面 store 行的明细。
func chainHealthDetail(sys *System) string {
	for _, c := range sys.DecisionChain.Health().Checks {
		if c.Name == "store" {
			return c.Detail
		}
	}
	return ""
}

// TestDecisionChainSurvivesAcrossInstances 写侧（实例一）记三条同链，
// 读侧（实例二，冷内存）必须查得到、Verify 一字不差地过——
// 含大整数 payload（float64 漂移会让链断成误报）与注入样串。
func TestDecisionChainSurvivesAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedDecisionDB(t, dbPath)

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	defer sys1.Close()
	if d := chainHealthDetail(sys1); !strings.Contains(d, ",persisted") {
		t.Fatalf("C19 store 健康行应标 ,persisted，实际 %q", d)
	}

	// 注入样串进 payload：值里出现引号、分号、DROP 语句也必须原样存取。
	inj := "cfg:1'; DROP TABLE decision_chain; --"
	ts := time.Date(2026, 11, 15, 8, 0, 0, 123456789, time.UTC)
	events := []dc.DecisionEvent{
		{TraceID: "trace-e2e", AgentID: "agent-1", Step: dc.StepIngest, Actor: "C26",
			Ts: ts, Payload: map[string]any{"note": inj, "big": int64(9007199254740993)}},
		{TraceID: "trace-e2e", AgentID: "agent-1", Step: dc.StepReason, Actor: "C26",
			Ts: ts.Add(time.Second), Payload: map[string]any{"score": 42}},
		{TraceID: "trace-e2e", AgentID: "agent-1", Step: dc.StepValidate, Actor: "C26",
			Ts: ts.Add(2 * time.Second), Payload: map[string]any{"ok": true}},
	}
	for i, ev := range events {
		if _, err := sys1.DecisionChain.Record(ctx, ev); err != nil {
			t.Fatalf("第 %d 条记录失败：%v", i+1, err)
		}
	}
	tail1, err := sys1.DecisionChain.Verify(ctx, "trace-e2e")
	if err != nil || !tail1.Intact {
		t.Fatalf("源链必须完整：%v %+v", err, tail1)
	}

	// 实例二：冷内存，链史只在库里。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	res, err := sys2.DecisionChain.Query(ctx, dc.Query{TraceID: "trace-e2e"})
	if err != nil {
		t.Fatalf("跨实例查询失败：%v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("链史必须活过进程：应查到 3 条，实得 %d", len(res.Items))
	}
	if res.Items[0].Payload["note"] != inj {
		t.Fatalf("注入样串必须原样存取，实得 %v", res.Items[0].Payload["note"])
	}
	if got := res.Items[0].Payload["big"]; got != json.Number("9007199254740993") {
		t.Fatalf("大整数必须以数字字面量承载（json.Number），实得 %v（%T）", got, got)
	}
	if got := res.Items[1].Payload["score"]; got != json.Number("42") {
		t.Fatalf("数字字面量承载：score 实得 %v（%T）", got, got)
	}
	// 跨进程 hash 复算：链一字不差地过、尾 hash 与源链一致。
	tail2, err := sys2.DecisionChain.Verify(ctx, "trace-e2e")
	if err != nil {
		t.Fatalf("跨实例 Verify 失败：%v", err)
	}
	if !tail2.Intact {
		t.Fatalf("跨进程 hash 复算必须过（UseNumber 保字面量是前提）：BrokenAt=%s", tail2.BrokenAt)
	}
	if tail2.Hash != tail1.Hash {
		t.Fatalf("尾 hash 必须一致：%s vs %s", tail2.Hash, tail1.Hash)
	}

	// 表还在（注入串没有被执行过）：再记一条照常入库。
	if _, err := sys2.DecisionChain.Record(ctx, dc.DecisionEvent{
		TraceID: "trace-e2e", AgentID: "agent-1", Step: dc.StepSign, Actor: "C26",
		Ts: time.Now().UTC(), Payload: map[string]any{"k": "v"},
	}); err != nil {
		t.Fatalf("注入样串之后链必须还能写：%v", err)
	}
	if tail, err := sys2.DecisionChain.Verify(ctx, "trace-e2e"); err != nil || !tail.Intact {
		t.Fatalf("追加后链必须仍完整：%v %+v", err, tail)
	}
}

// TestDecisionChainWALReplayedIntoLedgerOnBoot 预置 WAL（两条合法 + 一条
// 坏行）：启动装配必须把合法两条补写进**库**（不是只补内存）、坏行留在
// WAL、健康面 wal 行 degraded 点名待补写量。
func TestDecisionChainWALReplayedIntoLedgerOnBoot(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedDecisionDB(t, dbPath)

	// 预置 decision.wal：合法两条 + 一条解不开的坏行。
	ts := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	line1 := `{"trace_id":"t-wal","agent_id":"a1","step":"ingest","actor":"C26","ts":"` + ts.Format(time.RFC3339Nano) + `","payload":{"k":"v'; --"}}`
	line2 := `{"trace_id":"t-wal","agent_id":"a1","step":"reason","actor":"C26","ts":"` + ts.Add(time.Second).Format(time.RFC3339Nano) + `","payload":{"n":1}}`
	bad := `{not-json`
	if err := os.WriteFile(filepath.Join(dir, "decision.wal"),
		[]byte(line1+"\n"+line2+"\n"+bad+"\n"), 0o600); err != nil {
		t.Fatalf("预置 WAL 失败：%v", err)
	}

	ctx := context.Background()
	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("装配失败：%v", err)
	}
	defer sys1.Close()

	// 台账真相直查：两条必须真的进了库。
	raw, err := rdbsqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("开直查连接失败：%v", err)
	}
	evs, err := decisionStore{db: raw}.Load(ctx)
	if err != nil {
		t.Fatalf("直查链台账失败：%v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("关直查连接失败：%v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("WAL 两条合法事件必须补写进库，实得 %d", len(evs))
	}
	// 补写进库的链必须完整可验。
	if r, err := sys1.DecisionChain.Verify(ctx, "t-wal"); err != nil || !r.Intact {
		t.Fatalf("补写后链必须完整：%v %+v", err, r)
	}
	// 坏行留在 WAL（绝不丢弃），健康面点名待补写。
	walLeft, err := os.ReadFile(filepath.Join(dir, "decision.wal"))
	if err != nil {
		t.Fatalf("读 WAL 失败：%v", err)
	}
	if !strings.Contains(string(walLeft), "not-json") {
		t.Fatal("坏行必须留在 WAL，绝不丢弃")
	}
	foundPending := false
	for _, c := range sys1.DecisionChain.Health().Checks {
		if c.Name == "wal" && strings.Contains(c.Detail, "1 条待补写") {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatal("健康面 wal 行必须点名 1 条待补写（坏行补不进去）")
	}
}
