// Lite 版导航登记处：三站点页面已裁剪到 Lite 必需的最小集合。
//
// 这里只登记**去处**（路径 + 词条键 + 是否管理员专属），呈现交给调用方：
//   - 顶栏用它画三站点并做角色门；
//   - 站点壳用它把子导航按任务分组；
//   - 命令面板用它做全站跳转清单。

export interface Dest {
  path: string;
  labelKey: string;
}

export interface NavGroup {
  // titleKey 分组标题；只有一组时不给（单独一组的标题是废话）。
  titleKey?: string;
  items: Dest[];
}

export interface SiteDest {
  to: string;
  labelKey: string;
  adminOnly?: boolean;
}

// 角色字面值与 C32 的门槛一致（`admin` / `tenant_admin`）。
export const ADMIN_ROLES: readonly string[] = ["admin", "tenant_admin"];

// isAdminRole roles 里有没有管理控制台的角色。
export function isAdminRole(roles: readonly string[]): boolean {
  return roles.some((r) => ADMIN_ROLES.includes(r));
}

// navGate 这个站点入口对当前角色是「能进」「要置灰」还是「不判断」。
export type NavGate = "open" | "locked" | "unknown";

export function navGate(roles: readonly string[], adminOnly: boolean | undefined): NavGate {
  if (!adminOnly) {
    return "open";
  }
  if (roles.length === 0) {
    return "unknown";
  }
  return isAdminRole(roles) ? "open" : "locked";
}

export const SITE_LINKS: readonly SiteDest[] = [
  { to: "/portal", labelKey: "site.nav.portal" },
  { to: "/workbench", labelKey: "site.nav.workbench" },
  { to: "/admin", labelKey: "site.nav.admin", adminOnly: true },
];

// 门户两条入口（以 Agent 为中心：先选/建 Agent，录入与萃取在同一工作区完成）。
export const PORTAL_NAV: readonly NavGroup[] = [
  {
    items: [
      { path: "/portal/agents", labelKey: "portal.nav.agents" },
      { path: "/portal/create", labelKey: "portal.nav.create" },
    ],
  },
];

// 工作台只留问答。
export const WORKBENCH_NAV: readonly NavGroup[] = [
  {
    items: [{ path: "/workbench", labelKey: "wbp.nav.ask" }],
  },
];

// 管理台只留健康、Agent 管理、服务配置（大模型与语音多端点自动切换）、存储。
export const ADMIN_NAV: readonly NavGroup[] = [
  {
    items: [
      { path: "/admin/health", labelKey: "admin.nav.health" },
      { path: "/admin/agents", labelKey: "admin.nav.agents" },
      { path: "/admin/services", labelKey: "admin.nav.services" },
      { path: "/admin/storage", labelKey: "admin.nav.storage" },
    ],
  },
];

// ALL_DESTS 命令面板的候选清单：三站点的全部页面（顺序即分组顺序）。
export const ALL_DESTS: readonly Dest[] = [
  ...SITE_LINKS.map((s) => ({ path: s.to, labelKey: s.labelKey })),
  ...PORTAL_NAV.flatMap((g) => g.items),
  ...WORKBENCH_NAV.flatMap((g) => g.items),
  ...ADMIN_NAV.flatMap((g) => g.items),
];
