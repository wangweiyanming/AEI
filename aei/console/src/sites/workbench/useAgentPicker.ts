// 可选 Agent 的来源：C33 的资产视图（一次 ListAssets）。
//
// 工作台不持有 Agent 台账——那是 C31 的，复制一份之后「已退役」要两边同步。
//
// 取不到清单时不能当成「没有 Agent」：两种情况在界面上长得一模一样，
// 但一个该去创建 Agent，一个该去查资产视图为什么挂了。所以把失败如实交出去。
//
// **不按状态隐藏**：`configuring` 是复杂型提交后的
// 正常停留态，并不是「坏了」——它能不能回答取决于装配是否完整，而不取决于状态
// 本身（端到端判据里 configuring 的 Agent 请教是通的）。按状态隐藏的代价是：
// 刚创建好的复杂型 Agent 会从选择器里消失，用户会以为创建失败了，然后去建
// 第二个。所以这里只把「未启用」**标出来**、把启用的排前面，交给人判断。
//
// **补的一件事**：不隐藏不等于让它可选。停用三态（suspended / retired /
// discarded）后端一定会拒（`WBP-422-020`），界面就让它们**看得见但选不了**，
// 并把原因写在悬停提示与那句解释里。而查询用途（Tasks 页筛任务）**不置灰**——
// 停用只拦新建，在途任务仍要能查到。
//
// 规则本体在 `agentOptions.ts`（纯逻辑，判据直接跑它）；这里只负责取数、
// 标注与那两句话。
import { useEffect, useState } from "react";
import { agentLabel } from "../../lib/agentLabel";
import { t } from "../../lib/i18n";
import { listAssets } from "../../lib/portal";
import type { AgentSummary } from "../../lib/portal";
import {
  countOtherInactive,
  countSubmitBlocked,
  isServiceable,
  shouldDisable,
  sortAgents,
} from "./agentOptions";
import type { PickerPurpose } from "./agentOptions";

export interface AgentOption {
  value: string;
  label: string;
  disabled?: boolean;
  reason?: string;
}

// blockedReason 停用三态的「为什么选不了」。
//
// 三态各给一句话，而不是拼一句通用的：管理员停用是**可恢复**的（重新启用即可），
// 退役与放弃是终态——把三种情况说成同一句「不可用」，用户会去申请恢复一个
// 已经放弃的 Agent。逐态的措辞与后端 `blockedAgentStates` 那张表一致。
function blockedReason(state: string): string {
  switch (state) {
    case "suspended":
      return t("wbp.agent.blocked.suspended");
    case "retired":
      return t("wbp.agent.blocked.retired");
    case "discarded":
      return t("wbp.agent.blocked.discarded");
    default:
      return t("wbp.agent.blocked");
  }
}

// labelOf 下拉里的一行：名字 + 状态词（下拉没有状态列，只能在文字里说）。
//
// 状态词一律取 `portal.state.*`——与资产页的状态列是同一份词条。此前这里用 `wbp.agent.not_active`（「未启用」）盖住
// draft / configuring / ready 三态，于是同一个 configuring 在资产页叫
// 「待装配」、在这里叫「未启用」，用户会以为是两种不同的状态；而停用三态
// 更糟：suspended / retired / discarded **全被盖成一句「已停用」**，
// 可是同一个选项的悬停原因里写着「已退役」——同一行两个说法。
//
// active 不加后缀：它是「能直接用」的默认预期，每行都写「已启用」只是噪声。
function labelOf(ag: AgentSummary): string {
  const base = agentLabel(ag);
  return isServiceable(ag) ? base : `${base} · ${t(`portal.state.${ag.state}`)}`;
}

export function useAgentPicker(purpose: PickerPurpose = "submit") {
  const [options, setOptions] = useState<AgentOption[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  // notActive 未启用但**仍可请教**的条数（draft / configuring / ready）：
  // >0 时界面给一句解释，否则「未启用」三个字挂在一个照样能选的选项上，
  // 用户不知道它到底能不能用。
  const [notActive, setNotActive] = useState(0);
  // blocked 被置灰的条数：只可能来自停用三态，且只在 submit 用途下非零。
  const [blocked, setBlocked] = useState(0);

  useEffect(() => {
    let live = true;
    listAssets()
      .then((a) => {
        if (!live) {
          return;
        }
        const all = a.agents ?? [];
        setNotActive(countOtherInactive(all));
        setBlocked(purpose === "submit" ? countSubmitBlocked(all) : 0);
        setOptions(
          sortAgents(all).map((ag) => {
            const off = shouldDisable(ag, purpose);
            return {
              value: ag.agent_id,
              label: labelOf(ag),
              disabled: off,
              reason: off ? blockedReason(ag.state) : undefined,
            };
          }),
        );
      })
      .catch((e) => {
        if (live) {
          setError(e);
        }
      })
      .finally(() => {
        if (live) {
          setLoading(false);
        }
      });
    return () => {
      live = false;
    };
  }, [purpose]);

  return { options, error, loading, notActive, blocked };
}
