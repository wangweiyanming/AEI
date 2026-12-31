// Package bundle 是 **C29 多语言与本地化服务**的资源包实现。
//
// 依据 6.13.1：每个 locale 一个资源包目录，内含按域划分的 JSON 文件；
// 启动时载入并做结构校验，支持热重载（Reload）不重启生效。
//
// **新增一门语言不需要改任何 Go / TS 代码**——这条约定是本实现的硬约束：
// 语言清单来自 `manifest.json`，词条来自资源文件，二者都是数据。
// 任何"把语言写进 Go 常量"的做法都会让 6.13.4 的承诺作废。
//
// 三条降级语义（契约卡）：
//  1. 缺词→回退默认语言并留痕告警，**绝不返回空串或键名**
//  2. 语言包损坏→沿用上一版并告警，界面不得因此不可用
//  3. 存储与呈现分离——切换语言不改变任何已存储数据
package bundle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	// 内嵌时区数据库。**免 cgo 单二进制在 Windows 上读不到系统 tzdata**，
	// 没有这一行，Format 的 timezone 类别在该平台会直接失败。
	// 代价约 450KB，换来"任何平台行为一致"，值得。
	_ "time/tzdata"

	contract "github.com/aei/aei/internal/governance/localization/contract"
	"github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// localeBundle 是一门语言已加载的资源。
type localeBundle struct {
	code   string
	name   string
	status contract.Status
	// entries 是四个文案域合并后的词条索引（formats 不进索引）。
	entries map[string]Entry
	formats Formats
	version string
	loaded  time.Time
}

// Service 是 C29 的资源包实现。
//
// 全部状态在内存里，读多写少（重载是罕见操作），故用 RWMutex：
// 取词在界面渲染热路径上，不能让每次读都互斥。
type Service struct {
	mu       sync.RWMutex
	fsys     fs.FS
	manifest Manifest
	bundles  map[string]*localeBundle

	reg      metrics.Registry
	lookup   metrics.Counter
	fallback metrics.Counter
	version  metrics.Gauge
	missingN metrics.Gauge

	// missMu 单独保护 missing 集合。
	//
	// 为什么不用主锁：取词（T）走的是**读锁**，多个 goroutine 会同时进来；
	// 在读锁下写 map 是数据竞争。缺词记账是热路径上的小事，
	// 为它把整条取词路径升级成写锁会让界面渲染串行化——不值。
	// 用一把独立的短锁，取词路径的并发度不受影响。
	missMu  sync.Mutex
	missing map[string]bool
}

// Open 从资源根加载全部已登记语言包。
//
// 加载失败**整体返回错误**而不是"加载成功但少了几门语言"：
// 语言包是界面能说话的前提，半套语言包比没有更危险（界面一会儿中文一会儿英文，
// 看起来像没做完，实际上更糟——它掩盖了哪门语言真的坏了）。
func Open(fsys fs.FS, reg metrics.Registry) (*Service, error) {
	if reg == nil {
		reg = metrics.NewMem()
	}
	m, err := readManifest(fsys)
	if err != nil {
		return nil, errors.Wrap(contract.ErrBundleInvalid.Code, "语言包清单校验失败", err)
	}
	s := &Service{
		fsys:     fsys,
		manifest: m,
		bundles:  map[string]*localeBundle{},
		missing:  map[string]bool{},
		reg:      reg,
		lookup:   reg.Counter(contract.MetricLookupTotal),
		fallback: reg.Counter(contract.MetricFallbackTotal),
		version:  reg.Gauge(contract.MetricBundleVersion),
		missingN: reg.Gauge(contract.MetricMissingEntries),
	}
	s.version.Set(0)
	for _, code := range localeDirsSorted(m) {
		if _, err := s.loadLocale(code); err != nil {
			return nil, err
		}
	}
	s.version.Set(1)
	return s, nil
}

// loadLocale 加载单门语言；出错时把已加载的部分留在原处（不影响其他语言）。
func (s *Service) loadLocale(code string) (*localeBundle, error) {
	code = contract.NormalizeLocale(code)
	entries := map[string]Entry{}
	for _, d := range domains {
		got, err := readDomain(s.fsys, code, d)
		if err != nil {
			return nil, errors.Wrap(contract.ErrBundleInvalid.Code,
				"语言包 "+code+" 的 "+d+" 域校验失败", err)
		}
		for k, v := range got {
			if _, dup := entries[k]; dup {
				return nil, errors.New(contract.ErrBundleInvalid.Code,
					"语言包 "+code+" 的键 "+k+" 在多个域中重复")
			}
			entries[k] = v
		}
	}
	formats, err := readFormats(s.fsys, code)
	if err != nil {
		return nil, errors.Wrap(contract.ErrBundleInvalid.Code,
			"语言包 "+code+" 的 formats 校验失败", err)
	}
	var name string
	status := contract.StatusBeta
	for _, l := range s.manifest.Locales {
		if contract.NormalizeLocale(l.Code) == code {
			name = l.Name
			if strings.EqualFold(l.Status, string(contract.StatusActive)) {
				status = contract.StatusActive
			}
			break
		}
	}
	b := &localeBundle{
		code:    code,
		name:    name,
		status:  status,
		entries: entries,
		formats: formats,
		version: s.manifest.Version,
		loaded:  time.Now(),
	}
	s.bundles[code] = b
	return b, nil
}

// DefaultLocale 返回系统默认语言。
func (s *Service) DefaultLocale() string {
	return contract.NormalizeLocale(s.manifest.DefaultLocale)
}

// T 取词。
//
// 回退链：请求语言 → 请求 Fallback → 系统默认语言。
// 三段都没有 → **返回错误**而不是空串或键名（契约卡明令禁止后两者）。
func (s *Service) T(ctx context.Context, req contract.TRequest) (contract.TResult, error) {
	s.lookup.Inc()

	key := strings.TrimSpace(req.Key)
	if key == "" {
		return contract.TResult{}, errors.New(contract.ErrBadLocale.Code, "词条键不能为空")
	}
	if len(key) > contract.MaxKeyLength {
		return contract.TResult{}, errors.New(contract.ErrBadLocale.Code, "词条键超长")
	}
	if len(req.Args) > contract.MaxArgs {
		return contract.TResult{}, errors.New(contract.ErrBadLocale.Code, "args 个数超限")
	}

	want := contract.DefaultLocale
	if strings.TrimSpace(req.Locale) != "" {
		want = contract.NormalizeLocale(req.Locale)
		if !contract.ValidateLocale(want) {
			return contract.TResult{}, errors.New(contract.ErrBadLocale.Code,
				"locale 非法："+req.Locale)
		}
	}

	countVal, hasCount := float64(0), false
	if req.Args != nil {
		if v, ok := req.Args["count"]; ok {
			if f, ok := argAsFloat(v); ok {
				countVal, hasCount = f, true
			}
		}
	}
	rr := renderRequest{args: req.Args, countVal: countVal, hasCount: hasCount}

	s.mu.RLock()
	defer s.mu.RUnlock()

	chain := []string{want}
	if strings.TrimSpace(req.Fallback) != "" {
		fb := contract.NormalizeLocale(req.Fallback)
		if !contract.ValidateLocale(fb) {
			return contract.TResult{}, errors.New(contract.ErrBadLocale.Code,
				"fallback locale 非法："+req.Fallback)
		}
		chain = append(chain, fb)
	}
	def := s.DefaultLocale()
	chain = append(chain, def)

	seen := map[string]bool{}
	for _, loc := range chain {
		if seen[loc] {
			continue
		}
		seen[loc] = true
		b, ok := s.bundles[loc]
		if !ok {
			continue
		}
		e, ok := b.entries[key]
		if !ok {
			continue
		}
		rr.entry, rr.locale = e, loc
		text, err := render(rr)
		if err != nil {
			return contract.TResult{}, err
		}
		return contract.TResult{
			Text:         text,
			Locale:       loc,
			Hit:          loc == want,
			FallbackUsed: loc != want,
		}, nil
	}

	// 回退链全部落空：留痕（缺词计数），然后报错——绝不返回空串，也绝不返回键名。
	s.fallback.Inc()
	s.noteMissing(key)
	return contract.TResult{}, errors.New(contract.ErrBundleNotFound.Code,
		"词条不存在（已尝试回退链："+strings.Join(chain, " → ")+"）").WithDetail("key", key)
}

// noteMissing 记录一次缺词。
//
// 缺词是**要被看见并补上的债**，所以既要抬指标也要记键；
// 但记账本身不能反过来拖慢取词路径，故用独立的短锁且只做幂等写入。
func (s *Service) noteMissing(key string) {
	s.missMu.Lock()
	defer s.missMu.Unlock()
	if s.missing[key] {
		return
	}
	s.missing[key] = true
	s.missingN.Add(1)
}

// MissingKeys 返回运行期累计发现的缺词键（排序后），供运维与测试查看。
func (s *Service) MissingKeys() []string {
	s.missMu.Lock()
	defer s.missMu.Unlock()
	out := make([]string, 0, len(s.missing))
	for k := range s.missing {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Resolve 语言协商：用户偏好 > 租户默认 > Accept-Language > 系统默认。
//
// 每一级都先尝试匹配；匹配不上就落到下一级。
// 最后一级（系统默认）永远有效，因此 Resolve **不会返回错误**——
// 界面语言宁可不对，也不能没有。
func (s *Service) Resolve(ctx context.Context, req contract.ResolveRequest) (string, error) {
	s.mu.RLock()
	codes := make([]string, 0, len(s.bundles))
	for c := range s.bundles {
		codes = append(codes, c)
	}
	s.mu.RUnlock()
	sort.Strings(codes)

	candidates := []string{}
	// 1. 用户偏好
	if strings.TrimSpace(req.UserPref) != "" {
		candidates = append(candidates, req.UserPref)
	}
	// 2. 租户默认
	if strings.TrimSpace(req.TenantDefault) != "" {
		candidates = append(candidates, req.TenantDefault)
	}
	// 3. Accept-Language（按 q 降序）
	candidates = append(candidates, contract.ParseAcceptLanguage(req.AcceptLanguage)...)

	for _, c := range candidates {
		if got := contract.MatchLocale(c, codes); got != "" {
			return got, nil
		}
	}
	// 4. 系统默认
	return s.DefaultLocale(), nil
}

// ListLocales 列出已登记语言包。
//
// coverage 是**实测值**（该语言词条数 / 默认语言词条数），
// 而不是 manifest 里手写的数字——手写的数字会漂，实测的不会。
func (s *Service) ListLocales(ctx context.Context) ([]contract.LocaleMeta, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	base := 0
	if b, ok := s.bundles[s.DefaultLocale()]; ok {
		base = len(b.entries)
	}
	out := make([]contract.LocaleMeta, 0, len(s.bundles))
	for _, code := range sortedKeys(s.bundles) {
		b := s.bundles[code]
		cov := 1.0
		if base > 0 {
			cov = float64(len(b.entries)) / float64(base)
			if cov > 1 {
				cov = 1
			}
		}
		out = append(out, contract.LocaleMeta{
			Code:     b.code,
			Name:     b.name,
			Status:   b.status,
			Coverage: cov,
		})
	}
	// manifest 里登记了但没加载成功的语言也要出现在清单里（标 beta、覆盖度 0），
	// 否则"登记了却加载失败"会静悄悄消失——这正是要被看见的问题。
	for _, l := range s.manifest.Locales {
		code := contract.NormalizeLocale(l.Code)
		if _, ok := s.bundles[code]; ok {
			continue
		}
		out = append(out, contract.LocaleMeta{
			Code: code, Name: l.Name, Status: contract.StatusBeta, Coverage: 0,
		})
	}
	return out, nil
}

// Reload 热重载一门语言包。
//
// 两条硬规则：
//  1. checksum 不符 → I18N-422-002，且**沿用上一版**（界面不得因此不可用）；
//  2. 默认语言包不可被移除或降级为 beta（I18N-409-004）——
//     它是所有缺词的最终兜底，降级它就等于让缺词无处可退。
func (s *Service) Reload(ctx context.Context, req contract.ReloadRequest) (contract.BundleInfo, error) {
	ref := strings.TrimSpace(req.BundleRef)
	if ref == "" {
		return contract.BundleInfo{}, errors.New(contract.ErrBadLocale.Code, "bundle_ref 不能为空")
	}
	code := contract.NormalizeLocale(ref)
	if !contract.ValidateLocale(code) {
		return contract.BundleInfo{}, errors.New(contract.ErrBadLocale.Code, "bundle_ref 不是合法 BCP 47 标签："+ref)
	}
	if req.Checksum == "" {
		return contract.BundleInfo{}, errors.New(contract.ErrBundleInvalid.Code, "缺少 checksum")
	}

	// 先算实际 checksum 再动手——校验不通过时绝不碰已加载的版本。
	sum, err := BundleChecksum(s.fsys, code)
	if err != nil {
		return contract.BundleInfo{}, errors.Wrap(contract.ErrBundleInvalid.Code,
			"计算语言包 checksum 失败", err)
	}
	if !strings.EqualFold(sum, strings.TrimSpace(req.Checksum)) {
		return contract.BundleInfo{}, errors.New(contract.ErrBundleInvalid.Code,
			"checksum 不符，已沿用上一版语言包").
			WithDetail("expected", req.Checksum).WithDetail("actual", sum)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// 默认语言包不得移除或降级：manifest 里必须仍是 active。
	if code == s.DefaultLocale() {
		active := false
		for _, l := range s.manifest.Locales {
			if contract.NormalizeLocale(l.Code) == code &&
				strings.EqualFold(l.Status, string(contract.StatusActive)) {
				active = true
			}
		}
		if !active {
			return contract.BundleInfo{}, errors.New(contract.ErrDefaultLocked.Code,
				"默认语言包不可被移除或降级")
		}
	}

	reloadedManifest, mErr := readManifest(s.fsys)
	if mErr != nil {
		return contract.BundleInfo{}, errors.Wrap(contract.ErrBundleInvalid.Code,
			"重载时清单校验失败，已沿用上一版", mErr)
	}
	prev := s.manifest
	s.manifest = reloadedManifest
	b, err := s.loadLocale(code)
	if err != nil {
		s.manifest = prev // 回滚清单，保持与已加载内容一致
		return contract.BundleInfo{}, err
	}
	return contract.BundleInfo{
		Locale:  b.code,
		Version: b.version,
		Entries: len(b.entries),
		Missing: s.missingKeysLocked(code),
	}, nil
}

// missingKeysLocked 计算某语言相对默认语言缺了哪些键。
func (s *Service) missingKeysLocked(code string) []string {
	def, ok := s.bundles[s.DefaultLocale()]
	if !ok {
		return nil
	}
	cur, ok := s.bundles[code]
	if !ok {
		keys := make([]string, 0, len(def.entries))
		for k := range def.entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	var out []string
	for k := range def.entries {
		if _, ok := cur.entries[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// BundleChecksum 计算一门语言包的内容指纹。
//
// 口径：把该 locale 目录下**所有域文件按文件名字典序**拼接后取 SHA-256。
// 顺序必须固定，否则同一份内容在不同机器上算出不同指纹，checksum 校验就失去意义。
func BundleChecksum(fsys fs.FS, locale string) (string, error) {
	code := contract.NormalizeLocale(locale)
	names := make([]string, 0, len(domains)+1)
	names = append(names, domains...)
	names = append(names, domainFormats)
	sort.Strings(names)

	h := sha256.New()
	for _, d := range names {
		p := path.Join(code, d+".json")
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return "", err
		}
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Entries 返回某语言的词条索引快照（供术语一致性校验与测试使用）。
func (s *Service) Entries(locale string) map[string]Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bundles[contract.NormalizeLocale(locale)]
	if !ok {
		return nil
	}
	out := make(map[string]Entry, len(b.entries))
	for k, v := range b.entries {
		out[k] = v
	}
	return out
}

// FormatsOf 返回某语言的区域格式配置。
func (s *Service) FormatsOf(locale string) (Formats, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bundles[contract.NormalizeLocale(locale)]
	if !ok {
		return Formats{}, false
	}
	return b.formats, true
}

// Health 三态健康检查。
//
// 判据：默认语言包缺失 → down（系统没法说话了）；
// 有语言包缺词 → degraded（能说话，但某些界面会串味，须补）；
// 否则 healthy。
func (s *Service) Health() health.Report {
	s.mu.RLock()
	defer s.mu.RUnlock()

	checks := []health.Check{
		{Name: "manifest", Status: health.Healthy, Detail: "版本 " + s.manifest.Version},
	}
	def := s.DefaultLocale()
	if _, ok := s.bundles[def]; !ok {
		checks = append(checks, health.Check{
			Name: "default_bundle", Status: health.Down,
			Detail: "默认语言包 " + def + " 未加载，系统无法呈现任何文本",
		})
		return health.Aggregate(contract.Component, checks...)
	}
	checks = append(checks, health.Check{
		Name: "default_bundle", Status: health.Healthy,
		Detail: def + " 词条 " + itoa(len(s.bundles[def].entries)) + " 条",
	})

	total := 0
	for _, code := range sortedKeys(s.bundles) {
		total += len(s.missingKeysLocked(code))
	}
	if total > 0 {
		s.missingN.Set(float64(total))
		checks = append(checks, health.Check{
			Name: "coverage", Status: health.Degraded,
			Detail: "存在缺词，共 " + itoa(total) + " 条（已回退默认语言，须补齐）",
		})
	} else {
		checks = append(checks, health.Check{
			Name: "coverage", Status: health.Healthy, Detail: "无缺词",
		})
	}
	return health.Aggregate(contract.Component, checks...)
}

// sortedKeys 返回 map 的排序键，保证输出可复现（避免遍历顺序导致测试抖动）。
func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// itoa 最小整数转字符串（避免在本包引入额外的格式化开销与依赖）。
func itoa(v int) string {
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
		if v == 0 {
			break
		}
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// 编译期断言：本实现满足 C29 契约。
var _ contract.Localization = (*Service)(nil)
