package contract

import (
	"context"
	"errors"
	"sort"
	"testing"

	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
	"github.com/aei/aei/internal/expertise/pkgrepo/impl/repo"
	aierrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 测试替身 ----------

// fakeSystem 系统库替身（可读可写，append-only）。
type fakeSystem struct {
	// data: "domain/name" → version → package
	data    map[string]map[string]pkg.Package
	current map[string]string

	failLoads int
	loadCalls int
	saveErr   error
}

func newFakeSystem() *fakeSystem {
	return &fakeSystem{
		data:    map[string]map[string]pkg.Package{},
		current: map[string]string{},
	}
}

func pkgKey(ref pkg.PackageRef) string { return ref.Domain + "/" + ref.Name }

func (f *fakeSystem) Load(_ context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	f.loadCalls++
	if f.failLoads > 0 {
		f.failLoads--
		return pkg.Package{}, errors.New("系统库暂时不可用")
	}
	versions, ok := f.data[pkgKey(ref)]
	if !ok || len(versions) == 0 {
		return pkg.Package{}, errors.New("包不存在")
	}
	want := ref.Version
	if want == "" || want == pkg.VersionLatest {
		want = f.current[pkgKey(ref)]
	}
	p, ok := versions[want]
	if !ok {
		return pkg.Package{}, errors.New("版本不存在")
	}
	return p, nil
}

func (f *fakeSystem) Save(_ context.Context, p pkg.Package) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	k := p.Domain + "/" + p.Name
	if f.data[k] == nil {
		f.data[k] = map[string]pkg.Package{}
	}
	if _, exists := f.data[k][p.Version]; exists {
		return errors.New("版本已存在")
	}
	f.data[k][p.Version] = p
	return nil
}

func (f *fakeSystem) Versions(_ context.Context, ref pkg.PackageRef) ([]string, error) {
	m := f.data[pkgKey(ref)]
	out := make([]string, 0, len(m))
	for v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return pkg.CompareVersion(out[i], out[j]) < 0 })
	return out, nil
}

func (f *fakeSystem) SetCurrent(_ context.Context, ref pkg.PackageRef, version string) error {
	f.current[pkgKey(ref)] = version
	return nil
}

func (f *fakeSystem) List(_ context.Context, domain string) ([]pkg.PackageMeta, error) {
	var out []pkg.PackageMeta
	for k, versions := range f.data {
		p := versions[f.current[k]]
		if p.Name == "" {
			continue
		}
		if domain != "" && p.Domain != domain {
			continue
		}
		out = append(out, pkg.PackageMeta{
			Ref:  pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version},
			Name: p.Name, Domain: p.Domain, Version: p.Version,
			Description: p.Description, Source: pkg.ModeSystem,
		})
	}
	return out, nil
}

// fakeLocal 本地库替身——**只有 Load / List，没有写方法**（结构上就不可能写）。
type fakeLocal struct {
	data      map[string]pkg.Package // "domain/name" → package
	failLoads int
	loadCalls int
}

func (f *fakeLocal) Load(_ context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	f.loadCalls++
	if f.failLoads > 0 {
		f.failLoads--
		return pkg.Package{}, errors.New("本地库读取失败")
	}
	p, ok := f.data[pkgKey(ref)]
	if !ok {
		return pkg.Package{}, errors.New("本地包不存在")
	}
	return p, nil
}

func (f *fakeLocal) List(_ context.Context, domain string) ([]pkg.PackageMeta, error) {
	var out []pkg.PackageMeta
	for _, p := range f.data {
		if domain != "" && p.Domain != domain {
			continue
		}
		out = append(out, pkg.PackageMeta{
			Ref:  pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version},
			Name: p.Name, Domain: p.Domain, Version: p.Version,
			Description: p.Description, Source: pkg.ModeLocal,
		})
	}
	return out, nil
}

// fakeObject 对象存储替身：记录被上传过的 key。
type fakeObject struct {
	keys []string
	err  error
}

func (f *fakeObject) Upload(_ context.Context, key string, _ []byte) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.keys = append(f.keys, key)
	return "s3://bucket/" + key, nil
}

// fakeAlerter 告警替身。
type fakeAlerter struct {
	msgs []string
}

func (f *fakeAlerter) Alert(_ context.Context, _, msg string) { f.msgs = append(f.msgs, msg) }

// ---------- 造数工具 ----------

func pkgBasic(version string) pkg.Package {
	return pkg.Package{
		Name:        "predictive_maintenance",
		Version:     version,
		Domain:      "industrial_manufacturing",
		Contributor: "zhang_engineer",
		Description: "压缩机振动故障诊断与维护计划生成",
		Triggers:    []pkg.Trigger{{Keyword: "振动异常"}, {APIEvent: "sensor_alert"}},
		Prompts: map[string]string{
			"diagnosis":        "You are an expert in rotating machinery fault diagnosis.",
			"maintenance_plan": "Based on the diagnosed fault, generate a step-by-step plan.",
		},
		Rules: []pkg.Rule{
			{Condition: "2× running speed > 0.5 mm/s", Conclusion: "Unbalance", Confidence: 0.85},
		},
		Tools:      []pkg.Tool{{Name: "get_vibration_data", Handler: "tools/get_sensor_data.py"}},
		Workflow:   map[string]string{"standard": "collect → rules → diagnosis → plan"},
		Evaluation: pkg.Evaluation{SuccessCriteria: "故障修复后设备运行参数恢复正常"},
	}
}

func wantPkgCode(t *testing.T, err error, want string) *aierrors.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误 %s，实际为 nil", want)
	}
	ae, ok := aierrors.As(err)
	if !ok {
		t.Fatalf("不是 AEI 错误：%v", err)
	}
	if string(ae.Code) != want {
		t.Fatalf("错误码不符：期望 %s，实际 %s（%v）", want, ae.Code, err)
	}
	return ae
}

// TestContractPkgRepoC16 逐条断言 C11 契约卡（5.16）的硬语义。
func TestContractPkgRepoC16(t *testing.T) {
	t.Run("ref 解析：domain/name@version", func(t *testing.T) {
		ref, err := pkg.ParseRef("industrial_manufacturing/predictive_maintenance@1.0.0")
		if err != nil {
			t.Fatalf("解析失败：%v", err)
		}
		if ref.Domain != "industrial_manufacturing" || ref.Name != "predictive_maintenance" ||
			ref.Version != "1.0.0" {
			t.Fatalf("解析结果不符：%+v", ref)
		}
		if ref.String() != "industrial_manufacturing/predictive_maintenance@1.0.0" {
			t.Fatalf("String 还原不符：%s", ref.String())
		}
	})

	t.Run("ref 解析：省略版本与非法写法", func(t *testing.T) {
		ref, err := pkg.ParseRef("a/b")
		if err != nil || ref.Version != "" || ref.Specified() {
			t.Fatalf("省略版本解析不符：%+v err=%v", ref, err)
		}
		for _, bad := range []string{"", "onlyname", "a/b@v1", "a/b/c@1.0", "@1.0", "a/@1.0"} {
			if _, err := pkg.ParseRef(bad); err == nil {
				t.Fatalf("应判非法：%q", bad)
			} else {
				wantPkgCode(t, err, "PKG-400-005")
			}
		}
	})

	t.Run("版本比较：段数不足补 0，按数字比而非字典序", func(t *testing.T) {
		if pkg.CompareVersion("1.2", "1.2.0") != 0 {
			t.Fatal("1.2 应等于 1.2.0")
		}
		if pkg.CompareVersion("1.10", "1.9") <= 0 {
			t.Fatal("1.10 应大于 1.9（按数字比，不是字典序）")
		}
		if pkg.CompareVersion("0.9.0", "1.0.0") >= 0 {
			t.Fatal("0.9.0 应小于 1.0.0")
		}
	})

	t.Run("Fetch 系统模式：取当前生效版本并标注来源", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("1.0.0"))
		_ = sys.Save(context.Background(), pkgBasic("1.1.0"))
		_ = sys.SetCurrent(context.Background(), pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "1.1.0")
		s := repo.New(repo.WithSystemStore(sys))
		p, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeSystem)
		if err != nil {
			t.Fatalf("取包失败：%v", err)
		}
		if p.Version != "1.1.0" {
			t.Fatalf("应取当前生效版本 1.1.0，实际 %s", p.Version)
		}
		if p.Source != pkg.ModeSystem {
			t.Fatalf("来源标注不符：%s", p.Source)
		}
		if p.Prompts["diagnosis"] == "" {
			t.Fatal("提示词未随包返回（C04 依赖此处）")
		}
	})

	t.Run("Fetch 本地模式：只读本地库", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("9.9.9"))
		loc := &fakeLocal{data: map[string]pkg.Package{
			"industrial_manufacturing/predictive_maintenance": pkgBasic("2.0.0"),
		}}
		s := repo.New(repo.WithSystemStore(sys), repo.WithLocalStore(loc))
		p, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeLocal)
		if err != nil {
			t.Fatalf("取包失败：%v", err)
		}
		if p.Version != "2.0.0" || p.Source != pkg.ModeLocal {
			t.Fatalf("本地模式应只读本地库：%+v", p)
		}
	})

	t.Run("混合模式冲突时优先本地", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("9.9.9"))
		_ = sys.SetCurrent(context.Background(), pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "9.9.9")
		loc := &fakeLocal{data: map[string]pkg.Package{
			"industrial_manufacturing/predictive_maintenance": pkgBasic("2.0.0"),
		}}
		s := repo.New(repo.WithSystemStore(sys), repo.WithLocalStore(loc))
		p, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeHybrid)
		if err != nil {
			t.Fatalf("取包失败：%v", err)
		}
		if p.Version != "2.0.0" || p.Source != pkg.ModeLocal {
			t.Fatalf("混合模式应优先本地：%+v", p)
		}
	})

	t.Run("混合模式本地没有时回落系统库", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("9.9.9"))
		_ = sys.SetCurrent(context.Background(), pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "9.9.9")
		loc := &fakeLocal{data: map[string]pkg.Package{}}
		s := repo.New(repo.WithSystemStore(sys), repo.WithLocalStore(loc))
		p, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeHybrid)
		if err != nil {
			t.Fatalf("取包失败：%v", err)
		}
		if p.Version != "9.9.9" || p.Source != pkg.ModeSystem {
			t.Fatalf("应回落系统库：%+v", p)
		}
	})

	t.Run("指定版本不存在：按包不存在处理", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("1.0.0"))
		_ = sys.SetCurrent(context.Background(), pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "1.0.0")
		s := repo.New(repo.WithSystemStore(sys))
		_, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance@1.4.0", pkg.ModeSystem)
		wantPkgCode(t, err, "PKG-404-001")
	})

	t.Run("包不存在", func(t *testing.T) {
		s := repo.New(repo.WithSystemStore(newFakeSystem()))
		_, err := s.Fetch(context.Background(), "legal/none@1.0.0", pkg.ModeSystem)
		wantPkgCode(t, err, "PKG-404-001")
	})

	t.Run("Fetch 读取失败重试 2 次：第三次成功", func(t *testing.T) {
		sys := newFakeSystem()
		_ = sys.Save(context.Background(), pkgBasic("1.0.0"))
		_ = sys.SetCurrent(context.Background(), pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "1.0.0")
		sys.failLoads = 2 // 前两次失败
		s := repo.New(repo.WithSystemStore(sys))
		_, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeSystem)
		if err != nil {
			t.Fatalf("重试 2 次后应成功：%v", err)
		}
		if sys.loadCalls != 3 {
			t.Fatalf("应调用 3 次（1 次 + 重试 2 次），实际 %d", sys.loadCalls)
		}
	})

	t.Run("Fetch 重试后仍失败：只重试 2 次", func(t *testing.T) {
		sys := newFakeSystem()
		sys.failLoads = 9
		s := repo.New(repo.WithSystemStore(sys))
		_, err := s.Fetch(context.Background(), "industrial_manufacturing/predictive_maintenance", pkg.ModeSystem)
		wantPkgCode(t, err, "PKG-404-001")
		if sys.loadCalls != 3 {
			t.Fatalf("最多 3 次调用，实际 %d", sys.loadCalls)
		}
	})

	t.Run("Publish 系统模式：版本递增并回带前后版本，归档上传 1 次", func(t *testing.T) {
		mem := metrics.NewMem()
		sys := newFakeSystem()
		obj := &fakeObject{}
		s := repo.New(repo.WithSystemStore(sys), repo.WithObjectStore(obj), repo.WithRegistry(mem))
		ctx := context.Background()
		v1, err := s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k1",
		})
		if err != nil {
			t.Fatalf("首次发布失败：%v", err)
		}
		if v1.Version != "1.0.0" || v1.Previous != "" {
			t.Fatalf("首次发布结果不符：%+v", v1)
		}
		v2, err := s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("1.1.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k2",
		})
		if err != nil {
			t.Fatalf("第二次发布失败：%v", err)
		}
		if v2.Version != "1.1.0" || v2.Previous != "1.0.0" {
			t.Fatalf("第二次发布应回带上一个版本：%+v", v2)
		}
		if len(obj.keys) != 2 {
			t.Fatalf("系统模式应归档上传 2 次，实际 %d", len(obj.keys))
		}
		if got := mem.Snapshot()[pkg.MetricPublishTotal]; got != 2 {
			t.Fatalf("publish_total 应为 2，实际 %v", got)
		}
	})

	t.Run("Publish 本地模式：PKG-403-002 且绝不产生上传行为", func(t *testing.T) {
		mem := metrics.NewMem()
		sys := newFakeSystem()
		obj := &fakeObject{}
		al := &fakeAlerter{}
		s := repo.New(repo.WithSystemStore(sys), repo.WithObjectStore(obj),
			repo.WithRegistry(mem), repo.WithAlerter(al))
		_, err := s.Publish(context.Background(), pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeLocal, IdempotencyKey: "k1",
		})
		wantPkgCode(t, err, "PKG-403-002")
		if len(obj.keys) != 0 {
			t.Fatalf("本地模式不得上传任何内容，实际上传 %v", obj.keys)
		}
		// 契约：aei_pkg_upload_blocked_total 在本地模式下**应恒为 0**
		if got := mem.Snapshot()[pkg.MetricUploadBlockedTotal]; got != 0 {
			t.Fatalf("本地模式下 upload_blocked 必须为 0，实际 %v", got)
		}
		// 也不该触发"上传被阻断"告警——那说明代码走到了上传路径才被拦下
		if len(al.msgs) != 0 {
			t.Fatalf("本地模式应在入口就拒绝，不应触达上传路径：%v", al.msgs)
		}
		// 也绝不能悄悄退回系统存储
		versions, _ := sys.Versions(context.Background(), pkg.PackageRef{
			Domain: "industrial_manufacturing", Name: "predictive_maintenance",
		})
		if len(versions) != 0 {
			t.Fatalf("本地模式发布被拒后，系统库不得有任何写入：%v", versions)
		}
	})

	t.Run("Publish 缺幂等键：入参非法", func(t *testing.T) {
		s := repo.New(repo.WithSystemStore(newFakeSystem()))
		_, err := s.Publish(context.Background(), pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem,
		})
		wantPkgCode(t, err, "PKG-400-005")
	})

	t.Run("Publish 版本已存在 / 未递增：版本冲突", func(t *testing.T) {
		ctx := context.Background()
		sys := newFakeSystem()
		s := repo.New(repo.WithSystemStore(sys))
		if _, err := s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k1",
		}); err != nil {
			t.Fatalf("首次发布失败：%v", err)
		}
		// 同版本再发一次（换幂等键，绕过幂等去重）
		_, err := s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k2",
		})
		wantPkgCode(t, err, "PKG-409-003")
		// 版本回退式发布
		_, err = s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("0.9.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k3",
		})
		wantPkgCode(t, err, "PKG-409-003")
	})

	t.Run("Publish Schema 校验失败：PKG-422-004", func(t *testing.T) {
		ctx := context.Background()
		cases := map[string]func(p *pkg.Package){
			"缺 name":         func(p *pkg.Package) { p.Name = "" },
			"缺 domain":       func(p *pkg.Package) { p.Domain = "" },
			"版本为 latest":     func(p *pkg.Package) { p.Version = "latest" },
			"版本非点分数字":        func(p *pkg.Package) { p.Version = "v1" },
			"触发条件全空":         func(p *pkg.Package) { p.Triggers = []pkg.Trigger{{}} },
			"规则缺 conclusion": func(p *pkg.Package) { p.Rules[0].Conclusion = "" },
			"置信度越界":          func(p *pkg.Package) { p.Rules[0].Confidence = 1.5 },
			"工具缺 name":       func(p *pkg.Package) { p.Tools = []pkg.Tool{{Handler: "x.py"}} },
		}
		for name, mutate := range cases {
			p := pkgBasic("1.0.0")
			mutate(&p)
			s := repo.New(repo.WithSystemStore(newFakeSystem()))
			_, err := s.Publish(ctx, pkg.PublishRequest{
				Package: p, Mode: pkg.ModeSystem, IdempotencyKey: "k-" + name,
			})
			if err == nil {
				t.Fatalf("%s：应校验失败", name)
			}
			wantPkgCode(t, err, "PKG-422-004")
		}
	})

	t.Run("Publish 幂等：同一幂等键只发一次", func(t *testing.T) {
		ctx := context.Background()
		sys := newFakeSystem()
		obj := &fakeObject{}
		s := repo.New(repo.WithSystemStore(sys), repo.WithObjectStore(obj))
		req := pkg.PublishRequest{Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem, IdempotencyKey: "same"}
		v1, err := s.Publish(ctx, req)
		if err != nil {
			t.Fatalf("发布失败：%v", err)
		}
		v2, err := s.Publish(ctx, req)
		if err != nil {
			t.Fatalf("重复提交应幂等返回：%v", err)
		}
		if v1.Version != v2.Version {
			t.Fatalf("幂等返回的版本不一致：%s vs %s", v1.Version, v2.Version)
		}
		versions, _ := sys.Versions(ctx, pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"})
		if len(versions) != 1 {
			t.Fatalf("幂等键重复提交不得产生第二个版本：%v", versions)
		}
		if len(obj.keys) != 1 {
			t.Fatalf("幂等键重复提交不得重复上传：%v", obj.keys)
		}
	})

	t.Run("Rollback：指针指回历史版本，且不删除任何版本", func(t *testing.T) {
		ctx := context.Background()
		sys := newFakeSystem()
		s := repo.New(repo.WithSystemStore(sys))
		for i, v := range []string{"1.0.0", "1.1.0", "1.2.0"} {
			if _, err := s.Publish(ctx, pkg.PublishRequest{
				Package: pkgBasic(v), Mode: pkg.ModeSystem, IdempotencyKey: "k" + v,
			}); err != nil {
				t.Fatalf("发布 %s 失败：%v（%d）", v, err, i)
			}
		}
		v, err := s.Rollback(ctx, "industrial_manufacturing/predictive_maintenance", "1.0.0", pkg.ModeSystem)
		if err != nil {
			t.Fatalf("回滚失败：%v", err)
		}
		if v.Version != "1.0.0" || v.Previous != "1.2.0" {
			t.Fatalf("回滚结果不符：%+v", v)
		}
		versions, _ := sys.Versions(ctx, pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"})
		if len(versions) != 3 {
			t.Fatalf("回滚不得删除任何版本（append-only）：%v", versions)
		}
		// 回滚后取当前生效版本应为 1.0.0
		p, err := s.Fetch(ctx, "industrial_manufacturing/predictive_maintenance", pkg.ModeSystem)
		if err != nil {
			t.Fatalf("回滚后取包失败：%v", err)
		}
		if p.Version != "1.0.0" {
			t.Fatalf("回滚后当前生效版本应为 1.0.0，实际 %s", p.Version)
		}
	})

	t.Run("Rollback 目标版本不存在 / 本地模式禁止回滚", func(t *testing.T) {
		ctx := context.Background()
		sys := newFakeSystem()
		s := repo.New(repo.WithSystemStore(sys))
		if _, err := s.Publish(ctx, pkg.PublishRequest{
			Package: pkgBasic("1.0.0"), Mode: pkg.ModeSystem, IdempotencyKey: "k1",
		}); err != nil {
			t.Fatalf("发布失败：%v", err)
		}
		_, err := s.Rollback(ctx, "industrial_manufacturing/predictive_maintenance", "8.8.8", pkg.ModeSystem)
		wantPkgCode(t, err, "PKG-404-001")
		_, err = s.Rollback(ctx, "industrial_manufacturing/predictive_maintenance", "1.0.0", pkg.ModeLocal)
		wantPkgCode(t, err, "PKG-403-002")
		// latest 不能作为回滚目标
		_, err = s.Rollback(ctx, "industrial_manufacturing/predictive_maintenance", "latest", pkg.ModeSystem)
		wantPkgCode(t, err, "PKG-400-005")
	})

	t.Run("List 混合模式：同名包取本地，结果稳定排序", func(t *testing.T) {
		ctx := context.Background()
		sys := newFakeSystem()
		_ = sys.Save(ctx, pkgBasic("9.9.9"))
		_ = sys.SetCurrent(ctx, pkg.PackageRef{Domain: "industrial_manufacturing", Name: "predictive_maintenance"}, "9.9.9")
		other := pkgBasic("1.0.0")
		other.Name = "another_pkg"
		_ = sys.Save(ctx, other)
		_ = sys.SetCurrent(ctx, pkg.PackageRef{Domain: "industrial_manufacturing", Name: "another_pkg"}, "1.0.0")

		loc := &fakeLocal{data: map[string]pkg.Package{
			"industrial_manufacturing/predictive_maintenance": pkgBasic("2.0.0"),
		}}
		s := repo.New(repo.WithSystemStore(sys), repo.WithLocalStore(loc))
		items, err := s.List(ctx, pkg.ModeHybrid, "industrial_manufacturing")
		if err != nil {
			t.Fatalf("列举失败：%v", err)
		}
		if len(items) != 2 {
			t.Fatalf("同名包应合并为一条，实际 %d 条：%+v", len(items), items)
		}
		for _, it := range items {
			if it.Name == "predictive_maintenance" && it.Version != "2.0.0" {
				t.Fatalf("混合模式列举应优先本地版本：%+v", it)
			}
		}
		if items[0].Name != "another_pkg" || items[1].Name != "predictive_maintenance" {
			t.Fatalf("排序不稳定：%+v", items)
		}
	})

	t.Run("Health：双库缺失为 down，单库为 degraded，双库齐备为 healthy", func(t *testing.T) {
		empty := repo.New(repo.WithRegistry(metrics.NewMem()))
		if got := empty.Health().Status; got != health.Down {
			t.Fatalf("双库缺失应为 down，实际 %v", got)
		}
		onlySys := repo.New(repo.WithSystemStore(newFakeSystem()))
		if got := onlySys.Health().Status; got != health.Degraded {
			t.Fatalf("只装配系统库应为 degraded，实际 %v", got)
		}
		both := repo.New(repo.WithSystemStore(newFakeSystem()),
			repo.WithLocalStore(&fakeLocal{data: map[string]pkg.Package{}}))
		if got := both.Health().Status; got != health.Healthy {
			t.Fatalf("双库齐备应为 healthy，实际 %v", got)
		}
	})
}
