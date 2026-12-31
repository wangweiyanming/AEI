package locator

import (
	"testing"
	"time"

	"github.com/aei/aei/internal/platform/errors"
)

func TestValidateRequiresSourceRef(t *testing.T) {
	if err := (Locator{}).Validate(); err != ErrMissingSourceRef {
		t.Fatalf("空 source_ref 应报 ErrMissingSourceRef，实得 %v", err)
	}
	if err := (Locator{SourceRef: "   "}).Validate(); err != ErrMissingSourceRef {
		t.Fatalf("纯空白 source_ref 应报 ErrMissingSourceRef，实得 %v", err)
	}
}

func TestValidateCharRange(t *testing.T) {
	bad := []CharRange{{Start: -1, End: 3}, {Start: 5, End: 2}}
	for _, cr := range bad {
		l := Locator{SourceRef: "obj://b/k", CharRange: &cr}
		if err := l.Validate(); err != ErrBadRange {
			t.Fatalf("char_range %+v 应报 ErrBadRange，实得 %v", cr, err)
		}
	}
	ok := CharRange{Start: 2, End: 2} // 左闭右开，等长合法
	l := Locator{SourceRef: "doc://d1", CharRange: &ok}
	if err := l.Validate(); err != nil {
		t.Fatalf("合法 char_range 不应报错：%v", err)
	}
}

func TestValidateConfidenceBounds(t *testing.T) {
	low, high, zero, one := -0.1, 1.1, 0.0, 1.0
	if err := (Locator{SourceRef: "x", Confidence: &low}).Validate(); err != ErrBadConfidence {
		t.Fatalf("confidence<0 应报 ErrBadConfidence，实得 %v", err)
	}
	if err := (Locator{SourceRef: "x", Confidence: &high}).Validate(); err != ErrBadConfidence {
		t.Fatalf("confidence>1 应报 ErrBadConfidence，实得 %v", err)
	}
	for _, v := range []*float64{&zero, &one} {
		if err := (Locator{SourceRef: "x", Confidence: v}).Validate(); err != nil {
			t.Fatalf("confidence 边界值 0/1 应合法：%v", err)
		}
	}
}

func TestValidateFullLocator(t *testing.T) {
	page := 7
	ts := time.Now()
	l := Locator{
		SourceRef: "obj://bucket/key",
		Page:      &page,
		Timestamp: &ts,
		BBox:      &BBox{X: 0.1, Y: 0.2, W: 0.3, H: 0.4},
	}
	if err := l.Validate(); err != nil {
		t.Fatalf("完整合法定位不应报错：%v", err)
	}
}

func TestStringStableForm(t *testing.T) {
	page := 3
	cr := CharRange{Start: 10, End: 42}
	l := Locator{SourceRef: "doc://d9", Page: &page, CharRange: &cr}
	if got := l.String(); got != "doc://d9#p3#c10-42" {
		t.Fatalf("String 形态不符：%q", got)
	}
	if got := (Locator{SourceRef: "obj://b/k"}).String(); got != "obj://b/k" {
		t.Fatalf("裸 source_ref 的 String 不符：%q", got)
	}
}

func TestRefValidate(t *testing.T) {
	r := Ref{Source: " ", Locator: Locator{SourceRef: "x"}}
	err := r.Validate()
	if err == nil {
		t.Fatalf("空 source 应报错")
	}
	if e, ok := errors.As(err); !ok || e.Code != errors.NewCode(Domain, errors.BadRequest, 4) {
		t.Fatalf("ref 缺 source 的错误码应为 LOC-400-004，实得 %v", err)
	}
	good := Ref{Source: "C19", Locator: Locator{SourceRef: "obj://b/k"}}
	if err := good.Validate(); err != nil {
		t.Fatalf("合法 ref 不应报错：%v", err)
	}
	// 定位部分的错误应透传
	badLoc := Ref{Source: "C19", Locator: Locator{}}
	if err := badLoc.Validate(); err != ErrMissingSourceRef {
		t.Fatalf("定位校验错误应透传，实得 %v", err)
	}
}

func TestItoa(t *testing.T) {
	cases := map[int]string{0: "0", 7: "7", 42: "42", -13: "-13", 1000000: "1000000"}
	for in, want := range cases {
		if got := itoa(in); got != want {
			t.Fatalf("itoa(%d)=%q，应 %q", in, got, want)
		}
	}
}

func TestErrorCodesAreStable(t *testing.T) {
	// 冻结：LOC 域三枚包级错误的码不可漂移（审计与契约测试按码断言）
	for code, want := range map[string]string{
		string(ErrMissingSourceRef.Code): "LOC-400-001",
		string(ErrBadRange.Code):         "LOC-400-002",
		string(ErrBadConfidence.Code):    "LOC-400-003",
	} {
		if code != want {
			t.Fatalf("错误码漂移：得 %s，应 %s", code, want)
		}
	}
}
