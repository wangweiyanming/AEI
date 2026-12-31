// Package repo 是 C11 专业技能包仓库的默认实现（三态存储 + 版本管理）。
//
// 契约的几条硬语义在本实现中逐条落地：
//  1. **本地模式不可写 → 明确报错 PKG-403-002**，绝不退回系统存储
//     （退回系统存储就等于把用户不想上传的包传走了）
//  2. **本地/私有模式绝不产生任何上传行为**——上传只在系统模式下发生；
//     一旦有代码路径在非系统模式下触达上传，计数 `upload_blocked` 并告警。
//     因此**该指标在本地模式下恒为 0**，可直接拿来做验收
//  3. **混合模式冲突时优先本地**——本地命中即返回，本地没有才回落系统库
//  4. **发布不重试**（靠幂等键去重），读取重试 2 次
//  5. 回滚是 append-only：只把"当前生效版本"指针指回历史版本，不删除任何版本
//
// 与 C04 的衔接：**本包不得依赖 C04**。
// 提示词通过 `Package.Prompts` 暴露，由装配层适配为 C04 的 Template。
package repo

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// Service 专业技能包仓库实现。
type Service struct {
	mu sync.Mutex

	system  pkg.SystemStore
	local   pkg.LocalStore
	object  pkg.ObjectStore
	alerter pkg.Alerter

	reg           metrics.Registry
	fetchTot      metrics.Counter
	publishTot    metrics.Counter
	uploadBlocked metrics.Counter

	// idem 幂等键 → 已发布结果（发布不重试，靠幂等键去重）。
	idem map[string]pkg.Version

	// lastFail 最近一次失败原因，供健康态回带。
	lastFail string
}

// Option 配置仓库。
type Option func(*Service)

// WithRegistry 注入指标注册中心。
func WithRegistry(r metrics.Registry) Option { return func(s *Service) { s.reg = r } }

// WithSystemStore 注入系统库（C23/C25 侧，可读可写）。
func WithSystemStore(v pkg.SystemStore) Option { return func(s *Service) { s.system = v } }

// WithLocalStore 注入本地库（**只读**）。
func WithLocalStore(v pkg.LocalStore) Option { return func(s *Service) { s.local = v } }

// WithObjectStore 注入对象存储（C25 侧，仅系统模式使用）。
func WithObjectStore(v pkg.ObjectStore) Option { return func(s *Service) { s.object = v } }

// WithAlerter 注入告警端口。
func WithAlerter(v pkg.Alerter) Option { return func(s *Service) { s.alerter = v } }

// New 构造仓库。
func New(opts ...Option) *Service {
	s := &Service{idem: map[string]pkg.Version{}}
	for _, o := range opts {
		o(s)
	}
	if s.reg == nil {
		s.reg = metrics.NewMem()
	}
	s.fetchTot = s.reg.Counter(pkg.MetricFetchTotal)
	s.publishTot = s.reg.Counter(pkg.MetricPublishTotal)
	s.uploadBlocked = s.reg.Counter(pkg.MetricUploadBlockedTotal)
	return s
}

// Fetch 按引用与模式取包。
func (s *Service) Fetch(ctx context.Context, refStr string, mode pkg.StorageMode) (pkg.Package, error) {
	if !pkg.IsValidMode(mode) {
		return pkg.Package{}, s.failed(errors.Wrap(pkg.ErrBadInput.Code,
			"mode 非法："+string(mode), nil))
	}
	ref, err := pkg.ParseRef(refStr)
	if err != nil {
		return pkg.Package{}, s.failed(err)
	}
	s.fetchTot.Inc()

	switch mode {
	case pkg.ModeLocal:
		p, ferr := s.loadLocal(ctx, ref)
		if ferr != nil {
			return pkg.Package{}, s.failed(ferr)
		}
		p.Source = pkg.ModeLocal
		return s.checkVersion(ref, p)
	case pkg.ModeSystem:
		p, ferr := s.loadSystem(ctx, ref)
		if ferr != nil {
			return pkg.Package{}, s.failed(ferr)
		}
		p.Source = pkg.ModeSystem
		return s.checkVersion(ref, p)
	default: // hybrid：**本地优先**
		if s.local != nil {
			if p, lerr := s.loadLocal(ctx, ref); lerr == nil {
				p.Source = pkg.ModeLocal
				return s.checkVersion(ref, p)
			}
		}
		if s.system != nil {
			if p, serr := s.loadSystem(ctx, ref); serr == nil {
				p.Source = pkg.ModeSystem
				return s.checkVersion(ref, p)
			}
		}
		return pkg.Package{}, s.failed(errors.Wrap(pkg.ErrNotFound.Code,
			"包不存在："+ref.String(), nil))
	}
}

// Publish 发布新版本——**不重试**，靠幂等键去重。
func (s *Service) Publish(ctx context.Context, req pkg.PublishRequest) (pkg.Version, error) {
	if !pkg.IsValidMode(req.Mode) {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrBadInput.Code,
			"mode 非法："+string(req.Mode), nil))
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrBadInput.Code,
			"发布必须带 idempotency_key（发布不重试，靠幂等键去重）", nil))
	}
	// 幂等：同一 key 重复提交直接返回首次结果，绝不发两遍。
	if v, ok := s.idemHit(req.IdempotencyKey); ok {
		return v, nil
	}
	if verr := req.Package.Validate(); verr != nil {
		return pkg.Version{}, s.failed(verr)
	}
	if !req.Mode.Writable() {
		// **本地模式不可写 → 明确报错，绝不退回系统存储**。
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrLocalReadOnly.Code,
			"本地模式禁止写入：不得退回系统存储", nil))
	}
	s.mu.Lock()
	sys := s.system
	s.mu.Unlock()
	if sys == nil {
		s.alert(ctx, "error", "系统库未装配，发布被阻断")
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrLocalReadOnly.Code,
			"系统库未装配，发布被阻断（不降级）", nil))
	}

	p := req.Package
	ref := pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version}
	bare := pkg.PackageRef{Domain: p.Domain, Name: p.Name}

	versions, verr := sys.Versions(ctx, bare)
	if verr != nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrNotFound.Code,
			"无法读取版本清单："+bare.String(), verr))
	}
	for _, v := range versions {
		if v == p.Version {
			return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrVersionConflict.Code,
				"版本已存在："+p.Version, nil))
		}
	}
	previous := currentVersion(versions)
	if previous != "" && pkg.CompareVersion(p.Version, previous) <= 0 {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrVersionConflict.Code,
			"版本号必须递增：当前 "+previous+"，待发布 "+p.Version, nil))
	}

	if serr := sys.Save(ctx, p); serr != nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrVersionConflict.Code,
			"写入包失败（未产生任何版本变更）", serr))
	}
	if cerr := sys.SetCurrent(ctx, bare, p.Version); cerr != nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrVersionConflict.Code,
			"切换当前生效版本失败", cerr))
	}

	// 归档上传：**只有系统模式才可能发生**。
	s.uploadArchive(ctx, req.Mode, p)

	s.publishTot.Inc()
	s.setLastFail("")
	v := pkg.Version{Ref: ref, Version: p.Version, Previous: previous, CreatedAt: time.Now()}
	s.remember(req.IdempotencyKey, v)
	return v, nil
}

// List 列出可用包；混合模式下本地条目优先（同名以本地为准）。
func (s *Service) List(ctx context.Context, mode pkg.StorageMode, domain string) ([]pkg.PackageMeta, error) {
	if !pkg.IsValidMode(mode) {
		return nil, s.failed(errors.Wrap(pkg.ErrBadInput.Code, "mode 非法："+string(mode), nil))
	}
	s.mu.Lock()
	sys, loc := s.system, s.local
	s.mu.Unlock()

	out := make([]pkg.PackageMeta, 0)
	seen := map[string]bool{}
	add := func(items []pkg.PackageMeta) {
		for _, it := range items {
			if domain != "" && it.Domain != domain {
				continue
			}
			key := it.Domain + "/" + it.Name
			if seen[key] {
				continue // **混合模式冲突时优先本地**：本地先加，系统同名的不再覆盖
			}
			seen[key] = true
			out = append(out, it)
		}
	}
	if (mode == pkg.ModeLocal || mode == pkg.ModeHybrid) && loc != nil {
		if items, err := loc.List(ctx, domain); err == nil {
			add(items)
		}
	}
	if (mode == pkg.ModeSystem || mode == pkg.ModeHybrid) && sys != nil {
		if items, err := sys.List(ctx, domain); err == nil {
			add(items)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Domain != out[j].Domain {
			return out[i].Domain < out[j].Domain
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Rollback 把当前生效版本指回历史版本——**append-only，不删除任何版本**。
func (s *Service) Rollback(ctx context.Context, refStr string, version string, mode pkg.StorageMode) (pkg.Version, error) {
	if !pkg.IsValidMode(mode) {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrBadInput.Code, "mode 非法："+string(mode), nil))
	}
	if strings.TrimSpace(version) == "" || version == pkg.VersionLatest {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrBadInput.Code,
			"回滚必须指定确定版本，不得为 latest", nil))
	}
	ref, err := pkg.ParseRef(refStr)
	if err != nil {
		return pkg.Version{}, s.failed(err)
	}
	if !mode.Writable() {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrLocalReadOnly.Code,
			"本地模式禁止写入（回滚也是写操作）", nil))
	}
	s.mu.Lock()
	sys := s.system
	s.mu.Unlock()
	if sys == nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrLocalReadOnly.Code,
			"系统库未装配，回滚被阻断", nil))
	}
	bare := pkg.PackageRef{Domain: ref.Domain, Name: ref.Name}
	versions, verr := sys.Versions(ctx, bare)
	if verr != nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrNotFound.Code, "无法读取版本清单", verr))
	}
	found := false
	for _, v := range versions {
		if v == version {
			found = true
		}
	}
	if !found {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrNotFound.Code,
			"目标版本不存在，无法回滚："+version, nil))
	}
	previous := currentVersion(versions)
	if cerr := sys.SetCurrent(ctx, bare, version); cerr != nil {
		return pkg.Version{}, s.failed(errors.Wrap(pkg.ErrVersionConflict.Code,
			"回滚失败", cerr))
	}
	s.setLastFail("")
	return pkg.Version{
		Ref:       pkg.PackageRef{Domain: ref.Domain, Name: ref.Name, Version: version},
		Version:   version,
		Previous:  previous,
		CreatedAt: time.Now(),
	}, nil
}

// Health 三态健康检查。
func (s *Service) Health() health.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	checks := []health.Check{{
		Name: "stores",
		Status: func() health.Status {
			if s.system == nil && s.local == nil {
				return health.Down
			}
			if s.system == nil || s.local == nil {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			switch {
			case s.system == nil && s.local == nil:
				return "系统库与本地库均未装配：无法取包"
			case s.system == nil:
				return "系统库未装配：只能读本地包，发布与回滚不可用"
			case s.local == nil:
				return "本地库未装配：本地模式与混合模式不可用"
			}
			return "系统库与本地库均已装配"
		}(),
	}}
	blocked := 0.0
	if s.uploadBlocked != nil {
		blocked = s.uploadBlocked.Value()
	}
	checks = append(checks, health.Check{
		Name: "upload_blocked",
		Status: func() health.Status {
			if blocked > 0 {
				return health.Degraded // 出现"本不该发生的上传阻断"，必须排查
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if blocked > 0 {
				return "出现 " + ftostr(blocked) + " 次上传阻断（本地/私有模式下必须恒为 0）"
			}
			return "本地/私有模式下无任何上传行为"
		}(),
	})
	checks = append(checks, health.Check{
		Name: "last_op",
		Status: func() health.Status {
			if s.lastFail != "" {
				return health.Degraded
			}
			return health.Healthy
		}(),
		Detail: func() string {
			if s.lastFail != "" {
				return "最近一次失败：" + s.lastFail
			}
			return "无失败"
		}(),
	})
	return health.Aggregate(pkg.Component, checks...)
}

// ---------- 内部实现 ----------

// checkVersion 请求指定了版本就必须拿到那个版本——拿错版本等于给了错的判断依据。
func (s *Service) checkVersion(ref pkg.PackageRef, p pkg.Package) (pkg.Package, error) {
	if ref.Specified() && p.Version != ref.Version {
		return pkg.Package{}, errors.Wrap(pkg.ErrNotFound.Code,
			"版本不存在：请求 "+ref.Version+"，实际取到 "+p.Version, nil)
	}
	if p.Ref.Domain == "" || p.Ref.Name == "" {
		p.Ref = pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version}
	}
	return p, nil
}

// loadLocal 本地读取：失败重试 2 次（契约：读取重试 2 次）。
func (s *Service) loadLocal(ctx context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	s.mu.Lock()
	loc := s.local
	s.mu.Unlock()
	if loc == nil {
		return pkg.Package{}, errors.Wrap(pkg.ErrNotFound.Code, "本地库未装配", nil)
	}
	var last error
	for i := 0; i <= pkg.MaxFetchRetries; i++ {
		p, err := loc.Load(ctx, ref)
		if err == nil {
			return p, nil
		}
		last = err
	}
	return pkg.Package{}, errors.Wrap(pkg.ErrNotFound.Code,
		"本地库取包失败："+ref.String(), last)
}

// loadSystem 系统库读取：同样重试 2 次。
func (s *Service) loadSystem(ctx context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	s.mu.Lock()
	sys := s.system
	s.mu.Unlock()
	if sys == nil {
		return pkg.Package{}, errors.Wrap(pkg.ErrNotFound.Code, "系统库未装配", nil)
	}
	var last error
	for i := 0; i <= pkg.MaxFetchRetries; i++ {
		p, err := sys.Load(ctx, ref)
		if err == nil {
			return p, nil
		}
		last = err
	}
	return pkg.Package{}, errors.Wrap(pkg.ErrNotFound.Code,
		"系统库取包失败："+ref.String(), last)
}

// uploadArchive 归档上传——**本地/私有模式绝不得上传**。
//
// 正常路径下 Publish 已在入口拦掉非系统模式，因此本地模式下
// `aei_pkg_upload_blocked_total` 恒为 0；一旦它不为 0，说明有代码绕过拦截，必须排查。
func (s *Service) uploadArchive(ctx context.Context, mode pkg.StorageMode, p pkg.Package) {
	if mode != pkg.ModeSystem {
		s.uploadBlocked.Inc()
		s.alert(ctx, "error", "本地或私有模式下出现上传请求，已阻断："+p.Domain+"/"+p.Name)
		return
	}
	s.mu.Lock()
	obj := s.object
	s.mu.Unlock()
	if obj == nil {
		return // 未装配对象存储：归档是可选动作，不阻断发布
	}
	data, err := json.Marshal(p)
	if err != nil {
		s.alert(ctx, "warn", "包归档序列化失败："+err.Error())
		return
	}
	key := "expertise/" + p.Domain + "/" + p.Name + "@" + p.Version + ".json"
	if _, err := obj.Upload(ctx, key, data); err != nil {
		// 包已在系统库落盘，归档失败只告警，不影响本次发布结果。
		s.alert(ctx, "warn", "包归档上传失败："+err.Error())
	}
}

func (s *Service) alert(ctx context.Context, level, msg string) {
	s.mu.Lock()
	a := s.alerter
	s.mu.Unlock()
	if a != nil {
		a.Alert(ctx, level, msg)
	}
}

func (s *Service) failed(err error) error {
	if err != nil {
		s.setLastFail(err.Error())
	}
	return err
}

func (s *Service) setLastFail(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFail = reason
}

func (s *Service) idemHit(key string) (pkg.Version, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.idem[key]
	return v, ok
}

func (s *Service) remember(key string, v pkg.Version) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idem[key] = v
}

// currentVersion 版本清单里的最新版本（清单按升序给出）。
func currentVersion(versions []string) string {
	if len(versions) == 0 {
		return ""
	}
	return versions[len(versions)-1]
}

func ftostr(v float64) string {
	if v == float64(int(v)) {
		return itoa(int(v))
	}
	return itoa(int(v)) + "." + itoa(int((v-float64(int(v)))*1000+0.5))
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
