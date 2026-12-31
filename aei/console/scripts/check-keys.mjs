#!/usr/bin/env node
// 取词键存在性检查（V2.56 批 M）。
//
// 为什么要这条：`t()` 取不到键时按设计返回「—」并往控制台记一条 error——
// 这是**故意的**（绝不把键名显示给用户），代价是漏词条在界面上只剩一个破折号，
// 而破折号不会让任何人报警。代码里写错一个键、或加了键忘了补三语，
// 只有到用户眼前才会被发现。
//
// 查法与 6.13.1 一样保守：只认 `t("字面量")` 这种静态键，模板串
// （`wbp.state.${state}` 这类按枚举拼出来的）不在这里判——它们由
// 枚举全集那一处保证，硬判只会误报。
//
// 门禁必须能变红：`--selftest` 注入一条指向不存在键的调用，断言能抓到。

import { readFileSync, readdirSync, statSync, writeFileSync, unlinkSync, existsSync } from "node:fs";
import { join, extname, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const srcRoot = join(here, "..", "src");
const i18nRoot = join(here, "..", "..", "i18n");
// 与 i18n/manifest.json 的 active 语言一致：缺任何一门用户就会看到「—」。
const locales = ["zh-Hans", "zh-Hant", "en"];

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

// 取词调用的两种写法（V2.98 优3 之后多了一种）：
//   t("portal.doc.empty")            静态键——必须整串在词条里
//   t("admin.audit.kind." + action)  动态键——键由枚举拼出来，整串扫不到
//
// 动态键不能当静态键查：`admin.audit.kind.` 这一串当然不在词条里，
// 报「缺失」只会逼人把枚举抄成 22 个 t("...")，抄完还是会漂。
// 所以按写法分流——拼接式进 usedPrefixes，由 prefixProblems 按「前缀」查：
// 三语里同一个前缀下的键集合必须一致（漏译一门就红）。
export function usedKeys(dir) {
  const keys = new Map(); // key -> 第一处出现位置
  const re = /\bt\(\s*["']([A-Za-z0-9_.-]+)["']/g;
  for (const file of walk(dir)) {
    const src = stripComments(readFileSync(file, "utf8"));
    for (const m of src.matchAll(re)) {
      if (isDynamic(src, m)) continue;
      if (!keys.has(m[1])) {
        keys.set(m[1], file.slice(srcRoot.length + 1));
      }
    }
  }
  return keys;
}

// isDynamic 判断这处取词是不是「前缀 + 拼接」。
//
// 两种形态都算：字面量后面紧跟 `+`，或字面量本身以分隔符结尾。
function isDynamic(src, m) {
  const after = src.slice(m.index + m[0].length);
  if (/^\s*\+/.test(after)) return true;
  return /[.-]$/.test(m[1]);
}

// usedPrefixes 收集动态取词的前缀。
export function usedPrefixes(dir) {
  const out = new Map(); // prefix -> 第一处出现位置
  const re = /\bt\(\s*["']([A-Za-z0-9_.-]+)["']/g;
  for (const file of walk(dir)) {
    const src = stripComments(readFileSync(file, "utf8"));
    for (const m of src.matchAll(re)) {
      if (!isDynamic(src, m)) continue;
      if (!out.has(m[1])) {
        out.set(m[1], file.slice(srcRoot.length + 1));
      }
    }
  }
  return out;
}

// prefixProblems 检查每个动态前缀：三语都得有键落在它下面，且键集合一致。
// 「一门语言里漏了几个」正是翻译时最容易发生、又最难靠肉眼发现的事。
function prefixProblems(dir, sets) {
  const problems = [];
  for (const [prefix, where] of usedPrefixes(dir)) {
    const per = new Map(locales.map((l) => [l, new Set([...sets.get(l)].filter((k) => k.startsWith(prefix)))]));
    for (const l of locales) {
      if (per.get(l).size === 0) {
        problems.push(`${where}: 动态前缀 ${prefix} 在 ${l} 里一个键都没有——这条路径只会显示「—」`);
      }
    }
    const base = new Set(per.get(locales[0]));
    for (const l of locales.slice(1)) {
      const diff = [...base].filter((k) => !per.get(l).has(k));
      if (diff.length > 0) {
        problems.push(
          `${where}: 动态前缀 ${prefix} 下 ${l} 缺 ${diff.length} 个键（如 ${diff[0]}）——该语言下这几项会显示「—」`,
        );
      }
    }
  }
  return problems;
}

function entriesOf(locale) {
  const p = join(i18nRoot, locale, "ui.json");
  if (!existsSync(p)) {
    throw new Error(`找不到词条文件：${p}`);
  }
  return new Set(Object.keys(JSON.parse(readFileSync(p, "utf8")).entries ?? {}));
}

// textsOf 读出某门语言的「键 -> 文案」，用于占位符覆盖检查。
function textsOf(locale) {
  const p = join(i18nRoot, locale, "ui.json");
  return JSON.parse(readFileSync(p, "utf8")).entries ?? {};
}

// usedCalls 收集带参数的取词调用：`t("key", { a, b: c })`。
//
// 只认**有参数对象**的调用——没有参数就没有占位符可漏。参数名取对象
// 顶层的简写与 `name:` 两种写法；值是任意表达式（`name: label`、`name`,
// `name: props.x` 都能算「传了」）。
export function usedCalls(dir) {
  const out = [];
  const re = /\bt\(\s*["']([A-Za-z0-9_.-]+)["']\s*,\s*\{/g;
  for (const file of walk(dir)) {
    const src = stripComments(readFileSync(file, "utf8"));
    for (const m of src.matchAll(re)) {
      const start = m.index + m[0].length;
      let depth = 1;
      let i = start;
      while (i < src.length && depth > 0) {
        const ch = src[i];
        if (ch === "{") depth++;
        else if (ch === "}") depth--;
        i++;
      }
      const body = src.slice(start, i - 1);
      const provided = new Set();
      for (const pm of body.matchAll(/(?:^|[,{])\s*([A-Za-z_$][\w$]*)\s*(?=[,:}]|$)/g)) {
        provided.add(pm[1]);
      }
      out.push({
        key: m[1],
        file: file.slice(srcRoot.length + 1),
        line: src.slice(0, m.index).split("\n").length,
        provided,
      });
    }
  }
  return out;
}

// placeholderProblems 检查「词条要的占位符，调用处是否都传了」。
//
// 为什么要这条（V2.58 批 P #12）：`portal.agent.transited` 的文案是
// 「已{action}：{name}」，而 Assets.tsx 只传了 action——回执上直接显示
// 字面的 `{name}`。取词键存在不会挡住这种事：键对了、参数漏了，
// 用户看到的是「已停用：{name}」，比缺词条更难判断是哪里出错。
function placeholderProblems(dir) {
  const zh = textsOf("zh-Hans");
  const problems = [];
  for (const call of usedCalls(dir)) {
    const tpl = zh[call.key];
    if (typeof tpl !== "string") {
      continue;
    }
    const need = new Set([...tpl.matchAll(/\{([A-Za-z0-9_]+)\}/g)].map((m) => m[1]));
    const miss = [...need].filter((n) => !call.provided.has(n));
    if (miss.length > 0) {
      problems.push(
        `${call.file}:${call.line}: 词条 ${call.key} 需要占位符 ${miss.join(", ")}，调用处没传` +
          `——界面上会显示字面的 {${miss[0]}}`,
      );
    }
  }
  return problems;
}

const setsForProbe = () => locales.map((l) => entriesOf(l));

if (process.argv.includes("--selftest")) {
  const probe = join(srcRoot, "__key_probe__.tsx");
  writeFileSync(
    probe,
    'import { t } from "./lib/i18n";\n' +
      'export const x = t("__probe__.no_such_key");\n' +
      // 占位符漏传的注入样本：键真实存在，只少传 name
      'export const y = t("portal.agent.transited", { action });\n' +
      // 动态前缀的注入样本：它不该被当静态键，而该被当前缀
      'export const z = t("admin.audit.kind." + action);\n',
  );
  try {
    const keys = usedKeys(srcRoot);
    if (!keys.has("__probe__.no_such_key")) {
      console.error("自检失败：注入的取词键没被扫到——这条门禁是哑的");
      process.exit(1);
    }
    const miss = locales.filter((l) => !entriesOf(l).has("__probe__.no_such_key"));
    if (miss.length !== locales.length) {
      console.error("自检失败：不存在的键居然在词条里找到了");
      process.exit(1);
    }
    if (keys.has("admin.audit.kind.")) {
      console.error("自检失败：拼接式取词被当成了静态键——动态键会被误报成缺失");
      process.exit(1);
    }
    if (!usedPrefixes(srcRoot).has("admin.audit.kind.")) {
      console.error("自检失败：拼接式取词没被收成前缀——前缀下的漏译就没人管了");
      process.exit(1);
    }
    // 前缀漏译的注入样本：在真实键集里挖掉一门语言的某个 kind 词条
    const forged = new Map(setsForProbe().map((s0, i) => [locales[i], s0]));
    forged.set("en", new Set([...forged.get("en")].filter((k) => k !== "admin.audit.kind.dry_run")));
    if (prefixProblems(srcRoot, forged).length === 0) {
      console.error("自检失败：前缀下某门语言缺键没被抓到——漏译门禁是哑的");
      process.exit(1);
    }
    const ph = placeholderProblems(srcRoot).filter((p) => p.includes("portal.agent.transited"));
    if (ph.length === 0) {
      console.error("自检失败：注入的漏传占位符没被抓到——占位符门禁是哑的");
      process.exit(1);
    }
    console.log("自检通过：扫描器抓到了注入的键与漏传占位符，且三门语言都判为缺失");
  } finally {
    unlinkSync(probe);
  }
  process.exit(0);
}

const keys = usedKeys(srcRoot);
const sets = new Map(locales.map((l) => [l, entriesOf(l)]));
const prefixes = usedPrefixes(srcRoot);
const problems = [...placeholderProblems(srcRoot), ...prefixProblems(srcRoot, sets)];
for (const [key, where] of keys) {
  const miss = locales.filter((l) => !sets.get(l).has(key));
  if (miss.length > 0) {
    problems.push(`${where}: 键 ${key} 在 ${miss.join(" / ")} 里没有——界面上只会显示「—」`);
  }
}

if (problems.length > 0) {
  console.error(`发现 ${problems.length} 处取词键缺失：\n` + problems.join("\n"));
  process.exit(1);
}
console.log(
  `check-keys: ${keys.size} 个静态取词键在三门语言里都有，占位符覆盖无缺；` +
    `${prefixes.size} 个动态前缀下三语键集一致`,
);
