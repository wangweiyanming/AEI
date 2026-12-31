// 子导航：按任务分组 + 窄屏折叠。
//
// 两条都是同一个毛病的两面：九项平铺在一行里，宽屏要横着扫一遍才找得到，
// 窄屏直接溢出到屏幕外——被挤掉的正好是最后那几项（设置类），
// 而用户不知道它们存在。
//
// 分组标题是**任务**（看 / 改 / 查），不是实现分类：菜单存在的意义是
// 「我现在要做的事在哪」，不是「这个功能属于哪个包」。
//
// 折叠只在窄屏出现（CSS 的 @media 控制显隐），宽屏一律平铺——
// 平板宽度下还要多一次点击才能看到九个入口，是把好屏幕当小屏幕用。
import { useState } from "react";
import { NavLink } from "react-router-dom";
import { t } from "../lib/i18n";
import type { NavGroup } from "../lib/routes";

interface Props {
  groups: readonly NavGroup[];
  // ariaLabel 这组导航是什么（读屏用；视觉上不显示）。
  ariaLabel: string;
}

export function SubNav({ groups, ariaLabel }: Props) {
  const [open, setOpen] = useState(false);
  return (
    <div className="subnav-wrap">
      <button
        type="button"
        className="subnav-toggle"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        {t("common.menu")}
        <span aria-hidden="true">{open ? "▴" : "▾"}</span>
      </button>
      <nav className={`subnav${open ? " subnav-open" : ""}`} aria-label={ariaLabel}>
        {groups.map((g, gi) => (
          <div className="subnav-group" key={g.titleKey ?? `g${gi}`}>
            {g.titleKey ? <span className="subnav-title">{t(g.titleKey)}</span> : null}
            {g.items.map((item) => (
              <NavLink
                key={item.path}
                to={item.path}
                // end 只给站点根：`/admin` 不加 end 时，`/admin/audit` 会让
                // 「态势」也亮着，两个同时高亮等于没有高亮。
                end={item.path.split("/").length === 2}
                // 点完收起：窄屏上导航占半屏，不收起就看不到刚点开的那一页。
                onClick={() => setOpen(false)}
              >
                {t(item.labelKey)}
              </NavLink>
            ))}
          </div>
        ))}
      </nav>
    </div>
  );
}
