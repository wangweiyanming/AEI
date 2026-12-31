// C32 管理控制台的契约投影（Lite：健康 / Agent 管理 / 服务配置 / 存储）。

import { api } from "./api";

export interface HealthReport {
  component: string;
  status: "healthy" | "degraded" | "down";
  reason?: string;
  checked_at: string;
  checks?: { name: string; status: string; detail?: string }[];
}

export const health = () => api<HealthReport>("/api/admin/health");

// ---- Agent 管理 ----

export interface AgentRow {
  agent_id: string;
  name: string;
  named: boolean;
  state: string;
  version: number;
  created_at: string;
  updated_at: string;
  owner_id?: string;
  tenant_id?: string;
}

export interface AgentList {
  tenant_id: string;
  items: AgentRow[];
  limit: number;
}

// listAgents 按会话租户列 Agent（租户由服务端从会话取）。
export const listAgents = (q: {
  states?: string[];
  keyword?: string;
  excludeTerminal?: boolean;
  limit?: number;
} = {}) => {
  const p = new URLSearchParams();
  if (q.states && q.states.length > 0) {
    p.set("states", q.states.join(","));
  }
  if (q.keyword) {
    p.set("keyword", q.keyword);
  }
  if (q.excludeTerminal) {
    p.set("exclude_terminal", "1");
  }
  if (q.limit && q.limit > 0) {
    p.set("limit", String(q.limit));
  }
  const qs = p.toString();
  return api<AgentList>(`/api/admin/agents${qs === "" ? "" : `?${qs}`}`);
};

// ---- 存储配置 ----

export type StorageOp =
  | "storage.pg_set"
  | "storage.pg_rm"
  | "storage.redis_set"
  | "storage.redis_rm"
  | "storage.s3_set"
  | "storage.s3_rm";

export interface StorageSlotView {
  slot: "rdbms" | "cache" | "object";
  impl: string;
  hint: string;
  from: string;
  env_locked: boolean;
  pending: boolean;
}

export interface StoragePGView {
  dsn_hint: string;
  has_inline_cred: boolean;
}

export interface StorageRedisView {
  addr: string;
  username_set?: boolean;
  password_set?: boolean;
}

export interface StorageS3View {
  endpoint: string;
  region?: string;
  path_style: boolean;
  access_key_set: boolean;
  secret_key_set: boolean;
}

export interface StorageFileView {
  path: string;
  exists: boolean;
  postgres?: StoragePGView;
  redis?: StorageRedisView;
  s3?: StorageS3View;
  problems?: string[];
}

export interface StorageView {
  file: StorageFileView;
  slots: StorageSlotView[];
}

export interface StoragePGInput {
  dsn: string;
}

export interface StorageRedisInput {
  addr: string;
  username?: string;
  password?: string;
}

export interface StorageS3Input {
  endpoint: string;
  region?: string;
  path_style?: boolean;
  access_key?: string;
  secret_key?: string;
}

export interface StorageActResult {
  op: StorageOp;
  outcome: string;
  message?: string;
  admin_secret?: string;
  at: string;
  restart_required: boolean;
}

export interface StorageConfirmGrant {
  token: string;
  op: StorageOp;
  expires_at: string;
}

export interface StorageTestResult {
  slot: "postgres" | "redis" | "s3";
  ok: boolean;
  detail: string;
}

export const listStorage = () => api<StorageView>("/api/admin/storage");

export const storageConfirmToken = (req: {
  op: StorageOp;
  postgres?: StoragePGInput;
  redis?: StorageRedisInput;
  s3?: StorageS3Input;
}) => api<StorageConfirmGrant>("/api/admin/storage/confirm", { method: "POST", body: req });

export const storageAct = (req: {
  op: StorageOp;
  postgres?: StoragePGInput;
  redis?: StorageRedisInput;
  s3?: StorageS3Input;
  confirm_token?: string;
  reason: string;
  idempotency_key: string;
}) => api<StorageActResult>("/api/admin/storage/act", { method: "POST", body: req });

export const storageTest = (req: {
  postgres?: StoragePGInput;
  redis?: StorageRedisInput;
  s3?: StorageS3Input;
}) => api<StorageTestResult>("/api/admin/storage/test", { method: "POST", body: req });

// ---- 运行期服务池（大模型 + 语音转写，多端点 + 优先级故障转移）----

export type ServiceKind = "llm" | "transcribe";

export interface ServicesView {
  llm_pool?: LLMPoolView[];
  transcribe_pool?: TranscribePoolView[];
}

export interface ServiceTestResult {
  kind: ServiceKind;
  ok: boolean;
  detail: string;
  latency_ms: number;
}

export interface ServiceSaveResult {
  kind: ServiceKind;
  ok: boolean;
  detail: string;
  restart_required: boolean;
}

export const listServices = () => api<ServicesView>("/api/admin/services");

export interface LLMPoolEntry {
  id: string;
  name?: string;
  endpoint: string;
  model: string;
  api_key_env?: string;
  api_key?: string;
  priority: number;
  enabled: boolean;
  timeout_seconds?: number;
}

export interface LLMPoolView {
  id: string;
  name?: string;
  endpoint: string;
  model: string;
  api_key_env?: string;
  credential: string;
  priority: number;
  enabled: boolean;
  timeout_seconds?: number;
  status?: string;
  detail?: string;
  checked_at?: string;
  latency_ms?: number;
}

export interface TranscribePoolEntry {
  id: string;
  name?: string;
  endpoint: string;
  api_key_env?: string;
  api_key?: string;
  priority: number;
  enabled: boolean;
  timeout_seconds?: number;
}

export interface TranscribePoolView {
  id: string;
  name?: string;
  endpoint: string;
  api_key_env?: string;
  credential: string;
  priority: number;
  enabled: boolean;
  timeout_seconds?: number;
  status?: string;
  detail?: string;
  checked_at?: string;
  latency_ms?: number;
}

export const testServicePool = (req: { kind: ServiceKind; id: string }) =>
  api<ServiceTestResult>("/api/admin/services/test", { method: "POST", body: req });

export const saveServicePools = (req: {
  llm_pool: LLMPoolEntry[];
  transcribe_pool: TranscribePoolEntry[];
  reason: string;
}) => api<ServiceSaveResult>("/api/admin/services/save", { method: "POST", body: { kind: "pools", ...req } });
