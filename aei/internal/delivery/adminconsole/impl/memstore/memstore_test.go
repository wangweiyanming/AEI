package memstore

import (
	"context"
	"testing"
	"time"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

func memCode(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := perrors.As(err); ok {
		return string(e.Code)
	}
	return "other"
}

func memRec() contract.IdempotencyRecord {
	return contract.IdempotencyRecord{
		TenantID: "t-1", Subject: "u-1", Op: "act", Key: "k-1",
		Fingerprint: "fp-1", CreatedAt: time.Now().UTC(),
	}
}

func TestMemStoreIdempotencyLifecycle(t *testing.T) {
	s := New()
	ctx := context.Background()
	// 字段不齐 → 400。
	bad := memRec()
	bad.Fingerprint = ""
	if _, _, err := s.ClaimIdempotency(ctx, bad); memCode(err) != "ADC-400-006" {
		t.Fatalf("字段不齐必须 400，实得 %v", err)
	}
	// 占用 → 重放（未完成 pending 原样返回）→ 完成 → 重放已完成。
	rec, claimed, err := s.ClaimIdempotency(ctx, memRec())
	if err != nil || !claimed || rec.Done {
		t.Fatalf("首次占用：%+v claimed=%v err=%v", rec, claimed, err)
	}
	// 同键异内容 → 409-008。
	conflict := memRec()
	conflict.Fingerprint = "fp-2"
	if _, _, err := s.ClaimIdempotency(ctx, conflict); memCode(err) != "ADC-409-008" {
		t.Fatalf("同键异内容必须 409-008，实得 %v", err)
	}
	// 空引用完成 → 400。
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "act", "k-1", ""); memCode(err) != "ADC-400-006" {
		t.Fatalf("空引用完成必须 400，实得 %v", err)
	}
	// 不存在的键完成 → 404。
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "act", "k-9", "r-1"); memCode(err) != "ADC-404-004" {
		t.Fatalf("完成不存在的键必须 404-004，实得 %v", err)
	}
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "act", "k-1", "r-1"); err != nil {
		t.Fatalf("完成：%v", err)
	}
	// 重复完成：同引用幂等放行，异引用 409-008。
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "act", "k-1", "r-1"); err != nil {
		t.Fatalf("同引用重复完成必须幂等放行：%v", err)
	}
	if err := s.CompleteIdempotency(ctx, "t-1", "u-1", "act", "k-1", "r-2"); memCode(err) != "ADC-409-008" {
		t.Fatalf("异引用重复完成必须 409-008，实得 %v", err)
	}
	// 已完成记录绝不释放。
	if err := s.ReleaseIdempotency(ctx, "t-1", "u-1", "act", "k-1"); err != nil {
		t.Fatalf("释放：%v", err)
	}
	rec, claimed, err = s.ClaimIdempotency(ctx, memRec())
	if err != nil || claimed || !rec.Done {
		t.Fatalf("已完成记录必须仍在：%+v claimed=%v err=%v", rec, claimed, err)
	}
	// pending 记录可以释放并重新占用。
	if _, _, err := s.ClaimIdempotency(ctx, contract.IdempotencyRecord{
		TenantID: "t-1", Subject: "u-1", Op: "act", Key: "k-2", Fingerprint: "fp-x",
	}); err != nil {
		t.Fatalf("占用 k-2：%v", err)
	}
	if err := s.ReleaseIdempotency(ctx, "t-1", "u-1", "act", "k-2"); err != nil {
		t.Fatalf("释放 k-2：%v", err)
	}
	if _, claimed, err := s.ClaimIdempotency(ctx, contract.IdempotencyRecord{
		TenantID: "t-1", Subject: "u-1", Op: "act", Key: "k-2", Fingerprint: "fp-y",
	}); err != nil || !claimed {
		t.Fatalf("已释放的 pending 必须能重新占用：claimed=%v err=%v", claimed, err)
	}
}

func TestMemStoreConfirmTokenLifecycle(t *testing.T) {
	s := New()
	ctx := context.Background()
	// 字段不齐 → 400。
	if err := s.PutConfirmToken(ctx, contract.ConfirmToken{}); memCode(err) != "ADC-400-006" {
		t.Fatalf("令牌字段不齐必须 400，实得 %v", err)
	}
	tok := contract.ConfirmToken{
		Hash: "h-1", Action: contract.ActionAgentRetire, Target: "agent:a-1",
		Fingerprint: "fp", Subject: "u-1", TenantID: "t-1",
		ExpiresAt: time.Now().Add(time.Minute).UTC(), CreatedAt: time.Now().UTC(),
	}
	if err := s.PutConfirmToken(ctx, tok); err != nil {
		t.Fatalf("落令牌：%v", err)
	}
	// 同散列重复写入 → 409-008。
	if err := s.PutConfirmToken(ctx, tok); memCode(err) != "ADC-409-008" {
		t.Fatalf("同散列重复写入必须 409-008，实得 %v", err)
	}
	// 空散列核销 → 400。
	if _, _, err := s.ConsumeConfirmToken(ctx, " "); memCode(err) != "ADC-400-006" {
		t.Fatalf("空散列必须 400，实得 %v", err)
	}
	// 不存在 → ok=false。
	if _, ok, err := s.ConsumeConfirmToken(ctx, "h-9"); err != nil || ok {
		t.Fatalf("不存在的令牌：ok=%v err=%v", ok, err)
	}
	// 原子核销：第一次拿到，第二次拿不到。
	got, ok, err := s.ConsumeConfirmToken(ctx, "h-1")
	if err != nil || !ok || got.Target != "agent:a-1" {
		t.Fatalf("首次核销：%+v ok=%v err=%v", got, ok, err)
	}
	if _, ok, err := s.ConsumeConfirmToken(ctx, "h-1"); err != nil || ok {
		t.Fatalf("已用令牌必须核销不到：ok=%v err=%v", ok, err)
	}
}
