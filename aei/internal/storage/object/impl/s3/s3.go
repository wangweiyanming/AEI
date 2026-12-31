// Package s3 是 C25 的 S3 兼容服务实现。
//
// 依据契约卡与 6.10.3：**S3 兼容 API 是唯一契约**；对象存储服务只通过 S3 API 网络访问，
// 不链接、不分发其代码。因此本包只用标准库（net/http + crypto/hmac）手写 SigV4 签名，
// 不引入任何厂商 SDK——既满足许可证约束，也保证换服务只改配置。
//
// 本地模式硬约束：LocalOnly 请求一律阻断为 OBJ-403-003，本实现不发起任何网络调用。
package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	aerr "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
	object "github.com/aei/aei/internal/storage/object/contract"
)

// Config 是 S3 兼容服务的连接配置。凭据只以引用形式给出，明文由 C20 解析后传入内存。
type Config struct {
	Endpoint   string // 如 https://minio.internal:9000（仅作独立外部服务访问）
	Region     string
	AccessKey  string
	SecretKey  string
	PathStyle  bool // true 用 /bucket/key，false 用 bucket.endpoint/key
	DisableTLS bool // 仅测试用
	// HealthBucket 健康探测的落点桶（装配层注入业务主桶；为空退回探 endpoint 根）。
	//
	// 为什么不能只探根：任何真 S3——AWS 也在内——对根路径
	// 的 HEAD 一律回 405。旧探针把 405 归进「4xx = 凭据或权限被拒」，于是
	// 健康端点 + 正确凭据也被报成 Degraded；应答器测试永远抓不到这条，
	// 因为应答器不会自己发明「HEAD / 必须 405」这条服务端行为。
	// 探一个真实业务桶后 404（桶未建，签名已过）与 403（签名/凭据错）才能分开。
	HealthBucket string
}

// Store 是 S3 兼容实现。
type Store struct {
	cfg    Config
	client *http.Client
	mu     sync.Mutex
	closed bool

	reg   metrics.Registry
	puts  metrics.Counter
	gets  metrics.Counter
	bytes metrics.Counter
}

// New 创建 S3 兼容实现。
func New(cfg Config, reg metrics.Registry) (*Store, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("s3: endpoint 不能为空")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if reg == nil {
		reg = metrics.NewMem()
	}
	return &Store{
		cfg:    cfg,
		client: &http.Client{Timeout: object.TimeoutChunk},
		reg:    reg,
		puts:   reg.Counter(object.MetricPutTotal),
		gets:   reg.Counter(object.MetricGetTotal),
		bytes:  reg.Counter(object.MetricBytesTotal),
	}, nil
}

// validateKey 与 fs 实现同一语义：空 bucket/key、`..`、绝对路径前缀一律拒绝。
// S3 的 key 虽是Opaque字符串，但下游会把 key 落成路径（导出包、本地缓存），
// 「路径越界必须被拒」这条契约判据不能只在 fs 一侧成立。
func validateKey(bucket, key string) error {
	if bucket == "" || key == "" {
		return aerr.New(object.ErrForbidden.Code, "bucket 与 key 不能为空")
	}
	if strings.Contains(bucket, "..") || strings.Contains(key, "..") ||
		strings.HasPrefix(key, "/") || strings.HasPrefix(key, `\`) ||
		// Windows 盘符形态（`C:`）在任何平台上都算绝对路径——
		// 部署到 Linux 不能让它变成合法 key。
		(len(key) >= 2 && key[1] == ':' &&
			(key[0] >= 'a' && key[0] <= 'z' || key[0] >= 'A' && key[0] <= 'Z')) {
		return aerr.New(object.ErrForbidden.Code, "路径越界（禁止 .. 与绝对路径）")
	}
	return nil
}

// Put 上传对象。LocalOnly 时直接阻断——本地模式绝不外传（OBJ-403-003）。
func (s *Store) Put(ctx context.Context, req object.PutRequest) (object.ObjectRef, error) {
	if req.LocalOnly {
		return object.ObjectRef{}, aerr.New(object.ErrForbidden.Code,
			"本地模式下不得外传对象（策略阻断）").WithDetail("bucket", req.Bucket).WithDetail("key", req.Key)
	}
	if err := validateKey(req.Bucket, req.Key); err != nil {
		return object.ObjectRef{}, err
	}
	if req.Body == nil {
		return object.ObjectRef{}, aerr.New(object.ErrChecksum.Code, "缺少对象内容")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return object.ObjectRef{}, aerr.Wrap(object.ErrUnavailable.Code, "读取对象内容失败", err)
	}
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	if req.Checksum != "" && req.Checksum != hexSum {
		return object.ObjectRef{}, aerr.New(object.ErrChecksum.Code, object.ErrChecksum.Message)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, s.url(req.Bucket, req.Key), strings.NewReader(string(body)))
	if err != nil {
		return object.ObjectRef{}, aerr.Wrap(object.ErrUnavailable.Code, "构造请求失败", err)
	}
	httpReq.Header.Set("Content-Type", req.ContentType)
	httpReq.Header.Set("X-Amz-Content-Sha256", hexSum)
	for k, v := range req.Metadata {
		httpReq.Header.Set("X-Amz-Meta-"+k, v)
	}
	s.sign(httpReq, hexSum)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return object.ObjectRef{}, aerr.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return object.ObjectRef{}, aerr.New(object.ErrUnavailable.Code, "上传失败，状态码 "+resp.Status)
	}
	s.mu.Lock()
	s.puts.Inc()
	s.bytes.Add(float64(len(body)))
	s.mu.Unlock()
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	if etag == "" {
		etag = hexSum[:16]
	}
	return object.ObjectRef{
		Bucket:   req.Bucket,
		Key:      req.Key,
		Size:     int64(len(body)),
		Checksum: hexSum,
		ETag:     etag,
		StoredAt: time.Now().UTC(),
	}, nil
}

// Get 下载对象。
func (s *Store) Get(ctx context.Context, ref object.ObjectRef) (io.ReadCloser, error) {
	if err := validateKey(ref.Bucket, ref.Key); err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url(ref.Bucket, ref.Key), nil)
	if err != nil {
		return nil, aerr.Wrap(object.ErrUnavailable.Code, "构造请求失败", err)
	}
	httpReq.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
	s.sign(httpReq, emptyPayloadHash)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, aerr.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		return nil, aerr.New(object.ErrNotFound.Code, object.ErrNotFound.Message)
	case resp.StatusCode >= 300:
		resp.Body.Close()
		return nil, aerr.New(object.ErrUnavailable.Code, "下载失败，状态码 "+resp.Status)
	}
	s.mu.Lock()
	s.gets.Inc()
	s.mu.Unlock()
	return resp.Body, nil
}

// Delete 删除对象。Cascade 在 S3 侧无对应语义，仅保证对象本体被删除。
//
// 真实 S3 对不存在的 key 也回 204——「重复删除报 OBJ-404-001」这条契约判据
// 因此必须先 HEAD 探存在，再发 DELETE；省掉这一步，契约判据在真服务上永远不成立。
func (s *Store) Delete(ctx context.Context, req object.DeleteRequest) error {
	if err := validateKey(req.Ref.Bucket, req.Ref.Key); err != nil {
		return err
	}
	head, err := http.NewRequestWithContext(ctx, http.MethodHead, s.url(req.Ref.Bucket, req.Ref.Key), nil)
	if err != nil {
		return aerr.Wrap(object.ErrUnavailable.Code, "构造请求失败", err)
	}
	head.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
	s.sign(head, emptyPayloadHash)
	hresp, err := s.client.Do(head)
	if err != nil {
		return aerr.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	hresp.Body.Close()
	if hresp.StatusCode == http.StatusNotFound {
		return aerr.New(object.ErrNotFound.Code, object.ErrNotFound.Message)
	}
	if hresp.StatusCode >= 300 {
		return aerr.New(object.ErrUnavailable.Code, "探测对象失败，状态码 "+hresp.Status)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.url(req.Ref.Bucket, req.Ref.Key), nil)
	if err != nil {
		return aerr.Wrap(object.ErrUnavailable.Code, "构造请求失败", err)
	}
	httpReq.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
	s.sign(httpReq, emptyPayloadHash)
	resp, err := s.client.Do(httpReq)
	if err != nil {
		return aerr.Wrap(object.ErrUnavailable.Code, object.ErrUnavailable.Message, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return aerr.New(object.ErrUnavailable.Code, "删除失败，状态码 "+resp.Status)
	}
	return nil
}

// Presign 生成预签名 URL（查询串 SigV4）。
func (s *Store) Presign(ctx context.Context, req object.PresignRequest) (object.PresignResult, error) {
	if err := validateKey(req.Ref.Bucket, req.Ref.Key); err != nil {
		return object.PresignResult{}, err
	}
	if req.Mode != "read" && req.Mode != "write" {
		return object.PresignResult{}, aerr.New(object.ErrForbidden.Code, "mode 只支持 read 或 write")
	}
	if req.TTL <= 0 {
		req.TTL = 15 * time.Minute
	}
	expires := req.TTL
	if expires > 7*24*time.Hour {
		expires = 7 * 24 * time.Hour
	}
	method := http.MethodGet
	if req.Mode == "write" {
		method = http.MethodPut
	}
	now := time.Now().UTC()
	q := map[string]string{
		"X-Amz-Algorithm":     "AWS4-HMAC-SHA256",
		"X-Amz-Credential":    s.cfg.AccessKey + "/" + now.Format("20060102") + "/" + s.cfg.Region + "/s3/aws4_request",
		"X-Amz-Date":          now.Format("20060102T150405Z"),
		"X-Amz-Expires":       seconds(expires),
		"X-Amz-SignedHeaders": "host",
	}
	canonical := strings.Join([]string{
		method,
		s.canonicalURI(req.Ref.Bucket, req.Ref.Key),
		encodeQuery(q),
		"host:" + s.host() + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	scope := now.Format("20060102") + "/" + s.cfg.Region + "/s3/aws4_request"
	strToSign := "AWS4-HMAC-SHA256\n" + q["X-Amz-Date"] + "\n" + scope + "\n" +
		hex.EncodeToString(sha256New(canonical))
	sig := hmacHex(hmacKey(s.cfg.SecretKey, now, s.cfg.Region, "s3"), strToSign)
	url := s.url(req.Ref.Bucket, req.Ref.Key) + "?" + encodeQuery(q) + "&X-Amz-Signature=" + sig
	return object.PresignResult{URL: url, ExpiresAt: now.Add(expires)}, nil
}

// Close 关闭实现。
func (s *Store) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

// Health 三态：做一次签名 HEAD，超时或 5xx 为 down；4xx（权限/不存在）视为 degraded。
//
// 落点：HealthBucket 非空时探业务桶（装配层注入），为空退回探 endpoint 根
// （兼容旧形态）。404 只在探桶形态下有「签名已过、桶未建」的含义——
// 判读权在调用方（boot 的切换探针），本方法只报三态与原始状态码。
func (s *Store) Health() health.Report {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	target := s.cfg.Endpoint
	if s.cfg.HealthBucket != "" {
		// HeadBucket 标准形态是 /bucket（无尾斜杠）——带斜杠会被部分
		// 服务按 ListObjects 语义处理。
		target = strings.TrimSuffix(s.url(s.cfg.HealthBucket, ""), "/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return health.Aggregate("C25", health.Check{Name: "endpoint", Status: health.Down, Detail: err.Error()})
	}
	req.Header.Set("X-Amz-Content-Sha256", emptyPayloadHash)
	s.sign(req, emptyPayloadHash)
	resp, err := s.client.Do(req)
	if err != nil {
		return health.Aggregate("C25", health.Check{Name: "endpoint", Status: health.Down, Detail: err.Error()})
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return health.Aggregate("C25", health.Check{Name: "endpoint", Status: health.Down, Detail: resp.Status})
	}
	if resp.StatusCode >= 400 {
		return health.Aggregate("C25", health.Check{Name: "endpoint", Status: health.Degraded, Detail: resp.Status})
	}
	return health.Aggregate("C25", health.Check{Name: "endpoint", Status: health.Healthy})
}

// ---------- SigV4 ----------

const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func (s *Store) sign(req *http.Request, payloadHash string) {
	now := time.Now().UTC()
	req.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	if payloadHash != "" {
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	}
	// SigV4 规范要求 host 与**全部 x-amz-\*** 头都必须签名（AWS 官方 CLI 与
	// SDK 都这么做）。只签 host/content-sha256/date 三个头时，多出来的
	// X-Amz-Meta-* 是"未签名的 x-amz 头"——部分服务（SeaweedFS 4.53 真机
	// 实证；AWS 侧为宽松处理）会判 SignatureDoesNotMatch。真机切换
	// 抓到：HEAD/GET/建桶不带 meta 全绿，带元数据的对象 PUT 全部 403，
	// 症状指向凭据，实际是签名头集合不全。
	amz := make([]string, 0, 4)
	for k := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") {
			amz = append(amz, lk)
		}
	}
	sort.Strings(amz)
	signedHeaders := "host"
	for _, h := range amz {
		signedHeaders += ";" + h
	}
	var ch strings.Builder
	ch.WriteString("host:" + req.URL.Host + "\n")
	for _, h := range amz {
		ch.WriteString(h + ":" + firstHeaderValue(req, h) + "\n")
	}
	canonicalHeaders := ch.String()
	canonical := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := now.Format("20060102") + "/" + s.cfg.Region + "/s3/aws4_request"
	strToSign := "AWS4-HMAC-SHA256\n" + req.Header.Get("X-Amz-Date") + "\n" + scope + "\n" +
		hex.EncodeToString(sha256New(canonical))
	sig := hmacHex(hmacKey(s.cfg.SecretKey, now, s.cfg.Region, "s3"), strToSign)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+sig)
}

// firstHeaderValue 按小写头名取第一个值；同一头多值本实现不产生
// （Put 的 Metadata 循环一键一值），取首值即完整值。
func firstHeaderValue(req *http.Request, lower string) string {
	for k, vs := range req.Header {
		if strings.ToLower(k) == lower && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func (s *Store) host() string {
	e := strings.TrimPrefix(strings.TrimPrefix(s.cfg.Endpoint, "https://"), "http://")
	return strings.TrimSuffix(e, "/")
}

func (s *Store) url(bucket, key string) string {
	base := strings.TrimSuffix(s.cfg.Endpoint, "/")
	scheme := "https://"
	if s.cfg.DisableTLS {
		scheme = "http://"
	}
	if !strings.HasPrefix(base, "http") {
		base = scheme + base
	}
	if s.cfg.PathStyle {
		return base + "/" + bucket + "/" + escapeKey(key)
	}
	return scheme + bucket + "." + s.host() + "/" + escapeKey(key)
}

func (s *Store) canonicalURI(bucket, key string) string {
	if s.cfg.PathStyle {
		return "/" + bucket + "/" + escapeKey(key)
	}
	return "/" + escapeKey(key)
}

func escapeKey(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = escapePathSegment(p)
	}
	return strings.Join(parts, "/")
}

func escapePathSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

func encodeQuery(q map[string]string) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString("&")
		}
		b.WriteString(escapeQueryKey(k) + "=" + escapeQueryKey(q[k]))
	}
	return b.String()
}

func escapeQueryKey(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

func hmacKey(secret string, t time.Time, region, service string) []byte {
	k := []byte("AWS4" + secret)
	k = hmacSum(k, t.Format("20060102"))
	k = hmacSum(k, region)
	k = hmacSum(k, service)
	return hmacSum(k, "aws4_request")
}

func hmacSum(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func hmacHex(key []byte, data string) string {
	return hex.EncodeToString(hmacSum(key, data))
}

func sha256New(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func seconds(d time.Duration) string {
	n := int(d.Seconds())
	if n <= 0 {
		return "900"
	}
	return itoa(n)
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
