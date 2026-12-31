package contract

import (
	pkgrepo "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	"github.com/aei/aei/internal/platform/errors"
)

// ---------- 引用与版本 ----------
//
// 版本判据**不重新实现**：C11 已经有一套（`ParseRef` / `CompareVersion` /
// `IsValidVersion`），本组件直接复用。
// 再写一份的后果是"版本号比较"在两个组件里出现两套口径——
// 而 409-003 的判据恰恰依赖"谁更新"这个比较结果一致。

// PackageKey 取包的不带版本键（`domain/name`）。
//
// 热加载以**包**为单位替换，键里不能带版本：
// 带版本的话 `2.1` 与 `2.2` 会变成两个各自生效的包，
// "当前生效版本"这件事就没有唯一的落点了。
func PackageKey(ref string) (string, error) {
	p, err := pkgrepo.ParseRef(ref)
	if err != nil {
		return "", err
	}
	return p.Domain + "/" + p.Name, nil
}

// CanonicalRef 规范化引用为 `domain/name@version`。
//
// 版本为空或 `latest` 时省略 `@` 之后的部分：
// 规范化的用途是当**键与展示**，"取最新版"不是一个确定的版本，
// 写进键里会让"这一版是哪一版"丢失。
func CanonicalRef(ref string) (string, error) {
	p, err := pkgrepo.ParseRef(ref)
	if err != nil {
		return "", err
	}
	if p.Version == "" || p.Version == pkgrepo.VersionLatest {
		return p.Domain + "/" + p.Name, nil
	}
	return p.String(), nil
}

// CanonicalVersioned 规范化为**必须带版本**的引用。
//
// 供条目 ID 与定位使用：条目属于某个确定版本，
// 没有版本就无法回指（见 `Entry.ID` 的注释）。
func CanonicalVersioned(ref, version string) (string, error) {
	p, err := pkgrepo.ParseRef(ref)
	if err != nil {
		return "", err
	}
	if version != "" {
		p.Version = version
	}
	if p.Version == "" || p.Version == pkgrepo.VersionLatest {
		return "", errors.Wrap(ErrInvalid.Code,
			"条目定位需要确定版本，当前为："+ref, nil)
	}
	return p.String(), nil
}

// IsValidVersion 版本号校验（复用 C11 的判据）。
func IsValidVersion(v string) bool { return pkgrepo.IsValidVersion(v) }

// CompareVersion 版本比较：a>b 返回 1，a==b 返回 0，a<b 返回 -1。
func CompareVersion(a, b string) int { return pkgrepo.CompareVersion(a, b) }

// SameVersion 两个版本号是否等价。
func SameVersion(a, b string) bool { return CompareVersion(a, b) == 0 }

// IsDowngrade 从 from 换到 to 是否为**降级**（to 更旧）。
//
// 两边任一为空时不算降级：空版本表示"还不知道是哪一版"
// （通常是首次加载），此时没有"更旧"可言。
func IsDowngrade(from, to string) bool {
	if from == "" || to == "" {
		return false
	}
	return CompareVersion(to, from) < 0
}
