package preflight

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// stubTransport 是不发真实网络请求的 RoundTripper 替身。
//
// 为什么不用 httptest 起真服务：默认虚拟主机风格会拼出 `bucket.127.0.0.1` 这种
// 无法解析的主机名，测的就不是状态码映射而是 DNS 失败。注入 Transport 可把
// 请求完全截获，既确定性更强，也能顺带断言"发了什么请求"。
type stubTransport struct {
	status int
	header http.Header
	err    error

	gotMethod string
	gotURL    string
	gotHost   string
	body      io.ReadCloser
}

func (s *stubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.gotMethod = r.Method
	s.gotURL = r.URL.String()
	s.gotHost = r.URL.Host
	if s.err != nil {
		return nil, s.err
	}
	h := s.header
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{
		StatusCode: s.status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    r,
	}, nil
}

func (s *stubTransport) client() *http.Client { return &http.Client{Transport: s} }

func TestS3ProbeSkipWhenUnconfigured(t *testing.T) {
	got := S3Probe{}.Check(context.Background())
	if got.Status != StatusSkip {
		t.Fatalf("未配置应为 skip，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Kind != KindObject {
		t.Errorf("Kind 应为 %q，实得 %q", KindObject, got.Kind)
	}
}

// TestS3ProbeStatusMapping 覆盖状态码到结论的映射。
//
// 最关键的一条是 401/403 → **ok**：未签名请求被拒恰恰证明服务可达，
// 把它判成故障会让"桶是私有的"这一正常配置天天报警。
func TestS3ProbeStatusMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   Status
	}{
		{"空桶列表成功", http.StatusOK, StatusOK},
		{"无内容", http.StatusNoContent, StatusOK},
		{"私有桶拒绝未签名请求", http.StatusForbidden, StatusOK},
		{"需要鉴权", http.StatusUnauthorized, StatusOK},
		{"桶不存在", http.StatusNotFound, StatusWarn},
		{"请求不合法", http.StatusBadRequest, StatusWarn},
		{"服务端故障", http.StatusInternalServerError, StatusError},
		{"网关故障", http.StatusBadGateway, StatusError},
	}
	for _, c := range cases {
		st := &stubTransport{status: c.status}
		p := S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", Client: st.client()}
		got := p.Check(context.Background())

		if got.Status != c.want {
			t.Errorf("%s：状态=%s，期望 %s（详情：%s）", c.name, got.Status, c.want, got.Detail)
		}
		if c.want != StatusOK && got.Advice == "" {
			t.Errorf("%s：非通过结论必须给出修复建议", c.name)
		}
		if st.gotMethod != http.MethodGet {
			t.Errorf("%s：自检只允许发 GET，实得 %s", c.name, st.gotMethod)
		}
	}
}

// TestS3ProbeRecordsImplementation 验证实现提示被记录（MinIO 会在 Server 头自报家门）。
func TestS3ProbeRecordsImplementation(t *testing.T) {
	h := http.Header{}
	h.Set("Server", "MinIO")
	st := &stubTransport{status: http.StatusOK, header: h}
	got := S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", Client: st.client()}.Check(context.Background())
	if got.Status != StatusOK {
		t.Fatalf("应为 ok，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Version != "MinIO" {
		t.Errorf("应记录 Server 头作为实现提示，实得 %q", got.Version)
	}
}

// TestS3ProbeUnreachableIsError 验证端点不可达判为 error 并给出建议。
func TestS3ProbeUnreachableIsError(t *testing.T) {
	st := &stubTransport{err: errors.New("dial tcp 10.0.0.1:9000: connect: connection refused")}
	got := S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", Client: st.client()}.Check(context.Background())
	if got.Status != StatusError {
		t.Fatalf("不可达应为 error，实得 %s（%s）", got.Status, got.Detail)
	}
	if got.Advice == "" {
		t.Error("失败必须给出修复建议")
	}
	// 虚拟主机风格拼出的主机名无法解析时，建议里必须提示可能是访问风格配错——
	// 自建服务（MinIO 等）通常要求路径风格。
	if !strings.Contains(got.Advice, "PathStyle") {
		t.Errorf("虚拟主机风格失败时建议应提示核对访问风格，实得：%s", got.Advice)
	}
}

// TestS3ProbeMalformedEndpointIsError 验证端点格式错误不会 panic，而是给出明确结论。
func TestS3ProbeMalformedEndpointIsError(t *testing.T) {
	got := S3Probe{Endpoint: "http://\x7f invalid", Bucket: "aei"}.Check(context.Background())
	if got.Status != StatusError {
		t.Fatalf("畸形端点应为 error，实得 %s（%s）", got.Status, got.Detail)
	}
}

// TestS3ProbeURLStyles 验证两种访问风格拼出的 URL 形态。
func TestS3ProbeURLStyles(t *testing.T) {
	// 路径风格：/bucket?...
	st := &stubTransport{status: http.StatusOK}
	S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", PathStyle: true, Client: st.client()}.Check(context.Background())
	if st.gotHost != "obj.internal:9000" {
		t.Errorf("路径风格应访问端点主机，实得 %q", st.gotHost)
	}
	if st.gotURL != "https://obj.internal:9000/aei?list-type=2&max-keys=1" {
		t.Errorf("路径风格 URL 不符：%q", st.gotURL)
	}

	// 虚拟主机风格：bucket 进主机名，路径为根。
	st2 := &stubTransport{status: http.StatusOK}
	S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", Client: st2.client()}.Check(context.Background())
	if st2.gotHost != "aei.obj.internal:9000" {
		t.Errorf("虚拟主机风格应把桶名放进主机名，实得 %q", st2.gotHost)
	}
	if !strings.HasSuffix(st2.gotURL, "/?list-type=2&max-keys=1") {
		t.Errorf("虚拟主机风格路径应为根，实得 %q", st2.gotURL)
	}
}

// TestS3ProbeMakesNoWriteRequest 保证自检不会往对象存储写东西。
func TestS3ProbeMakesNoWriteRequest(t *testing.T) {
	st := &stubTransport{status: http.StatusOK}
	S3Probe{Endpoint: "https://obj.internal:9000", Bucket: "aei", PathStyle: true, Client: st.client()}.Check(context.Background())
	if st.gotMethod != http.MethodGet {
		t.Errorf("自检只发 GET，实得 %q", st.gotMethod)
	}
}
