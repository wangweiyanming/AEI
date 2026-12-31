// 等待保护的判据（V2.56 批 M，黑盒实测 BUG-04）。
//
// 黑盒当时看到的是：第 3 轮 /answer 等了 30 秒，界面停在「加载中…」，
// 测试人员分不清是慢还是挂。修法有三件（上限 / 防重 / 进度），其中
// **上限**是唯一能被机器判定的：它要么兑现，要么不兑现。
//
// 这个脚本把 src/lib/api.ts 原样搬到一个临时目录里跑（不复制实现、只改一行
// import 的扩展名——Node 的 ESM 要求显式扩展名），用替身 fetch 制造四种等待：
//
//   ① 服务端一直不回           → 必须报 HTTP-0-TIMEOUT
//   ② 用户点「不再等」         → 必须报 HTTP-0-CANCELLED
//   ③ 根本没连上               → 必须报 HTTP-0-NETWORK（这条不能退化成别的码）
//   ④ 响应头到了但 body 卡住   → 必须报 HTTP-0-TIMEOUT（只握到响应头不算有回应）
//
// ④ 是这套判据的重点：如果上限靠 fetch 的 abort 兑现，body 卡住时就会一直挂着，
// 而「一直挂着」正是 BUG-04 的形状。上限必须由我们自己兑现。
//
// 每条都带看门狗：卡住不返回本身就是缺陷，按失败处理，不让它把构建挂死。

import { mkdtempSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const WATCHDOG_MS = 2000;
const CASE_TIMEOUT_MS = 30;

let failed = 0;
function ok(name, detail) {
  process.stdout.write(`ok   ${name}${detail ? ` — ${detail}` : ""}\n`);
}
function bad(name, detail) {
  failed += 1;
  process.stdout.write(`FAIL ${name} — ${detail}\n`);
}

// 没被任何人观测到的等待结局本身就是缺陷：那条等待永远不会有人解释它。
// 不加这个处理，Node 会直接崩掉，把「哪一条判据红了」变成一句无用的栈。
const unobserved = [];
process.on("unhandledRejection", (e) => {
  unobserved.push(e);
});

// 看门狗：p 在 limit 内没落定就是「挂住了」，按失败算并让脚本继续跑下一条。
async function within(p, limit, name) {
  let timer;
  const guard = new Promise((resolve) => {
    timer = setTimeout(() => resolve({ hung: true }), limit);
  });
  try {
    const r = await Promise.race([p.then((v) => ({ value: v })).catch((e) => ({ error: e })), guard]);
    if (r.hung) {
      bad(name, `超过 ${limit}ms 仍未落定——等待没有上限，正是 BUG-04 的形状`);
      return null;
    }
    return r;
  } finally {
    clearTimeout(timer);
  }
}

const dir = mkdtempSync(join(tmpdir(), "aei-api-guard-"));
try {
  // 词条替身：t() 原样回显键名（并带上具名参数），这样断言既能证明
  // 「消息确实走了词条」——写死中文的实现在这里会露。
  writeFileSync(
    join(dir, "i18n.ts"),
    'export function t(key: string, args?: Record<string, unknown>): string {\n' +
      '  return args ? `${key}(${JSON.stringify(args)})` : key;\n' +
      "}\n",
    "utf8",
  );

  const src = readFileSync(new URL("../src/lib/api.ts", import.meta.url), "utf8");
  // 只改模块说明符的扩展名，其余原样——判据跑的必须是源码本体。
  const patched = src.replace('from "./i18n"', 'from "./i18n.ts"');
  if (patched === src) {
    bad("源码定位", "src/lib/api.ts 里找不到 from \"./i18n\"——判据的落点变了，先修这个脚本");
    throw new Error("anchor missing");
  }
  writeFileSync(join(dir, "api.ts"), patched, "utf8");
  // gate.ts 没有 import，原样搬过去即可。
  writeFileSync(
    join(dir, "gate.ts"),
    readFileSync(new URL("../src/lib/gate.ts", import.meta.url), "utf8"),
    "utf8",
  );

  const mod = await import(pathToFileURL(join(dir, "api.ts")).href);
  const { api, ApiError, DEFAULT_TIMEOUT_MS, ANSWER_TIMEOUT_MS, LONG_TIMEOUT_MS } = mod;
  const { createGate } = await import(pathToFileURL(join(dir, "gate.ts")).href);

  // ⓪ 防重：同一刻连开三次，只能进去一次；落定之后必须重新放行。
  // 这一条对应黑盒 BUG-04 的「loading 期间能重复提交」——它是四件里唯一
  // 不靠等待、全靠同步语义的，所以单独判。
  {
    const g = createGate();
    let entered = 0;
    const job = () => new Promise((r) => setTimeout(r, 20)).then(() => void (entered += 1));
    const all = await Promise.all([g.run(job), g.run(job), g.run(job)]);
    const accepted = all.filter(Boolean).length;
    if (entered !== 1 || accepted !== 1) {
      bad("⓪ 防重", `同一刻连开三次：进来 ${entered} 次、闸放行 ${accepted} 次，期望各 1 次`);
    } else {
      ok("⓪ 防重", "三次并发只执行一次，另两次被闸挡下");
    }
    if (g.busy) {
      bad("⓪ 防重", "闸落定后仍关着——界面会被锁死");
    } else if (!(await g.run(() => Promise.resolve()))) {
      bad("⓪ 防重", "闸落定后不再放行——失败一次就只能重来");
    } else {
      ok("⓪ 防重", "落定后重新放行");
    }
    // 抛错也必须开闸：一次失败不该把界面永久锁死。
    const g2 = createGate();
    await g2.run(() => Promise.reject(new Error("boom"))).catch(() => {});
    const reopened = await g2.run(() => Promise.resolve());
    reopened ? ok("⓪ 防重", "抛错后仍开闸") : bad("⓪ 防重", "抛错后闸没开——界面永久锁死");
  }

  // 三档上限的排序是这份判据的前提：普通 < 对话轮 <= 模型调用。
  if (!(DEFAULT_TIMEOUT_MS > 0 && ANSWER_TIMEOUT_MS > 0 && LONG_TIMEOUT_MS > 0)) {
    bad("三档上限", "有人把某一档改成了 0 或负数——那就是「不限时」回来了");
  } else if (!(ANSWER_TIMEOUT_MS <= DEFAULT_TIMEOUT_MS && DEFAULT_TIMEOUT_MS <= LONG_TIMEOUT_MS)) {
    bad("三档上限", `排序被打乱：${ANSWER_TIMEOUT_MS}/${DEFAULT_TIMEOUT_MS}/${LONG_TIMEOUT_MS}`);
  } else {
    ok("三档上限", `${ANSWER_TIMEOUT_MS} <= ${DEFAULT_TIMEOUT_MS} <= ${LONG_TIMEOUT_MS}`);
  }

  const codeOf = async (fn) => {
    const r = await within(fn(), WATCHDOG_MS, "case");
    if (!r) return null;
    if (r.error === undefined) return "NO-ERROR";
    if (!(r.error instanceof ApiError)) return `NOT-APIERROR(${r.error?.constructor?.name})`;
    return r.error.code;
  };

  // ① 服务端一直不回（fetch 只挂着，只有 abort 时才反应）
  globalThis.fetch = (_p, init) =>
    new Promise((_res, rej) => {
      init.signal?.addEventListener("abort", () => rej(new DOMException("aborted", "AbortError")));
    });
  let c = await codeOf(() => api("/x", { timeoutMs: CASE_TIMEOUT_MS }));
  c === "HTTP-0-TIMEOUT"
    ? ok("① 服务端一直不回", c)
    : bad("① 服务端一直不回", `期望 HTTP-0-TIMEOUT，实得 ${c}`);

  // ② 用户主动取消
  const ctl = new AbortController();
  setTimeout(() => ctl.abort(), 5);
  c = await codeOf(() => api("/x", { timeoutMs: 5000, signal: ctl.signal }));
  c === "HTTP-0-CANCELLED"
    ? ok("② 用户取消", c)
    : bad("② 用户取消", `期望 HTTP-0-CANCELLED，实得 ${c}`);

  // ③ 根本没连上：不能让网络失败冒充超时或取消
  globalThis.fetch = () => Promise.reject(new TypeError("fetch failed"));
  c = await codeOf(() => api("/x"));
  c === "HTTP-0-NETWORK" ? ok("③ 没连上", c) : bad("③ 没连上", `期望 HTTP-0-NETWORK，实得 ${c}`);

  // ④ 响应头到了、body 永远读不完
  globalThis.fetch = () =>
    Promise.resolve({ status: 200, ok: true, statusText: "OK", text: () => new Promise(() => {}) });
  c = await codeOf(() => api("/x", { timeoutMs: CASE_TIMEOUT_MS }));
  c === "HTTP-0-TIMEOUT"
    ? ok("④ 响应体卡住", c)
    : bad("④ 响应体卡住", `期望 HTTP-0-TIMEOUT，实得 ${c}`);

  // 消息必须来自词条：写死中文的实现过不了这一条
  globalThis.fetch = (_p, init) =>
    new Promise((_res, rej) => {
      init.signal?.addEventListener("abort", () => rej(new DOMException("aborted", "AbortError")));
    });
  const r = await within(api("/x", { timeoutMs: CASE_TIMEOUT_MS }), WATCHDOG_MS, "⑤ 消息来源");
  const msg = r?.error?.message ?? "";
  msg.includes("api.timeout")
    ? ok("⑤ 消息走词条", msg)
    : bad("⑤ 消息走词条", `消息不是从词条取的：${msg || "(空)"}`);
} catch (e) {
  if (e?.message !== "anchor missing") {
    bad("判据自身", e?.stack ?? String(e));
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}

// 给计时器一个落定的机会：最后一条用例之后才炸的等待结局也得被算进来。
await new Promise((r) => setTimeout(r, 100));
if (unobserved.length > 0) {
  bad(
    "等待结局全部可观测",
    `${unobserved.length} 条 rejection 没人接：${unobserved.map((e) => e?.message ?? String(e)).join("; ")}`,
  );
} else {
  ok("等待结局全部可观测");
}

if (failed > 0) {
  process.stdout.write(`\ncheck-api-guard: ${failed} 条失败\n`);
  process.exit(1);
}
process.stdout.write("\ncheck-api-guard: 全部通过\n");
