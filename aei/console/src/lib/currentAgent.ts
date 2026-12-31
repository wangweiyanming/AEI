// 「上次选中的 Agent」本机记忆（Lite 以 Agent 为中心改造）。
//
// 权威的 Agent 清单、经验归属域（domain）与专业范围标签全部来自服务端的
// ListAssets / agent_scopes；这里只记「人上次选的是哪一个」，刷新页面后
// 能直接回到同一个工作区，不构成第二套台账。
//
// 存不下（隐私模式）时静默降级：页面退而选中清单里的第一个 Agent，主流程照走。

import type { AgentSummary } from "./portal";
import { agentLabel } from "./agentLabel";

const CURRENT_AGENT_KEY = "aei_lite_current_agent";

export interface CurrentAgent {
  agent_id: string;
  label: string;
  created_at: string;
}

function read(): CurrentAgent | null {
  try {
    const raw = globalThis.localStorage?.getItem(CURRENT_AGENT_KEY);
    if (!raw) {
      return null;
    }
    const v = JSON.parse(raw) as CurrentAgent;
    return v && typeof v.agent_id === "string" && v.agent_id !== "" ? v : null;
  } catch {
    return null;
  }
}

// currentAgent 取当前助手；没有就是 null（界面引导先建助手）。
export const currentAgent = (): CurrentAgent | null => read();

// setCurrentAgent 建好助手后调用，把它设为当前助手。
export const setCurrentAgent = (ag: AgentSummary): void => {
  const row: CurrentAgent = {
    agent_id: ag.agent_id,
    label: agentLabel(ag),
    created_at: ag.created_at,
  };
  try {
    globalThis.localStorage?.setItem(CURRENT_AGENT_KEY, JSON.stringify(row));
  } catch {
    // 隐私模式写不进去也不挡主流程。
  }
};

// clearCurrentAgent 用户显式切换/移除时使用（当前没有入口，留作对称）。
export const clearCurrentAgent = (): void => {
  try {
    globalThis.localStorage?.removeItem(CURRENT_AGENT_KEY);
  } catch {
    // 同上。
  }
};
