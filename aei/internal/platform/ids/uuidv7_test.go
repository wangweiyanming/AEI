package ids

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

var fixedRand = bytes.NewReader(bytes.Repeat([]byte{0xAB}, 64))

func TestNewV7Shape(t *testing.T) {
	u := NewV7()
	if u.Version() != 7 {
		t.Fatalf("版本位应为 7，实得 %d", u.Version())
	}
	if u[8]&0xC0 != 0x80 {
		t.Fatalf("variant 应为 10xx：%08b", u[8])
	}
	s := u.String()
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		t.Fatalf("String 形态非法：%q", s)
	}
	if u.IsZero() {
		t.Fatalf("新生成的 UUID 不应为零值")
	}
}

func TestNewV7TimeOrdered(t *testing.T) {
	t1 := time.UnixMilli(1700000000000)
	t2 := t1.Add(time.Millisecond)
	a := NewV7FromTime(t1, fixedRand)
	b := NewV7FromTime(t2, bytes.NewReader(bytes.Repeat([]byte{0xAB}, 64)))
	if a.String() >= b.String() {
		t.Fatalf("v7 应时间有序：%s 应小于 %s", a, b)
	}
	if !a.Time().Equal(t1.UTC()) || !b.Time().Equal(t2.UTC()) {
		t.Fatalf("内嵌时间戳还原不符：%v / %v", a.Time(), b.Time())
	}
}

func TestNewV7FromTimeNilRand(t *testing.T) {
	u := NewV7FromTime(time.Now(), nil) // nil 随机源回落 crypto/rand
	if u.IsZero() {
		t.Fatalf("nil 随机源应回落 crypto/rand")
	}
}

func TestParseRoundTrip(t *testing.T) {
	u := NewV7()
	for _, form := range []string{u.String(), strings.ReplaceAll(u.String(), "-", "")} {
		got, err := Parse(form)
		if err != nil {
			t.Fatalf("Parse(%q) 报错：%v", form, err)
		}
		if got != u {
			t.Fatalf("Parse(%q) 往返不一致", form)
		}
	}
}

func TestParseRejects(t *testing.T) {
	bad := []string{
		"",
		"abc",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",     // 32 位但非 hex
		"018e5f20-0000-7000-8000-00000000000",  // 35 位
		"018e5f20000070008000000000000000x",    // 非法字符
		"018e5f20_0000-7000-8000-000000000000", // 分隔符错位
		"018e5f20-zzzz-7000-8000-000000000000", // 段内非 hex
	}
	for _, s := range bad {
		if _, err := Parse(s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Parse(%q) 应报 ErrInvalid，实得 %v", s, err)
		}
	}
}

func TestMustParsePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatalf("非法串 MustParse 应 panic")
		}
	}()
	MustParse("not-a-uuid")
}

func TestTimeOfNonV7IsZero(t *testing.T) {
	u := MustParse("018e5f20-1234-4000-8000-000000000000") // version 4
	if !u.Time().IsZero() {
		t.Fatalf("非 v7 的 Time 应为零值时间，实得 %v", u.Time())
	}
}

func TestIsZero(t *testing.T) {
	if !(UUID{}).IsZero() {
		t.Fatalf("全零 UUID 应判零值")
	}
}
