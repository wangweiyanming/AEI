package boot

// 判据：「创建 → 重启 → 命名」必须走通。
//
// 缺陷形状：C22 的实例登记表只存进程内（isolationlocal 的内存 map），
// 而 C14 台账已持久化（0015）——重启后实例在台账里活着、在 C22 眼里
// 却不存在。C31 的 `load` 调 C22 `Enforce` 判可见性，对未登记实例
// fail-closed 报 404（「隔离判定不可得」），黑盒实测：刚建的 Agent
// 命名 / 描述一律 404 USP-404-007，且审计 result=denied。
//
// 这是「写读两侧没在同一进程见过面」的又一例（0015 落了库，
// 读路径的另一半——C22 登记——没跟着活过重启）：
//   - 写侧：Commit 时 `isolator.Register`（creator.go:671）→ 内存 map；
//   - 读侧：重启后 C31 `visible` → Enforce 在同一张内存 map 上查。
//
// 修复口径：装配期从**权威台账**（creator_agents）补登记——台账是
// 实例事实的唯一权威，C22 的 map 是它的进程内投影；重启后投影丢了，
// 就从权威源重放一遍 `RegisterInstance`（与 C26 `LoadPersisted` 同一条
// 纪律：加载失败即装配失败，静默放行的结果是用户永远 404 而日志里
// 一句报错都没有）。
//
// 反证锚点：拆掉 boot 的补登记（退回不读台账），本用例红在重启后
// 命名 404（USP-404-007 形状）。

import (
	"context"
	"path/filepath"
	"testing"

	usp "github.com/aei/aei/internal/delivery/userportal/contract"
)

// TestRenameAndTransitSurviveRestart 实例一：门户注册 → 对话式创建 →
// 落库。实例二（冷内存、同一 dataDir）：重新登录 → 命名 + 启停。
//
// 会话令牌重启失效是已知设计（OBS-257-04），所以实例二要重新登录；
// 但**实例本身**（含命名权）必须活过重启——否则「重启后 Agent 还在
// 却什么都做不了」比「重启后消失」更难排查：清单里看得见，点什么都 404。
func TestRenameAndTransitSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "aei.db")
	openMigratedVaultDB(t, dbPath) // 全量迁移（含 0015/0016/0017）
	ctx := context.Background()

	sys1, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例一装配失败：%v", err)
	}
	seedStandards(t, sys1)
	sess1 := uspRegisterLogin(t, sys1, "rename-owner")
	agentID := uspAgent(t, sys1, sess1)
	sys1.Close()

	// 实例二（重启）：冷内存、同一 dataDir。
	sys2, err := New(Config{DataDir: dir, SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("实例二装配失败：%v", err)
	}
	defer sys2.Close()
	sess2 := uspLogin(t, sys2, "rename-owner")

	// 命名：重启后必须照常可用（缺陷形态：USP-404-007）。
	name := "火灾视频监控预警系统"
	res, err := sys2.UserPortal.Service.UpdateAgent(ctx, usp.UpdateAgentRequest{
		AuthRequest: uspAuth(sess2), AgentID: agentID, Name: &name, Reason: "重启后补一个名字",
	})
	if err != nil || !res.OK {
		t.Fatalf("重启后命名必须成功（404 隔离判定不可得）：%+v err=%v", res, err)
	}

	// 清单回读：名字真的在台账里，不是操作回包自说自话。
	assets, err := sys2.UserPortal.Service.ListAssets(ctx, usp.AssetsRequest{AuthRequest: uspAuth(sess2)})
	if err != nil {
		t.Fatalf("重启后清单回读：%v", err)
	}
	named := false
	for _, a := range assets.Agents {
		if a.AgentID == agentID {
			if !a.Named || a.Name != name {
				t.Fatalf("重启后清单必须显示新名字：named=%v name=%q", a.Named, a.Name)
			}
			named = true
		}
	}
	if !named {
		t.Fatal("重启后清单必须含刚命名的实例")
	}

	// 启停同一条链（load → visible(write)）：停得下也要起得来。
	// 简单型 Agent 提交时即 active（4.7），所以这条链是 active→suspended。
	if _, err := sys2.UserPortal.Service.TransitAgent(ctx, usp.TransitAgentRequest{
		AuthRequest: uspAuth(sess2), AgentID: agentID, To: "suspended",
		Reason: "重启后停用检查", IdempotencyKey: "rehydrate-transit-1",
	}); err != nil {
		t.Fatalf("重启后停用必须成功（同一 load/visible 链）：%v", err)
	}
}
