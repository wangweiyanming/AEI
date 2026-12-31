package installer

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// 可走连续迁移升级的最低发行版本：**1.0.0 起**（本项目的首个公开版本）。
//
// 1.0 之前的内部历史版本，其目录形态与当前迁移序列不连续：
// 直接跑一遍 Migrate 会造出「一部分新表、一部分旧列」的库，而升级报告
// 每一步都是 ok——`aei upgrade` 返回 0，机器却在第一次写入时才炸。
// 这条闸把拒绝落在任何写入之前。
//
// 不用字符串比大小：`"0.9"` 与 `"0.10"` 按字典序比较会给出错误顺序。
const (
	minUpgradableMajor = 1
	minUpgradableMinor = 0
	floorVersion       = "1.0.0"
)

// releaseVer 是解析后的发行版本（只留 major/minor/patch 三段数字）。
type releaseVer struct{ major, minor, patch int }

// parseRelease 解析 "1.0.0" / "1.0" / "v1.0.0" / "1.1.0-rc1"。
//
// 构建元数据与预发布后缀在第一段数字之后截掉；每一段只认**前导数字**，
// 任一段没有数字即判为不可信。不可信不按「新版本」放行——
// 读不懂的版本号与旧版本号一样，都必须拒绝（fail-closed）。
func parseRelease(s string) (releaseVer, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return releaseVer{}, false
	}
	nums := [3]int{}
	for i, p := range parts {
		j := 0
		for j < len(p) && p[j] >= '0' && p[j] <= '9' {
			j++
		}
		if j == 0 {
			return releaseVer{}, false
		}
		n, err := strconv.Atoi(p[:j])
		if err != nil {
			return releaseVer{}, false
		}
		nums[i] = n
	}
	return releaseVer{major: nums[0], minor: nums[1], patch: nums[2]}, true
}

// belowFloor 判该版本是否低于首个公开版本（1.0 之前）。
func (v releaseVer) belowFloor() bool {
	if v.major != minUpgradableMajor {
		return v.major < minUpgradableMajor
	}
	return v.minor < minUpgradableMinor
}

func (v releaseVer) String() string {
	return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) + "." + strconv.Itoa(v.patch)
}

// legacyRejection 造一条跨代拒绝（**带可执行的重装指引**）。
//
// detail 里点名「哪一处证据、读到什么、地板是什么」：只回一句
// 「不支持升级」会让运维去猜是版本问题、目录问题还是环境问题。
func legacyRejection(reason, evidence, raw string) error {
	return contract.ErrUpgradeRequiresReinstall.Clone().
		WithDetail("reason", reason).
		WithDetail("evidence", evidence).
		WithDetail("current_version", strings.TrimSpace(raw)).
		WithDetail("floor_version", floorVersion).
		WithDetail("advice", "先导出数据（BundleExport），再用新安装包 aei init 重装后导入；不要对 1.0 之前的实例直接跑 aei upgrade")
}

// requireUpgradableGeneration 在**任何写入之前**判代际。
//
// 两处证据，任一显旧即拒绝：
//   - 安装台账 `Record.Version`（权威记录，跨进程可见）
//   - `<data_dir>/version` 标记（升级时写下的现场事实）
//
// 为什么两处都要：旧工具、手工改台账、跨目录拷贝都会让二者不同步。
// 只信一处，把旧实例判成新代的代价是「半新半旧的库」；
// 取更保守的一侧，代价只是多一次重装。
// 标记文件**读不了**与「标记不存在」分开：前者是证据不可信，必须拒；
// 后者是 1.0+ 首次升级的正常形态（install 不写 version 文件）。
func (s *Service) requireUpgradableGeneration(ctx context.Context, rec contract.Record, up contract.UpgradeRequest) error {
	// 目标版本同样要能解析、且不低于地板：不允许把实例降到跨代版本。
	tv, ok := parseRelease(up.TargetVersion)
	if !ok {
		return contract.ErrBadTarget.
			WithDetail("field", "target_version").
			WithDetail("why", "目标版本不是可解析的发行版本号，拒绝在无法判代际的情况下升级")
	}
	if tv.belowFloor() {
		return legacyRejection("target-below-floor", "target_version", up.TargetVersion)
	}

	type evidence struct{ source, raw string }
	evs := []evidence{{"install_records", rec.Version}}

	verPath := filepath.Join(up.DataDir, versionFile)
	_, exists, statErr := s.storage.Stat(ctx, verPath)
	if statErr != nil {
		return legacyRejection("version-marker-unreadable", "version 标记", statErr.Error())
	}
	if exists {
		b, err := s.storage.ReadFile(ctx, verPath)
		if err != nil {
			return legacyRejection("version-marker-unreadable", "version 标记", err.Error())
		}
		evs = append(evs, evidence{"version 标记", strings.TrimSpace(string(b))})
	}

	for _, e := range evs {
		v, ok := parseRelease(e.raw)
		if !ok {
			return legacyRejection("version-unparsable", e.source, e.raw)
		}
		if v.belowFloor() {
			return legacyRejection("legacy-version", e.source, e.raw)
		}
	}
	return nil
}
