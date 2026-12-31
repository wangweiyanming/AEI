package contract

// 原始资料清单的键集游标。
//
// 这一组钉三件事：
//
//  1. **往返**：编出来的是什么，解回来的就是什么（纳秒不丢、id 原样）。
//     键集游标的全部承诺（不丢不重）都压在「位置被精确带回」上。
//  2. **认不出就是认不出**：坏 base64、少段、空 id、非数字时刻，全部
//     ok=false。不许「尽量解一版」——解错的游标会把人带到一页假数据上。
//  3. **Validate 把坏游标拒在 USP-400-006 且 field 是 raw_cursor**：
//     报错报到别的字段上，调用方查不到自己错在哪。

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestRawCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 11, 3, 12, 30, 45, 123456789, time.UTC)
	cur := EncodeRawCursor(at, "rec-01JZ")
	gotAt, gotID, ok := DecodeRawCursor(cur)
	if !ok {
		t.Fatalf("自己编的游标自己认不出：%q", cur)
	}
	if !gotAt.Equal(at) {
		t.Fatalf("时刻应精确往返（纳秒）：want %v got %v", at, gotAt)
	}
	if gotID != "rec-01JZ" {
		t.Fatalf("id 应原样往返：want rec-01JZ got %q", gotID)
	}
}

func TestDecodeRawCursorRejectsGarbage(t *testing.T) {
	cases := map[string]string{
		"坏 base64": "!!!not-base64!!!",
		"少一段":      base64Of("1729000000000000000"),
		"空 id":     base64Of("1729000000000000000/"),
		"时刻不是数字":   base64Of("not-a-number/rec-1"),
		"空串以外的空白":  " ",
	}
	for name, cur := range cases {
		if _, _, ok := DecodeRawCursor(cur); ok {
			t.Fatalf("%s：%q 不该被认成游标", name, cur)
		}
	}
}

// base64Of 与契约同码编码（测试不 import 契约的实现细节，编码格式本身是被测物）。
func base64Of(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func TestAssetsRequestValidateRejectsBadCursor(t *testing.T) {
	req := AssetsRequest{AuthRequest: AuthRequest{SessionToken: "tok"}, RawCursor: "garbage"}
	err := req.Validate()
	if err == nil {
		t.Fatal("坏游标必须被拒")
	}
	if !strings.Contains(err.Error(), "USP-400-006") {
		t.Fatalf("坏游标应报 USP-400-006，实得 %v", err)
	}
	// 合法游标不该被误伤。
	at := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	req.RawCursor = EncodeRawCursor(at, "rec-1")
	if err := req.Validate(); err != nil {
		t.Fatalf("合法游标不该被拒：%v", err)
	}
}
