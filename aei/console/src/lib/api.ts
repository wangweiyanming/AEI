// API 客户端：与 C16 同一套契约形状——错误体 {error:{code, category, message, details}}，
// category 即 HTTP 状态码（见 internal/delivery/siteserver/errors.go）。
// 会话走 cookie（aei_session，HttpOnly），前端不持有令牌本体。

import { t } from "./i18n";

// 等待上限三档。
//
// 没有上限的等待把「慢」与「挂」变成同一件事：黑盒里第 3 轮 /answer 等了
// 30 秒，界面一直停在「加载中…」，测试人员判断不了该继续等还是刷新。
// 上限的作用不是催服务端，而是**让界面有机会把话说清楚**——
// 到点就停，然后如实告诉用户「本地不再等了、服务端可能还在处理」。
//
// 为什么不是一档：这三类请求的服务端预算是不同的，拿一个数按死，
// 要么把模型调用误杀，要么让对话式创建等得离谱。取值依据都写在注释里。
export const DEFAULT_TIMEOUT_MS = 60_000;
// 对话式创建一轮的上限＝C14 单轮预算（contract.TimeoutTurn = 15s）的两倍。
// 超过两倍还没回，问题不在这一轮的推理上，继续等也不会有新结果。
export const ANSWER_TIMEOUT_MS = 30_000;
// 模型与媒体：萃取、提问式执行、含 ASR/OCR 的原料录入都要等外部模型，
// 5 分钟是「宁可让用户等到上限」的一档，不做更细的猜测。
export const LONG_TIMEOUT_MS = 300_000;

export class ApiError extends Error {
  readonly code: string;
  readonly status: number;
  readonly details?: Record<string, unknown>;

  constructor(status: number, code: string, message: string, details?: Record<string, unknown>) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.details = details;
  }
}

// onUnauthorized 由会话层注册：401 到达时清态并跳登录。
// 传输层不自己改 location——跳不跳、跳去哪是会话层的事。
let onUnauthorized: (() => void) | null = null;
export function setUnauthorizedHandler(fn: () => void): void {
  onUnauthorized = fn;
}

interface Options {
  method?: string;
  body?: unknown;
  // timeoutMs 不传即用 DEFAULT_TIMEOUT_MS——**没有「不限时」这一档**，
  // 否则「忘了传」就等于「回到」。确有大调用请显式给 LONG_TIMEOUT_MS。
  timeoutMs?: number;
  // signal 供调用方主动放弃（界面上的「取消」）。与超时共用同一条 abort，
  // 谁先到算谁的，两种结局给两个不同的错误码。
  signal?: AbortSignal;
}

// 秒数只用于文案：不足一秒按一秒算，不显示 0。
function secondsOf(ms: number): number {
  return Math.max(1, Math.round(ms / 1000));
}

function timeoutError(timeoutMs: number): ApiError {
  return new ApiError(0, "HTTP-0-TIMEOUT", t("api.timeout", { seconds: secondsOf(timeoutMs) }), {
    timeout_ms: timeoutMs,
  });
}

export async function api<T>(path: string, opts: Options = {}): Promise<T> {
  const timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  const ctl = new AbortController();

  // 上限由**我们**兑现，不靠 fetch 的 abort：abort 只是顺手让连接早点断，
  // 等待的终点是下面这两条 race 的 deadline。差别在一处细节上——
  // 若某个环境里 abort 没能让读体停下来（或读的是缓存响应），
  // 「交给 fetch」的写法会一直挂着，而 deadline 照样会到点。
  let timer: ReturnType<typeof setTimeout> | undefined;
  let byTimeout = false;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      byTimeout = true;
      ctl.abort();
      reject(timeoutError(timeoutMs));
    }, timeoutMs);
  });
  // 取消同理：用户点了「不再等」，等待就必须当场结束，不等 fetch 反应。
  let rejectCancelled: ((e: ApiError) => void) | null = null;
  const cancelled = new Promise<never>((_, reject) => {
    rejectCancelled = reject;
  });
  const relay = () => {
    ctl.abort();
    rejectCancelled?.(new ApiError(0, "HTTP-0-CANCELLED", t("api.cancelled")));
  };
  if (opts.signal) {
    if (opts.signal.aborted) {
      relay();
    } else {
      opts.signal.addEventListener("abort", relay);
    }
  }

  let res: Response;
  let text: string;
  try {
    const rt = await Promise.race([
      (async () => {
        // 读响应体也在闸内：只握到响应头不算「有回应」，body 卡住一样是挂
        const r = await fetch(path, {
          method: opts.method ?? "GET",
          credentials: "same-origin",
          headers: opts.body === undefined ? undefined : { "Content-Type": "application/json" },
          body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
          signal: ctl.signal,
        });
        return { r, body: await r.text() };
      })(),
      deadline,
      cancelled,
    ]);
    res = rt.r;
    text = rt.body;
  } catch (e) {
    // 顺序有讲究：deadline / 取消抛的已经是成品 ApiError，原样出去；
    // 再认「被自己 abort 掉的 fetch 错误」；最后才是「根本没连上」。
    // 超时与取消的文案与后端同一条回退链（同一个词条文件）——
    // 前端自己产的错也必须能被同一种方式读懂。
    if (e instanceof ApiError) {
      throw e;
    }
    if (ctl.signal.aborted) {
      // fetch 抢在 deadline 之前把 AbortError 抛了出来：谁先到不重要，
      // 重要的是「为什么断的」——byTimeout 是这条分岔的唯一依据。
      throw byTimeout
        ? timeoutError(timeoutMs)
        : new ApiError(0, "HTTP-0-CANCELLED", t("api.cancelled"));
    }
    // 网络层失败没有错误体——状态码 0 表示「根本没连上」，与任何 HTTP 码都不冲突。
    throw new ApiError(0, "HTTP-0-NETWORK", e instanceof Error ? e.message : String(e));
  } finally {
    clearTimeout(timer);
    opts.signal?.removeEventListener("abort", relay);
  }

  if (res.status === 401) {
    onUnauthorized?.();
  }

  let payload: unknown = undefined;
  if (text !== "") {
    try {
      payload = JSON.parse(text);
    } catch {
      throw new ApiError(res.status, "HTTP-0-BADRESPONSE", text.slice(0, 200));
    }
  }

  if (!res.ok) {
    const err = (payload as { error?: { code?: string; message?: string; details?: Record<string, unknown> } })
      ?.error;
    throw new ApiError(
      res.status,
      err?.code ?? `HTTP-${res.status}`,
      err?.message ?? res.statusText,
      err?.details,
    );
  }
  return payload as T;
}
