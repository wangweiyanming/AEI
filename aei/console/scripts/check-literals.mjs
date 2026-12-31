#!/usr/bin/env node
// 面向用户字面量扫描（6.13.1：「代码里不出现面向用户的字面量」是 CI 检查项）。
//
// 判据刻意简单且保守：src 下的 .ts/.tsx 源码里出现 CJK 字符即失败。
// 注释里的中文说明是允许的（不面向用户），所以先剥掉注释再扫；
// 词条文件在仓库根 i18n/，不在本目录，不会被误伤。
//
// 门禁必须能变红：node scripts/check-literals.mjs --selftest 注入一条
// 含中文的临时源码并断言扫描器能抓到它。

import { readFileSync, readdirSync, statSync, writeFileSync, unlinkSync } from "node:fs";
import { join, extname } from "node:path";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../src", import.meta.url));

// 去掉行注释与块注释（不处理字符串里的「//」——前端源码里这种形态极少，
// 误报方向是收紧：宁可多报一条让人豁免，也不放过一条真文案）。
function stripComments(src) {
  return src
    .replace(/\/\*[\s\S]*?\*\//g, (m) => " ".repeat(m.length))
    .replace(/(^|[^:])\/\/[^\n"]*/g, "$1");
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

export function scan(dir) {
  const hits = [];
  for (const file of walk(dir)) {
    const src = stripComments(readFileSync(file, "utf8"));
    src.split("\n").forEach((line, i) => {
      const m = line.match(/[一-鿿]/);
      if (m) {
        hits.push(`${file}:${i + 1}: ${line.trim().slice(0, 80)}`);
      }
    });
  }
  return hits;
}

if (process.argv.includes("--selftest")) {
  const probe = join(root, "__literal_probe__.ts");
  writeFileSync(probe, 'const x = "写一条中文文案";\nexport default x;\n');
  try {
    const hits = scan(root);
    if (hits.length === 0) {
      console.error("自检失败：注入的中文文案没被抓到——这条门禁是哑的");
      process.exit(1);
    }
    console.log("自检通过：扫描器抓到了注入的中文文案");
  } finally {
    unlinkSync(probe);
  }
  process.exit(0);
}

const hits = scan(root);
if (hits.length > 0) {
  console.error(
    `发现 ${hits.length} 处面向用户的中文字面量——界面文案一律放 i18n/<locale>/ui.json、经 t() 取键：\n` +
      hits.join("\n"),
  );
  process.exit(1);
}
console.log("check-literals: src 下无 CJK 字面量");
