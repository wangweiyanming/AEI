package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/aei/aei/internal/platform/canonical"
)

// Validate 校验用例集是否可用；非法即 EVA-400-001 的判据。
//
// 为什么在**契约层**校验而不是留给实现：用例集合法性是本组件唯一的输入契约，
// 放实现里会让"什么样的 evaluation 算配置好了"随实现漂移。
func (s Suite) Validate() error {
	if strings.TrimSpace(s.Ref) == "" {
		return fmt.Errorf("用例集缺少 ref")
	}
	if len(s.Cases) == 0 {
		return fmt.Errorf("用例集 %q 没有任何用例", s.Ref)
	}
	if len(s.Cases) > MaxCases {
		return fmt.Errorf("用例集 %q 的用例数 %d 超过上限 %d", s.Ref, len(s.Cases), MaxCases)
	}
	seen := map[string]bool{}
	for i, c := range s.Cases {
		if strings.TrimSpace(c.Expected) == "" {
			return fmt.Errorf("用例集 %q 的第 %d 条用例缺少 expected", s.Ref, i+1)
		}
		if c.ID == "" {
			continue // 由实现补默认 ID
		}
		if seen[c.ID] {
			return fmt.Errorf("用例集 %q 的用例 ID %q 重复", s.Ref, c.ID)
		}
		seen[c.ID] = true
	}
	if s.MinAccuracy < 0 || s.MinAccuracy > 1 {
		return fmt.Errorf("用例集 %q 的 min_accuracy %v 必须落在 [0,1]", s.Ref, s.MinAccuracy)
	}
	return nil
}

// Normalize 补齐用例 ID 并返回规范化后的副本（不改原值）。
//
// ID 为空的用例在报告里会全部显示为 "case-N"——**报告必须指得出是哪一条**，
// 否则专家拿着"命中率下降"的结论无从下手。
func (s Suite) Normalize() Suite {
	out := s
	out.Cases = make([]Case, len(s.Cases))
	for i, c := range s.Cases {
		out.Cases[i] = c
		if strings.TrimSpace(c.ID) == "" {
			out.Cases[i].ID = "case-" + itoa(i+1)
		}
	}
	return out
}

// Checksum 用例集指纹：规范化 JSON 的 SHA-256。
//
// 走 `canonical` 而不是 `json.Marshal`，是因为后者对 map 的键顺序不稳定——
// 同一份用例集在不同进程里算出不同指纹，"是否同一批用例"就判不出来了。
func (s Suite) Checksum() string {
	b, err := canonical.Bytes(s)
	if err != nil {
		// canonical 只对不可序列化的值报错（如 chan / func）。
		// 走到这里说明调用方塞了不该塞的东西，用空串标记"指纹不可得"，
		// 而不是 panic——评估路径不该因为一个元信息把整个沉淀流程带崩。
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// itoa 最小整型转字符串（与实现同层用同一份口径，避免为一件小事引入 strconv 依赖）。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
