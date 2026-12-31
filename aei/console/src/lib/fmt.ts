// 时间与计数的一处格式化。
//
// 现状是两种并存：有的地方 `new Date(x).toLocaleString`，有的地方把后端给的
// ISO 串原样贴到表格里。同一页里两种写法并排出现时，用户看到的是
// `2026-11-25T08:03:11Z` 与 `2026/11/25 08:03:11` 两种「同一件事」——
// 前者还得自己换算时区。
//
// 两条口径：
//   1. **一律绑当前界面语言**（`locale`），不用浏览器语言。切到英文界面时
//      时间也该是英文格式，否则「界面语言」这件事只做了一半；
//   2. 解析不了的输入返回「—」，与 `t` 缺键同一个占位符——**绝不把
//      `Invalid Date` 显示给用户**，也绝不编一个时间出来。
//
// 判据：`scripts/check-format.mjs` 禁止 src 下（本文件除外）出现
// `toLocaleString` / `toLocaleDateString` / `toLocaleTimeString` 三兄弟——
// 「再写一处就地格式化」正是这条统一要防的事。

import { locale } from "./i18n";

// UNKNOWN 与 t() 缺键时的占位符保持同一个字符：界面上「不知道」只有一种长相。
const UNKNOWN = "—";

function toDate(value: string | number | Date): Date | null {
  const d = value instanceof Date ? value : new Date(value);
  return Number.isNaN(d.getTime()) ? null : d;
}

// formatDateTime 日期 + 时分秒。审计、回执、采集时刻都用它。
export function formatDateTime(value: string | number | Date): string {
  const d = toDate(value);
  if (!d) {
    return UNKNOWN;
  }
  return new Intl.DateTimeFormat(locale(), {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  }).format(d);
}

// formatBriefDateTime 月日 + 时分（无秒、无年份），用于「在哪一刻」的轻量指称。
// 典型场景：未命名助手用创建时间代替 ID 前缀做区分——形如「未命名 · 12/21 02:10」。
// 仍绑界面语言，仍走这里统一格式化，不让别处再写 toLocale*。
export function formatBriefDateTime(value: string | number | Date): string {
  const d = toDate(value);
  if (!d) {
    return UNKNOWN;
  }
  return new Intl.DateTimeFormat(locale(), {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  }).format(d);
}

// formatDate 只有日期。到期日、报告日这类「是哪一天」的场合用它。
export function formatDate(value: string | number | Date): string {
  const d = toDate(value);
  if (!d) {
    return UNKNOWN;
  }
  return new Intl.DateTimeFormat(locale(), {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).format(d);
}

// formatTimeOfDay 只有时分秒。令牌 5 分钟有效这类「今天几点几分」的场合用它。
export function formatTimeOfDay(value: string | number | Date): string {
  const d = toDate(value);
  if (!d) {
    return UNKNOWN;
  }
  return new Intl.DateTimeFormat(locale(), {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  }).format(d);
}

// formatNumber 千分位（token 总量、派发次数这类大数）。
// 不传小数位就是整数——`toFixed(2)` 用在计数上会写出「1.00 次派发」。
export function formatNumber(value: number, fractionDigits = 0): string {
  if (!Number.isFinite(value)) {
    return UNKNOWN;
  }
  return new Intl.NumberFormat(locale(), {
    minimumFractionDigits: fractionDigits,
    maximumFractionDigits: fractionDigits,
  }).format(value);
}

// formatPercent 比例（0—1）转百分比，固定一位小数。
export function formatPercent(ratio: number): string {
  if (!Number.isFinite(ratio)) {
    return UNKNOWN;
  }
  return `${formatNumber(ratio * 100, 1)}%`;
}

// formatBytes 字节数换可读单位。
// 单位用 KiB 而不是 KB：这些数字来自内存/磁盘统计，1024 进制，
// 写成 KB 会让人按 1000 进制去核对，差出 2.4%。
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) {
    return UNKNOWN;
  }
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i += 1;
  }
  return `${formatNumber(v, i === 0 ? 0 : 1)} ${units[i]}`;
}
