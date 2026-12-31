#!/usr/bin/env node
// 界面契约判据（V2.98）：三态分离（优18）+ 无障碍关联（优24）+ 字段说明槽（优26）。
//
// 三条都是「组件里有、用的时候悄悄丢了」的形状——不会有任何报错，
// 只是某一天用户发现「加载中」永远不结束、读屏读不出哪个字段错了。
// 静态判据在这里的价值是：**改动发生时当场红**，而不是等下一次黑盒测试。
//
// 判据分两半：
//   A. 页面侧：`empty={t(...)}` 一律不许——空态必须是一个节点
//      （`EmptyState` 带原因与去处），而不是一句「暂无数据」。
//      加载中的文案改由 `Table` 的 `loading` / `loadingNode` 承担。
//   B. 组件侧：Table / FormField / TextArea / EmptyState 里的关键属性
//      与结构必须还在（有人删掉它们时，这条会红）。
//
// 门禁必须能变红：`--selftest` 用内存样本跑同一套断言，缺一条就报。
//
// C 组还有一条「同源」判据（V2.98 优3）：审计类型下拉的取值集合抄的是 Go 契约的
// `Action` 常量。两份枚举谁也不会报错，但一旦漂了，用户选中一个后端不认的类型，
// 结果是空表——界面还得为此编一个理由。所以直接解析 Go 文件逐字比对。
import { readFileSync, readdirSync, statSync } from "node:fs";
import { join, extname, relative, sep } from "node:path";
import { fileURLToPath } from "node:url";

const SRC = join(fileURLToPath(new URL(".", import.meta.url)), "..", "src");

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

// 组件侧要守住的属性。键=文件，值=必须出现的片段 + 缺了会怎样。
const CONTRACT = {
  "components/Table.tsx": [
    ["scope=\"col\"", "表头没有 scope，读屏无法把表头与整列关联（优24）"],
    ["aria-sort", "可排序表头没有 aria-sort，读屏听不出当前排序（优24）"],
    ["if (loading)", "Table 没有 loading 分支，「加载中」与「空」又会混成一句（优18）"],
    ["caption", "表格没有 caption，读屏听不出这张表是什么（优24）"],
  ],
  "components/FormField.tsx": [
    ["aria-invalid", "字段错误没有 aria-invalid，读屏听不出这个字段错了（优24）"],
    ["aria-describedby", "错误/说明没有 aria-describedby，焦点落上去听不到原因（优24）"],
    ["field-desc", "FormField 没有 description 槽，说明只能塞进 placeholder（优26）"],
  ],
  "components/TextArea.tsx": [
    ["aria-invalid", "多行字段错误没有 aria-invalid（优24）"],
    ["aria-describedby", "多行字段没有 aria-describedby（优24）"],
    ["field-desc", "多行字段没有 description 槽（优26）"],
  ],
};

// 页面侧：空态不许是一句取词。
const EMPTY_STRINGY = /empty=\{\s*t\(/;

// check 返回问题清单。入参是 {rel, src} 列表，便于自检时用内存样本。
export function check(files) {
  const problems = [];
  for (const f of files) {
    const src = stripComments(f.src);

    // A. 空态：`empty={t("…")}` 说明这一格只有一句文案，没有去处。
    src.split("\n").forEach((line, i) => {
      if (EMPTY_STRINGY.test(line)) {
        problems.push(
          `${f.rel}:${i + 1} 的 empty 是一句取词——空态要给原因与去处（用 EmptyState），` +
            `加载中的文案改走 Table 的 loading/loadingNode`,
        );
      }
    });

    // B. 组件契约：只查登记过的文件。
    const rules = CONTRACT[f.rel];
    if (!rules) {
      continue;
    }
    for (const [needle, why] of rules) {
      if (!src.includes(needle)) {
        problems.push(`${f.rel} 缺 ${needle}：${why}`);
      }
    }
  }
  return problems;
}

// ---- C. 审计类型枚举：界面下拉与 Go 契约必须是同一份 ----

const CONSOLE = join(SRC, "..");
const GO_CONTRACT = join(CONSOLE, "..", "internal", "governance", "audit", "contract", "contract.go");
const ADMIN_TS = join(SRC, "lib", "admin.ts");

export function goAuditActions(src) {
  return [...src.matchAll(/\bAction\w+\s+Action\s*=\s*"([a-z_]+)"/g)].map((m) => m[1]);
}

export function tsAuditActions(src) {
  const m = /export const auditActions[\s\S]*?=\s*\[([\s\S]*?)\]/.exec(src);
  if (!m) return null;
  return [...m[1].matchAll(/"([a-z_]+)"/g)].map((x) => x[1]);
}

// auditEnumProblems 两个方向都钉：少了（选不到）与多了（选了不认）都算红。
// 只钉一个方向的话，「永远报缺」或「永远报多」都能通过其中一半。
export function auditEnumProblems({ goActs, tsActs, entries }) {
  const problems = [];
  if (!tsActs) {
    problems.push("lib/admin.ts 里找不到 auditActions——审计类型下拉的取值集合没有判据依据");
    return problems;
  }
  if (goActs.length === 0) {
    problems.push("从 Go 契约里没解析出任何 Action 常量——判据读不到表就是哑的（fail-closed）");
    return problems;
  }
  const want = new Set(goActs);
  const have = new Set(tsActs);
  for (const a of want) {
    if (!have.has(a)) problems.push(`auditActions 缺 ${a}：契约里有，界面上选不到`);
  }
  for (const a of have) {
    if (!want.has(a)) problems.push(`auditActions 多了 ${a}：契约里没有，选了后端也不认`);
  }
  const locales = Object.keys(entries);
  for (const a of have) {
    const key = "admin.audit.kind." + a;
    const miss = locales.filter((l) => !entries[l].has(key));
    if (miss.length > 0) {
      problems.push(`词条 ${key} 在 ${miss.join(" / ")} 里没有：下拉里会显示「—」`);
    }
  }
  return problems;
}

function loadEntries() {
  const out = {};
  for (const l of ["zh-Hans", "zh-Hant", "en"]) {
    const p = join(CONSOLE, "..", "i18n", l, "ui.json");
    out[l] = new Set(Object.keys(JSON.parse(readFileSync(p, "utf8")).entries ?? {}));
  }
  return out;
}

// ---- D. 动作目录与后端读取的参数必须同一份（V2.98 优2）----
//
// `agent.retire` 的 `purge_data`、`import.execute` 的 `target_ref` 曾经缺席：
// 后端读它们、界面不提供，于是「退役时清不清数据」只能由默认值代劳，
// 而 overwrite / merge 策略必然 400。参数少一个不会报错，也不会有人抱怨——
// 只会让某个决定悄悄换了主人。所以按函数体逐个动作比对。
// 管理控制台自己的契约（与上面 GO_CONTRACT 那个审计契约不是同一份文件——
// 名字相近，取错就会得到「解析不出任何动作」的 fail-closed）。
const GO_ADMIN_CONTRACT = join(CONSOLE, "..", "internal", "delivery", "adminconsole", "contract", "contract.go");
const GO_ACT = join(CONSOLE, "..", "internal", "delivery", "adminconsole", "impl", "adminconsole", "act.go");

// goActionSpecs 同时给出「后端每个动作读哪些参数」与「target 要求哪个前缀」。
export function goActionSpecs(contractSrc, actSrc) {
  const consts = Object.fromEntries(
    [...contractSrc.matchAll(/\b(Action\w+)\s+AdminAction\s*=\s*"([a-z_.]+)"/g)].map((m) => [m[1], m[2]]),
  );
  const cases = Object.fromEntries(
    [...actSrc.matchAll(/case contract\.(Action\w+):\s*\n\s*return s\.(act\w+)\(/g)].map((m) => [m[1], m[2]]),
  );
  const out = {};
  for (const [cname, fn] of Object.entries(cases)) {
    const act = consts[cname];
    if (!act) continue;
    const at = actSrc.search(new RegExp(`func \\(s \\*Service\\) ${fn}\\(`));
    if (at < 0) continue;
    const next = actSrc.indexOf("\nfunc ", at + 1);
    const body = actSrc.slice(at, next < 0 ? actSrc.length : next);
    out[act] = {
      params: [...new Set([...body.matchAll(/req\.Params\["(\w+)"\]/g)].map((m) => m[1]))].sort(),
      prefix: (body.match(/targetID\(req\.Target, "(\w+)"\)/) ?? [])[1],
    };
  }
  return out;
}

// tsActionSpecs 从 admin.ts 的动作目录里取出每个动作的参数名。
export function tsActionSpecs(src) {
  const out = {};
  const blocks = src.split(/action:\s*"/).slice(1);
  for (const b of blocks) {
    const action = (b.match(/^([a-z_.]+)"/) ?? [])[1];
    if (!action) continue;
    const spec = b.slice(0, b.indexOf("highRisk"));
    out[action] = [...new Set([...spec.matchAll(/name:\s*"(\w+)"/g)].map((m) => m[1]))].sort();
  }
  return out;
}

export function actionParamProblems({ go, ts }) {
  const problems = [];
  const goKeys = Object.keys(go);
  if (goKeys.length === 0) {
    problems.push("从 act.go 里没解析出任何动作——参数同源判据是哑的（fail-closed）");
    return problems;
  }
  const tsKeys = Object.keys(ts);
  for (const a of goKeys) {
    if (!tsKeys.includes(a)) {
      problems.push(`动作目录缺 ${a}：后端有分支，界面上选不到`);
      continue;
    }
    const missing = go[a].params.filter((p) => !ts[a].includes(p));
    const extra = ts[a].filter((p) => !go[a].params.includes(p));
    for (const p of missing) {
      problems.push(`${a} 缺参数 ${p}：后端读它，界面上填不了（只能由默认值代劳）`);
    }
    for (const p of extra) {
      problems.push(`${a} 多了参数 ${p}：后端不读，填了也不会生效`);
    }
  }
  for (const a of tsKeys) {
    if (!goKeys.includes(a)) problems.push(`动作目录多了 ${a}：后端没有这个分支`);
  }
  return problems;
}

// targetPrefixProblems 比对「后端用 targetID 校验哪个前缀」与界面那张表。
// 只钉一个方向不够：永远不写前缀、或永远写前缀，都能通过一半。
export function targetPrefixProblems({ go, tsPrefix }) {
  const problems = [];
  for (const [a, spec] of Object.entries(go)) {
    const want = spec.prefix ?? null;
    const have = tsPrefix[a] ?? null;
    if (want !== have) {
      problems.push(
        `${a} 的 target 前缀不一致：后端要 ${want ?? "不校验"}，界面写 ${have ?? "不校验"}` +
          `——用户会照着界面填，然后吃一个字段格式错误`,
      );
    }
  }
  return problems;
}

// tsTargetPrefixes 从 admin.ts 的 targetPrefixOf 表里取值。
export function tsTargetPrefixes(src) {
  const at = src.search(/const targetPrefixOf[^=]*=\s*\{/);
  if (at < 0) return {};
  const end = src.indexOf("};", at);
  const body = src.slice(at, end < 0 ? src.length : end);
  return Object.fromEntries(
    [...body.matchAll(/"([a-z_.]+)":\s*"(\w+)"/g)].map((m) => [m[1], m[2]]),
  );
}

// contractTargetPrefixes 从 Go 契约的 targetPrefixOf 表里取值（V3.02）。
//
// 这张表决定「target 必不必填」（contract.TargetPrefix 被两个 Validate 用）。
// 表外 = 不消费 target，界面就不该显示目标框——所以它必须与 impl 真调
// targetID 的动作、以及界面的显示表三方一致。
export function contractTargetPrefixes(src) {
  const at = src.search(/var targetPrefixOf\s*=\s*map\[AdminAction\]string\s*\{/);
  if (at < 0) return {};
  const end = src.indexOf("}", at);
  const body = src.slice(at, end < 0 ? src.length : end);
  const consts = Object.fromEntries(
    [...src.matchAll(/\b(Action\w+)\s+AdminAction\s*=\s*"([a-z_.]+)"/g)].map((m) => [m[1], m[2]]),
  );
  const out = {};
  for (const m of body.matchAll(/\b(Action\w+):\s*"(\w+)"/g)) {
    const act = consts[m[1]];
    if (act) out[act] = m[2];
  }
  return out;
}

// targetPrefixTriadProblems 三方比对：契约要求必填的 / impl 真读的 / 界面显示的。
//
// 只钉两边不够——契约要求 target 而 impl 不读，用户填了个白填的 ID；
// impl 读而界面不显示，四个动作在界面上永远提交不了（V3.02 第 2 批 #3 就
// 是这个形状：界面一律显示目标框，而创建动作的 ID 由系统生成）。
export function targetPrefixTriadProblems({ contract, impl, tsPrefix }) {
  const problems = [];
  if (Object.keys(contract).length === 0) {
    problems.push("从 contract.go 里没解析出 targetPrefixOf——契约表读不到就是哑的（fail-closed）");
    return problems;
  }
  const actions = new Set([...Object.keys(contract), ...Object.keys(impl), ...Object.keys(tsPrefix)]);
  for (const a of actions) {
    const want = contract[a] ?? null;
    const read = impl[a]?.prefix ?? null;
    const shown = tsPrefix[a] ?? null;
    if (want !== read) {
      problems.push(
        `${a} 的 target：契约要求 ${want ?? "可空"}，impl ${read ? `按 ${read} 定位` : "不读它"}` +
          `——要么契约逼人填一个没人读的值，要么服务端拿空串去定位`,
      );
    }
    if (read !== shown) {
      problems.push(
        `${a} 的 target：impl ${read ? `按 ${read} 定位` : "不读它"}，界面写 ${shown ?? "不校验"}` +
          `——用户会照着界面填，然后吃一个字段格式错误`,
      );
    }
  }
  return problems;
}

function load() {
  const files = [];
  for (const file of walk(SRC)) {
    const rel = relative(SRC, file).split(sep).join("/");
    files.push({ rel, src: readFileSync(file, "utf8") });
  }
  return files;
}

function main() {
  if (process.argv.includes("--selftest")) {
    const good = [
      { rel: "components/Table.tsx", src: 'scope="col" aria-sort caption if (loading) {}' },
      {
        rel: "components/FormField.tsx",
        src: "aria-invalid aria-describedby field-desc",
      },
      { rel: "components/TextArea.tsx", src: "aria-invalid aria-describedby field-desc" },
      { rel: "sites/x/Page.tsx", src: "empty={<EmptyState text={x} />}" },
    ];
    let failed = false;
    if (check(good).length !== 0) {
      console.error("自检失败：合法样本被误报——" + check(good).join("；"));
      failed = true;
    }
    // ① 空态退回一句取词 → 必须报
    const stringyEmpty = [...good.filter((f) => !f.rel.startsWith("components/"))];
    stringyEmpty.push({ rel: "sites/x/Page.tsx", src: 'empty={t("common.empty")}' });
    if (check(stringyEmpty).length === 0) {
      console.error("自检失败：empty={t(...)} 没被抓到——优18 的门禁是哑的");
      failed = true;
    }
    // ② 组件里删掉 aria-invalid → 必须报
    const noAria = good.map((f) =>
      f.rel === "components/FormField.tsx"
        ? { rel: f.rel, src: "aria-describedby field-desc" }
        : f,
    );
    if (check(noAria).length === 0) {
      console.error("自检失败：删掉 aria-invalid 没被抓到——优24 的门禁是哑的");
      failed = true;
    }
    // ③ 删掉 description 槽 → 必须报
    const noDesc = good.map((f) =>
      f.rel === "components/TextArea.tsx" ? { rel: f.rel, src: "aria-invalid aria-describedby" } : f,
    );
    if (check(noDesc).length === 0) {
      console.error("自检失败：删掉 description 槽没被抓到——优26 的门禁是哑的");
      failed = true;
    }
    if (failed) {
      process.exit(1);
    }
    // ④ 审计枚举：两个方向 + 词条缺失，各造一次
    const go = ["a_one", "b_two"];
    const ent = loadEntries();
    const ok = { goActs: go, tsActs: ["a_one", "b_two"], entries: ent };
    if (goAuditActions('ActionAOne Action = "a_one"\nActionBTwo Action = "b_two"').length !== 2) {
      console.error("自检失败：Go 契约解析不出 Action 常量");
      failed = true;
    }
    if (auditEnumProblems(ok).some((p) => p.includes("auditActions 缺"))) {
      console.error("自检失败：合法样本被判为缺项");
      failed = true;
    }
    if (!auditEnumProblems({ ...ok, tsActs: ["a_one"] }).some((p) => p.includes("auditActions 缺 b_two"))) {
      console.error("自检失败：界面上少了契约里的类型没被抓到——优3 的门禁是哑的");
      failed = true;
    }
    if (!auditEnumProblems({ ...ok, tsActs: ["a_one", "b_two", "c_three"] }).some((p) => p.includes("多了 c_three"))) {
      console.error("自检失败：界面上多了契约里没有的类型没被抓到");
      failed = true;
    }
    if (!auditEnumProblems({ ...ok, tsActs: ["a_one", "admin_console"] }).some((p) => p.includes("多了 admin_console"))) {
      console.error("自检失败：不在契约里的值没被抓到");
      failed = true;
    }
    // ⑤ 动作参数与 target 前缀：两向 + 解析可用性
    const goSample = goActionSpecs(
      'ActionTenantDelete AdminAction = "tenant.delete"',
      'case contract.ActionTenantDelete:\n\t\treturn s.actTenantDelete(ctx, sess, req)\n' +
        'func (s *Service) actTenantDelete(ctx context.Context) error {\n' +
        '\tmode := req.Params["mode"]\n\tid, err := targetID(req.Target, "tenant")\n}\n',
    );
    if (!goSample["tenant.delete"] || goSample["tenant.delete"].params.join() !== "mode") {
      console.error("自检失败：act.go 的参数解析不出东西——优2 的门禁是哑的");
      failed = true;
    }
    if (goSample["tenant.delete"].prefix !== "tenant") {
      console.error("自检失败：targetID 的前缀没解析出来");
      failed = true;
    }
    const tsSample = tsActionSpecs('{ action: "tenant.delete", params: [{ name: "mode" }], highRisk: true }');
    if (tsSample["tenant.delete"]?.join() !== "mode") {
      console.error("自检失败：admin.ts 的动作目录解析不出参数");
      failed = true;
    }
    if (actionParamProblems({ go: goSample, ts: tsSample }).length !== 0) {
      console.error("自检失败：合法的动作目录被误报");
      failed = true;
    }
    if (!actionParamProblems({ go: goSample, ts: {} }).some((p) => p.includes("动作目录缺"))) {
      console.error("自检失败：界面缺整个动作没被抓到");
      failed = true;
    }
    if (
      !actionParamProblems({ go: goSample, ts: { "tenant.delete": [] } }).some((p) => p.includes("缺参数 mode"))
    ) {
      console.error("自检失败：界面缺参数没被抓到——参数只能由默认值代劳的情况会漏过去");
      failed = true;
    }
    if (
      !actionParamProblems({ go: goSample, ts: { "tenant.delete": ["mode", "extra"] } }).some((p) =>
        p.includes("多了参数 extra"),
      )
    ) {
      console.error("自检失败：界面多出不存在的参数没被抓到");
      failed = true;
    }
    if (
      targetPrefixProblems({ go: goSample, tsPrefix: { "tenant.delete": "agent" } }).length === 0
    ) {
      console.error("自检失败：target 前缀不一致没被抓到");
      failed = true;
    }
    if (targetPrefixProblems({ go: goSample, tsPrefix: { "tenant.delete": "tenant" } }).length !== 0) {
      console.error("自检失败：一致的 target 前缀被误报");
      failed = true;
    }
    // ⑤b 三方比对（V3.02）：契约表解析 + 两种单边改动都要能变红。
    const contractSample = contractTargetPrefixes(
      'ActionTenantDelete AdminAction = "tenant.delete"\n' +
        'var targetPrefixOf = map[AdminAction]string{\n\tActionTenantDelete: "tenant",\n}\n',
    );
    if (contractSample["tenant.delete"] !== "tenant") {
      console.error("自检失败：契约的 targetPrefixOf 表解析不出东西——三方比对是哑的");
      failed = true;
    }
    const triadOk = { contract: { "tenant.delete": "tenant" }, impl: goSample, tsPrefix: { "tenant.delete": "tenant" } };
    if (targetPrefixTriadProblems(triadOk).length !== 0) {
      console.error("自检失败：三方一致的 target 前缀被误报——" + targetPrefixTriadProblems(triadOk).join("；"));
      failed = true;
    }
    if (
      !targetPrefixTriadProblems({ ...triadOk, contract: {} }).some((p) =>
        p.includes("没解析出 targetPrefixOf"),
      )
    ) {
      console.error("自检失败：契约表空转（fail-closed）没被抓到");
      failed = true;
    }
    if (
      !targetPrefixTriadProblems({ ...triadOk, impl: { "tenant.delete": { params: ["mode"], prefix: undefined } } }).some(
        (p) => p.includes("impl 不读它"),
      )
    ) {
      console.error("自检失败：契约要求必填而 impl 不读没被抓到——会逼人填一个没人读的值");
      failed = true;
    }
    if (
      !targetPrefixTriadProblems({ ...triadOk, tsPrefix: {} }).some((p) => p.includes("界面写 不校验"))
    ) {
      console.error("自检失败：impl 读而界面不显示没被抓到——那几个动作在界面上永远提交不了");
      failed = true;
    }
    if (failed) {
      process.exit(1);
    }
    console.log("自检通过：空态取词、缺 aria、缺说明槽、审计枚举、动作参数与 target 前缀，全部能变红");
    return;
  }

  // Lite 版裁剪掉了审计页与动作页，契约判据只保留页面侧空态与组件无障碍契约。
  const problems = [...check(load())];
  if (problems.length > 0) {
    console.error("界面契约不符：\n" + problems.map((p) => "  - " + p).join("\n"));
    process.exit(1);
  }
  console.log("check-ui-contract: 空态带去处、表格三态分离、表单错误与说明可被读屏关联");
}

main();
