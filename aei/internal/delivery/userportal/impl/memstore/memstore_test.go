package memstore

// memstore 的错误分支：参数不齐的写、不存在的完成、形态不符的归属绑定。
// 夹具前缀 memT*。

import (
	"context"
	"testing"

	"github.com/aei/aei/internal/delivery/userportal/contract"
)

func TestMemStoreGuards(t *testing.T) {
	ctx := context.Background()
	s := New()

	// PutLocale 参数不齐
	if err := s.PutLocale(ctx, "", "u-1", "zh-CN"); err == nil {
		t.Fatal("空租户写语言必须拒绝")
	}
	if err := s.PutLocale(ctx, "t-1", "u-1", "  "); err == nil {
		t.Fatal("空语言必须拒绝")
	}
	// ClaimIdempotency 记录不齐
	if _, _, err := s.ClaimIdempotency(ctx, contract.IdempotencyRecord{TenantID: "t-1"}); err == nil {
		t.Fatal("字段不齐的幂等记录必须拒绝")
	}
	// CompleteIdempotency：不存在 / 空引用
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "op", "no-such", "ref"); err == nil {
		t.Fatal("完成不存在的幂等记录必须拒绝")
	}
	rec := contract.IdempotencyRecord{
		TenantID: "t-1", UserID: "u-1", Op: "op", Key: "k-1", Fingerprint: "fp",
	}
	if _, claimed, err := s.ClaimIdempotency(ctx, rec); err != nil || !claimed {
		t.Fatalf("占用：claimed=%v err=%v", claimed, err)
	}
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "op", "k-1", ""); err == nil {
		t.Fatal("空结果引用必须拒绝")
	}
	// PutJob：字段不齐 / 形态不符
	if err := s.PutJob(ctx, contract.JobBinding{JobID: "j-1"}); err == nil {
		t.Fatal("字段不齐的归属绑定必须拒绝")
	}
}

func TestMemStoreLenAndReset(t *testing.T) {
	ctx := context.Background()
	s := New()
	if err := s.PutLocale(ctx, "t-1", "u-1", "zh-CN"); err != nil {
		t.Fatalf("写语言：%v", err)
	}
	if _, _, err := s.ClaimIdempotency(ctx, contract.IdempotencyRecord{
		TenantID: "t-1", UserID: "u-1", Op: "op", Key: "k-1", Fingerprint: "fp",
	}); err != nil {
		t.Fatalf("占用：%v", err)
	}
	if err := s.PutJob(ctx, contract.JobBinding{
		JobID: "j-1", UserID: "u-1", TenantID: "t-1", Source: contract.JobSourceAgentMgr,
	}); err != nil {
		t.Fatalf("写归属：%v", err)
	}
	l, i, j := s.Len()
	if l != 1 || i != 1 || j != 1 {
		t.Fatalf("Len = (%d,%d,%d)，要 (1,1,1)", l, i, j)
	}
	s.Reset()
	l, i, j = s.Len()
	if l != 0 || i != 0 || j != 0 {
		t.Fatalf("Reset 后 Len = (%d,%d,%d)，要 (0,0,0)", l, i, j)
	}
}
