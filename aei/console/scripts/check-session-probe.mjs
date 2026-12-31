#!/usr/bin/env node
/**
 * check-session-probe.mjs —— 「公开路由上不许探测会话」的静态兜底（V2.74，BUG-271-10）。
 *
 * 为什么要这条：启动探测打的是 GET /api/portal/prefs（唯一「必须登录才能读」的
 * 最轻入口）。登录页与注册页上「还没有会话」是**正常状态**，在那儿问一次等于问
 * 一个已知答案的问题，换来的是一条红色 401 记录——把「登录转换期到底哪一步
 * 401 了」这条排障线索搅浑，实测就是这样被报上来的。
 *
 * 这条规则有一个特别容易被"顺手改回去"的形状：把 `if (!probe)` 删掉、
 * 或者把探测挪到守卫之前，代码照样编译、页面照样能用，只有控制台多一行 401。
 * 所以判据必须同时管两件事：**规则本身**（纯函数）与**规则真的被用上了**（源码结构）。
 *
 * 用法：
 *   node scripts/check-session-probe.mjs              # 门禁用
 *   node scripts/check-session-probe.mjs --selftest   # 自证：两条判据都必须能变红
 *
 * 退出码：0 = 通过；1 = 不通过 / 自证失败。
 */
import { readFileSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { shouldProbeSession } from "../src/lib/sessionprobe.ts";

const HERE = dirname(fileURLToPath(import.meta.url));
const SESSION = join(HERE, "..", "src", "lib", "session.tsx");
const PREFS = '"/api/portal/prefs"';

// check 把两组断言跑在给定实现与源码上，返回问题清单（空 = 通过）。
function check(predicate, source) {
  const problems = [];

  // ① 规则本体：公开路由不探，受保护路由要探。
  const cases = [
    ["/login", false],
    ["/register", false],
    ["/login/step2", false],
    ["/login-help", true],
    ["/portal", true],
    ["/admin/users", true],
    ["/workbench/ask", true],
    ["/", true],
  ];
  for (const [path, want] of cases) {
    const got = predicate(path);
    if (got !== want) {
      problems.push(`shouldProbeSession("${path}") 期望 ${want}，实得 ${got}`);
    }
  }

  // ② 规则真的被用上了：探测必须落在守卫**之后**。
  //    只断言"文件里出现过 shouldProbeSession"是不够的——把它删了、或
  //    先 fetch 再判断，那句 import 还在，判据却什么都拦不住。
  const guard = source.indexOf("if (!probe)");
  const call = source.indexOf(PREFS);
  if (guard === -1) {
    problems.push("session.tsx 里找不到 `if (!probe)` 守卫——公开路由会重新开始探测");
  }
  if (call === -1) {
    problems.push(`session.tsx 里找不到 ${PREFS}，探测口径变了？`);
  }
  if (guard !== -1 && call !== -1 && call < guard) {
    problems.push("prefs 探测排在守卫之前：公开路由上照样会发那个注定 401 的请求");
  }
  if (!source.includes("shouldProbeSession(")) {
    problems.push("session.tsx 没调用 shouldProbeSession：探测与否不再看路由");
  }
  return problems;
}

if (process.argv.includes("--selftest")) {
  const source = readFileSync(SESSION, "utf8");

  // 样本一：规则被改成"一律探测"（正是本次要防的那个改动）
  const alwaysProbe = check(() => true, source);
  if (alwaysProbe.length === 0) {
    console.error("自检失败：把规则改成「一律探测」，判据没抓到——这条门禁是哑的");
    process.exit(1);
  }

  // 样本二：规则没毛病，但探测被挪到守卫之前
  const unguarded = source.replace("if (!probe) {", "if (false) {");
  const unguardedProblems = check(shouldProbeSession, unguarded);
  if (unguardedProblems.length === 0) {
    console.error("自检失败：把守卫拆掉，判据没抓到——源码结构那条是哑的");
    process.exit(1);
  }
  console.log(
    `自检通过：规则改坏被抓到 ${alwaysProbe.length} 处，守卫拆掉被抓到 ${unguardedProblems.length} 处`,
  );
  process.exit(0);
}

const problems = check(shouldProbeSession, readFileSync(SESSION, "utf8"));
if (problems.length > 0) {
  console.error("会话探测口径不符：\n" + problems.map((p) => "  - " + p).join("\n"));
  process.exit(1);
}
console.log("check-session-probe: 登录页 / 注册页不探测会话，受保护路由照探");
