#!/usr/bin/env node
// 时间/数字格式统一判据（V2.98，优21）。
//
// 为什么要这条：界面上原本两种写法并存——有的地方 `toLocaleString()`，
// 有的地方把后端给的 ISO 串原样贴进表格。用户看到的是同一件事的两种长相，
// 而且 `toLocaleString()` 不带参数时用的是**浏览器语言**，不是用户选的界面语言：
// 切到英文界面后时间仍是中文格式，切到繁体后日期顺序仍是本机习惯。
//
// 判据：src 下除 `lib/fmt.ts` 之外，不许出现 `toLocaleString` /
// `toLocaleDateString` / `toLocaleTimeString`。统一走 fmt.ts 里的
// `formatDateTime` / `formatDate` / `formatTimeOfDay`（它们绑 `locale()`）。
//
// 为什么豁免 fmt.ts：那里正是**唯一**允许直接调 Intl 的地方，
// 而且它自己传了 `locale()`——不豁免就没有实现处了。
//
// 门禁必须能变红：`--selftest` 造一个含 toLocaleString 的临时源文件，
// 断言扫描器抓得到；再造一个只含注释的样本，断言不误报。
import { readFileSync, readdirSync, statSync, writeFileSync, mkdirSync, rmSync } from "node:fs";
import { join, extname, relative, sep } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";

const SRC = join(fileURLToPath(new URL(".", import.meta.url)), "..", "src");

// ALLOW 免检文件（相对 src，用 / 分隔）。只允许 fmt.ts：它是唯一实现处。
const ALLOW = new Set(["lib/fmt.ts"]);

// BANNED 三兄弟，以及它们为什么坏（报错时带上，省得被当成风格意见）。
const BANNED = [
  ["toLocaleString", "不带参数时按浏览器语言格式化，不跟界面语言"],
  ["toLocaleDateString", "同上：日期顺序会跟界面语言脱节"],
  ["toLocaleTimeString", "同上：12/24 小时制会跟界面语言脱节"],
];

function stripComments(src) {
  return src
    .replace(/\/\*[\s\S]*?\*\//g, (m) => " ".repeat(m.length))
    .replace(/(^|[^:])\/\/[^\n]*/g, "$1");
}

function* walk(dir) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) {
      yield* walk(p);
    } else if ([".ts", ".tsx"].includes(extname(p))) {
      yield p;
    }
  }
}

// scan 返回违规清单（空 = 通过）。allow 是相对 root 的免检集合。
export function scan(root, allow = ALLOW) {
  const hits = [];
  for (const file of walk(root)) {
    const rel = relative(root, file).split(sep).join("/");
    if (allow.has(rel)) {
      continue;
    }
    const src = stripComments(readFileSync(file, "utf8"));
    src.split("\n").forEach((line, i) => {
      for (const [word, why] of BANNED) {
        if (line.includes(word)) {
          hits.push(`${rel}:${i + 1} 用了 ${word}（${why}）`);
        }
      }
    });
  }
  return hits;
}

function main() {
  if (process.argv.includes("--selftest")) {
    const dir = join(tmpdir(), `aei-fmt-selftest-${process.pid}`);
    mkdirSync(dir, { recursive: true });
    try {
      // ① 违规样：必须被抓到。
      writeFileSync(join(dir, "bad.ts"), 'const s = new Date().toLocaleString();\n');
      // ② 合法样：注释里提到这三个词不算违规（否则改注释都要改门禁）。
      writeFileSync(join(dir, "ok.ts"), "// 不要用 toLocaleString，走 fmt.ts\nexport const x = 1;\n");
      const hits = scan(dir, new Set());
      const badCaught = hits.some((h) => h.startsWith("bad.ts"));
      const okClean = !hits.some((h) => h.startsWith("ok.ts"));
      if (!badCaught) {
        console.error("自检失败：含 toLocaleString 的样本没被抓到——这条门禁是哑的");
        process.exit(1);
      }
      if (!okClean) {
        console.error("自检失败：注释里的词被当成了违规——会误报到让人关掉门禁");
        process.exit(1);
      }
      console.log(`自检通过：违规样被抓到 ${hits.length} 处，注释样零误报`);
      return;
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  }

  const hits = scan(SRC);
  if (hits.length > 0) {
    console.error(
      "时间/数字格式没有统一（改用 src/lib/fmt.ts 里的 format* 函数）：\n" +
        hits.map((h) => "  - " + h).join("\n"),
    );
    process.exit(1);
  }
  console.log("check-format: 时间与数字一律经 lib/fmt.ts（绑界面语言），无就地格式化");
}

main();
