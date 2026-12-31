// 前端取词：构建期把仓库根 i18n/ 的三语词条打进来，运行时只按键引用。
//
// 口径与 C29 一致（6.13）：
//   - 键与呈现语言无关，代码里不出现面向用户的字面量；
//   - 回退链两段：当前语言 → 默认语言（zh-Hans），全落空记 console.error
//     并返回占位符「—」，**绝不把键名本身显示给用户**；
//   - 占位符一律具名 {name}，不做位置拼接；
//   - 复数走 Intl.PluralRules（CLDR），数量取自 args.count。
//
// 与 C29 的分工：后端组件运行时经 C29 取词；前端构建期共享同一套词条文件，
// 词条本体只有一份，不存在第二处需要同步的翻译。
//
// **改了两件事**：
//   1. 切语言不再 `location.reload`。整页重载会把正在填的表单、正在跟的
//      任务、正在选的批量项一起丢掉——只为换一句文案，代价大得离谱。
//      改成订阅制：`useLocale` 订上，`setLocale` 通知，切语言的成本
//      等于一次普通重渲（词条是运行时按 `current` 取的，重渲就换过来了）。
//   2. 语言只有一个入口：`applyLocale`（本地生效 + 已登录时写回 C33 偏好）。
//      之前顶栏改 localStorage、偏好页改服务端偏好，两条链路互不知道对方，
//      结果「顶栏切了、偏好页还显示旧语言」。

import { useSyncExternalStore } from "react";

import manifest from "@i18n/manifest.json";
import zhHans from "@i18n/zh-Hans/ui.json";
import zhHant from "@i18n/zh-Hant/ui.json";
import en from "@i18n/en/ui.json";

type Entry = string | Record<string, string>;
type Bundle = { domain: string; entries: Record<string, Entry> };

const bundles: Record<string, Bundle> = {
  "zh-Hans": zhHans as Bundle,
  "zh-Hant": zhHant as Bundle,
  en: en as Bundle,
};

const DEFAULT_LOCALE: string = manifest.default_locale;
const STORAGE_KEY = "aei_locale";

// activeLocales 是 manifest 里登记为 active 的语言清单（语言切换器的唯一来源）。
export const activeLocales: readonly { code: string; name: string }[] =
  manifest.locales.filter((l) => l.status === "active");

// negotiate 语言协商（前端段）：用户显式选择（localStorage）→ 浏览器语言 → 默认语言。
// 用户站点的语言偏好由 C33 后端持久化；这里只承接「本次浏览器会话」的选择。
export function negotiate(): string {
  const stored = globalThis.localStorage?.getItem(STORAGE_KEY);
  if (stored && bundles[stored]) {
    return stored;
  }
  const nav = globalThis.navigator?.language ?? "";
  for (const l of manifest.locales) {
    if (nav.toLowerCase().startsWith(l.code.toLowerCase())) {
      return l.code;
    }
  }
  // zh / zh-CN / zh-SG → zh-Hans；zh-TW / zh-HK / zh-MO → zh-Hant
  if (/^zh[-_]?(tw|hk|mo|hant)/i.test(nav)) {
    return "zh-Hant";
  }
  if (/^zh/i.test(nav)) {
    return "zh-Hans";
  }
  if (/^en/i.test(nav)) {
    return "en";
  }
  return DEFAULT_LOCALE;
}

let current: string = negotiate();

export function locale(): string {
  return current;
}

// ---------- 订阅制换语言 ----------

const listeners = new Set<() => void>();

export function subscribeLocale(fn: () => void): () => void {
  listeners.add(fn);
  return () => {
    listeners.delete(fn);
  };
}

function notify(): void {
  // 复制一份再遍历：订阅者里可能有在回调中就退订的组件（卸载），
  // 直接遍历 Set 会在迭代中途删除，行为依赖实现细节。
  for (const fn of [...listeners]) {
    fn();
  }
}

export function setLocale(code: string): void {
  if (!bundles[code]) {
    console.error(`i18n: unknown locale ${code}, keeping ${current}`);
    return;
  }
  if (code === current) {
    return;
  }
  current = code;
  globalThis.localStorage?.setItem(STORAGE_KEY, code);
  notify();
}

// useLocale 订阅当前语言。组件读它一次，切语言时就地重渲——
// 不再 location.reload()（那样会把正在填的表单、正在跟的任务全丢掉）。
//
// 每个直接渲染 t() 文案的「站点根组件」都要自己订一次（PortalSite /
// WorkbenchSite / AdminSite）。只挂在 Layout 上不够：React Router 的
// <Outlet/> 渲染的是路由表里创建的稳定 element 引用，Layout 重渲时
// 这段子树会被 React bail out，语言切换后内容区停在旧语言、要刷新才同步。
// 站点根组件订阅后，它重渲会带着内联的子页面一起 update（不是 remount），
// 正在填的表单不会丢。
export function useLocale(): string {
  return useSyncExternalStore(subscribeLocale, locale, locale);
}

// persistLocale 由会话层注册：已登录时把语言写回 C33 的用户偏好。
//
// 注册式而不是直接 import：`lib/i18n` 是启动期第一个被求值的模块，
// 让它去 import 会话/接口层会造出循环依赖。没注册（未登录、或还在探测）
// 就只改本地——语言是对**这台浏览器**的选择，不必等登录。
let persistLocale: ((code: string) => Promise<void>) | null = null;

export function setLocalePersister(fn: ((code: string) => Promise<void>) | null): void {
  persistLocale = fn;
}

// applyLocale 语言切换的**唯一入口**（：顶栏与偏好页共用这一个）。
//
// 顺序：先本地生效（用户立刻看到结果，不等网络），再尽力写回服务端。
// 写回失败不回滚本地选择——服务端那份是「下次登录的默认值」，
// 不是「这一次能不能用」；回滚等于因为网络抖动把人踢回看不懂的语言。
export async function applyLocale(code: string): Promise<void> {
  setLocale(code);
  if (persistLocale) {
    await persistLocale(code);
  }
}

// interpolate 用具名占位符回填；缺失的占位符原样保留——
// 「这段文案缺一段信息」必须能被看见，静默吞掉比显示 {name} 更难排查。
function interpolate(text: string, args?: Record<string, unknown>): string {
  if (!args) {
    return text;
  }
  return text.replace(/\{([a-z0-9_]+)\}/g, (raw, name: string) =>
    name in args ? String(args[name]) : raw,
  );
}

function pluralForm(entry: Record<string, string>, loc: string, count: unknown): string {
  const n = typeof count === "number" ? count : Number.NaN;
  const category = Number.isNaN(n)
    ? "other"
    : new Intl.PluralRules(loc).select(n);
  return entry[category] ?? entry.other ?? "";
}

// t 取词。缺失回退默认语言；再缺记 error 并返回「—」——
// 空串与键名都不许出现在用户眼前。
export function t(key: string, args?: Record<string, unknown>): string {
  for (const loc of [current, DEFAULT_LOCALE]) {
    const entry = bundles[loc]?.entries[key];
    if (entry === undefined) {
      continue;
    }
    if (typeof entry === "string") {
      return interpolate(entry, args);
    }
    return interpolate(pluralForm(entry, loc, args?.count), args);
  }
  console.error(`i18n: missing key ${key} (absent in ${current} and ${DEFAULT_LOCALE})`);
  return "—";
}
