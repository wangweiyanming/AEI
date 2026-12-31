package installer

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// 数据目录的子结构。
var dataSubdirs = []string{"data", "logs", "config"}

// configFileName 主配置文件名。
const configFileName = "aei.yaml"

// Install 执行安装（契约入口二）。
//
// 判定顺序固定：**画像校验 → 端口 → 路径与实例存在性（409）→ 预检（422，
// 仅 `block` 拦截）→ 生成 `rollback_ref` → 建目录与初始化 → 注册服务
// → 首次自检 → 落台账**。
//
// 三处最容易写反的地方，都在下面的注释里点名了位置。
func (s *Service) Install(ctx context.Context, req contract.InstallRequest) (contract.Result, error) {
	p := req.Profile.Normalize()
	res := contract.Result{Op: contract.OpInstall, Mode: p.Mode, Version: s.version}
	started := s.now()
	s.counter(MetricInstallTotal).Inc()

	err := s.install(ctx, &res, p)
	res.OK = err == nil
	if err != nil {
		s.counter(MetricInstallFailTotal).Inc()
	}
	s.histogram(MetricInstallDurationMs).Observe(elapsedMs(started, s.now()))
	s.audit(ctx, "install", p.DataDir, resultOf(err), reasonOf(err), map[string]any{
		"mode":         string(p.Mode),
		"version":      s.version,
		"rollback_ref": res.RollbackRef,
		"offline":      p.Offline,
	})
	return res, err
}

// install 是安装的主体（把 error 汇总在一处，便于统一记账）。
func (s *Service) install(ctx context.Context, res *contract.Result, p contract.Profile) (err error) {
	if err := p.Validate(); err != nil {
		return err
	}
	// **绝对路径**：相对路径在安装成功后就没有意义了——服务的工作目录
	// 是它自己注册的那一个，而"安装时在哪个目录敲的命令"不会被记住
	if !filepath.IsAbs(p.DataDir) {
		return contract.ErrBadTarget.Clone().WithDetail("field", "data_dir").WithDetail("why", "必须是绝对路径")
	}
	if err := s.requirePorts("store", "storage", "schema", "secrets", "accounts", "registrar"); err != nil {
		return err
	}

	// ① 实例存在性 —— **排在预检之前**。
	// 预检要读数据目录的可用空间，而一个属于另一个实例的目录，
	// 它给出的磁盘结论没有意义；更重要的是，装过的机器上重跑一次
	// `install` 是照着旧文档操作时最常见的一步，用户需要先看到
	// "已经装过了，请用 upgrade"这条事实，而不是一屏预检结果
	rec, exists, err := s.store.Latest(ctx, p.DataDir)
	if err != nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "store").WithDetail("cause", redact(err.Error()))
	}
	if exists && rec.State != contract.StateRolledBack {
		return contract.ErrInstanceExists.
			WithDetail("state", string(rec.State)).
			WithDetail("version", rec.Version).
			WithDetail("advice", existsAdvice(rec.State, rec.Version))
	}

	plan := []contract.StepName{
		contract.StepPrecheck, contract.StepResolveInstance, contract.StepInitDirs,
		contract.StepInitSchema, contract.StepInitAdmin, contract.StepInitCredentials,
		contract.StepFetchAssets, contract.StepRegisterService, contract.StepDoctor,
	}
	r := s.startRun(ctx, contract.OpInstall, plan)
	res.TaskID = r.taskID
	// 命名返回值 + defer：无论从哪一处返回，步骤与任务终态都会被写上。
	// 三个入口各写一遍 `finish` 的话，必然有一处漏掉，而漏掉的那一处
	// 会让 `Progress` 永远显示 `running`
	defer func() {
		res.Steps = r.stepsDone()
		r.finish(err)
	}()

	// ② 预检 —— **以后跑的这一份为准**。`req.PrecheckReport` 只用于对号：
	// 允许调用方送一份"通过"的报告来绕过预检，等于把"不做带病安装"
	// 这条验收标准交给调用方自己去守
	rep, perr := s.Precheck(ctx, contract.PrecheckRequest{Mode: p.Mode, DataDir: p.DataDir, Port: p.Port})
	switch {
	case perr != nil:
		r.mark(contract.StepPrecheck, contract.StepFailed, redact(perr.Error()))
		return perr
	case rep.Verdict == contract.VerdictBlock:
		s.counter(MetricPrecheckBlock).Inc()
		r.mark(contract.StepPrecheck, contract.StepFailed, summarizeReport(rep))
		return contract.ErrPrecheckBlocked.
			WithDetail("blockers", blockerNames(rep)).
			WithDetail("advice", blockerAdvices(rep))
	case rep.Verdict == contract.VerdictWarn:
		r.mark(contract.StepPrecheck, contract.StepSucceeded, summarizeReport(rep)+"（有警告，可安装）")
	default:
		r.mark(contract.StepPrecheck, contract.StepSucceeded, summarizeReport(rep))
	}
	r.mark(contract.StepResolveInstance, contract.StepSucceeded, "无既有实例，按全新安装处理")

	// ③ `rollback_ref` 在**第一次写入之前**生成。
	// 等失败时才生成，那时"安装前的状态"已经不存在了
	instanceID := s.newID("inst")
	rollbackRef := filepath.Join(p.DataDir, ".aei-rollback", instanceID)
	res.RollbackRef = rollbackRef

	// 目录是否已存在决定"回滚要不要删它"：删掉一个本来就在的目录，
	// 就是把别人的数据当成自己装的
	_, preExists, statErr := s.storage.Stat(ctx, p.DataDir)
	if statErr != nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "storage").WithDetail("cause", redact(statErr.Error()))
	}
	created := []string{}
	if !preExists {
		created = append(created, p.DataDir)
	}

	// ④ 台账先记 `installing`：进程被杀、机器断电之后，这是唯一能识别
	// "半装"的线索。写不进只告警——台账不可用不该让一次能成功的安装失败，
	// 但那时健康态会点名
	s.appendRecord(ctx, contract.Record{
		InstanceID:  instanceID,
		Mode:        p.Mode,
		Version:     s.version,
		DataDir:     p.DataDir,
		State:       contract.StateInstalling,
		InstalledAt: s.now(),
		RollbackRef: rollbackRef,
		Actor:       contract.Component,
	})

	stages := []func(*run) error{
		func(r *run) error {
			return r.step(contract.StepInitDirs, func(ctx context.Context) (string, error) {
				for _, sub := range append([]string{""}, dataSubdirs...) {
					dir := filepath.Join(p.DataDir, sub)
					if err := s.storage.EnsureDir(ctx, dir, 0o750); err != nil {
						return "", err
					}
				}
				return "数据目录 " + p.DataDir + "（含 " + strings.Join(dataSubdirs, " / ") + "）", nil
			})
		},
		func(r *run) error {
			return r.step(contract.StepInitSchema, func(ctx context.Context) (string, error) {
				if err := s.schema.Migrate(ctx, contract.MigrateRequest{
					DataDir: p.DataDir, Mode: p.Mode, ToVersion: s.version,
				}); err != nil {
					return "", err
				}
				return "库已初始化并迁移到 " + s.version, nil
			})
		},
		func(r *run) error { return s.stepInitAdmin(r, res, p) },
		func(r *run) error { return s.stepInitCredentials(r, p, instanceID) },
		func(r *run) error { return s.stepFetchAssets(r, p) },
		func(r *run) error { return s.stepRegister(r, p) },
		func(r *run) error { return s.stepDoctor(r, p) },
	}
	for _, st := range stages {
		if err := st(r); err != nil {
			return s.rollbackInstall(ctx, r, created, instanceID, p, err)
		}
	}

	// 成功：台账追加 installed（**只增不改**，见 `contract.Record`）
	s.appendRecord(ctx, contract.Record{
		InstanceID:  instanceID,
		Mode:        p.Mode,
		Version:     s.version,
		DataDir:     p.DataDir,
		State:       contract.StateInstalled,
		InstalledAt: s.now(),
		RollbackRef: rollbackRef,
		Actor:       contract.Component,
	})
	return nil
}

// stepInitAdmin 生成首个管理员账号。
//
// **已存在时不重置口令**：重复安装的第二次会走到这一步，而"重装时把管理员
// 口令重置掉"是最容易发生、也最容易被忽略的一类破坏——用户重装是为了修
// 别的问题，结果把自己锁在门外
func (s *Service) stepInitAdmin(r *run, res *contract.Result, p contract.Profile) error {
	return r.step(contract.StepInitAdmin, func(ctx context.Context) (string, error) {
		acct, existed, err := s.accounts.CreateFirstAdmin(ctx, contract.CreateAdminRequest{
			Locale: p.Locale,
			Actor:  contract.Component,
		})
		if err != nil {
			return "", err
		}
		if existed {
			return "首个管理员已存在（" + acct.AccountID + "），未重置口令", nil
		}
		// **初始口令只经这一个字段传出一次**，不进 Step.Detail——
		// 步骤详情会进安装日志，而日志会被整段贴进工单
		res.AdminSecret = acct.InitialSecret
		return "首个管理员已创建（" + acct.AccountID + "）；初始口令仅在本次输出中显示一次", nil
	})
}

// stepInitCredentials 初始化安装期凭据，并把引用写进配置。
//
// 6.9.7 步骤③：**凭据只写 `vault://…` 引用，安装过程不落任何明文**。
// 这条在这里落成一个会失败的检查：拿回来的引用不以 `vault://` 开头即拒绝
// 写入，而不是"照抄进配置并告警"——告警之后继续写，泄露已经发生了
func (s *Service) stepInitCredentials(r *run, p contract.Profile, instanceID string) error {
	return r.step(contract.StepInitCredentials, func(ctx context.Context) (string, error) {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return "", err
		}
		ref, err := s.secrets.Put(ctx, contract.PutSecretRequest{
			Namespace: "install",
			Name:      "session-signing/" + instanceID,
			Value:     secret,
			Caller:    contract.Component,
		})
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(ref, "vault://") {
			return "", contract.ErrPlaintextCredential.Clone().WithDetail("field", "session_signing_ref")
		}
		// **逐行写**，不是 `joinDetail`。
		//
		// `joinDetail` 是给人看的详情串，用中文分号「；」连接；拿它拼配置文件，
		// 得到的是一行 `profile: single；data_dir: ...`——读侧按行切、按冒号切，
		// 只会切出第一条，`data_dir` 永远读不到。现象是：安装报告全部 ok、
		// 文件确实存在，而 `aei serve` 认为「未安装」，落回内存库与 8080 端口。
		// 装完的服务看起来正常，重启后数据全没——最难查的那一类。
		cfg := strings.Join([]string{
			"profile: " + string(p.Mode),
			"data_dir: " + p.DataDir,
			"port: " + strconv.Itoa(p.Port),
			"locale: " + p.Locale,
			"session_signing: " + ref,
		}, "\n")
		cfgPath := filepath.Join(p.DataDir, "config", configFileName)
		if err := s.storage.WriteFile(ctx, cfgPath, []byte(cfg+"\n"), 0o600); err != nil {
			return "", err
		}
		return "凭据已由 C20 保管，配置只留 vault:// 引用", nil
	})
}

// stepFetchAssets 下载可选资产。
//
// 三种情形互不相同，**都不能合并成一个"没下载"**：
//   - 没指定 → 跳过（用户没要）
//   - 离线 → 跳过（用户选的，可稍后补装）
//   - 端口没装配 → **失败**（用户要了、也不是离线，但下不了）
//
// 把第三种也当成跳过，用户会在几天后发现模型不存在，而安装日志里
// 写着"跳过：未指定可选资产"
func (s *Service) stepFetchAssets(r *run, p contract.Profile) error {
	if len(p.WithModels) == 0 {
		r.skip(contract.StepFetchAssets, "未指定可选资产（with_models 为空）")
		return nil
	}
	if p.Offline {
		r.skip(contract.StepFetchAssets, "离线模式：不下载可选资产，可稍后用离线包补装")
		return nil
	}
	return r.step(contract.StepFetchAssets, func(ctx context.Context) (string, error) {
		// 端口缺失记在**这一步里**：在步骤之外直接返回的话，报告里
		// 最后一条是 `init-credentials`，读的人会以为是凭据那一步坏的
		if s.downloader == nil {
			return "", contract.ErrRegistrationFailed.Clone().WithDetail("why", "可选资产下载端口未装配")
		}
		for _, src := range p.WithModels {
			dest := filepath.Join(p.DataDir, "models", filepath.Base(src))
			if _, err := s.downloader.Fetch(ctx, contract.FetchRequest{URL: src, Dest: dest}); err != nil {
				return "", err
			}
		}
		return "已下载 " + strconv.Itoa(len(p.WithModels)) + " 项可选资产", nil
	})
}

// stepRegister 注册服务并设为开机自启。
//
// 平台不支持时**降级为手动启动并如实记录**，不伪造一次成功：
// 注册失败之后系统里留下的是一个"文件都在、但开不了机"的目录，
// 而它看起来和装好了一模一样
func (s *Service) stepRegister(r *run, p contract.Profile) error {
	if s.registrar == nil {
		return contract.ErrPortUnavailable.Clone().WithDetail("port", "registrar")
	}
	if !s.registrar.Supported() {
		r.skip(contract.StepRegisterService, "当前平台不支持服务注册，降级为手动启动：aei serve")
		return nil
	}
	return r.step(contract.StepRegisterService, func(ctx context.Context) (string, error) {
		// 二进制先落进实例内，再让服务定义指向它。指向 `s.binaryPath`
		// 等于指向当前解压包：删包、换机、换版本之后服务就找不到可执行文件，
		// 而安装报告里每一步都是 ok。
		dst, _, _, err := s.placeBinary(ctx, p.DataDir)
		if err != nil {
			return "", err
		}
		spec := contract.ServiceSpec{
			Name:      "aei",
			Binary:    dst,
			Args:      []string{"serve", "--data-dir", p.DataDir},
			DataDir:   p.DataDir,
			Port:      p.Port,
			AutoStart: true,
		}
		if err := s.registrar.Register(ctx, spec); err != nil {
			return "", contract.ErrRegistrationFailed.Clone().WithDetail("cause", redact(err.Error()))
		}
		return "服务已注册并设为开机自启（" + p.DataDir + "，二进制 " + dst + "）", nil
	})
}

// stepDoctor 首次启动自检。
//
// 再跑一次预检而不是复用前面那份：前面那份是**安装前**的环境，
// 而这一步要回答的是"装完之后还能不能跑"——目录建了、库迁了、
// 服务注册了，任何一项做坏了都会在这里显形
func (s *Service) stepDoctor(r *run, p contract.Profile) error {
	return r.step(contract.StepDoctor, func(ctx context.Context) (string, error) {
		rep, err := s.Precheck(ctx, contract.PrecheckRequest{Mode: p.Mode, DataDir: p.DataDir, Port: p.Port})
		if err != nil {
			return "", err
		}
		if rep.Verdict == contract.VerdictBlock {
			return "", contract.ErrPrecheckBlocked.
				WithDetail("stage", "doctor").
				WithDetail("blockers", blockerNames(rep)).
				WithDetail("advice", blockerAdvices(rep))
		}
		return fmt.Sprintf("首次启动自检通过；访问 http://127.0.0.1:%d 进入用户站点（C33）注册 / 登录",
			p.Port), nil
	})
}

// rollbackInstall 回滚一次失败的安装。
//
// **不留半装状态**：已经建出来的目录要删掉。回滚也失败时，结论必须盖过
// 原始失败——"装失败且回滚失败"是一个需要人工介入的状态，
// 而"装失败"不是。用原始错误盖住回滚失败，用户会以为重跑一次就好
func (s *Service) rollbackInstall(ctx context.Context, r *run, created []string, instanceID string, p contract.Profile, cause error) error {
	s.counter(MetricInstallRollback).Inc()
	rbErr := r.step(contract.StepRollback, func(ctx context.Context) (string, error) {
		// 逆序删：后建的先删
		for i := len(created) - 1; i >= 0; i-- {
			if err := s.storage.Remove(ctx, created[i]); err != nil {
				return "", err
			}
		}
		if len(created) == 0 {
			return "本次安装未创建新目录（数据目录原本已存在），无需删除", nil
		}
		return "已删除本次创建的数据目录，回到安装前状态", nil
	})

	state := contract.StateRolledBack
	out := cause
	if rbErr != nil {
		state = contract.StateFailed
		// **原始原因进 `Cause`**：`Error()` 只渲染码与消息，挂在 `Details`
		// 里的东西在安装日志里看不见——而排障要看的第一件事，
		// 就是「原本是为什么失败的」
		fail := contract.ErrRollbackFailed.Clone()
		fail.Cause = cause
		out = fail.WithDetail("rollback", redact(rbErr.Error()))
	}
	s.appendRecord(ctx, contract.Record{
		InstanceID:  instanceID,
		Mode:        p.Mode,
		Version:     s.version,
		DataDir:     p.DataDir,
		State:       state,
		InstalledAt: s.now(),
		RollbackRef: "",
		Actor:       contract.Component,
	})
	return out
}

// existsAdvice 给出"已存在实例"时的可执行建议。
func existsAdvice(state contract.InstanceState, version string) string {
	switch state {
	case contract.StateInstalling:
		return "上一次安装未完成（半装）：请先执行 aei rollback 回到安装前状态，再决定重装或升级"
	case contract.StateInstalled:
		return "已安装 " + version + "：升级用 aei upgrade，卸载用 aei uninstall，重复安装不会覆盖既有数据"
	case contract.StateFailed:
		return "上次安装失败且回滚未完成：请按 install_records 里的 rollback_ref 人工恢复后再重试"
	default:
		return "已存在安装实例：请先卸载或升级"
	}
}

// resultOf 把错误映射成审计里的结论词。
func resultOf(err error) string {
	if err == nil {
		return "success"
	}
	return "failure"
}

// reasonOf 取错误消息（成功时为空）。
func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	return redact(err.Error())
}
