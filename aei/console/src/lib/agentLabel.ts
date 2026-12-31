// Agent 显示标签的**唯一出处**。
//
// 以前未命名助手用「未命名 · 前 8 位 ID」指称。用户 2026-12-21 拍板：
// 这个系统不是给 AI 用的——ID 前缀是机器标识，不该出现在界面上；改用
// **创建时间**做指称（形如「未命名 · 12/21 02:10」），人能读、也能在同一批里区分。
//
// 两条口径（保留）：
//   - **没名字就是没名字**：不编「Agent N」这类默认名。`named` 为假是一个
//     **真实的用户信号**（他还没起名），编默认名会抹掉这个信号。
//   - **不带状态**：资产页/总览页有单独状态列，名字里再说一遍会对不上。
//     需要状态的只有下拉，由 `useAgentPicker` 在这句之后自己拼。
import type { AgentSummary } from "./portal";
import { t } from "./i18n";
import { formatBriefDateTime } from "./fmt";

// shortAgentID 保留导出：向后兼容仍可能引用它的旧代码路径；界面不再用它。
export const SHORT_ID_LEN = 8;
export function shortAgentID(id: string): string {
  return id.slice(0, SHORT_ID_LEN);
}

// agentLabel 有名用名，没名用「未命名 · 创建时间」（拍板⑤，不再露 ID）。
export function agentLabel(ag: AgentSummary): string {
  if (ag.named) {
    return ag.name;
  }
  const when = formatBriefDateTime(ag.created_at);
  return when === "—" ? t("portal.agent.unnamed") : `${t("portal.agent.unnamed")} · ${when}`;
}
