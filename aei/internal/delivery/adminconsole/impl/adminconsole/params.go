package adminconsole

import (
	"context"
	"strings"

	"github.com/aei/aei/internal/delivery/adminconsole/contract"
	auditcontract "github.com/aei/aei/internal/governance/audit/contract"
	iam "github.com/aei/aei/internal/governance/iam/contract"
	perrors "github.com/aei/aei/internal/platform/errors"
)

// ParamCatalog 读四个模块的参数目录与当前值。
//
// 三件事都不做：不写审计（与 Metrics / Models / Storage 同类，只读视图）、
// 不写配置、不缓存值。第三条尤其要紧——**当前值每次现问旧C38**，
// 这样界面上看到的数就是模块读到的数；在站点侧留一份缓存，
// 第一次出现「页面说 512、实际跑 64」时就再也说不清哪一边是假的。
//
// 目录本身由装配层给（ParamCatalogSource）。本站对目录内容只做两件事：
// 逐条 Validate，
// 然后把旧C38 里的当前值填进去。
func (s *Service) ParamCatalog(ctx context.Context, req contract.AuthRequest) (contract.ParamCatalogResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ParamCatalogResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ParamCatalogResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ParamCatalogResult{}, err
	}
	if err := s.authorize(ctx, sess, iam.ActionRead, "admin:params"); err != nil {
		return contract.ParamCatalogResult{}, err
	}
	if s.params == nil {
		return contract.ParamCatalogResult{}, missing("params")
	}
	specs, err := s.params.ParamSpecs(ctx)
	if err != nil {
		return contract.ParamCatalogResult{}, downstream("params", err)
	}
	if s.config == nil {
		return contract.ParamCatalogResult{}, missing("config")
	}
	items := make([]contract.ParamItem, 0, len(specs))
	for _, spec := range specs {
		if err := spec.Validate(); err != nil {
			return contract.ParamCatalogResult{}, contract.ErrConfigInvalid.Clone().
				WithDetail("path", spec.Path).WithDetail("why", "参数目录形状不合法")
		}
		path := contract.NormalizeConfigPath(spec.Path)
		item := contract.ParamItem{
			ParamSpec:       spec,
			Current:         spec.Default,
			Source:          contract.ParamSourceDefault,
			RequiresRestart: contract.RequiresRestart(path),
		}
		cur, ok, err := s.config.Get(ctx, path)
		if err != nil {
			return contract.ParamCatalogResult{}, downstream("config", err)
		}
		if ok && strings.TrimSpace(cur) != "" {
			item.Current = cur
			item.Source = contract.ParamSourceConfig
		}
		items = append(items, item)
	}
	return contract.ParamCatalogResult{Items: items, ConfigVersion: s.activeVersion(ctx)}, nil
}

// activeVersion 取当前生效的配置版本号；通道没有版本出口时返回空串。
//
// 空串是**诚实值**：还没有任何生效版本时，界面不该编一个版本号出来。
// 版本号是 旧C38 的既有事实，但「读版本」不进 ConfigChannel——扩那个端口会让
// 每个实现（含测试替身）都多写一个与本组件无关的方法；这里用窄接口断言取。
func (s *Service) activeVersion(ctx context.Context) string {
	reporter, ok := s.config.(ContractVersionReporter)
	if !ok {
		return ""
	}
	version, err := reporter.ActiveVersion(ctx)
	if err != nil {
		return ""
	}
	return version
}

// ContractVersionReporter 配置通道的版本出口（可选能力）。
//
// 只暴露「当前生效版本号」这一个事实；写版本仍只走 Apply / Rollback。
// 装配层实现它之后，参数页才能回答「我改的那一版到底生不生效」。
type ContractVersionReporter interface {
	ActiveVersion(ctx context.Context) (string, error)
}

// paramSpec 在目录里按路径找一条形状；目录不可用或不在目录内返回 (零值, false)。
//
// **取不到目录不作为拒绝写配置的理由**：写路径的权威是旧C38，
// 参数目录只做值域策展。目录挂了就退回行为（自由 path/value），
// 而不是把配置写入整体关掉——那会把一个只读视图的故障放大成写通道故障。
//
// 注意这与 PublishParams 的取舍**故意相反**（那边目录不可用即拒）：SetConfig
// 是通配入口，目录只是加持；参数页的全部合法性都建立在目录之上。
func (s *Service) paramSpec(ctx context.Context, path string) (contract.ParamSpec, bool) {
	if s.params == nil {
		return contract.ParamSpec{}, false
	}
	specs, err := s.params.ParamSpecs(ctx)
	if err != nil {
		return contract.ParamSpec{}, false
	}
	for _, spec := range specs {
		if contract.NormalizeConfigPath(spec.Path) == path {
			return spec, true
		}
	}
	return contract.ParamSpec{}, false
}

// PublishParams 把参数页上的多处改动一次发布。
//
// 顺序与 SetConfig 完全一致：校验 → 会话 → 角色门槛 → 动作级授权 → 幂等 →
// 通道 → 完成 → 留痕。唯一区别在通道那一步：这里一次 ApplyBatch，
// **产出一个版本号**，而不是 N 次 Apply 产出 N 个。
//
// 与 SetConfig 的两处刻意不同：
//
//   - 目录不可用即拒（missing/downstream），不退回自由 path/value。
//     SetConfig 是通配入口，目录只做值域加持；参数页的全部合法性都建立在目录上，
//     目录问不到时「你提交的这八项对不对」就无从判定。**不在目录内的路径一律拒**——
//     参数页不是第二个配置通配入口。
//   - 全部编辑都等于当前值时拒发。一个版本号必须对应一次真实变化，
//     否则「回滚到上一版」会回出一个与当前内容完全相同的版本，回执也就成了空话。
func (s *Service) PublishParams(ctx context.Context, req contract.ParamPublishRequest) (contract.ParamPublishResult, error) {
	if err := req.Validate(); err != nil {
		return contract.ParamPublishResult{}, err
	}
	sess, err := s.principal(ctx, req.SessionToken)
	if err != nil {
		return contract.ParamPublishResult{}, err
	}
	if err := s.adminGate(ctx, sess); err != nil {
		return contract.ParamPublishResult{}, err
	}
	// 与 ParamCatalog 同一个资源名、不同动作：谁被授权「看这页」≠ 谁被授权「改这页」，
	// 但两者说的是同一个对象，不另起一个资源名让策略表多一份要维护的东西。
	if err := s.authorize(ctx, sess, iam.ActionConfigure, "admin:params"); err != nil {
		return contract.ParamPublishResult{}, err
	}
	if s.params == nil {
		return contract.ParamPublishResult{}, missing("params")
	}
	specs, err := s.params.ParamSpecs(ctx)
	if err != nil {
		return contract.ParamPublishResult{}, downstream("params", err)
	}
	byPath := make(map[string]contract.ParamSpec, len(specs))
	for _, spec := range specs {
		if err := spec.Validate(); err != nil {
			return contract.ParamPublishResult{}, contract.ErrConfigInvalid.Clone().
				WithDetail("path", spec.Path).WithDetail("why", "参数目录形状不合法")
		}
		byPath[contract.NormalizeConfigPath(spec.Path)] = spec
	}
	if s.config == nil {
		return contract.ParamPublishResult{}, missing("config")
	}

	reason := strings.TrimSpace(req.Reason)
	type pending struct {
		path  string
		value string
		// defaulting 目录声明的默认值：没设过的项，发布前的生效值就是它。
		defaulting string
		old        string
		restart    bool
	}
	list := make([]pending, 0, len(req.Edits))
	values := make(map[string]string, len(req.Edits))
	// 第一遍只做**不依赖当前值**的两件事：归属与值域。读当前值放到幂等之后——
	// 重投时「当前值」已经是上次发布后的值，在这里读会把重投误判成
	// 「所有值都没变」，用户拿到的就是一句「没有可发布的改动」而不是那次的版本号。
	for i, e := range req.Edits {
		path := contract.NormalizeConfigPath(e.Path)
		spec, ok := byPath[path]
		if !ok {
			s.emit(ctx, sess, "publish_params", path, auditcontract.ResultDenied, map[string]any{
				"why": "路径不在参数目录内",
			})
			return contract.ParamPublishResult{}, contract.ErrBadRequest.Clone().
				WithDetail("field", "edits.path").WithDetail("index", i).WithDetail("value", path).
				WithDetail("why", "不在参数目录内")
		}
		if err := spec.CheckValue(e.Value); err != nil {
			s.emit(ctx, sess, "publish_params", path, auditcontract.ResultDenied, map[string]any{
				"why": "参数值域校验不过",
			})
			return contract.ParamPublishResult{}, err
		}
		values[path] = e.Value
		list = append(list, pending{
			path: path, value: e.Value, defaulting: spec.Default,
			restart: contract.RequiresRestart(path),
		})
	}

	// 指纹按路径排序（ParamsFingerprint 内部排序）+ 理由：同一批改动不论提交顺序，
	// 指纹一致——否则重投会被当成「另一批改动」。
	fingerprint := contract.Fingerprint(contract.ParamsFingerprint(values), reason)
	rec, replay, err := s.claim(ctx, sess, "publish_params", req.IdempotencyKey, fingerprint)
	if err != nil {
		return contract.ParamPublishResult{}, err
	}
	if replay {
		return contract.ParamPublishResult{Version: rec.RefID, Replayed: true}, nil
	}

	// 第二遍读当前值：回执的「旧值」要说发布前**生效**的那个数，
	// 没设过就是目录默认值（与 ParamCatalog 同一条口径，否则页面说「默认 512」
	// 而回执说「旧值空」，两处自相矛盾）。
	realChanges := 0
	for i := range list {
		cur, has, err := s.config.Get(ctx, list[i].path)
		if err != nil {
			s.release(ctx, sess, "publish_params", req.IdempotencyKey)
			return contract.ParamPublishResult{}, downstream("config", err)
		}
		if !has || strings.TrimSpace(cur) == "" {
			cur = list[i].defaulting
		}
		list[i].old = cur
		if cur != list[i].value {
			realChanges++
		}
	}
	if realChanges == 0 {
		// 同值重设是**幂等 200**，不是 400。
		//
		// 改之前这里回 `ADC-400-006`「没有可发布的改动」。可这不是一次错误提交：
		// 版本号没跳、通道一次都没被调、系统状态与提交前完全一样——「把同一份
		// 配置再发一遍」本来就该是无操作。报成 400 的后果是批处理脚本与 CLI
		// 会把一次成功的重放当成失败去重试或告警；而**单点保存那条路早就是 200**
		// （`TestSetConfigSameValueIsIdempotentOnRealStore`），两条入口对同一件事
		// 给出不同结论，本身就是缺陷。
		//
		// 回的是**当前生效版本**（不是空、也不是新造一个）：操作者要确认的是
		// 「现在生效的是哪一版」，而不是「我这次拿到了一个新号」。
		version := s.activeVersion(ctx)
		if err := s.complete(ctx, sess, "publish_params", req.IdempotencyKey, version); err != nil {
			return contract.ParamPublishResult{}, err
		}
		s.emit(ctx, sess, "publish_params", "params", auditcontract.ResultSuccess, map[string]any{
			"why": "所有值都与当前生效值相同，未产生新版本", "version": version, "unchanged": true,
		})
		return contract.ParamPublishResult{Version: version, Unchanged: true}, nil
	}

	// **一次 ApplyBatch**：所有叶子共用同一个幂等键（一个请求一个动作），
	// 通道据此产出一个版本号。逐条 Apply 会让「回滚到改之前」变成 N 次回滚。
	c38Key := strings.TrimSpace(req.IdempotencyKey) + ":c38"
	changes := make([]contract.ConfigChange, 0, len(list))
	for _, p := range list {
		changes = append(changes, contract.ConfigChange{
			Path: p.path, Value: p.value, Reason: reason,
			Operator: sess.Subject, TenantID: sess.TenantID, IdempotencyKey: c38Key,
		})
	}
	receipt, err := s.config.ApplyBatch(ctx, changes)
	if err != nil {
		s.release(ctx, sess, "publish_params", req.IdempotencyKey)
		// 与单点保存**同一个口径**——失败要留痕、要说清为什么。
		//
		// 改之前这里只有一句 `path: "params"`：没有 `why`（通道原话，比如
		// dry-run 未通过），没有组件码（`CVR-...`），审计里一条也没有
		// （`return` 写在 `emit` 之前）；而 409 那类「内容已发布过 / 灰度中」
		// 更是直接漏出 `CVR-409-006`——控制台码与组件码混成同一个出口。
		// 参数页恰恰是现场改配置的地方，两套口径的分歧在这里最容易被撞上。
		//
		// 三支分开（与 `SetConfig` 逐行对齐）：422 改值、409 回滚或等灰度、
		// 503 修机器。`denied` 与 `error` 也分开记：前者是「通道按规则拒了」。
		details := map[string]any{"why": "配置通道未接受"}
		var code, why, leaf string
		var ae *perrors.Error
		if e, ok := perrors.As(err); ok {
			ae = e
			code, why = string(e.Code), e.Message
			details["code"] = code
			details["why"] = why
			// 通道点了名就透出它点的那条叶子，没点名才退回批次名——
			// 一批里只有一条过不了时，「拒的是哪一条」才是操作者要的答案。
			if v, has := e.Details["path"]; has {
				details["path"] = v
				if named, isStr := v.(string); isStr {
					leaf = named
				}
			}
			if v, has := e.Details["version"]; has {
				// 「内容已发布过」会点名撞的是哪一版，透传：只说「重复了」
				// 而说不出重复的是哪一版，操作者没法判断该不该回滚。
				details["version"] = v
			}
		}
		result := auditcontract.ResultError
		if ae != nil {
			switch ae.Code.Category() {
			case perrors.Unprocessable, perrors.Conflict:
				result = auditcontract.ResultDenied
			}
		}
		s.emit(ctx, sess, "publish_params", "params", result, details)
		if ae != nil {
			where := leaf
			if where == "" {
				where = "params"
			}
			switch ae.Code.Category() {
			case perrors.Unprocessable:
				return contract.ParamPublishResult{}, contract.ErrConfigInvalid.Clone().
					WithDetail("path", where).WithDetail("why", why).WithDetail("code", code)
			case perrors.Conflict:
				return contract.ParamPublishResult{}, contract.ErrConflictingState.Clone().
					WithDetail("path", where).WithDetail("why", why).WithDetail("code", code)
			}
		}
		return contract.ParamPublishResult{}, downstream("config", err)
	}
	if len(receipt.Olds) != len(list) {
		// 通道回带的旧值与提交条数不等，说明它没按「一次发布」处理这批改动。
		// 此时版本号已经产生，不能假装成功——如实报依赖不可用，让人去查通道。
		s.emit(ctx, sess, "publish_params", "params", auditcontract.ResultError, map[string]any{
			"why": "通道回执的旧值条数与提交不符",
		})
		return contract.ParamPublishResult{}, contract.ErrDependencyUnavailable.Clone().
			WithDetail("why", "配置通道回执与提交不符").WithDetail("version", receipt.Version)
	}
	if err := s.complete(ctx, sess, "publish_params", req.IdempotencyKey, receipt.Version); err != nil {
		return contract.ParamPublishResult{}, err
	}
	// 指标按**叶子**计数：批量的权重等于它实际改了几项，
	// 否则「今天改了多少个配置项」会因为走了参数页而凭空缩水。
	s.meter.Counter(contract.MetricConfigChangeTotal).Add(float64(len(list)))

	out := contract.ParamPublishResult{
		Version: receipt.Version, Fingerprint: receipt.Fingerprint,
		Changes: make([]contract.ParamChangeView, 0, len(list)),
	}
	for i, p := range list {
		// 旧值以**通道发布前读到的**为准（receipt.Olds），不用本方法前面那次 Get：
		// 两次读之间有并发窗口，回执必须说通道实际改掉了什么。
		old := p.old
		if strings.TrimSpace(receipt.Olds[i]) != "" {
			old = receipt.Olds[i]
		}
		if old == p.value {
			continue // 与发布前的生效值相同 → 这一版没改它，不进回执
		}
		out.Changes = append(out.Changes, contract.ParamChangeView{
			Path: p.path, Old: old, New: p.value, RequiresRestart: p.restart,
		})
		if p.restart {
			out.RequiresRestart = true
		}
	}
	s.emit(ctx, sess, "publish_params", "params", auditcontract.ResultSuccess, map[string]any{
		"version": receipt.Version, "edits": len(list), "changed": len(out.Changes),
	})
	return out, nil
}
