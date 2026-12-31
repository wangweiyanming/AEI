package sqlcore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aei/aei/internal/platform/errors"
	rdbms "github.com/aei/aei/internal/storage/rdbms/contract"
)

// Step 是一对迁移脚本（前向 + 回滚）。
//
// 依据 6.6.6：migrations/ 与业务代码分离存放，每个迁移必须配回滚脚本。
// 缺 .down.sql 的迁移一律拒绝加载。
type Step struct {
	Version string // 形如 0001
	Name    string // 形如 init
	Up      string // 前向脚本内容
	Down    string // 回滚脚本内容
}

// relMigrations 是迁移脚本在各类交付布局里的相对位置（SQLite 视角的默认值）。
const relMigrations = "migrations/sqlite"

// dialectDir 把方言名映射到迁移子目录名。
//
// **迁移脚本按方言分目录**：同一句 DDL 在 SQLite 与 PostgreSQL 上不是一回事
// （自增列、布尔、时间类型、IF NOT EXISTS 的适用范围都不同），
// 一份脚本两头跑的结果是「在一个库上能建、在另一个库上报错」——
// 而报错发生在安装那一步，装不上的人第一个怀疑的是包坏了。
func dialectDir(dialect string) string {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "postgres", "postgresql", "pg", "cockroach":
		return "postgres"
	default:
		return "sqlite"
	}
}

// MigrationsDir 返回迁移脚本根目录。
//
// **不能只看当前目录**：安装器是「一键装」的入口，用户会在任何目录下敲
// `aei init`；而按当前目录找迁移脚本，一旦找错地方 `LoadMigrations` 只会
// 返回空列表（不报错），于是「库已初始化并迁移到 x.y」这句报告就成了假话——
// 库里一张业务表都没有，安装却报成功。
//
// 优先级：显式环境变量 → 可执行文件相邻的三种布局 → 当前目录（开发态）。
// 三种布局分别对应：单文件平铺（`aei` 与 `migrations/` 同级）、
// 离线包（`bin/aei` 与 `../migrations/`）、系统前缀（`bin/aei` 与 `../share/aei/migrations/`）。
//
// `AEI_MIGRATIONS_DIR` 是**方言无关**的显式覆盖：设了就只认它，
// 因为设它的人已经知道自己在指向哪一份脚本。
func MigrationsDir() string { return MigrationsDirFor("sqlite") }

// MigrationsDirFor 返回给定方言的迁移脚本根目录。
//
// **为什么必须带方言**：之前这条链只认 `migrations/sqlite`，
// 于是 `AEI_PG_DSN` 配上之后，跑在 PostgreSQL 上的仍是 SQLite 那份 DDL——
// `doctor` 报 PostgreSQL `ok`，业务表却在另一个库（或根本没建）。
// 建库这一步的判据是「按哪个方言建的」，不是「连不连得上」。
func MigrationsDirFor(dialect string) string {
	if v := os.Getenv("AEI_MIGRATIONS_DIR"); v != "" {
		return v
	}
	sub := dialectDir(dialect)
	for _, c := range migrationCandidates(sub) {
		if hasMigrations(c) {
			return c
		}
	}
	// 一个都找不到时返回开发态的默认值：错误由调用方（Migrate）报，
	// 而不是在这里 panic——「没找到」与「读不了」是两件事。
	return filepath.Join("migrations", sub)
}

// migrationsDir 是**本实例实际连接的那个库**对应的目录。
//
// 与 `MigrationsDir()` 的区别：这里取的是 `s.dialect.Name`，即连接时的那个方言。
// 库里是什么方言，就建哪一份表——两者不一致时，迁移会被当成「跑过了」。
func (s *Store) migrationsDir() string { return MigrationsDirFor(s.dialect.Name) }

// migrationCandidates 返回候选目录，按优先级从高到低。
func migrationCandidates(sub string) []string {
	out := make([]string, 0, 4)
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		out = append(out,
			filepath.Join(dir, "migrations", sub),
			filepath.Join(dir, "..", "migrations", sub),
			filepath.Join(dir, "..", "share", "aei", "migrations", sub),
		)
	}
	return append(out, filepath.Join("migrations", sub))
}

// hasMigrations 判断目录里是否有前向脚本。
func hasMigrations(dir string) bool {
	ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	return err == nil && len(ups) > 0
}

// LoadMigrations 扫描目录内的 *.up.sql / *.down.sql 成对脚本。
func LoadMigrations(dir string) ([]Step, error) {
	ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil {
		return nil, errors.Wrap(rdbms.ErrBadStatement.Code, "迁移目录不可读", err)
	}
	sort.Strings(ups)
	var steps []Step
	for _, up := range ups {
		base := strings.TrimSuffix(filepath.Base(up), ".up.sql")
		down := filepath.Join(dir, base+".down.sql")
		upBody, err := os.ReadFile(up)
		if err != nil {
			return nil, errors.Wrap(rdbms.ErrBadStatement.Code, "前向脚本不可读："+base, err)
		}
		downBody, err := os.ReadFile(down)
		if err != nil {
			// 缺回滚脚本即拒绝加载——这是 6.6.6 的硬要求。
			return nil, errors.Wrap(rdbms.ErrBadStatement.Code,
				"迁移缺少回滚脚本（必须配 .down.sql）："+base, err)
		}
		version, name := splitBase(base)
		steps = append(steps, Step{Version: version, Name: name, Up: string(upBody), Down: string(downBody)})
	}
	return steps, nil
}

func splitBase(base string) (version, name string) {
	if i := strings.Index(base, "_"); i > 0 {
		return base[:i], base[i+1:]
	}
	return base, base
}

func (s *Store) ensureMigrationTable(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at TEXT NOT NULL,
		rollback_script_ref TEXT NOT NULL
	)`)
	return err
}

func (s *Store) currentVersion(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version DESC")
	if err != nil {
		return "", s.wrap(err)
	}
	defer rows.Close()
	if rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return "", s.wrap(err)
		}
		return v, nil
	}
	return "", nil
}

func (s *Store) applyStep(ctx context.Context, st Step) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return s.wrap(err)
	}
	if _, err := tx.ExecContext(ctx, st.Up); err != nil {
		_ = tx.Rollback()
		return errors.Wrap(rdbms.ErrBadStatement.Code, "前向脚本执行失败："+st.Version, err)
	}
	ref := "migrations/" + s.dialect.Name + "/" + st.Version + "_" + st.Name + ".down.sql"
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO schema_migrations (version, name, applied_at, rollback_script_ref) VALUES ("+
			s.dialect.Placeholder(1)+", "+s.dialect.Placeholder(2)+", "+s.dialect.Placeholder(3)+", "+s.dialect.Placeholder(4)+")",
		st.Version, st.Name, time.Now().UTC().Format(time.RFC3339), ref); err != nil {
		_ = tx.Rollback()
		return s.wrap(err)
	}
	if err := tx.Commit(); err != nil {
		return s.wrap(err)
	}
	return nil
}

// Rollback 执行回滚脚本，把 schema 回退到指定版本之前。
// 契约卡要求"任意版本可回滚且回滚后行为一致"，故回滚同样记录到 schema_migrations。
func (s *Store) Rollback(ctx context.Context, target string) ([]string, error) {
	steps, err := LoadMigrations(s.migrationsDir())
	if err != nil {
		return nil, err
	}
	current, err := s.currentVersion(ctx)
	if err != nil {
		return nil, err
	}
	var done []string
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if !after(current, st.Version) && current != st.Version {
			continue
		}
		if after(target, st.Version) || target == st.Version {
			break
		}
		if _, err := s.db.ExecContext(ctx, st.Down); err != nil {
			return done, errors.Wrap(rdbms.ErrBadStatement.Code, "回滚脚本执行失败："+st.Version, err)
		}
		if _, err := s.db.ExecContext(ctx,
			"DELETE FROM schema_migrations WHERE version = "+s.dialect.Placeholder(1), st.Version); err != nil {
			return done, s.wrap(err)
		}
		current = st.Version
		done = append(done, st.Version+" "+st.Name)
	}
	return done, nil
}

// SchemaVersion 是本构建期望的 schema 版本。
//
// **迁移脚本是文件系统加载的（不是 go:embed）**，所以「二进制里的代码」与
// 「旁边那袋脚本」是两件可以各自不同步的东西。部署时漏传新脚本，
// `aei init` 会「迁到目录里最高的那一版」然后报成功——2026-11-17 实测
// 就是这么撞的：容器里的目录停在 0014，0015–0019 五个脚本没传，
// C14/C31/旧C35 的落库 store 静默回退进程内，创建 Agent 报 503、
// 自动萃取报 422，而安装日志里一路「迁移成功」。
//
// 常量与仓库脚本由 TestSchemaVersionMatchesScripts 互相钉住：
// 加一条迁移忘了改这里，测试红；改了这里脚本没落，测试也红。
//
// （X6）：0029 → 0030，旧C74 的采样点与缺口落库（`sensor_points` /
// `sensor_gaps` 两张表）。加这两张表的理由不是「文件不好」，是**文件实现的
// 窗口读是 O(总量)**：实测 6.9 µs/行，20 测点的站点跑满一天一次读 2.4 秒、
// 30 天 71 秒，且同一个代价还压在重启建索引上（6.42）。
//
// （替身第四批第一件）：0030 → 0031，旧C19 的断点落库
// （`source_checkpoints` 一张表）。这条迁移与 0030 是**相反方向**的同一类
// 问题：0030 换掉的是"读得慢"的文件实现，这一条换掉的是"重启就没"的
// 进程内 map——前者的错是慢，后者的错是**静默重取**（水位回零，下一次
// 调度从批次 1 重来，源系统看到重复读、下游看到重复入库，而日志里一声
// 不响）。一张表就够了：断点是每连接一行、覆盖写，批号与水位只在 payload 里。
// 基线：0001_lite_baseline 加 0002_agent_scopes
// （以 Agent 为中心的经验归属域与专业范围投影）。
const SchemaVersion = "0002"

// LatestScriptVersion 返回目录里最高的迁移版本（空目录返回空串）。
func LatestScriptVersion(dir string) (string, error) {
	steps, err := LoadMigrations(dir)
	if err != nil {
		return "", err
	}
	if len(steps) == 0 {
		return "", nil
	}
	return steps[len(steps)-1].Version, nil
}

// VerifyScripts 校验本实例要用的那份脚本是否完整到本构建期望的版本。
//
// 调用点在安装（C30 的 schema 步骤）——那里是唯一能「在写任何数据之前
// 就叫停」的位置。**不放在 Migrate 里**：Migrate 也服务于测试夹具与
// 单步回滚，把构建级期望塞进通用迁移语义会让「迁一部分」变成不可能。
func (s *Store) VerifyScripts() error {
	dir := s.migrationsDir()
	steps, err := LoadMigrations(dir)
	if err != nil {
		return err
	}
	if len(steps) == 0 {
		return errors.Wrap(rdbms.ErrBadStatement.Code,
			"迁移脚本目录为空，本构建期望 "+SchemaVersion+"："+dir, nil).
			WithDetail("expected", SchemaVersion).
			WithDetail("dir", dir)
	}
	latest := steps[len(steps)-1].Version
	if after(SchemaVersion, latest) {
		miss := missingVersions(steps)
		return errors.Wrap(rdbms.ErrBadStatement.Code,
			"迁移脚本不完整：本构建期望 "+SchemaVersion+"，目录里最高只有 "+latest+
				"（缺 "+strings.Join(miss, ", ")+"；"+dir+"）——此时继续安装会得到一个"+
				"「看起来装好了」的库：落库 store 会静默回退到进程内，运行后才以 503/422 暴露", nil).
			WithDetail("expected", SchemaVersion).
			WithDetail("actual", latest).
			WithDetail("missing", strings.Join(miss, ",")).
			WithDetail("dir", dir)
	}
	return nil
}

// missingVersions 列出 0001..SchemaVersion 之间目录里缺的版本。
//
// 只按连续段算：脚本编号本来就不该跳号，跳号本身就是需要人看一眼的状态。
func missingVersions(steps []Step) []string {
	have := make(map[string]bool, len(steps))
	for _, st := range steps {
		have[st.Version] = true
	}
	var miss []string
	n := 0
	fmt.Sscanf(SchemaVersion, "%d", &n)
	for i := 1; i <= n; i++ {
		v := fmt.Sprintf("%04d", i)
		if !have[v] {
			miss = append(miss, v)
		}
	}
	return miss
}

// after 比较迁移版本号（字典序等价于数值序，因定长补零）。
func after(a, b string) bool { return strings.Compare(a, b) > 0 }

// String 便于日志输出。
func (st Step) String() string { return fmt.Sprintf("%s_%s", st.Version, st.Name) }
