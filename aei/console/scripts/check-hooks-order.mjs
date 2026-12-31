#!/usr/bin/env node
/**
 * check-hooks-order.mjs —— 组件内「条件 return 之后不许再调 Hook」的静态兜底。
 *
 * 为什么要这条：React 要求同一组件每次渲染调用 Hook 的次数与顺序一致。若
 * `useRef(...)` 落在 `if (!props.agent) return null;` 之后，关闭态渲染 6 个
 * hooks、打开态 7 个，React 直接抛 error #310（Rendered more hooks than during
 * the previous render）并卸载整棵组件树 —— 用户看到的是整页白屏、无错误提示。
 *
 * V2.59 批 Q 横向铺防重闸时，Assets.tsx 的 RenameDialog / TransitDialog 与
 * Overview.tsx 的 RetireDialog 正是这样踩的（三处 useRef 都放在提前返回之后），
 * 活了 12 个版本没被 tsc / eslint 拦住 —— 本仓未引入 eslint-plugin-react-hooks。
 * 两位同事在 V2.71 分别独立实测撞到（docs/ui-test-bugs-v271.html #1 /
 * docs/AEI-271-Test/ BUG-271-01）。本脚本把这条规则钉进门禁。
 *
 * 判据只认「函数体第一层」的 if + return：useEffect 回调里的早退不影响 hooks
 * 顺序，不能误报（否则门禁信誉耗尽，见项目教训 22）。
 *
 * 用法：
 *   node scripts/check-hooks-order.mjs              # 扫 src 全量（门禁用）
 *   node scripts/check-hooks-order.mjs <path...>    # 扫指定文件/目录（反证用）
 *   node scripts/check-hooks-order.mjs --selftest   # 自证：违规样必报、合法样零报
 *
 * 退出码：0 = 无违规；1 = 有违规 / 自证失败。
 */
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const SRC = resolve(HERE, "..", "src");

// 函数起点：具名函数 / 大写开头的箭头函数组件（组件与自定义 hook 都要守规则）
const FUNC_DECL = /^\s*(?:export\s+)?(?:async\s+)?function\s+([A-Z][A-Za-z0-9_]*)\s*\(/;
const FUNC_ARROW = /^\s*(?:export\s+)?const\s+([A-Z][A-Za-z0-9_]*)\s*(?::[^{=]+)?=\s*(?:\([^)]*\)|[A-Za-z0-9_]+)\s*=>/;
const HOOK_CALL = /\buse[A-Z][A-Za-z0-9_]*\s*\(/;

/** 去掉字符串字面量与注释，只留代码骨架（避免注释里的 useRef 被误判） */
function strip(line) {
  let out = "";
  let q = null;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (q) {
      if (ch === "\\") { i++; continue; }
      if (ch === q) q = null;
      continue;
    }
    if (ch === '"' || ch === "'" || ch === "`") { q = ch; continue; }
    if (ch === "/" && line[i + 1] === "/") break;
    out += ch;
  }
  return out;
}

/**
 * 扫描一段源码，返回违规位置。
 * @param {string} src
 * @param {string} file 仅用于报错展示
 */
export function scan(src, file = "<inline>") {
  const lines = src.split(/\r?\n/);
  const findings = [];
  let i = 0;

  while (i < lines.length) {
    const m = lines[i].match(FUNC_DECL) || lines[i].match(FUNC_ARROW);
    if (!m) { i++; continue; }
    const fn = m[1];

    // 先跨过参数列表（参数里的类型对象 `{ a: string }` 不是函数体），
    // 参数括号配对归零之后的第一个 `{` 才是函数体起点。
    let bodyLine = -1;
    let bodyCol = -1;
    let paren = 0;
    let seenParen = false;
    for (let j = i; j < lines.length && bodyLine < 0; j++) {
      const code = strip(lines[j]);
      for (let c = 0; c < code.length; c++) {
        const ch = code[c];
        if (ch === "(") { paren++; seenParen = true; continue; }
        if (ch === ")") { paren--; continue; }
        if (ch === "{" && seenParen && paren === 0) { bodyLine = j; bodyCol = c; break; }
      }
    }
    // 没有函数体（纯表达式箭头函数 / 单行声明）不参与判定
    if (bodyLine < 0) { i++; continue; }

    // 从函数体起点做括号配对，depth 归 0 即函数结束
    let depth = 0;
    let end = bodyLine;
    for (let j = bodyLine; j < lines.length; j++) {
      const code = strip(lines[j]);
      const from = j === bodyLine ? bodyCol : 0;
      for (let c = from; c < code.length; c++) {
        if (code[c] === "{") depth++;
        else if (code[c] === "}") depth--;
      }
      end = j;
      if (depth <= 0) break;
    }

    // 在函数体内按「第一层语句」扫描：d === 1 即函数体直接层（d=0 只在
    // 函数体 `{` 之前，d>=2 是 if / useEffect 等嵌套块，不参与判定）
    let d = 0;
    let absentAt = -1;
    for (let k = bodyLine; k <= end; k++) {
      const code = strip(lines[k]);
      const t = code.trim();
      const firstLayer = k > bodyLine && d === 1;

      if (firstLayer && /^if\s*\(/.test(t)) {
        // 同行含 return，或紧随其后的块内（≤5 行）含 return，即视为提前返回
        let hasReturn = /\breturn\b/.test(t);
        if (!hasReturn) {
          for (let w = k + 1; w <= Math.min(k + 5, end); w++) {
            if (/\breturn\b/.test(strip(lines[w]))) { hasReturn = true; break; }
          }
        }
        if (hasReturn) absentAt = k;
      }

      if (firstLayer && absentAt >= 0 && k > absentAt && HOOK_CALL.test(t)) {
        findings.push({ file, line: k + 1, fn, text: t });
      }

      for (let c = k === bodyLine ? bodyCol : 0; c < code.length; c++) {
        if (code[c] === "{") d++;
        else if (code[c] === "}") d--;
      }
    }

    i = end + 1;
  }
  return findings;
}

function walk(dir, out = []) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    const st = statSync(p);
    if (st.isDirectory()) {
      if (name === "node_modules" || name === "dist") continue;
      walk(p, out);
    } else if (name.endsWith(".tsx") || name.endsWith(".ts")) {
      out.push(p);
    }
  }
  return out;
}

function run(paths) {
  const files = [];
  for (const p of paths) {
    const abs = resolve(p);
    if (statSync(abs).isDirectory()) files.push(...walk(abs));
    else files.push(abs);
  }
  const all = [];
  for (const f of files) {
    const src = readFileSync(f, "utf8");
    all.push(...scan(src, relative(process.cwd(), f)));
  }
  return all;
}

const BAD = `
import { useRef, useState, useEffect } from "react";
function Bad(props: { agent: any | null }) {
  const [a] = useState(0);
  useEffect(() => { setA(1); }, []);
  if (!props.agent) {
    return null;
  }
  const gate = useRef(createGate());
  return null;
}
`;

const GOOD = `
import { useRef, useState } from "react";
function Good(props: { agent: any | null }) {
  const gate = useRef(createGate());
  const [a] = useState(0);
  if (!props.agent) {
    return null;
  }
  return null;
}
`;

const GOOD_EFFECT_EARLY = `
import { useState, useEffect } from "react";
function GoodEffect(props: { agent: any | null }) {
  const [a] = useState(0);
  useEffect(() => {
    if (a) return;
    doThing();
  }, [a]);
  const [b] = useState(1);
  if (!props.agent) {
    return null;
  }
  return null;
}
`;

function selftest() {
  const bad = scan(BAD, "selftest/Bad.tsx");
  const good = scan(GOOD, "selftest/Good.tsx");
  const goodEff = scan(GOOD_EFFECT_EARLY, "selftest/GoodEffect.tsx");
  const ok = bad.length === 1 && good.length === 0 && goodEff.length === 0;
  console.log(`SELFTEST 违规样命中 ${bad.length}（期望 1） / 合法样 ${good.length}（期望 0） / effect 内早退 ${goodEff.length}（期望 0）`);
  if (!ok) {
    console.error("SELFTEST FAILED：规则本身不可信，先修脚本再谈门禁");
    return 1;
  }
  console.log("SELFTEST OK：规则能变红，且不误报合法写法");
  return 0;
}

const argv = process.argv.slice(2);
if (argv.includes("--selftest")) {
  process.exit(selftest());
}

const targets = argv.length ? argv : [SRC];
let findings;
try {
  findings = run(targets);
} catch (e) {
  console.error(`check-hooks-order: 无法读取目标（${targets.join(", ")}）：${e.message}`);
  process.exit(1);
}

if (findings.length === 0) {
  console.log(`check-hooks-order OK：${targets.map((t) => relative(process.cwd(), resolve(t))).join(", ")} 无「条件 return 之后的 Hook 调用」`);
  process.exit(0);
}

console.error("check-hooks-order FAILED：条件 return 之后调用了 Hook —— 关闭态与打开态 hooks 数不同，React error #310 白屏");
for (const f of findings) {
  console.error(`  ${f.file}:${f.line}  在 ${f.fn}() 中：${f.text}`);
}
console.error("修法：把该 Hook 提到任何条件 return 之前（组件顶部与其它 hooks 并列），而不是放进提前返回之后的渲染分支。");
process.exit(1);
