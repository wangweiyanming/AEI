// C15 工作台的契约投影（Lite：只保留问答）。
//
// 请求里的 Subject / TenantID 由传输层用会话无条件覆盖，前端不主动传。

import { LONG_TIMEOUT_MS, api } from "./api";

export type TaskState = "queued" | "running" | "succeeded" | "failed" | "aborted" | "paused";

export interface TaskHandle {
  task_id: string;
  agent_id: string;
  state: TaskState;
  updated_at: string;
  error?: string;
  paused?: PauseView;
  answer?: string;
}

export interface PauseView {
  node: string;
  since: string;
}

export interface AskResult {
  task: TaskHandle;
}

// ask 提问式执行：等的是模型，上限给 LONG。
export const ask = (req: { agent_id: string; question: string }) =>
  api<AskResult>("/api/workbench/ask", { method: "POST", body: req, timeoutMs: LONG_TIMEOUT_MS });

export const getTask = (id: string) =>
  api<TaskHandle>(`/api/workbench/tasks/${encodeURIComponent(id)}`);
