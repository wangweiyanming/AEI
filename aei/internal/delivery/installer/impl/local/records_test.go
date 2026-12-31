package local

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

func rec(dir, ver string, at time.Time) contract.Record {
	return contract.Record{
		InstanceID:  "inst-" + ver,
		Mode:        contract.ModeSingle,
		Version:     ver,
		DataDir:     dir,
		State:       contract.StateInstalled,
		InstalledAt: at,
	}
}

// TestRecordsPersistAcrossInstances 台账必须跨「进程」可读。
//
// 这是 C30 卸载与升级的前置条件：`aei init` 装完退出之后，
// `aei uninstall` 是另一个进程。台账若只在内存里，后者查不到实例，
// 会对一台装好的机器报「没有安装实例」。
func TestRecordsPersistAcrossInstances(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "inst")

	first := NewRecords(dir)
	if err := first.Append(ctx, rec(dataDir, "1.0", time.Now().UTC())); err != nil {
		t.Fatalf("写入台账失败：%v", err)
	}
	if _, err := os.Stat(first.Path()); err != nil {
		t.Fatalf("台账未落盘：%v", err)
	}

	// 换一个实例读（等价于换一个进程）
	second := NewRecords(dir)
	got, ok, err := second.Latest(ctx, dataDir)
	if err != nil || !ok {
		t.Fatalf("换实例后读不到台账：ok=%v err=%v", ok, err)
	}
	if got.Version != "1.0" || got.DataDir != dataDir {
		t.Fatalf("台账内容不对：%+v", got)
	}

	// 再追加一条，Latest 必须给最新那条
	if err := second.Append(ctx, rec(dataDir, "1.1", time.Now().UTC())); err != nil {
		t.Fatalf("追加失败：%v", err)
	}
	third := NewRecords(dir)
	got, ok, _ = third.Latest(ctx, dataDir)
	if !ok || got.Version != "1.1" {
		t.Fatalf("Latest 应给最新一条，实得 %+v（ok=%v）", got, ok)
	}
	hist, err := third.History(ctx, dataDir)
	if err != nil || len(hist) != 2 {
		t.Fatalf("History 应为 2 条：%d err=%v", len(hist), err)
	}
}

// TestRecordsAppendAssignsID 未给 RecordID 时按序补。
func TestRecordsAppendAssignsID(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := NewRecords(dir)
	if err := r.Append(ctx, rec("/d/a", "1.0", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if err := r.Append(ctx, rec("/d/b", "1.0", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	hist, err := r.History(ctx, "/d/b")
	if err != nil || len(hist) != 1 {
		t.Fatalf("History 应对应 1 条：%d err=%v", len(hist), err)
	}
	if hist[0].RecordID != "rec-2" {
		t.Fatalf("RecordID 应按序生成，实得 %q", hist[0].RecordID)
	}
}

// TestRecordsMissingDataDir 缺 data_dir 直接拒写（否则台账里会出现一条查不回来的记录）。
func TestRecordsMissingDataDir(t *testing.T) {
	if err := NewRecords(t.TempDir()).Append(context.Background(), contract.Record{Version: "1.0"}); err == nil {
		t.Fatal("缺 data_dir 必须拒写")
	}
}

// TestRecordsCorruptFileIsError 台账损坏要报错，不能当空。
//
// 「当空」会让卸载以为没装过，从而拒绝卸载一台装好的机器。
func TestRecordsCorruptFileIsError(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RecordsFile), []byte("{ 这不是 JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRecords(dir)
	if _, _, err := r.Latest(ctx, "/d/a"); err == nil {
		t.Fatal("台账损坏时 Latest 必须报错")
	}
	if _, err := r.History(ctx, "/d/a"); err == nil {
		t.Fatal("台账损坏时 History 必须报错")
	}
	if err := r.Append(ctx, rec("/d/a", "1.0", time.Now().UTC())); err == nil {
		t.Fatal("台账损坏时 Append 必须报错（不能覆盖掉已有记录）")
	}
}

// TestRecordsFileShape 落盘格式是对外可读的 JSON（排障时人能看）。
func TestRecordsFileShape(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := NewRecords(dir)
	if err := r.Append(ctx, rec("/d/a", "1.0", time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.Path())
	if err != nil {
		t.Fatal(err)
	}
	var doc recordsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("台账应是可解析的 JSON：%v", err)
	}
	if len(doc.Records) != 1 || doc.Records[0].DataDir != "/d/a" {
		t.Fatalf("台账内容不对：%+v", doc)
	}
	// 台账里有实例标识与目录，不是公开信息：类 Unix 上必须是 0600。
	// Windows 没有 POSIX 权限位，Stat 一律回 0666（写 0600 也不生效），
	// 在那里断言这一条只会得到一条假红——真实防线是 ACL，不是 mode。
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(r.Path()); err == nil {
			if perm := fi.Mode().Perm(); perm&0o077 != 0 {
				t.Errorf("台账权限应为 0600，实得 %o", perm)
			}
		}
	}
}
