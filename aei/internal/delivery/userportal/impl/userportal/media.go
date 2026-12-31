// C33 媒体上传。
//
// 缺口的形状：SubmitExperience 收 media_ref，而站点没有一个入口能产出它——
// 经验录入的语音/图片/视频三形态在站点上走不通。这里补「上传字节 →
// 拿到 media_ref」这一步：对象落 C25（经 MediaStore 投影），归属事实落
// 本站绑定台账（与文档上传同一套纪律：判定顺序、幂等三阶段、审计、
// 软端口），回的 media_ref 原样填进 SubmitExperience 即可。
//
// 边界与文档上传完全一致：C25 存对象本体（桶与前缀是部署形态的事实，
// 由装配层适配器决定，本站不出现桶名）；「这个 media_ref 是谁的」只有
// 本站台账能答——C25 没有用户维度。
package userportal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"

	"github.com/aei/aei/internal/delivery/userportal/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
)

// UploadMedia 上传一个经验媒体原件，回可直接用于 SubmitExperience 的 media_ref。
//
// 同步操作，幂等照占：网络重放同一份字节 + 同一个键，第二次不重写对象、
// 直接交回第一次的绑定——回执从绑定台账投影，不从对象存储猜。
func (s *Service) UploadMedia(ctx context.Context, req contract.UploadMediaRequest) (contract.MediaUpload, error) {
	if err := req.Validate(); err != nil {
		return contract.MediaUpload{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.MediaUpload{}, err
	}
	if s.media == nil {
		return contract.MediaUpload{}, missing("media")
	}
	raw, err := base64.StdEncoding.DecodeString(req.DataBase64)
	if err != nil {
		// 解不开是请求形状问题，不是端口问题——报 400 而不是 503
		return contract.MediaUpload{}, contract.ErrBadRequest.Clone().
			WithDetail("field", "data_base64").WithDetail("why", "不是合法的 base64")
	}
	if len(raw) == 0 {
		return contract.MediaUpload{}, contract.ErrBadRequest.Clone().
			WithDetail("field", "data_base64").WithDetail("why", "空媒体不落实例")
	}
	if len(raw) > contract.MaxMediaBytes {
		return contract.MediaUpload{}, contract.ErrBadRequest.Clone().
			WithDetail("field", "data_base64").
			WithDetail("limit_bytes", contract.MaxMediaBytes).
			WithDetail("why", "单个媒体超出字节上限")
	}
	sum := sha256.Sum256(raw)
	fingerprint := contract.Fingerprint("media_upload", string(req.Kind), req.ContentType, hex.EncodeToString(sum[:]))
	rec, replay, err := s.claim(ctx, sess, "media_upload", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.MediaUpload{}, err
	}
	if replay {
		// 幂等重放：交回第一次的绑定，不再写一遍对象
		b, ok, gerr := s.store.GetMedia(ctx, rec.RefID)
		if gerr == nil && ok {
			return mediaUploadOf(b), nil
		}
		// 绑定读不回来：如实报依赖不可用，不悄悄重新上传
		return contract.MediaUpload{}, unavailable("store")
	}
	committed := false
	defer func() {
		if !committed {
			s.release(ctx, sess, "media_upload", req.IdempotencyKey)
		}
	}()
	mediaRef, err := s.media.Put(ctx, contract.MediaPut{
		TenantID: sess.TenantID, Subject: sess.Subject,
		Name: s.newID("media"), ContentType: contract.NormalizeMediaType(req.ContentType),
		Body: raw,
	})
	if err != nil {
		s.emit(ctx, sess, "media_upload", "media:"+mediaRef, auditcontract.ResultDenied, map[string]any{
			"kind": string(req.Kind), "reason": "对象写入失败",
		})
		return contract.MediaUpload{}, downstream("media", err)
	}
	b := contract.MediaBinding{
		MediaRef: mediaRef, UserID: sess.Subject, TenantID: sess.TenantID,
		Kind: string(req.Kind), ContentType: contract.NormalizeMediaType(req.ContentType),
		Bytes: len(raw), Checksum: hex.EncodeToString(sum[:]), CreatedAt: s.now(),
	}
	if err := s.store.PutMedia(ctx, b); err != nil {
		// 对象已写、绑定没落上：对象在 C25 但重放对不上账——报依赖不可用，
		// 让人查 Store，而不是让用户以为失败再传一遍（同一键换内容会 409）
		return contract.MediaUpload{}, unavailable("store")
	}
	committed = true
	if err := s.complete(ctx, sess, "media_upload", req.IdempotencyKey, mediaRef); err != nil {
		return contract.MediaUpload{}, err
	}
	s.meter.Counter(contract.MetricMediaUploadTotal).Inc()
	s.emit(ctx, sess, "media_upload", "media:"+mediaRef, auditcontract.ResultSuccess, map[string]any{
		"kind": string(req.Kind), "bytes": b.Bytes,
	})
	return mediaUploadOf(b), nil
}

// mediaUploadOf 从绑定投影上传回执——重放与首次同形，没有第二套字段。
func mediaUploadOf(b contract.MediaBinding) contract.MediaUpload {
	return contract.MediaUpload{
		MediaRef: b.MediaRef, Kind: b.Kind, ContentType: b.ContentType,
		Bytes: b.Bytes, Checksum: b.Checksum, CreatedAt: b.CreatedAt,
	}
}
