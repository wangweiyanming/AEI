// C33 语音转文字（麦克风录入的第二步）。
//
// 语音在界面上是一种「说话的输入方式」，不是一种另存的经验形态：录音
// 经 UploadMedia 落到 C25、归属登记在本站 Binding，这里只负责把它变回
// 文字交还给人。人看过、改过之后，按「文字」提交——于是转写服务只是
// 输入法的后端，不参与经验的归档形态判定。
//
// 纪律与 SubmitExperience 的语音分支完全一致：
//   - 只转本人上传的原件（Binding 归属闸），不把 media_ref 当能力令牌；
//   - 转写端口缺失 / 服务不可达 / 返回空文本，都原样上抛，不编一个空串
//     冒充「听清了」；
//   - 这里不归档、不写台账，转写失败对已有经验零影响。
package userportal

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
)

// Transcribe 取回本人上传的语音原件，交给外部转写端口，回文字。
func (s *Service) Transcribe(ctx context.Context, req contract.TranscribeRequest) (contract.TranscribeResult, error) {
	if err := req.Validate(); err != nil {
		return contract.TranscribeResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.TranscribeResult{}, err
	}
	if s.store == nil {
		return contract.TranscribeResult{}, missing("store")
	}
	binding, ok, gerr := s.store.GetMedia(ctx, req.MediaRef)
	if gerr != nil {
		return contract.TranscribeResult{}, unavailable("store")
	}
	if !ok || binding.UserID != sess.Subject || binding.TenantID != sess.TenantID {
		s.emit(ctx, sess, "transcribe", "media:"+req.MediaRef, auditcontract.ResultDenied, nil)
		return contract.TranscribeResult{}, contract.ErrDenied.Clone().WithDetail("field", "media_ref")
	}
	// 只转语音族原件： Binding 里记着上传时的形态，调用方改不了。
	if binding.Kind != string(contract.ExperienceVoice) {
		return contract.TranscribeResult{}, contract.ErrUnsupportedMedia.
			Clone().WithDetail("content_type", contract.NormalizeMediaType(binding.ContentType))
	}
	if s.transcriber == nil {
		return contract.TranscribeResult{}, missing("transcriber")
	}
	text, terr := s.transcriber.Transcribe(ctx, req.MediaRef, contract.NormalizeMediaType(binding.ContentType))
	if terr != nil {
		return contract.TranscribeResult{}, downstream("transcriber", terr)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return contract.TranscribeResult{}, contract.ErrDependencyUnavailable.Clone().
			WithDetail("port", "transcriber").WithDetail("why", "转写服务返回空文本")
	}
	s.emit(ctx, sess, "transcribe", "media:"+req.MediaRef, auditcontract.ResultSuccess, map[string]any{
		"chars": len([]rune(text)),
	})
	return contract.TranscribeResult{Text: text}, nil
}
