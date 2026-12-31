#!/usr/bin/env node
// 工作台 Agent 选择器的取舍判据（V2.74 立，V2.98 补两条）。
//
// 为什么这条要单独做一个门禁：「按状态过滤」是一个看起来很合理、写起来只有一行、
// 直到用户发现刚建好的 Agent 不见了才暴露的改动。它不会让任何界面报错，
// 只会让清单少几行——而少的那几行正好是用户刚创建的那一个。
//
// V2.98 补的两条是同一种形状的另一半：
//   ⑤ **置灰矩阵**——停用三态在「新建」用途下必须置灰（看得见、选不了），
//      在「查询」用途下必须**不**置灰（停用只拦新建，在途任务仍要能查到）。
//      这一条也会因「永不置灰」变红：那正是 V2.98 之前的形状，用户能选中、
//      填完表单、点下去才吃 WBP-422-020。
//   ⑥ **与后端同一张表**——直接去解析 Go 侧 `blockedAgentStates` 的键，
//      与前端 `SUBMIT_BLOCKED_STATES` 逐个比对。两处字面值对不齐的表现是
//      「界面让人选、服务端拒绝」，或者反过来「界面灰了、服务端其实放行」；
//      后者更坏——功能明明能用，界面说不能用。
//
// 判据只跑纯逻辑模块 `agentOptions.ts`（不依赖 React、不依赖取词），
// 所以这里能直接 import 它，验的是真代码而不是抄一份。

import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import {
  SUBMIT_BLOCKED_STATES,
  isServiceable,
  sortAgents,
  countNotActive,
  countSubmitBlocked,
  countOtherInactive,
  isSubmitBlocked,
  shouldDisable,
} from "../src/sites/workbench/agentOptions.ts";

const here = dirname(fileURLToPath(import.meta.url));

const ag = (id, state) => ({ agent_id: id, state });

// goAgentStates 从 C14 契约里取出生命周期状态的**全部枚举值**。
//
// 不在这里手写八态：手抄的枚举会腐烂——契约加了第九态，这里的判据仍只测旧的
// 八个，而「新加一态、忘了归到哪边」正是这张表最容易出的错。取不到就返回
// null，判据因此失败（fail-closed），不静默通过。
function goAgentStates() {
  const p = join(here, "..", "..", "internal", "interaction", "creator", "contract", "contract.go");
  let src;
  try {
    src = readFileSync(p, "utf8");
  } catch {
    return null;
  }
  const block = src.match(/type AgentState string([\s\S]*?)\n\)/);
  if (!block) {
    return null;
  }
  const states = [...block[1].matchAll(/AgentState = "([a-z_]+)"/g)].map((m) => m[1]);
  return states.length === 0 ? null : states;
}

// goBlockedStates 从后端 Go 源码里取出 `blockedAgentStates` 的键集合。
// 找不到那张表时返回 null——**判据必须因此失败**，不能静默通过：
// 表被改名/挪走后还能「通过」的门禁，等于把这条规矩取消了。
function goBlockedStates() {
  const p = join(here, "..", "..", "internal", "interaction", "workbench", "impl", "portal", "portal.go");
  let src;
  try {
    src = readFileSync(p, "utf8");
  } catch {
    return null;
  }
  const block = src.match(/var blockedAgentStates = map\[string\]string\{([\s\S]*?)\n\}/);
  if (!block) {
    return null;
  }
  const keys = [...block[1].matchAll(/"([a-z_]+)"\s*:/g)].map((m) => m[1]);
  return keys.length === 0 ? null : keys.sort();
}

// check 把断言跑在给定实现上，返回问题清单（空 = 通过）。
// states 传 null 表示「契约里的枚举没读到」；goStates 传 null 同理。
function check(impl, goStates, states) {
  const problems = [];

  // ① 不隐藏：清单可以调序、可以标注，但不能少人。
  //    这一条是本次缺陷的反面——过滤掉未启用的 Agent 必然在这里红。
  const sample = [ag("a", "configuring"), ag("b", "active"), ag("c", "suspended"), ag("d", "draft")];
  const sorted = impl.sortAgents(sample);
  if (sorted.length !== sample.length) {
    problems.push(
      `sortAgents 丢人：进来 ${sample.length} 个，出去 ${sorted.length} 个——` +
        `未启用的 Agent 被隐藏了，用户会以为创建失败`,
    );
  }
  const kept = new Set(sorted.map((x) => x.agent_id));
  for (const x of sample) {
    if (!kept.has(x.agent_id)) {
      problems.push(`sortAgents 丢了 ${x.agent_id}（state=${x.state}）`);
    }
  }

  // ② 启用的排前面：常用的不用在长清单里翻。
  const firstNonActive = sorted.findIndex((x) => !impl.isServiceable(x));
  const lastActive = sorted.map((x) => impl.isServiceable(x)).lastIndexOf(true);
  if (firstNonActive !== -1 && lastActive > firstNonActive) {
    problems.push(`未启用的排到了启用前面（第 ${firstNonActive} 位是未启用，第 ${lastActive} 位还是启用）`);
  }

  // ③ 同状态保持后端给的顺序：换一次「顺手排个序」打乱肌肉记忆，比不排序更烦人。
  const order = [ag("x1", "configuring"), ag("x2", "configuring"), ag("x3", "active")];
  const ids = impl.sortAgents(order).map((x) => x.agent_id);
  const keptOrder = ids.filter((id) => id !== "x3");
  if (keptOrder.join(",") !== "x1,x2") {
    problems.push(`同状态内顺序被打乱：期望 x1,x2，实得 ${keptOrder.join(",")}`);
  }

  // ④ 计数要与标注对得上：界面上那句「另有 N 个未启用」不能比实际多也不能少。
  const n = impl.countNotActive(sample);
  if (n !== 3) {
    problems.push(`countNotActive 期望 3（configuring/suspended/draft），实得 ${n}`);
  }
  if (impl.countNotActive([ag("only", "active")]) !== 0) {
    problems.push("全启用时不该提示未启用");
  }

  // ⑤ 置灰矩阵：停用三态在 submit 下置灰、在 filter 下不置灰；其余各态都不置灰。
  //    两个方向都钉——只钉「停用态要灰」的话，「一律灰掉」也照样通过，
  //    而那会把 active 的 Agent 也锁死（比不置灰更坏）。
  const blocked = impl.SUBMIT_BLOCKED_STATES ?? [];
  if (states === null) {
    problems.push(
      "读不到 C14 契约里的 AgentState 枚举（creator/contract/contract.go）——" +
        "置灰矩阵无枚举可测，不能当作通过",
    );
  } else {
    for (const st of states) {
      const one = ag("probe", st);
      const inTable = blocked.includes(st);
      if (impl.isSubmitBlocked(one) !== inTable) {
        problems.push(`isSubmitBlocked(${st}) 期望 ${inTable}，实得 ${impl.isSubmitBlocked(one)}`);
      }
      if (inTable) {
        if (!impl.shouldDisable(one, "submit")) {
          problems.push(`submit 用途下 ${st} 必须置灰：否则用户能选中、填完表单才吃拒绝`);
        }
        if (impl.shouldDisable(one, "filter")) {
          problems.push(
            `filter 用途下 ${st} 不许置灰：停用只拦新建，它的在途任务仍要能在任务页查到`,
          );
        }
      } else if (impl.shouldDisable(one, "submit") || impl.shouldDisable(one, "filter")) {
        problems.push(`${st} 不该置灰（它仍可请教，灰掉等于把能用的功能锁死）`);
      }
    }
  }

  // ⑤b 两个计数必须互补且不重叠：置灰的 + 「未启用但可请教」的 = 全部非 active。
  //     重叠会让同一句提示对同一批 Agent 说两种相反的话。
  const mixed = [ag("m1", "suspended"), ag("m2", "configuring"), ag("m3", "active"), ag("m4", "retired")];
  if (impl.countSubmitBlocked(mixed) !== 2) {
    problems.push(`countSubmitBlocked 期望 2，实得 ${impl.countSubmitBlocked(mixed)}`);
  }
  if (impl.countOtherInactive(mixed) !== 1) {
    problems.push(`countOtherInactive 期望 1（只有 configuring），实得 ${impl.countOtherInactive(mixed)}`);
  }
  if (impl.countSubmitBlocked(mixed) + impl.countOtherInactive(mixed) !== impl.countNotActive(mixed)) {
    problems.push("置灰数 + 未启用可请教数 ≠ 非 active 总数：同一批 Agent 被两句提示重复计数了");
  }

  // ⑥ 与后端同一张表：前端这张表的键必须与 Go 侧 `blockedAgentStates` 逐字一致。
  if (goStates === null) {
    problems.push(
      "读不到后端 blockedAgentStates（portal.go）——这条判据已失效，" +
        "不能当作通过：要么表改名了，要么路径变了，去修判据",
    );
  } else if (goStates.join(",") !== [...blocked].sort().join(",")) {
    problems.push(
      `前后端停用态表不一致：后端 [${goStates.join(",")}]，前端 [${blocked.join(",")}]——` +
        `界面与服务端必须对同一批 Agent 说同一句话`,
    );
  }
  return problems;
}

const real = {
  SUBMIT_BLOCKED_STATES,
  isServiceable,
  sortAgents,
  countNotActive,
  countSubmitBlocked,
  countOtherInactive,
  isSubmitBlocked,
  shouldDisable,
};

const goStates = goBlockedStates();
const states = goAgentStates();

if (process.argv.includes("--selftest")) {
  // 错误实现之一：按状态过滤——V2.74 那个缺陷的形状。
  const filtering = {
    ...real,
    sortAgents: (all) => all.filter(isServiceable),
    countNotActive: () => 0,
  };
  // 错误实现之二：永不置灰——V2.98 之前的形状（停用态照选，点了才报错）。
  const neverGrey = { ...real, shouldDisable: () => false };
  // 错误实现之三：一律置灰——过修的方向，会把能用的 Agent 也锁死。
  const greyAll = { ...real, shouldDisable: () => true };

  let failed = false;
  for (const [name, bad] of [
    ["按状态过滤", filtering],
    ["永不置灰", neverGrey],
    ["一律置灰", greyAll],
  ]) {
    const problems = check(bad, goStates, states);
    if (problems.length === 0) {
      console.error(`自检失败：「${name}」这个错误实现，判据居然没抓到——这条门禁是哑的`);
      failed = true;
      continue;
    }
    console.log(`自检通过：「${name}」被抓到 ${problems.length} 处（首条：${problems[0]}）`);
  }
  // 前后端表不一致也必须在自检里被抓到（否则 ⑥ 是哑的）。
  // 后端多出一个停用态（模拟契约漂移）——⑥ 必须抓到。
  const drift = check(real, ["suspended", "retired", "discarded", "pending_tech"], states);
  if (drift.length === 0) {
    console.error("自检失败：后端多了一个停用态，判据居然没抓到——⑥ 是哑的");
    failed = true;
  } else {
    console.log(`自检通过：前后端表漂移被抓到（首条：${drift[0]}）`);
  }
  // 读不到后端表时同样必须变红（fail-closed）。
  if (check(real, null, states).length === 0) {
    console.error("自检失败：读不到后端那张表时判据竟然通过——应 fail-closed");
    failed = true;
  } else {
    console.log("自检通过：读不到后端表时判据失败（fail-closed）");
  }
  process.exit(failed ? 1 : 0);
}

const problems = check(real, goStates, states);
if (problems.length > 0) {
  console.error("Agent 选择器取舍不符：\n" + problems.map((p) => "  - " + p).join("\n"));
  process.exit(1);
}
console.log(
  "check-agent-picker: 未启用的 Agent 不隐藏、启用的排前面、同状态保序、计数对齐、" +
    `停用三态只在新建入口置灰、与后端同一张表（${goStates.join("/")}）`,
);
