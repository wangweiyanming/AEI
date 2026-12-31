// C33 用户站点的契约投影（Lite）。
//
// 字段名与 internal/delivery/userportal/contract 一一对应——前端不做重命名，
// 这样「界面显示的那个字段」与「后端判定的那个字段」不可能对不上。
// 站点不持有任何台账：每一项都是问一次取一次。

import { ANSWER_TIMEOUT_MS, LONG_TIMEOUT_MS, api } from "./api";

export type AgentState =
  | "draft"
  | "configuring"
  | "pending_tech"
  | "ready"
  | "active"
  | "suspended"
  | "retired"
  | "discarded";

export interface AgentSummary {
  agent_id: string;
  name: string;
  named: boolean;
  state: AgentState;
  version: number;
  created_at: string;
  updated_at: string;
  fingerprint: string;
  tenant_id?: string;
  owner_id?: string;
}

// RawRecord 是 C08 原始资料在资产清单里的投影。List 不带正文，
// 所以界面上的「摘要」优先取本机录入时记下的一句话，取不到才退回领域与时间。
export interface RawRecord {
  id: string;
  domain: string;
  source: string;
  author: string;
  created_at: string;
  source_ref: string;
  hash: string;
  size: number;
  content_type?: string;
  transcript_ref?: string;
  transcript?: string;
  metadata?: Record<string, string>;
}

// AgentScope 是后端按 agent_id 固定下来的经验归属域与专业范围投影。
// 前端只显示 specialties / experience_count，不自己推导标签、也不拿显示名当归属键。
export interface AgentScope {
  agent_id: string;
  user_id: string;
  tenant_id?: string;
  domain: string;
  specialties?: string[];
  specialty_source?: string;
  specialty_updated_at?: string;
  experience_count: number;
  created_at: string;
  updated_at: string;
}

export interface Assets {
  agents?: AgentSummary[];
  agent_scopes?: AgentScope[];
  raw_records?: RawRecord[];
  record_contents?: Record<string, string>;
  raw_records_has_more?: boolean;
}

// Question 是 C14 的一轮提问。
// slot 为空串表示这不是提问而是收尾话术；非空才是一道要答的题。
export interface Question {
  seq: number;
  text: string;
  // options 只是「把话填进输入框」的便捷，**不等于只能选这些**（C14 明写）。
  options?: string[];
  slot?: string;
  filled?: string[];
}

export interface SessionRef {
  session_id: string;
  user_id: string;
  locale?: string;
  seq: number;
  question?: Question;
  tenant_id?: string;
}

// AssemblyPreview 是 C14 收敛后的装配预览。
// 三个清单都是 C14 算出来的，前端只显示，不推导也不筛选。
export interface AssemblyPreview {
  modules_enabled: string[];
  modules_order: string[];
  components: string[];
}

// AnswerResult 一轮回答的结果：**要么还有下一问，要么已经收敛出预览**。
export interface AnswerResult {
  question?: Question;
  preview?: AssemblyPreview;
}

// NameStatus 创建时顺带那一步命名的结局。
export type NameStatus = "none" | "saved" | "failed";

// CreatedAgent 是 C14 的 AgentInstance。
export interface CreatedAgent {
  agent_id: string;
  version: number;
  modules: string[];
  modules_order: string[];
  components: string[];
  status: AgentState;
  created_at: string;
  assembly_log_ref: string;
  flow_ref?: string;
  fingerprint: string;
  name_status: NameStatus;
  name_error?: string;
}

export type JobState = "queued" | "running" | "succeeded" | "failed";

export interface JobRef {
  job_id: string;
  status: JobState;
  progress?: number;
  artifact_ref?: string;
  op: string;
  message?: string;
  updated_at: string;
}

export type ExperienceKind = "text" | "voice";

export type TranscriptState = "not_required" | "ready" | "pending_transcript";

export type DistillState =
  | "not_required"
  | "drafted"
  | "confirmed"
  | "failed"
  | "pending_transcript";

export interface ExperienceRef {
  record_id: string;
  archived_at: string;
  fingerprint: string;
  transcript_status: TranscriptState;
  degraded?: boolean;
  distill_status?: DistillState;
  distill_draft_id?: string;
  distill_reason?: string;
  distill_hint?: DistillHint;
}

export type DistillHint = "model_output" | "raw_not_textual" | "dependency";

// ---- 萃取（C09 投影）----

export type DraftStatus = "draft" | "confirmed";
export type DecisionAction = "accept" | "reject" | "modify";
export type EntryType = "logic" | "threshold" | "path" | "pitfall" | "exception";

export interface Conflict {
  existing_entry_id: string;
  reason: string;
  similarity?: number;
  estimated?: boolean;
}

export interface Entry {
  id: string;
  type: EntryType;
  content: string;
  condition?: string;
  conclusion?: string;
  confidence?: number;
  conflicts?: Conflict[];
  conflicts_unparsed?: string[];
  source_refs: string[];
}

export interface DistillOptions {
  dedupe: boolean;
  conflict_check: boolean;
}

export interface Draft {
  id: string;
  target_package: string;
  raw_ids: string[];
  entries: Entry[];
  model: string;
  options: DistillOptions;
  created_at: string;
  status: DraftStatus;
  fingerprint: string;
  evaluated: boolean;
  replayed?: boolean;
  confirmed_at?: string;
  confirmed_by?: string;
  actor?: string;
  previous_version?: string;
  package_version?: string;
  entry_ids?: string[];
}

export interface Decision {
  entry_id: string;
  action: DecisionAction;
  content?: string;
}

export interface ConfirmResult {
  entry_ids: string[];
  package_version: string;
  previous_version?: string;
  replayed?: boolean;
}

export interface Prefs {
  locale: string;
}

export const listAssets = () => api<Assets>("/api/portal/assets");

// register 注册。注册不发会话——会话只能由 Login 产出。
export const register = (req: { username: string; password: string; tenant_id: string; idempotency_key: string }) =>
  api<{ username: string; tenant_id: string; roles: string[]; registered_at: string }>(
    "/api/portal/register",
    { method: "POST", body: req },
  );

// startCreate 开一段对话式创建。
export const startCreate = (intent: string, signal?: AbortSignal) =>
  api<SessionRef>("/api/portal/agents", {
    method: "POST",
    body: { intent },
    timeoutMs: ANSWER_TIMEOUT_MS,
    signal,
  });

// answerCreate 回答创建对话的一轮（Lite：只传这一句话）。
export const answerCreate = (
  sessionId: string,
  body: { utterance?: string },
  signal?: AbortSignal,
) =>
  api<AnswerResult>(`/api/portal/agents/${encodeURIComponent(sessionId)}/answer`, {
    method: "POST",
    body,
    timeoutMs: ANSWER_TIMEOUT_MS,
    signal,
  });

// commitCreate 提交创建（Lite：无幂等键；name 可空，来自创建对话里的命名那一轮）。
export const commitCreate = (sessionId: string, name: string, signal?: AbortSignal) =>
  api<CreatedAgent>(`/api/portal/agents/${encodeURIComponent(sessionId)}/commit`, {
    method: "POST",
    body: {
      confirmed: true,
      ...(name.trim() === "" ? {} : { name }),
    },
    timeoutMs: LONG_TIMEOUT_MS,
    signal,
  });

// updateAgent 给自己创建的 Agent 改名（与创建时命名走同一条 C31 判据）。
export const updateAgent = (agentId: string, req: { name: string; reason: string }) =>
  api<{ ok: boolean; version: number; state: string }>(
    `/api/portal/agents/${encodeURIComponent(agentId)}/update`,
    { method: "POST", body: req },
  );

export const submitExperience = (req: {
  kind: ExperienceKind;
  domain: string;
  agent_id?: string;
  content?: string;
  media_ref?: string;
  content_type?: string;
  idempotency_key: string;
}) =>
  api<ExperienceRef>("/api/portal/experience", {
    method: "POST",
    body: req,
    timeoutMs: LONG_TIMEOUT_MS,
  });

export const distillExperience = (req: {
  domain: string;
  agent_id?: string;
  raw_ids: string[];
  idempotency_key: string;
}) =>
  api<Draft>("/api/portal/experience/distill", {
    method: "POST",
    body: req,
    timeoutMs: LONG_TIMEOUT_MS,
  });

export const getDistillDraft = (draftId: string) =>
  api<Draft>(`/api/portal/experience/drafts/${encodeURIComponent(draftId)}`);

export const confirmDistill = (draftId: string, req: { decisions: Decision[]; idempotency_key: string }) =>
  api<ConfirmResult>(`/api/portal/experience/drafts/${encodeURIComponent(draftId)}/confirm`, {
    method: "POST",
    body: req,
  });

// 让 AI 对已有草稿排解冲突并自动固化；人不需要逐条做决定。
export const autoConfirmDraft = (draftId: string) =>
  api<ConfirmResult>(`/api/portal/experience/drafts/${encodeURIComponent(draftId)}/auto-confirm`, {
    method: "POST",
    body: {},
    timeoutMs: LONG_TIMEOUT_MS,
  });

// ---- 媒体上传与本机回执记忆 ----
//
// 前端不做对象存储：文件读成 base64 交给 C33 的 media 入口，
// 回执里的 media_ref 直接进 SubmitExperience 的隐藏字段。
// 人不该看到那串引用，也不该为「下一页还要用」而抄一遍。

export interface MediaUpload {
  media_ref: string;
  kind: string;
  content_type: string;
  bytes: number;
  checksum?: string;
  created_at: string;
}

export const uploadMedia = (req: {
  kind: ExperienceKind;
  content_type: string;
  data_base64: string;
  idempotency_key: string;
}) =>
  api<MediaUpload>("/api/portal/media", {
    method: "POST",
    body: req,
    timeoutMs: LONG_TIMEOUT_MS,
  });

// 语音转文字：麦克风录音上传后，换成人能读、能改的文字。
// 语音在 Lite 版只是一种输入法——回执是文字，经验最终按「文字」提交。
export interface TranscribeResult {
  text: string;
}

export const transcribe = (req: { media_ref: string; content_type?: string }) =>
  api<TranscribeResult>("/api/portal/transcribe", {
    method: "POST",
    body: req,
    timeoutMs: LONG_TIMEOUT_MS,
  });

// 本机记忆只服务「让人不抄编号」这一件事，不是第二套台账：
// 记录/草稿的权威永远在服务端，这里存的是录入时用户自己写过的摘要
// 与刚刚拿到的标识，页面刷新后还能把列表填成人能读的样子。
interface RememberedRecord {
  id: string;
  domain: string;
  summary: string;
  created_at: string;
}

interface RememberedDraft {
  id: string;
  domain: string;
  created_at: string;
}

const RECORDS_KEY = "aei_lite_records";
const DRAFTS_KEY = "aei_lite_drafts";

function readLocal<T>(key: string): T[] {
  try {
    const raw = globalThis.localStorage?.getItem(key);
    if (!raw) {
      return [];
    }
    const value: unknown = JSON.parse(raw);
    return Array.isArray(value) ? (value as T[]) : [];
  } catch {
    return [];
  }
}

function writeLocal<T>(key: string, rows: T[]): void {
  try {
    globalThis.localStorage?.setItem(key, JSON.stringify(rows.slice(-100)));
  } catch {
    // 隐私模式下写不进去也不该挡住主流程：记忆只是便利，不是判据。
  }
}

export const rememberRecord = (r: RememberedRecord): void => {
  const rows = readLocal<RememberedRecord>(RECORDS_KEY).filter((x) => x.id !== r.id);
  rows.push(r);
  writeLocal(RECORDS_KEY, rows);
};

export const rememberedRecords = (): RememberedRecord[] => readLocal<RememberedRecord>(RECORDS_KEY);

export const rememberDraft = (d: RememberedDraft): void => {
  const rows = readLocal<RememberedDraft>(DRAFTS_KEY).filter((x) => x.id !== d.id);
  rows.push(d);
  writeLocal(DRAFTS_KEY, rows);
};

export const rememberedDrafts = (): RememberedDraft[] => readLocal<RememberedDraft>(DRAFTS_KEY);

// 服务端已找不到这份草稿时，把本机记忆清掉——下次不再让用户点一个必然报错的选项。
export const forgetDraft = (id: string): void => {
  writeLocal(
    DRAFTS_KEY,
    readLocal<RememberedDraft>(DRAFTS_KEY).filter((x) => x.id !== id),
  );
};

export const getPrefs = () => api<Prefs>("/api/portal/prefs");

export const setPrefs = (req: { locale?: string; idempotency_key?: string }) =>
  api<Prefs>("/api/portal/prefs", { method: "PUT", body: req });

export const getJob = (id: string) => api<JobRef>(`/api/portal/jobs/${encodeURIComponent(id)}`);

// newKey 幂等键：浏览器侧生成一次，之后的网络重试沿用同一个键。
export const newKey = (): string => {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  if (typeof crypto !== "undefined" && typeof crypto.getRandomValues === "function") {
    const b = crypto.getRandomValues(new Uint8Array(16));
    return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  }
  return `fallback-${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`;
};
