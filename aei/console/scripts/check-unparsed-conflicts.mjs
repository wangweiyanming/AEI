#!/usr/bin/env node
// 「读不成结构的冲突」两方对齐判据（V3.04 · 同事第 2 批 #4 的守卫；V4.04 随自动排解收缩）。
//
// 这一版把冲突形状的容错开成「契约认得、前端类型接得住」，两处必须同时成立：
//   1. **契约**：`Entry` 有 `conflicts_unparsed`，且 `HasConflict` 认它。
//      少了后半个，带读不出冲突的条目能被原样采纳 —— 等于把「不静默覆盖」
//      换成了「静默覆盖得看不出来」（C09 的硬边界）。
//   2. **前端类型**：`portal.ts` 的 `Entry` 必须用**同一个 JSON 名**。
//      改成驼峰就取不到值，字段静默为空。
//
// V4.04 起冲突由 AI 自动排解并固化，已无人工确认冲突的页面（旧 Distill.tsx 删除），
// 因此原第 3 项「界面冲突列渲染」判据随死代码一并移除；契约与类型两处继续守护
// 「不静默覆盖」的硬边界。
//
// 静态判据的防骗三条与 check-agent-switch 同：注释抹成空白再判、
// 解析不到就红（fail-closed）、每个断点分别判。
// `--selftest` 三组样本，两组是「该红的」。
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = fileURLToPath(new URL(".", import.meta.url));
const FILES = {
  contract: join(HERE, "..", "..", "internal", "expertise", "distiller", "contract", "contract.go"),
  portal: join(HERE, "..", "src", "lib", "portal.ts"),
};

export function stripComments(src) {
  return src
    .replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, " "))
    .replace(/\/\/[^\n]*/g, (m) => " ".repeat(m.length));
}

// hasConflictBody 取 `func (e Entry) HasConflict() bool { … }` 的函数体。
export function hasConflictBody(src) {
  const at = src.search(/func\s*\(e\s+Entry\)\s+HasConflict\s*\(\s*\)\s+bool\s*\{/);
  if (at < 0) {
    return { body: "", why: "contract.go 里找不到 HasConflict —— 判据找不到校验对象（fail-closed）" };
  }
  const open = src.indexOf("{", at);
  let depth = 0;
  for (let i = open; i < src.length; i += 1) {
    const ch = src[i];
    if (ch === "{") {
      depth += 1;
    } else if (ch === "}") {
      depth -= 1;
      if (depth === 0) {
        return { body: src.slice(open + 1, i), why: "" };
      }
    }
  }
  return { body: "", why: "HasConflict 的花括号没闭合（fail-closed）" };
}

export function unparsedConflictProblems({ contract, portal }) {
  const problems = [];
  const c = stripComments(contract);
  const p = stripComments(portal);

  // 1. 契约：字段在（json 名必须是 conflicts_unparsed，蛇形——后端 JSON 就是它）
  const fields = c.match(/json:"conflicts_unparsed(,omitempty)?"/g) ?? [];
  if (fields.length !== 1) {
    problems.push(
      `contract.go 里 json:"conflicts_unparsed" 应恰好出现 1 次，实得 ${fields.length} 次` +
        "（0 次=字段被删/改名，前端与回执都取不到；多次=有两个来源，说不清哪个是准的）",
    );
  }

  // 2. 契约：HasConflict 必须认它 —— 少了这一条，条目能被原样采纳
  const hb = hasConflictBody(c);
  if (hb.why) {
    problems.push(hb.why);
  } else if (!/UnparsedConflicts/.test(hb.body)) {
    problems.push(
      "HasConflict 没把 UnparsedConflicts 算进去 —— 带读不出冲突的条目会被原样采纳，" +
        "等于静默覆盖包内已有条目（C09 硬边界）",
    );
  }

  // 3. 前端类型：同一个 JSON 名，且是字符串数组
  if (!/conflicts_unparsed\?:/.test(p)) {
    problems.push(
      "portal.ts 的 Entry 没声明 conflicts_unparsed —— 后端回了值，前端类型里没有，" +
        "取不到就等于没有；改成驼峰同样取不到（JSON 名是蛇形）",
    );
  } else if (!/conflicts_unparsed\?:\s*string\[\]/.test(p)) {
    problems.push("portal.ts 的 conflicts_unparsed 不是 string[] —— 后端给的是给人读的原文数组");
  }
  return problems;
}

function main() {
  const args = process.argv.slice(2);
  if (args.includes("--selftest")) {
    return selftest();
  }
  const read = (k) => readFileSync(FILES[k], "utf8");
  const src = { contract: read("contract"), portal: read("portal") };
  const problems = unparsedConflictProblems(src);
  if (problems.length === 0) {
    console.log("[OK ] 读不成结构的冲突：契约 / 前端类型两处对齐");
    return 0;
  }
  for (const w of problems) {
    console.log("[RED] " + w);
  }
  return 1;
}

function selftest() {
  const okContract = [
    "type Entry struct {",
    '\tConflicts []Conflict `json:"conflicts,omitempty"`',
    '\tUnparsedConflicts []string `json:"conflicts_unparsed,omitempty"`',
    "}",
    "func (e Entry) HasConflict() bool {",
    "\treturn len(e.Conflicts) > 0 || len(e.UnparsedConflicts) > 0",
    "}",
  ].join("\n");
  const okPortal = "export interface Entry {\n  conflicts?: Conflict[];\n  conflicts_unparsed?: string[];\n}\n";

  const cases = [
    ["两处对齐", { contract: okContract, portal: okPortal }, 0],
    [
      "HasConflict 不认（条目可被原样采纳）",
      {
        contract: okContract.replace(
          "return len(e.Conflicts) > 0 || len(e.UnparsedConflicts) > 0",
          "return len(e.Conflicts) > 0",
        ),
        portal: okPortal,
      },
      1,
    ],
    [
      "前端字段名改成驼峰（取不到值）",
      { contract: okContract, portal: "export interface Entry {\n  conflictsUnparsed?: string[];\n}\n" },
      1,
    ],
  ];
  let bad = 0;
  for (const [name, src, wantMin] of cases) {
    const got = unparsedConflictProblems(src);
    const pass = wantMin === 0 ? got.length === 0 : got.length >= wantMin;
    if (!pass) {
      bad += 1;
      console.log(`[RED] 自检「${name}」期望${wantMin === 0 ? "全绿" : "≥" + wantMin + " 条红"}，实得 ${got.length} 条`);
      for (const w of got) {
        console.log("      " + w);
      }
    } else {
      console.log(`[OK ] 自检「${name}」${got.length} 条`);
    }
  }
  return bad === 0 ? 0 : 1;
}

process.exit(main());
