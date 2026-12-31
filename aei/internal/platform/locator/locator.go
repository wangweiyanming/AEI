// Package locator 实现 5.14「组件接口契约规范」冻结的来源定位结构。
//
// 全局约定原文：
//
//	凡输出需要指出"结论来自哪里"的组件，统一用
//	  locator{ source_ref*, char_range?{start,end}, page?, timestamp?, bbox?{x,y,w,h}, confidence? }
//	source_ref* 必填且必须能回溯到 C25 的原始对象或 旧C43 的文档记录；
//	**各组件不得自定义定位结构**（C03 / C11 / 旧C22 / 旧C42 曾各写一套，已统一）
//
// 本包放在平台层，是因为它是被所有层共享的纯数据类型，不含任何组件逻辑；
// 任何组件包都可直接引用，不构成编译期反向依赖。
package locator

import (
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
)

// Domain 用于定位结构自身的校验错误码域。
const Domain = "LOC"

var (
	// ErrMissingSourceRef source_ref 缺失——契约规定必填。
	ErrMissingSourceRef = errors.New(errors.NewCode(Domain, errors.BadRequest, 1), "locator 缺少 source_ref")
	// ErrBadRange char_range 非法（负數或 start > end）。
	ErrBadRange = errors.New(errors.NewCode(Domain, errors.BadRequest, 2), "char_range 非法")
	// ErrBadConfidence confidence 越界（应在 0—1）。
	ErrBadConfidence = errors.New(errors.NewCode(Domain, errors.BadRequest, 3), "confidence 越界（0—1）")
)

// CharRange 字符区间，左闭右开。
type CharRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// BBox 页面/图像上的矩形区域，坐标为归一化的 0—1 比例。
type BBox struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// Locator 来源定位。带 * 的字段必填（source_ref）。
type Locator struct {
	// SourceRef 必填：必须能回溯到 C25 的原始对象（如 obj://bucket/key）
	// 或 旧C43 的文档记录（如 doc://<doc_id>）。
	SourceRef  string     `json:"source_ref"`
	CharRange  *CharRange `json:"char_range,omitempty"`
	Page       *int       `json:"page,omitempty"`
	Timestamp  *time.Time `json:"timestamp,omitempty"`
	BBox       *BBox      `json:"bbox,omitempty"`
	Confidence *float64   `json:"confidence,omitempty"`
}

// Validate 校验必填项与取值范围。
func (l Locator) Validate() error {
	if strings.TrimSpace(l.SourceRef) == "" {
		return ErrMissingSourceRef
	}
	if l.CharRange != nil {
		if l.CharRange.Start < 0 || l.CharRange.End < l.CharRange.Start {
			return ErrBadRange
		}
	}
	if l.Confidence != nil && (*l.Confidence < 0 || *l.Confidence > 1) {
		return ErrBadConfidence
	}
	return nil
}

// String 输出便于日志与审计的稳定表示。
func (l Locator) String() string {
	var b strings.Builder
	b.WriteString(l.SourceRef)
	if l.Page != nil {
		b.WriteString("#p" + itoa(*l.Page))
	}
	if l.CharRange != nil {
		b.WriteString("#c" + itoa(l.CharRange.Start) + "-" + itoa(l.CharRange.End))
	}
	return b.String()
}

// Ref 是决策链事件中的引用项：来源 + 定位。
type Ref struct {
	Source  string  `json:"source"`
	Locator Locator `json:"locator"`
}

// Validate 校验引用项。
func (r Ref) Validate() error {
	if strings.TrimSpace(r.Source) == "" {
		return errors.New(errors.NewCode(Domain, errors.BadRequest, 4), "ref 缺少 source")
	}
	return r.Locator.Validate()
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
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
