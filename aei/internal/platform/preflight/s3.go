package preflight

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

// KindObject 是对象存储服务的检查类型。
const KindObject = "object"

// S3Probe 检查 S3 兼容对象存储的**连通性**。
//
// 设计取舍（重要）：本探针**不携带凭据、不做签名**。
//
//   - 目标是"这条网络路径通不通"，不是"这组 AK/SK 对不对"；
//   - 不带签名的请求打到私有桶会返回 403——**403 恰恰证明服务可达**，
//     因此这里把 401/403 判为 ok（并在 Detail 里说明凭据未校验）；
//   - 不重放 SigV4 也就不需要在本包再维护一份签名实现，避免与 C25 的 s3 impl 双份分叉。
//
// 凭据正确性属于运行期 Put/Get 的验证范畴，交给 C25 自身的健康检查与契约测试。
type S3Probe struct {
	Endpoint string // 如 https://minio.internal:9000；为空表示未配置（本地 fs 形态），报 skip
	Bucket   string //
	Region   string // 仅用于请求串，不影响连通性判定
	// PathStyle 为 true 用 /bucket，false 用 bucket.endpoint（虚拟主机风格）。
	PathStyle bool

	// Client 是可注入的 HTTP 客户端，便于用 httptest 覆盖各状态码分支。
	// 为空时用 DefaultHTTPClient()。
	Client *http.Client
}

// DefaultHTTPClient 给出探针默认的 HTTP 客户端。
//
// 超时按 DefaultOpTimeout 收紧，并且**不跟随重定向**——对象存储的错误响应常常带 3xx，
// 跟下去只会把"桶不存在"这类结论搅浑。
func DefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: DefaultOpTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Kind 返回检查类型。
func (p S3Probe) Kind() string { return KindObject }

// Name 返回展示名。
func (p S3Probe) Name() string { return "S3 兼容对象存储（C25）" }

// Target 返回已脱敏的目标（端点 + 桶名；本探针不持凭据，无口令可泄）。
func (p S3Probe) Target() string {
	if p.Endpoint == "" {
		return "(未配置)"
	}
	if p.Bucket == "" {
		return p.Endpoint
	}
	return p.Endpoint + " bucket=" + p.Bucket
}

// Check 执行一次连通性检查。
func (p S3Probe) Check(ctx context.Context) Result {
	if p.Endpoint == "" {
		return skipped(KindObject, p.Name(), p.Target(),
			"未配置对象存储端点——本地 fs 形态由文件系统承担对象存储，属正常情形")
	}

	// 探测桶根：列一个对象即可（max-keys=1）。这是**只读**请求，
	// 且对未签名请求而言，服务端在鉴权前就会给出可判定的响应。
	base := strings.TrimRight(p.Endpoint, "/")
	var u string
	if p.PathStyle || p.Bucket == "" {
		u = base + "/" + p.Bucket + "?list-type=2&max-keys=1"
	} else {
		scheme := ""
		rest := base
		if i := strings.Index(base, "://"); i > 0 {
			scheme = base[:i+3]
			rest = base[i+3:]
		}
		u = scheme + p.Bucket + "." + rest + "/?list-type=2&max-keys=1"
	}

	cli := p.Client
	if cli == nil {
		cli = DefaultHTTPClient()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Result{
			Kind:   KindObject,
			Name:   p.Name(),
			Target: p.Target(),
			Status: StatusError,
			Detail: "构造探测请求失败：" + oneLine(err.Error()),
			Advice: "检查端点格式（当前 " + p.Target() + "），应为 http(s)://host[:port]",
		}
	}

	// 虚拟主机风格会把桶名拼进主机名（`bucket.endpoint`），自建服务往往没有这条 DNS 记录。
	// 一旦拨号失败，光说"连不上"会让人一直查网络——真正的病因常常只是访问风格配错，
	// 因此在建议里显式点出 PathStyle。
	styleHint := ""
	if !p.PathStyle && p.Bucket != "" {
		styleHint = "；⑤ 当前用虚拟主机风格（bucket.endpoint），自建服务（MinIO 等）通常要求路径风格，" +
			"请确认 PathStyle 配置（AEI_S3_PATH_STYLE=1）"
	}

	start := time.Now()
	resp, err := cli.Do(req)
	if err != nil {
		return Result{
			Kind:    KindObject,
			Name:    p.Name(),
			Target:  p.Target(),
			Status:  StatusError,
			Latency: ms(time.Since(start)),
			Detail:  "请求失败：" + oneLine(err.Error()),
			Advice: "① 确认对象存储服务已启动且端点可达（当前 " + p.Target() + "）；" +
				"② 若为 HTTPS，检查证书是否被本机信任（自签证书需把 CA 加入信任库）；" +
				"③ 检查防火墙与安全组；④ 如本意就是本地 fs 形态，请清空 AEI_S3_ENDPOINT" +
				styleHint,
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	cost := time.Since(start)

	// Server 响应头是唯一能拿到的"实现侧"信息（MinIO 会回 "MinIO"）。
	// 它不是版本号，只作为实现提示记录，不参与版本基线判定。
	impl := resp.Header.Get("Server")

	res := Result{
		Kind:    KindObject,
		Name:    p.Name(),
		Target:  p.Target(),
		Latency: ms(cost),
		Version: impl,
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		// 端点通、桶不存在——这几乎总是配置错（桶名打错或未建桶）。
		res.Status = StatusWarn
		res.Detail = "服务可达，但桶不存在（HTTP 404）"
		res.Advice = "确认桶名是否正确并已创建（当前 " + p.Target() + "）；" +
			"若用虚拟主机风格访问，请核对 PathStyle 设置与实际端点是否匹配"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// 见包注释：鉴权拒绝 = 网络可达。凭据正确性不在本探针职责内。
		res.Status = StatusOK
		res.Detail = "服务可达（HTTP " + resp.Status + "，未签名请求被拒绝属预期）；凭据未在本步校验"
	case resp.StatusCode >= 500:
		res.Status = StatusError
		res.Detail = "服务返回服务端错误（HTTP " + resp.Status + "）"
		res.Advice = "检查对象存储服务自身状态与其依赖（磁盘、元数据后端）；查看服务端日志定位 5xx 原因"
	case resp.StatusCode >= 400:
		res.Status = StatusWarn
		res.Detail = "服务可达但请求被拒（HTTP " + resp.Status + "）"
		res.Advice = "核对端点、桶名与访问风格（PathStyle）配置"
	default:
		res.Status = StatusOK
		res.Detail = "服务可达（HTTP " + resp.Status + "）"
	}
	return res
}
