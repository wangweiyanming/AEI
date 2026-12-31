// Package canonical 提供确定性序列化，是配置指纹与签名验签的共同底座。
//
// 依据契约卡：
//   - 旧C38 配置版本与回滚管理器：指纹算法 = 规范化配置 + SHA-256，算法冻结，变更须仍可查询旧指纹
//   - 旧C36 签发留痕器：签名算法与规范化序列化格式（canonical JSON / CBOR）冻结，算法变更须仍能验旧签
//
// 规范化规则（冻结）：
//  1. 对象键按 Unicode 码点升序排列，与结构体字段声明顺序无关
//  2. 不使用任何可选空白
//  3. 数字保持原始字面量（用 json.Number 承载，不做 float64 往返，避免精度漂移）
//  4. 字符串按 RFC 8785 的最小转义规则处理（仅 " \ 与控制字符转义）
//  5. 数组保序；null 序列化为 null
package canonical

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrUnsupported 表示出现了无法规范化的类型（如 chan、func）。
var ErrUnsupported = errors.New("canonical: 不支持的类型")

// Bytes 返回 v 的规范 JSON 表示。
func Bytes(v any) ([]byte, error) {
	nv, err := normalize(v)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := Encode(&buf, nv); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// String 返回 v 的规范 JSON 字符串；出错时返回空串。
func String(v any) string {
	b, err := Bytes(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// normalize 把任意值转为可规范化的中间表示：
// map[string]any / 结构体（经 JSON 往返）/ 切片 / 标量 / json.Number。
//
// 遇到无法序列化的值（func、chan 等）**必须返回错误，不得静默置空**——
// 静默置空会让配置指纹与签名摘要落到一份"看似合法"的空内容上，
// 直接破坏 旧C38 的可复现性与 旧C36 的验签可靠性。
func normalize(v any) (any, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case json.Number:
		return t, nil
	case string:
		return t, nil
	case bool:
		return t, nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			nv, err := normalize(val)
			if err != nil {
				return nil, fmt.Errorf("%w: 字段 %s：%v", ErrUnsupported, k, err)
			}
			out[k] = nv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			nv, err := normalize(val)
			if err != nil {
				return nil, fmt.Errorf("%w: 下标 %d：%v", ErrUnsupported, i, err)
			}
			out[i] = nv
		}
		return out, nil
	case []byte:
		return string(t), nil
	default:
		// 结构体、数值、指针等：经 JSON 往返转为通用表示（用 UseNumber 保数字字面量）。
		raw, err := json.Marshal(t)
		if err != nil {
			return nil, fmt.Errorf("%w: %T 不可序列化", ErrUnsupported, v)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var generic any
		if err := dec.Decode(&generic); err != nil {
			return nil, fmt.Errorf("%w: %T 反序列化失败", ErrUnsupported, v)
		}
		return normalize(generic)
	}
}

// Encode 把已规范化的值写入 w。
func Encode(w io.Writer, v any) error {
	switch t := v.(type) {
	case nil:
		_, err := io.WriteString(w, "null")
		return err
	case bool:
		var err error
		if t {
			_, err = io.WriteString(w, "true")
		} else {
			_, err = io.WriteString(w, "false")
		}
		return err
	case json.Number:
		if t.String() == "" {
			return fmt.Errorf("%w: 空数字", ErrUnsupported)
		}
		_, err := io.WriteString(w, t.String())
		return err
	case string:
		return writeString(w, t)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if _, err := io.WriteString(w, "{"); err != nil {
			return err
		}
		for i, k := range keys {
			if i > 0 {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			if err := writeString(w, k); err != nil {
				return err
			}
			if _, err := io.WriteString(w, ":"); err != nil {
				return err
			}
			if err := Encode(w, t[k]); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, "}")
		return err
	case []any:
		if _, err := io.WriteString(w, "["); err != nil {
			return err
		}
		for i, item := range t {
			if i > 0 {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			if err := Encode(w, item); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, "]")
		return err
	}
	return fmt.Errorf("%w: %T", ErrUnsupported, v)
}

// writeString 按最小转义规则输出字符串。
func writeString(w io.Writer, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: 非法 UTF-8", ErrUnsupported)
	}
	var buf bytes.Buffer
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				buf.WriteString(`\u` + strconv.FormatInt(int64(r), 16))
				continue
			}
			buf.WriteRune(r)
		}
	}
	buf.WriteByte('"')
	_, err := w.Write(buf.Bytes())
	return err
}

// Equal 判断两个值的规范表示是否一致——用于配置是否变更的比较，比指纹更直观。
func Equal(a, b any) bool {
	return strings.Compare(String(a), String(b)) == 0 && String(a) != ""
}
