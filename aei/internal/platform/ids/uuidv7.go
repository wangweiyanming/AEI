// Package ids 提供 UUIDv7（RFC 9562）的生成与解析。
//
// 契约卡中大量标识（RecordID / trace_id / run_id / tenant_id / dispatch_id …）
// 要求"时间有序且全局唯一"，UUIDv7 同时满足这两点：
// 高 48 位为 Unix 毫秒时间戳，因此索引友好；低 74 位为随机数。
package ids

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// UUID 是 16 字节的 UUID。
type UUID [16]byte

// ErrInvalid 表示 UUID 字符串格式不合法。
var ErrInvalid = errors.New("ids: 非法 UUID 字符串")

// NewV7 生成一个 UUIDv7。
func NewV7() UUID { return NewV7FromTime(time.Now(), rand.Reader) }

// NewV7FromTime 用指定时间与随机源生成 UUIDv7，便于测试确定性重放。
func NewV7FromTime(t time.Time, rnd io.Reader) UUID {
	if rnd == nil {
		rnd = rand.Reader
	}
	var u UUID
	ms := uint64(t.UTC().UnixMilli())
	u[0] = byte(ms >> 40)
	u[1] = byte(ms >> 32)
	u[2] = byte(ms >> 24)
	u[3] = byte(ms >> 16)
	u[4] = byte(ms >> 8)
	u[5] = byte(ms)

	var tail [10]byte
	if _, err := io.ReadFull(rnd, tail[:]); err != nil {
		panic("ids: 随机数不可用：" + err.Error())
	}
	copy(u[6:], tail[:])

	u[6] = (u[6] & 0x0f) | 0x70 // version 7
	u[8] = (u[8] & 0x3f) | 0x80 // variant 10xx (RFC 4122)
	return u
}

// String 返回标准 8-4-4-4-12 形式。
func (u UUID) String() string {
	var buf [36]byte
	dst := buf[:]
	hex.Encode(dst[0:8], u[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], u[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], u[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], u[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], u[10:16])
	return string(buf[:])
}

// Parse 解析 UUID 字符串。
func Parse(s string) (UUID, error) {
	var u UUID
	switch len(s) {
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return u, fmt.Errorf("%w: %q", ErrInvalid, s)
		}
		b := make([]byte, 0, 16)
		for _, seg := range []string{s[0:8], s[9:13], s[14:18], s[19:23], s[24:36]} {
			d, err := hex.DecodeString(seg)
			if err != nil {
				return u, fmt.Errorf("%w: %q", ErrInvalid, s)
			}
			b = append(b, d...)
		}
		copy(u[:], b)
	case 32:
		d, err := hex.DecodeString(s)
		if err != nil {
			return u, fmt.Errorf("%w: %q", ErrInvalid, s)
		}
		copy(u[:], d)
	default:
		return u, fmt.Errorf("%w: %q", ErrInvalid, s)
	}
	return u, nil
}

// MustParse 解析，失败 panic——仅用于编译期常量。
func MustParse(s string) UUID {
	u, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

// Version 返回 UUID 版本号。
func (u UUID) Version() int { return int(u[6] >> 4) }

// Time 还原 UUIDv7 内嵌的时间戳；非 v7 返回零值时间。
func (u UUID) Time() time.Time {
	if u.Version() != 7 {
		return time.Time{}
	}
	ms := uint64(u[0])<<40 | uint64(u[1])<<32 | uint64(u[2])<<24 |
		uint64(u[3])<<16 | uint64(u[4])<<8 | uint64(u[5])
	return time.UnixMilli(int64(ms)).UTC()
}

// IsZero 报告是否为全零 UUID。
func (u UUID) IsZero() bool { return u == UUID{} }
