package memstore

import (
	"context"
	"testing"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// TestAppendAndLatest 台账只增：同名目录多次追加后 `Latest` 取最后一条。
func TestAppendAndLatest(t *testing.T) {
	ctx := context.Background()
	st := New()

	if _, ok, err := st.Latest(ctx, "/data"); err != nil || ok {
		t.Fatalf("空台账应返回 (false, nil)，实得 (%v, %v)", ok, err)
	}
	if err := st.Append(ctx, contract.Record{DataDir: "/data", State: contract.StateInstalling, Version: "1.65"}); err != nil {
		t.Fatalf("追加失败：%v", err)
	}
	if err := st.Append(ctx, contract.Record{DataDir: "/data", State: contract.StateInstalled, Version: "1.65"}); err != nil {
		t.Fatalf("追加失败：%v", err)
	}
	if err := st.Append(ctx, contract.Record{DataDir: "/other", State: contract.StateInstalled}); err != nil {
		t.Fatalf("追加失败：%v", err)
	}

	rec, ok, err := st.Latest(ctx, "/data")
	if err != nil || !ok {
		t.Fatalf("应取到记录：%v", err)
	}
	if rec.State != contract.StateInstalled {
		t.Errorf("Latest 应取最后一条（installed），实得 %s", rec.State)
	}
	if rec.RecordID == "" {
		t.Error("记录标识应被补齐")
	}
	if st.Len() != 3 {
		t.Errorf("记录数应为 3，实得 %d", st.Len())
	}

	hist, err := st.History(ctx, "/data")
	if err != nil {
		t.Fatalf("取历史失败：%v", err)
	}
	if len(hist) != 2 || hist[0].State != contract.StateInstalling {
		t.Fatalf("历史应为按时间正序的两条，实得 %+v", hist)
	}

	// 缺 data_dir 的记录一律拒绝：它进了台账就再也查不清是哪台机器
	if err := st.Append(ctx, contract.Record{}); err == nil {
		t.Error("缺 data_dir 的记录应被拒")
	}

	st.Reset()
	if st.Len() != 0 {
		t.Errorf("Reset 后应为空，实得 %d", st.Len())
	}
}
