package contract

// 执行快照与回放。
//
// 这一组类型与 C14 的**装配快照**（`creator.Snapshot` / `Restore`）是两件事，
// 四条不许混：
//
//  1. 回答的问题不同：C14 记的是"装的是什么"（装配版本、模块、组件清单），
//     本文件记的是"这一次跑到哪一步了"（已完成节点、各节点输出的摘要、待执行节点）。
//  2. 能不能写不同：装配快照可以 `Restore`（回滚会改实例的装配字段、落决策链），
//     执行快照**只读**——回放不改任何执行状态、不重放任何副作用。
//     方向反过来的代价最贵：一份"调试材料"能把生产实例的装配改回去，那它就是一把钥匙。
//  3. 标识不同域：本组件的快照标识是 `runtime:esnap:<run_id>:<seq>`，
//     C14 的是 `creator:snap:<agent_id>:v<n>`。两个域号一眼能分开，
//     "把装配快照当执行快照回放"这种事在取回那一步就会失败，不会走到比对。
//  4. 入口不同名：本组件只有 `Capture` / `GetExecutionSnapshot` / `Replay`。
//     **`Restore` 这个名字在这里不存在**——"恢复"在装配快照那边已经被占了；
//     同一个词指两件事，下一次谁写了 `Restore` 都会被读成"回滚实例装配"。
//
// 四条里真正拦得住事故的是第 2 条与第 3 条：第 2 条让"回放"不可能产生外部动作，
// 第 3 条让"拿错快照"在最早的一步就暴露。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	dc "github.com/aei/aei/internal/governance/decisionchain/contract"
	"github.com/aei/aei/internal/platform/canonical"
	"github.com/aei/aei/internal/platform/errors"
)

// 快照标识的前缀（**与 C14 的 `creator:snap:` 分开**）。
const snapshotPrefix = "runtime:esnap:"

// SnapshotRefFor 执行快照的标识：`runtime:esnap:<run_id>:<seq>`。
//
// 标识里带序号是为了让"同一 run 的第 3 份快照"能被**直接点名**：
// 事后复盘要问的是"第 5 个节点之后那份"，而不是"最早那份"。
func SnapshotRefFor(runID string, seq int) string {
	return snapshotPrefix + runID + ":" + strconv.Itoa(seq)
}

// 回放注记的两个取值（`ReplayResult.Planned` 用）。
const (
	// NoteWouldExecute 这一步**会**产生外部副作用（dispatch 类），但回放里一次都没有发。
	NoteWouldExecute = "would_execute"
	// NoteWouldRun 这一步会执行，但本组件知道它不动外部系统。
	//
	// 为什么 tool 也在这里而不在 `would_execute`：C17 看不到工具内部是否动外部系统
	// （工具由 旧C51 自己声明副作用），把 tool 一并标成"会产生副作用"等于让
	// "有哪些东西真的动过外面"这句话失去区分度——而它恰恰是复盘时最要紧的一句。
	NoteWouldRun = "would_run"
)

// 决策链里的结局取值（与 `recordChain` 的调用一致，**两边必须同词**）。
const (
	// ChainResultSucceeded 跑完了。
	ChainResultSucceeded = "run_succeeded"
	// ChainResultFailed 失败了。
	ChainResultFailed = "run_failed"
	// ChainResultAborted 被中止了。
	ChainResultAborted = "abort"
)

// SnapshotNode 快照里一个已经发生过的节点。
type SnapshotNode struct {
	// NodeID 节点标识。
	NodeID string `json:"node_id"`
	// Seq 该节点在轨迹里的序号（从 1 开始）。
	Seq int `json:"seq"`
	// Type 节点类型。
	Type NodeType `json:"type"`
	// Status 落点（passed / failed / paused / skipped）。
	Status StepStatus `json:"status"`
	// Attempts 实际尝试次数。
	Attempts int `json:"attempts"`
	// Digest 该节点**输出的摘要**（`OutputDigest`）。
	//
	// 存摘要不存本体：输出的本体可能是一份文档、一张图、一次模型应答，
	// 把它们抄进快照会让快照变成第二份产物库；摘要回答的是
	// "回放出来的这一段，与当时跑出来的那一段是不是同一段"。
	Digest string `json:"digest"`
	// IORefs 输出的外部引用（与轨迹里那一份同源）。
	IORefs []string `json:"io_refs,omitempty"`
	// EndedAt 结束时刻。
	EndedAt time.Time `json:"ended_at"`
}

// PendingNode 截取时刻**还没跑**的节点。
type PendingNode struct {
	// NodeID 节点标识。
	NodeID string `json:"node_id"`
	// Type 节点类型。
	Type NodeType `json:"type"`
	// WouldExecute 这一步会不会动外部系统（见 `NodeType.External`）。
	WouldExecute bool `json:"would_execute,omitempty"`
}

// ExecutionSnapshot 一份执行快照（**只读材料，不是装配快照**）。
type ExecutionSnapshot struct {
	// SnapshotID 快照标识（`SnapshotRefFor`）；与 `RunID` + `Seq` 必须自洽。
	SnapshotID string `json:"snapshot_id"`
	// Seq 同一 run 内的序号（从 1 递增）。多份快照靠它定位。
	Seq int `json:"seq"`
	// RunID 所属 run。
	RunID string `json:"run_id"`
	// At 截取时刻。
	At time.Time `json:"at"`

	// State 截取时该 run 的状态。
	State RunState `json:"state"`
	// Current 截取时所在的节点（刚跑完的那个）。
	Current string `json:"current,omitempty"`
	// Error 截取时的失败/中止原因（`State` 为终态时才有值）。
	//
	// 存它是因为"为什么停的"是复盘的第一问；没有它，回放只能重建到
	// "停在这一步"，说不出"为什么停"。
	Error string `json:"error,omitempty"`

	// TaskID 入口的任务标识。
	TaskID string `json:"task_id"`
	// TraceID 追踪标识（核对决策链就靠它）。
	TraceID string `json:"trace_id"`
	// AgentID 所属 Agent。
	AgentID string `json:"agent_id,omitempty"`
	// TenantID 租户。
	TenantID string `json:"tenant_id,omitempty"`

	// FlowID 流程标识。
	FlowID string `json:"flow_id"`
	// FlowVersion 流程版本。
	FlowVersion string `json:"flow_version"`
	// FlowFingerprint 流程指纹（同一份流程才谈得上"回放得出同一条轨迹"）。
	FlowFingerprint string `json:"flow_fingerprint"`

	// IdempotencyKey 本次 run 的**根幂等键**（`rt:<run_id>:*:<trace_id>`）。
	IdempotencyKey string `json:"idempotency_key"`
	// NodeKeys 逐节点幂等键（`rt:<run_id>:<node_id>:<trace_id>`）。
	//
	// 为什么要逐节点这一份：回放里"这一步本来会用哪个键发出去"必须答得出来——
	// 答不出来，"如果真发了会不会重发"就只能靠猜。
	NodeKeys map[string]string `json:"node_keys,omitempty"`

	// Completed 已完成节点序列（**按轨迹顺序**，跳过的也在里面）。
	Completed []SnapshotNode `json:"completed"`
	// Pending 截取时从当前位置**还走得到**、且尚未出现在轨迹里的节点。
	//
	// 为什么按可达性算而不是"流程里没跑过的全部"：分支未命中的那几条边
	// 是**永远不会**到的，把它们列成"待执行"会让"还剩几步"这个数没有意义。
	Pending []PendingNode `json:"pending,omitempty"`

	// ReplayOnly **恒为 true**（本期只做"快照 + 轨迹重建"，不做"从快照继续执行"）。
	//
	// 这一位不是自谦，是护栏：调用方看到 `false` 会以为可以拿它 resume，
	// 而 resume 只走 `Resume` + C24 的检查点——两条路各自负责一件事，
	// **从快照续跑一次派发都不该少、也不该多**，这件事本期没有做，就不许看起来像做了。
	ReplayOnly bool `json:"replay_only"`

	// Digest 快照自身的指纹（对着它回放，才知道回放的是哪一份）。
	Digest string `json:"digest,omitempty"`
}

// CaptureRequest 截一份执行快照。
type CaptureRequest struct {
	// RunID 运行标识，必填。
	RunID string `json:"run_id"`
	// AfterNode 这份快照是在哪个节点之后截的（自动截取时填；手工截取可空）。
	AfterNode string `json:"after_node,omitempty"`
	// Reason 截取原因（留给人看的一句话：为什么在这一步截）。
	Reason string `json:"reason,omitempty"`
}

// ReplayRequest 回放一份快照。
type ReplayRequest struct {
	// SnapshotID 快照标识（与 `Snapshot` 二选一）。
	SnapshotID string `json:"snapshot_id,omitempty"`
	// Snapshot 直接给一份快照内容（二选一：运维从别处导出的那一份没有本地存储）。
	//
	// 允许内联的另一个理由：**回放是只读的**，它不需要"这份快照在本机存过"
	// 这个前提；把前提加上，等于让"盘上数据被清理过之后就再也回放不了"。
	Snapshot *ExecutionSnapshot `json:"snapshot,omitempty"`
	// UptoSeq 回放到第几步（0 表示快照里的全部已完成节点）。
	UptoSeq int `json:"upto_seq,omitempty"`
	// TraceID 可选：核对哪条决策链（默认为快照自带的那个）。
	TraceID string `json:"trace_id,omitempty"`
}

// ReplayStep 回放重建出来的一步。
type ReplayStep struct {
	// NodeID 节点标识。
	NodeID string `json:"node_id"`
	// Seq 轨迹序号（重建时沿用快照里的序号，不重新编号——
	// 重新编号会让"轨迹与决策链对不上"这件事从序号上就看不出来）。
	Seq int `json:"seq,omitempty"`
	// Type 节点类型。
	Type NodeType `json:"type"`
	// Status 落点；`Planned` 里的步骤没有落点（它们还没跑）。
	Status StepStatus `json:"status,omitempty"`
	// Digest 输出摘要。
	Digest string `json:"digest,omitempty"`
	// IORefs 输出引用。
	IORefs []string `json:"io_refs,omitempty"`
	// Key 这一步本来会用哪个幂等键（待执行步骤才有意义）。
	Key string `json:"key,omitempty"`
	// Note 注记：`would_execute` / `would_run`。
	Note string `json:"note,omitempty"`
}

// ReplayResult 一次回放的结果。
type ReplayResult struct {
	// SnapshotID 回放的是哪一份。
	SnapshotID string `json:"snapshot_id"`
	// RunID 所属 run。
	RunID string `json:"run_id"`
	// UptoSeq 实际重建到第几步。
	UptoSeq int `json:"upto_seq"`
	// Steps 重建出的轨迹（**只含快照里已经发生过的节点**）。
	Steps []ReplayStep `json:"steps"`
	// Planned 截取时刻之后本该执行的节点。
	//
	// **它们一步都没有执行**：回放不放行任何动作。这一份清单的作用是
	// 让"如果继续跑会做什么"可读，而不是让回放去跑。
	Planned []ReplayStep `json:"planned,omitempty"`
	// WouldExecute `Planned` 里会动外部系统的那些节点号。
	WouldExecute []string `json:"would_execute,omitempty"`
	// ChainChecked 是否与决策链核对过（没装 C19 时为 false，那时回放本身就是失败）。
	ChainChecked bool `json:"chain_checked"`
	// ChainEvents 核对过的链环节条数。
	ChainEvents int `json:"chain_events"`
	// Mismatches 对不上的地方（**空才算通过**）。
	//
	// 有值时调用方必须当失败处理：轨迹与决策链不一致，说明其中一处记错了——
	// 而这种"记错了"不会自己好。
	Mismatches []string `json:"mismatches,omitempty"`
	// ReplayOnly 恒 true（与快照同位，避免"从结果上看不出这是只读回放"）。
	ReplayOnly bool `json:"replay_only"`
}

// Eviction 一条淘汰记录。
type Eviction struct {
	// RunID 被淘汰的 run。
	RunID string `json:"run_id"`
	// Snapshots 这个 run 被删掉的快照份数。
	Snapshots int `json:"snapshots"`
	// At 淘汰时刻。
	At time.Time `json:"at"`
	// Reason 淘汰原因（保留策略的第几条）。
	Reason string `json:"reason"`
}

// SnapshotStore 执行快照的落点（C23 关系型 / C25 对象存储 / 单机本地）。
//
// 用本组件自己的类型而非 C25 的对象结构：换落点时只改装配层的适配器。
// **淘汰必须留记录**：快照被删掉是正常运维，但"这一份曾经存在过、被谁按哪条策略删的"
// 必须查得出来——否则"快照怎么没了"会变成一个谁都不认账的问题。
type SnapshotStore interface {
	// Save 写入一份快照（同一标识覆盖）。
	Save(ctx context.Context, snap ExecutionSnapshot) error
	// Get 按标识取回；第二个返回值为 false 表示没有。
	Get(ctx context.Context, snapshotID string) (ExecutionSnapshot, bool, error)
	// List 按序号升序取回该 run 的全部快照。
	List(ctx context.Context, runID string) ([]ExecutionSnapshot, error)
	// Trim 只保留最近 keep 次执行的快照，其余整份淘汰并留下记录。
	Trim(ctx context.Context, keep int) ([]Eviction, error)
	// Evictions 取回淘汰记录（按时间升序）。
	Evictions(ctx context.Context) ([]Eviction, error)
}

// ChainReader 决策链的读取口（C19 侧投影，L1 向下依赖）。
//
// 与 `ChainSink` 分开：写链是每个组件都会做的事，**读链只有核对才需要**。
// 合成一个接口会让所有只写不读的调用方都被迫实现 `Query`。
type ChainReader interface {
	Query(ctx context.Context, q dc.Query) (dc.QueryResult, error)
}

// ---------- 纯函数：摘要、校验、重建、核对 ----------

// OutputDigest 节点输出的摘要。
//
// 无法规范化的输出（chan / func 之类）**不静默置空**：空串会被读成
// "这个节点没有输出"，而它其实有输出、只是记不下来。留一个显式标记，
// 让读的人知道摘要不可用，而不是以为它为空。
func OutputDigest(v any) string {
	b, err := canonical.Bytes(v)
	if err != nil {
		return "unrepresentable:" + fmt.Sprintf("%T", v)
	}
	return digestBytes(b)
}

// SnapshotDigest 快照自身的指纹（不含 `Digest` 自身）。
func SnapshotDigest(s ExecutionSnapshot) string {
	s.Digest = ""
	b, err := canonical.Bytes(s)
	if err != nil {
		return "unrepresentable:" + fmt.Sprintf("%T", s)
	}
	return digestBytes(b)
}

func digestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Validate 快照的自洽性校验。
//
// 这里判的不是"内容对不对"（那要拿决策链核），而是"这份东西像不像一份执行快照"：
// 标识与 run/序号对不上、序号不递增、注记张冠李戴——这些都是**制作者**的错误，
// 放到回放里再发现，就变成了"回放说对不上"，而真正错的是快照本身。
func (s ExecutionSnapshot) Validate() error {
	if s.RunID == "" {
		return errors.Wrap(ErrSnapshotBad.Code, "快照缺 run_id", nil)
	}
	if s.Seq < 1 {
		return errors.Wrap(ErrSnapshotBad.Code, "快照序号必须从 1 开始", nil)
	}
	if want := SnapshotRefFor(s.RunID, s.Seq); s.SnapshotID != want {
		// 顺带把"把装配快照当执行快照"挡在门外：C14 的标识是 `creator:snap:...`，
		// 它永远不可能等于这里算出来的那个。
		return errors.Wrap(ErrSnapshotBad.Code,
			"快照标识与 run/序号不自洽（应为 "+want+"，实为 "+s.SnapshotID+"）", nil)
	}
	if s.FlowID == "" {
		return errors.Wrap(ErrSnapshotBad.Code, "快照缺 flow_id", nil)
	}
	if s.TraceID == "" {
		return errors.Wrap(ErrSnapshotBad.Code, "快照缺 trace_id（没有它就无法与决策链核对）", nil)
	}
	if !IsValidRunState(s.State) {
		return errors.Wrap(ErrSnapshotBad.Code, "快照状态非法："+string(s.State), nil)
	}
	if !s.ReplayOnly {
		// 本期不支持从快照继续执行。`false` 会被读成"可以 resume"，
		// 而 resume 只走 `Resume` + C24 检查点——这一位写错比不写更糟。
		return errors.Wrap(ErrSnapshotBad.Code,
			"快照必须标 replay_only=true（本期不支持从快照继续执行）", nil)
	}
	last := 0
	for _, n := range s.Completed {
		if n.NodeID == "" {
			return errors.Wrap(ErrSnapshotBad.Code, "快照里有节点没有 id", nil)
		}
		if n.Seq <= last {
			return errors.Wrap(ErrSnapshotBad.Code,
				"快照里的节点序号必须递增（"+n.NodeID+" 在 "+strconv.Itoa(n.Seq)+"）", nil)
		}
		last = n.Seq
		if !IsValidStepStatus(n.Status) {
			return errors.Wrap(ErrSnapshotBad.Code,
				"节点 "+n.NodeID+" 的落点非法："+string(n.Status), nil)
		}
		if n.Digest == "" {
			return errors.Wrap(ErrSnapshotBad.Code, "节点 "+n.NodeID+" 缺输出摘要", nil)
		}
	}
	for _, p := range s.Pending {
		if !IsValidNodeType(p.Type) {
			return errors.Wrap(ErrSnapshotBad.Code, "待执行节点 "+p.NodeID+" 的类型非法", nil)
		}
		if p.WouldExecute && !p.Type.External() {
			// 把不产生副作用的节点标成 `would_execute`，等于让"回放里会出现
			// 哪些外部动作"这个清单失去意义——而这张清单就是第 4 项的判据。
			return errors.Wrap(ErrSnapshotBad.Code,
				"节点 "+p.NodeID+"（"+string(p.Type)+"）不产生外部副作用，不能标 would_execute", nil)
		}
	}
	return nil
}

// RebuildSteps 由快照重建"到第 upto 步为止"的轨迹。
//
// **纯函数**：不读时钟、不碰存储、不调任何执行端口——回放"一次派发都不发"
// 这件事，在这里是靠"根本没有可调用的东西"来保证的，不是靠自觉。
func RebuildSteps(s ExecutionSnapshot, upto int) ([]ReplayStep, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	n := len(s.Completed)
	if upto <= 0 {
		upto = n
	}
	if upto > n {
		return nil, errors.Wrap(ErrSnapshotBad.Code,
			"快照只记到第 "+strconv.Itoa(n)+" 步，回放不了第 "+strconv.Itoa(upto)+" 步", nil)
	}
	out := make([]ReplayStep, 0, upto)
	for i := 0; i < upto; i++ {
		c := s.Completed[i]
		out = append(out, ReplayStep{
			NodeID: c.NodeID, Seq: c.Seq, Type: c.Type, Status: c.Status,
			Digest: c.Digest, IORefs: append([]string(nil), c.IORefs...),
			Key: s.NodeKeys[c.NodeID],
		})
	}
	return out, nil
}

// PlannedSteps 列出截取时刻之后本该执行的节点（**回放不会执行它们**）。
func PlannedSteps(s ExecutionSnapshot) []ReplayStep {
	out := make([]ReplayStep, 0, len(s.Pending))
	for _, p := range s.Pending {
		note := NoteWouldRun
		if p.WouldExecute {
			note = NoteWouldExecute
		}
		out = append(out, ReplayStep{
			NodeID: p.NodeID, Type: p.Type, Note: note, Key: s.NodeKeys[p.NodeID],
		})
	}
	return out
}

// WouldExecuteNodes 从待执行节点里挑出会动外部系统的那些（按快照顺序）。
func WouldExecuteNodes(s ExecutionSnapshot) []string {
	var out []string
	for _, p := range s.Pending {
		if p.WouldExecute {
			out = append(out, p.NodeID)
		}
	}
	return out
}

// ReplayChainCheck 把重建出的轨迹与决策链逐条核对，返回**对不上的地方**（空 = 通过）。
//
// 核对哪些：只看本组件自己落的那几条流程级环节（`Actor == C17` 且
// `payload.run_id` 等于本 run）——同一条 trace 上还有 旧C26 的校验、C07 的匹配，
// 那些不是本组件的事实，替它们判对错只会制造假警报。
//
// 逐条判四件事：
//  1. 环节里的 `flow_id` / `flow_version` 与快照是不是同一份流程；
//  2. 快照说"已经结束"时，链上必须有对应的结局，且**结局不能相反**
//     （链说跑完了、快照说失败了，这就是"其中一处记错了"）；
//  3. 结局里的节点数与重建出的步数一致（只在**整份快照**回放时比——
//     回放到第 N 步时步数当然少于总数，那不是错）；
//  4. 失败/中止的原因两处一致。
func ReplayChainCheck(s ExecutionSnapshot, steps []ReplayStep, events []dc.DecisionEvent) []string {
	var out []string
	terminal := ""
	terminalReason := ""
	chainNodes := -1
	for _, ev := range events {
		if ev.Actor != Component {
			continue
		}
		runID, _ := ev.Payload["run_id"].(string)
		if runID != s.RunID {
			// 同一条 trace 下的另一次执行：不是本 run 的事实，不判。
			continue
		}
		if fid, _ := ev.Payload["flow_id"].(string); fid != s.FlowID {
			out = append(out, "链上的流程是 "+quoteOrEmpty(fid)+"，快照是 "+quoteOrEmpty(s.FlowID))
		}
		if fv, _ := ev.Payload["flow_version"].(string); fv != s.FlowVersion {
			out = append(out, "链上的流程版本是 "+quoteOrEmpty(fv)+"，快照是 "+quoteOrEmpty(s.FlowVersion))
		}
		res, _ := ev.Payload["result"].(string)
		switch res {
		case ChainResultSucceeded, ChainResultFailed, ChainResultAborted:
			terminal = res
			terminalReason, _ = ev.Payload["reason"].(string)
			chainNodes = intOf(ev.Payload["nodes"], -1)
		case "":
			out = append(out, "链上有一条没写结局的环节（record_id "+ev.ID+"）")
		default:
			out = append(out, "链上有一条认不出的结局："+res)
		}
	}

	if !s.State.Terminal() {
		// 截取时还在跑：链上可能已经有结局（快照是先截的、之后才跑完），
		// 这不是矛盾——快照是那一刻的切片。
		return out
	}

	want, ok := chainResultOf(s.State)
	if terminal == "" {
		// 快照说结束了、链上没有结局：这是"决策链缺环节"，不是快照的错也不是链的错，
		// 而是两处之一没写。回放要把它报成失败，因为"跑完了但链上没记"恰恰是
		// 审计最不能接受的那一种。
		out = append(out, "快照说这一次已经结束（"+string(s.State)+"），决策链上没有对应的结局环节")
		return out
	}
	if ok && terminal != want {
		out = append(out, "决策链说 "+terminal+"，快照说 "+string(s.State))
	}
	if len(steps) == len(s.Completed) && chainNodes >= 0 && chainNodes != len(steps) {
		out = append(out, "决策链记了 "+strconv.Itoa(chainNodes)+" 个节点，回放只重建出 "+
			strconv.Itoa(len(steps))+" 个")
	}
	if s.Error != "" && terminal != ChainResultSucceeded && terminalReason != s.Error {
		out = append(out, "失败/中止的原因对不上：链上 "+quoteOrEmpty(terminalReason)+
			"，快照 "+quoteOrEmpty(s.Error))
	}
	return out
}

// chainResultOf 快照状态对应的链上结局。
func chainResultOf(st RunState) (string, bool) {
	switch st {
	case StateSucceeded:
		return ChainResultSucceeded, true
	case StateFailed:
		return ChainResultFailed, true
	case StateAborted:
		return ChainResultAborted, true
	}
	return "", false
}

func quoteOrEmpty(s string) string {
	if s == "" {
		return "（空）"
	}
	return "「" + s + "」"
}

// intOf 从 `map[string]any` 里取一个整数（JSON 往返后是 float64）。
func intOf(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case nil:
		return def
	}
	return def
}
