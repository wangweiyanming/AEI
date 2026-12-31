// 工作台「目标 Agent」清单的取舍（纯逻辑，不碰 React、不碰取词）。
//
// 单独成一个文件的原因：这三条规则是**产品取舍**，必须能被判据直接跑。
// 放在 hook 里就只能靠人看代码，而「按状态隐藏」恰恰是一个看起来很合理、
// 直到用户发现刚建好的 Agent 不见了才暴露的改动。
//
// 取舍本身：**不隐藏、只调序 + 计数**。
// `configuring` 是复杂型提交后的正常停留态，不是「坏了」——它能不能回答取决于
// 装配是否完整，而不取决于状态本身（端到端判据里 configuring 的 Agent 请教是通的）。
// 按状态隐藏的代价：刚创建好的复杂型 Agent 从选择器里消失，用户以为创建失败，
// 然后去建第二个。
import type { AgentSummary } from "../../lib/portal";

// SERVICEABLE 与 C14 的 `AgentState.Serviceable()` 同一口径（只认 active）。
// 只用于排序与标注，**不用于过滤**。
export const SERVICEABLE = "active";

export function isServiceable(ag: AgentSummary): boolean {
  return ag.state === SERVICEABLE;
}

// sortAgents 启用的排前面，其余原序不动。
//
// 用下标稳定排序：同一个 state 里保持后端给的顺序（那是按更新时间来的），
// 换一次「顺手排个序」把用户的肌肉记忆打乱，比不排序更烦人。
export function sortAgents(all: AgentSummary[]): AgentSummary[] {
  const rank = (ag: AgentSummary) => (isServiceable(ag) ? 0 : 1);
  return all
    .map((ag, i) => ({ ag, i }))
    .sort((x, y) => rank(x.ag) - rank(y.ag) || x.i - y.i)
    .map((x) => x.ag);
}

// countNotActive 未启用的条数。0 时界面不必多一句话。
export function countNotActive(all: AgentSummary[]): number {
  return all.filter((ag) => !isServiceable(ag)).length;
}

// ---------- 停用态：看得见、选不了、说得出为什么 ----------

// SUBMIT_BLOCKED_STATES 发起新请教 / 上传材料时后端明确拒绝的三态。
//
// **这张表在后端有一份权威实现**：`internal/interaction/workbench/impl/portal/portal.go`
// 的 `blockedAgentStates`（suspended / retired / discarded）。两处字面值必须逐字
// 一致，`scripts/check-agent-picker.mjs` 直接去解析那个 Go 文件比对——对不齐的
// 表现是「界面让人选、点了才报错」，或者反过来「界面灰了、服务端其实放行」。
//
// 为什么比 `SERVICEABLE`（只认 active）窄：`draft` / `configuring` / `ready`
// 是过渡态，取舍是它们照样能请教（端到端判据实证过 configuring 是通的）。
// 照抄 SERVICEABLE 会把刚建好的复杂型 Agent 灰掉，与那条取舍正面冲突。
export const SUBMIT_BLOCKED_STATES: readonly string[] = ["suspended", "retired", "discarded"];

// isSubmitBlocked 这个 Agent 能不能发起新的请教 / 上传。
export function isSubmitBlocked(ag: AgentSummary): boolean {
  return SUBMIT_BLOCKED_STATES.includes(ag.state);
}

// PickerPurpose 这个选择器拿来干什么：
//   - submit：发起新动作（请教、上传材料）——停用三态置灰；
//   - filter：查已有任务——**一律不置灰**，停用 Agent 的在途任务仍要能查到
export type PickerPurpose = "submit" | "filter";

// shouldDisable 该 Agent 在这个用途下是否置灰。
// 置灰 ≠ 隐藏：清单照列，只是选不了。
export function shouldDisable(ag: AgentSummary, purpose: PickerPurpose): boolean {
  return purpose === "submit" && isSubmitBlocked(ag);
}

// countSubmitBlocked 置灰条数（submit 用途下才有意义）。
export function countSubmitBlocked(all: AgentSummary[]): number {
  return all.filter(isSubmitBlocked).length;
}

// countOtherInactive 既不是 active、也不属于停用三态的条数——
// 也就是「未启用但仍可请教」的那批（draft / configuring / ready）。
//
// 与 countNotActive 分开的理由：停用态被置灰之后，再把它算进「另有 N 个未启用，
// 它们仍可问答」那句提示里，同一句就对同一批 Agent 说了两种相反的话。
export function countOtherInactive(all: AgentSummary[]): number {
  return all.filter((ag) => !isServiceable(ag) && !isSubmitBlocked(ag)).length;
}
