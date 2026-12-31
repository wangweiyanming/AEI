package userportal

import (
	"context"
	"strings"
	"testing"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
)

type stubTranscriber struct {
	text string
	err  error
	got  string
}

func (s *stubTranscriber) Transcribe(_ context.Context, mediaRef, contentType string) (string, error) {
	s.got = mediaRef + "|" + contentType
	return s.text, s.err
}

// ---- 最小替身：只覆盖 Transcribe 会走到的那两个入口 ----

type trAccounts struct{}

func (trAccounts) RegisterAccount(context.Context, string, string, string, []string) error {
	return nil
}
func (trAccounts) Authenticate(context.Context, iam.Credential) (iam.Session, error) {
	return iam.Session{}, nil
}
func (trAccounts) ValidateSession(_ context.Context, _ string) (iam.Session, error) {
	return iam.Session{Subject: "u1", TenantID: "t1"}, nil
}
func (trAccounts) Revoke(context.Context, string) error { return nil }

type trAuthz struct{}

func (trAuthz) Authorize(context.Context, iam.AuthorizeRequest) (iam.Decision, error) {
	return iam.Decision{}, nil
}

type trStore struct{}

func (trStore) GetLocale(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}
func (trStore) PutLocale(context.Context, string, string, string) error { return nil }
func (trStore) ClaimIdempotency(context.Context, contract.IdempotencyRecord) (contract.IdempotencyRecord, bool, error) {
	return contract.IdempotencyRecord{}, true, nil
}
func (trStore) CompleteIdempotency(context.Context, string, string, string, string, string) error {
	return nil
}
func (trStore) ReleaseIdempotency(context.Context, string, string, string, string) error { return nil }
func (trStore) PutJob(context.Context, contract.JobBinding) error                        { return nil }
func (trStore) GetJob(context.Context, string) (contract.JobBinding, bool, error) {
	return contract.JobBinding{}, false, nil
}
func (trStore) PutMedia(context.Context, contract.MediaBinding) error { return nil }
func (trStore) GetMedia(_ context.Context, ref string) (contract.MediaBinding, bool, error) {
	if ref == "m" {
		return contract.MediaBinding{
			MediaRef: "m", UserID: "u1", TenantID: "t1",
			Kind: string(contract.ExperienceVoice), ContentType: "audio/webm",
		}, true, nil
	}
	return contract.MediaBinding{}, false, nil
}
func (trStore) PutAgentScope(context.Context, contract.AgentScope) error { return nil }
func (trStore) GetAgentScope(context.Context, string, string, string) (contract.AgentScope, bool, error) {
	return contract.AgentScope{}, false, nil
}
func (trStore) ListAgentScopes(context.Context, string, string) ([]contract.AgentScope, error) {
	return nil, nil
}

func newTranscribeTestService(t *testing.T, tr contract.Transcriber) *Service {
	t.Helper()
	return New(
		WithAccounts(trAccounts{}),
		WithAuthorizer(trAuthz{}),
		WithStore(trStore{}),
		WithTranscriber(tr),
	)
}

func TestTranscribeRejectsEmptyText(t *testing.T) {
	svc := newTranscribeTestService(t, &stubTranscriber{text: "   "})
	_, err := svc.Transcribe(context.Background(), contract.TranscribeRequest{
		AuthRequest: contract.AuthRequest{SessionToken: "t"}, MediaRef: "m",
	})
	if err == nil {
		t.Fatal("空转写结果不该报成功")
	}
}

func TestTranscribeReturnsText(t *testing.T) {
	tr := &stubTranscriber{text: "  超过五毫米每秒即异常，停机检查。  "}
	svc := newTranscribeTestService(t, tr)
	out, err := svc.Transcribe(context.Background(), contract.TranscribeRequest{
		AuthRequest: contract.AuthRequest{SessionToken: "t"}, MediaRef: "m",
	})
	if err != nil {
		t.Fatalf("转写失败：%v", err)
	}
	if out.Text != "超过五毫米每秒即异常，停机检查。" {
		t.Fatalf("回执应只含去空白的文字，得到 %q", out.Text)
	}
	if !strings.Contains(tr.got, "audio/webm") {
		t.Fatalf("应按绑定里记的媒体类型调用转写端口，得到 %q", tr.got)
	}
}

func TestTranscribeDeniesForeignMedia(t *testing.T) {
	svc := newTranscribeTestService(t, &stubTranscriber{text: "不该被调用"})
	_, err := svc.Transcribe(context.Background(), contract.TranscribeRequest{
		AuthRequest: contract.AuthRequest{SessionToken: "t"}, MediaRef: "别人的",
	})
	if err == nil {
		t.Fatal("非本人原件不该能转写")
	}
}
