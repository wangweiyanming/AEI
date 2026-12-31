package local

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// TestStorageRoundTrip 目录存储的六个动作都能用（且"不存在"不是错误）。
func TestStorageRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := NewStorage()
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	file := filepath.Join(dir, "a.txt")

	// 不存在时 exists=false 且 err=nil——这是安装流程里的正常分支
	// （决定回滚要不要删它），不是故障
	if _, exists, err := st.Stat(ctx, dir); err != nil || exists {
		t.Fatalf("不存在的目录应返回 (false, nil)，实得 (%v, %v)", exists, err)
	}
	if err := st.EnsureDir(ctx, dir, 0o750); err != nil {
		t.Fatalf("建目录失败：%v", err)
	}
	info, exists, err := st.Stat(ctx, dir)
	if err != nil || !exists || !info.Dir {
		t.Fatalf("目录应存在且为目录：%+v（exists=%v, err=%v）", info, exists, err)
	}

	if err := st.WriteFile(ctx, file, []byte("body"), 0o640); err != nil {
		t.Fatalf("写文件失败：%v", err)
	}
	body, err := st.ReadFile(ctx, file)
	if err != nil || string(body) != "body" {
		t.Fatalf("读回不符：%q（%v）", string(body), err)
	}
	if info, _, _ := st.Stat(ctx, file); info.Size != 4 {
		t.Errorf("文件大小应为 4，实得 %d", info.Size)
	}

	// Rename 会先建目标父目录
	moved := filepath.Join(root, "moved", "a.txt")
	if err := st.Rename(ctx, file, moved); err != nil {
		t.Fatalf("移动失败：%v", err)
	}
	if _, exists, _ := st.Stat(ctx, moved); !exists {
		t.Error("移动后目标不存在")
	}

	if err := st.Remove(ctx, dir); err != nil {
		t.Fatalf("删除失败：%v", err)
	}
	if _, exists, _ := st.Stat(ctx, dir); exists {
		t.Error("删除后仍存在")
	}
	// 再删一次不算失败（幂等）
	if err := st.Remove(ctx, dir); err != nil {
		t.Errorf("重复删除应幂等：%v", err)
	}
	if _, err := st.ReadFile(ctx, filepath.Join(root, "nope")); !os.IsNotExist(err) {
		t.Errorf("读不存在的文件应返回 IsNotExist，实得 %v", err)
	}
}

// TestSchemaWritesMarker 库初始化把"迁到哪个版本"落成事实；dry-run 不写。
//
// 安装器不写 DDL（那是 C23 的职责），它需要的是**一个可读的版本标记**：
// 升级与首次自检都靠它判"现在是什么版本"。
func TestSchemaWritesMarker(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sc := Schema{}

	if err := sc.Migrate(ctx, contract.MigrateRequest{DataDir: dir, Mode: contract.ModeSingle, DryRun: true}); err != nil {
		t.Fatalf("dry-run 失败：%v", err)
	}
	marker := filepath.Join(dir, "data", schemaMarker)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不得写任何文件，实得 %v", err)
	}

	if err := sc.Migrate(ctx, contract.MigrateRequest{DataDir: dir, Mode: contract.ModeSingle, ToVersion: "1.66"}); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	body, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("标记未写出：%v", err)
	}
	if !strings.Contains(string(body), "1.66") {
		t.Errorf("标记应含目标版本，实得 %q", string(body))
	}
	// 幂等：再跑一次不报错
	if err := sc.Migrate(ctx, contract.MigrateRequest{DataDir: dir, Mode: contract.ModeSingle, ToVersion: "1.66"}); err != nil {
		t.Errorf("重复迁移应幂等：%v", err)
	}
	// 缺 data_dir 必须报错，否则会把标记写进当前目录
	if err := sc.Migrate(ctx, contract.MigrateRequest{}); err == nil {
		t.Error("缺 data_dir 应报错")
	}
}

// TestRegistrarWritesNativeDefinition 服务注册落成平台原生定义文件 + 下一步命令。
func TestRegistrarWritesNativeDefinition(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	reg := NewRegistrar(dir)

	if !reg.Supported() {
		t.Skipf("当前平台（%s）不在三平台矩阵内，跳过", runtime.GOOS)
	}
	spec := contract.ServiceSpec{
		Name: "aei", Binary: "/usr/local/bin/aei",
		Args:    []string{"serve", "--data-dir", "/var/lib/aei"},
		DataDir: "/var/lib/aei", Port: 8080, AutoStart: true,
	}
	if err := reg.Register(ctx, spec); err != nil {
		t.Fatalf("注册失败：%v", err)
	}
	def := filepath.Join(dir, serviceFileName())
	body, err := os.ReadFile(def)
	if err != nil {
		t.Fatalf("服务定义未写出：%v", err)
	}
	if !strings.Contains(string(body), "/var/lib/aei") {
		t.Errorf("服务定义应含工作目录，实得 %q", string(body))
	}
	// 下一条命令必须落在同目录：无人值守安装跑完后没人会去翻日志
	hint, err := os.ReadFile(filepath.Join(dir, hintFile))
	if err != nil {
		t.Fatalf("提示文件未写出：%v", err)
	}
	if !strings.Contains(string(hint), "aei") {
		t.Errorf("提示应给出装载服务的命令，实得 %q", string(hint))
	}

	// 注销幂等
	if err := reg.Unregister(ctx, "aei"); err != nil {
		t.Fatalf("注销失败：%v", err)
	}
	if _, err := os.Stat(def); !os.IsNotExist(err) {
		t.Errorf("注销后定义应被删除，实得 %v", err)
	}
	if err := reg.Unregister(ctx, "aei"); err != nil {
		t.Errorf("重复注销应幂等：%v", err)
	}
}

// TestRegistrarWithoutDirIsIdempotent 不知道定义在哪时，注销返回 nil 而不是失败。
//
// 把"我不知道"报成失败，会让卸载卡在一个无法自愈的位置。
func TestRegistrarWithoutDirIsIdempotent(t *testing.T) {
	reg := NewRegistrar("")
	if err := reg.Unregister(context.Background(), "aei"); err != nil {
		t.Errorf("无目录时注销应幂等返回 nil，实得 %v", err)
	}
}

// TestRegistrarFallsBackToServiceDataDir 未指定目录时按服务自身的数据目录落地。
func TestRegistrarFallsBackToServiceDataDir(t *testing.T) {
	if !NewRegistrar("").Supported() {
		t.Skip("当前平台不支持服务注册")
	}
	ctx := context.Background()
	root := t.TempDir()
	reg := NewRegistrar("")
	spec := contract.ServiceSpec{Name: "aei", DataDir: root, AutoStart: false}
	if err := reg.Register(ctx, spec); err != nil {
		t.Fatalf("注册失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "config", serviceFileName())); err != nil {
		t.Fatalf("应按服务的数据目录落地：%v", err)
	}
	// 注销会记住上一次的目录
	if err := reg.Unregister(ctx, "aei"); err != nil {
		t.Fatalf("注销失败：%v", err)
	}
}

// TestRegistrarAutoStartPropagatesAllPlatforms AutoStart 必须传导到三个平台分支。
//
// macOS 走 RunAtLoad、Windows 走 startmode 是一直都在的；Linux 曾经
// 无条件写 `[Install] WantedBy` 并教人 `enable --now`——`AutoStart=false`
// 在 Linux 上的语义完全没兑现。判据用可测形态（`*For`）把三个分支
// 都走到，不依赖宿主机是什么系统
func TestRegistrarAutoStartPropagatesAllPlatforms(t *testing.T) {
	spec := contract.ServiceSpec{
		Name: "aei", Binary: "/usr/local/bin/aei",
		Args:    []string{"serve", "--data-dir", "/var/lib/aei"},
		DataDir: "/var/lib/aei", Port: 8080,
	}
	on := spec
	on.AutoStart = true
	off := spec
	off.AutoStart = false

	// Linux：定义文件——true 带 [Install]（可被 enable），false 不带
	if got := serviceDefinitionFor("linux", on); !strings.Contains(got, "[Install]") || !strings.Contains(got, "WantedBy=multi-user.target") {
		t.Errorf("linux AutoStart=true 的定义应带 [Install] 段，实得 %q", got)
	}
	if got := serviceDefinitionFor("linux", off); strings.Contains(got, "[Install]") {
		t.Errorf("linux AutoStart=false 的定义不得带 [Install] 段（否则 enable 仍可打开自启），实得 %q", got)
	}
	if got := serviceDefinitionFor("linux", off); !strings.Contains(got, "[Service]") {
		t.Errorf("linux AutoStart=false 的定义仍应可手动启动（保留 [Service]），实得 %q", got)
	}
	// Linux：装载命令——true 教人 enable --now，false 只 start
	hOn := unitHintFor("linux", "/tmp/x", on)
	if !strings.Contains(hOn, "enable --now") {
		t.Errorf("linux AutoStart=true 的提示应教人 enable --now，实得 %q", hOn)
	}
	hOff := unitHintFor("linux", "/tmp/x", off)
	if strings.Contains(hOff, "enable") || !strings.Contains(hOff, "systemctl start") {
		t.Errorf("linux AutoStart=false 的提示应只 start、不得再教人 enable，实得 %q", hOff)
	}

	// macOS：RunAtLoad 传导（定义即行为，装载命令不随 AutoStart 分叉）
	if got := serviceDefinitionFor("darwin", on); !strings.Contains(got, "<key>RunAtLoad</key><true/>") {
		t.Errorf("darwin AutoStart=true 的定义应 RunAtLoad=true，实得 %q", got)
	}
	if got := serviceDefinitionFor("darwin", off); !strings.Contains(got, "<key>RunAtLoad</key><false/>") {
		t.Errorf("darwin AutoStart=false 的定义应 RunAtLoad=false，实得 %q", got)
	}

	// Windows：startmode 传导 + 提示分叉（true 注册计划任务，false 只给手动启动）
	if got := serviceDefinitionFor("windows", on); !strings.Contains(got, "<startmode>auto</startmode>") {
		t.Errorf("windows AutoStart=true 的定义应 startmode=auto，实得 %q", got)
	}
	if got := serviceDefinitionFor("windows", off); !strings.Contains(got, "<startmode>demand</startmode>") {
		t.Errorf("windows AutoStart=false 的定义应 startmode=demand，实得 %q", got)
	}
	wOn := unitHintFor("windows", "/tmp/x", on)
	if !strings.Contains(wOn, "schtasks") {
		t.Errorf("windows AutoStart=true 的提示应给计划任务注册命令，实得 %q", wOn)
	}
	wOff := unitHintFor("windows", "/tmp/x", off)
	if strings.Contains(wOff, "schtasks") {
		t.Errorf("windows AutoStart=false 的提示不得教人注册计划任务，实得 %q", wOff)
	}
	if !strings.Contains(wOff, "aei serve") {
		t.Errorf("windows AutoStart=false 的提示应给手动启动命令，实得 %q", wOff)
	}
}

// TestBackupsCopyAndRestore 备份整目录、还原覆盖回去。
func TestBackupsCopyAndRestore(t *testing.T) {
	ctx := context.Background()
	st := NewStorage()
	dir := t.TempDir()
	if err := st.WriteFile(ctx, filepath.Join(dir, "data", "db.sqlite"), []byte("v1"), 0o640); err != nil {
		t.Fatalf("铺底失败：%v", err)
	}
	bk := NewBackups()

	ref, err := bk.Backup(ctx, contract.BackupRequest{DataDir: dir, Reason: "upgrade"})
	if err != nil {
		t.Fatalf("备份失败：%v", err)
	}
	if ref.Ref == "" || ref.Checksum == "" || ref.Bytes == 0 {
		t.Fatalf("备份引用不完整：%+v", ref)
	}
	// 备份不能把备份目录自己再备份一遍（否则会无限递归）
	if _, err := os.Stat(filepath.Join(ref.Ref, backupDirName)); !os.IsNotExist(err) {
		t.Errorf("备份里不该出现备份根目录自身，实得 %v", err)
	}

	// 改掉原件，再还原
	if err := st.WriteFile(ctx, filepath.Join(dir, "data", "db.sqlite"), []byte("v2"), 0o640); err != nil {
		t.Fatalf("改写失败：%v", err)
	}
	if err := bk.Restore(ctx, contract.RestoreRequest{Ref: ref.Ref, DataDir: dir}); err != nil {
		t.Fatalf("还原失败：%v", err)
	}
	body, err := st.ReadFile(ctx, filepath.Join(dir, "data", "db.sqlite"))
	if err != nil || string(body) != "v1" {
		t.Fatalf("还原后应为 v1，实得 %q（%v）", string(body), err)
	}

	// 同一份数据两次备份的校验值必须一致：否则校验值认不出"同一份数据"
	ref2, err := bk.Backup(ctx, contract.BackupRequest{DataDir: dir})
	if err != nil {
		t.Fatalf("二次备份失败：%v", err)
	}
	if ref2.Checksum != ref.Checksum {
		t.Errorf("同一份数据两次备份的校验值应一致：%s vs %s", ref.Checksum, ref2.Checksum)
	}
	// 备份不存在时还原要报错，不能静默成功
	if err := bk.Restore(ctx, contract.RestoreRequest{Ref: filepath.Join(dir, "nope"), DataDir: dir}); err == nil {
		t.Error("备份不存在时还原应报错")
	}
	if _, err := bk.Backup(ctx, contract.BackupRequest{}); err == nil {
		t.Error("缺 data_dir 的备份应报错")
	}
}
