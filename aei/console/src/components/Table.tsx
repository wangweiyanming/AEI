// 表格：列定义 + 行数据 + 三态（加载中 / 空 / 有行）。
//
// 三态必须分开给：此前不少页面把 `empty` 写成 `t("common.loading")`，
// 于是「正在取数」与「取回来了但没有」在用户眼里是同一句话；取数失败时更糟——
// 错误条在上面、表格里还写着「加载中」，看起来像永远等不完。
// 现在 `loading` 与 `empty` 是两个入参：加载中说加载中，空态说空态（并且
// **空态要带一条可操作的去处**），失败由页面上的 ErrorView 说。
//
// 排序：列上给了 `sortValue` 就可排序，点表头切换升序 → 降序 → 不排序。
// 排序只在**本地对已取到的行**做——不假装能排服务端分页之外的数据。
import { useMemo, useState } from "react";
import type { ReactNode } from "react";

export interface Column<T> {
  key: string;
  header: ReactNode;
  render: (row: T) => ReactNode;
  // sortValue 给了它这一列才可排序。返回原值，比较交给下面统一做。
  sortValue?: (row: T) => string | number;
  // align 数字列右对齐：位数对不齐时，右对齐能让量级一眼可比。
  align?: "left" | "right";
}

interface Props<T> {
  columns: Column<T>[];
  rows: T[];
  rowKey: (row: T) => string;
  // empty 是「确实没有」时的内容，通常是 EmptyState（带下一步动作）。
  empty: ReactNode;
  // loading 为真时显示 loadingNode，不去看 rows——
  // 首屏取数期间 rows 是空数组，若按 rows 判空就会先闪一下「暂无数据」。
  loading?: boolean;
  loadingNode?: ReactNode;
  // caption 给读屏用的一句话（表格是什么）。不显示，只在语义树里。
  caption?: string;
}

type SortState = { key: string; desc: boolean } | null;

export function Table<T>({
  columns,
  rows,
  rowKey,
  empty,
  loading = false,
  loadingNode,
  caption,
}: Props<T>) {
  // Hooks 一律在提前 return 之前。
  const [sort, setSort] = useState<SortState>(null);

  const sorted = useMemo(() => {
    if (sort === null) {
      return rows;
    }
    const col = columns.find((c) => c.key === sort.key);
    if (!col || !col.sortValue) {
      return rows;
    }
    const pick = col.sortValue;
    // 复制一份再排：直接排 props 里的数组等于就地改调用方的状态。
    // 比较函数里同值时保持原序（现代 V8 的 sort 稳定，这里显式写出来，
    // 免得哪天换成别的引擎时「同状态的行乱跳」）。
    const copy = [...rows];
    copy.sort((a, b) => {
      const x = pick(a);
      const y = pick(b);
      if (x === y) {
        return 0;
      }
      const cmp = x < y ? -1 : 1;
      return sort.desc ? -cmp : cmp;
    });
    return copy;
  }, [rows, columns, sort]);

  if (loading) {
    return <div className="table-placeholder">{loadingNode}</div>;
  }
  if (rows.length === 0) {
    return <div className="table-empty">{empty}</div>;
  }

  const toggle = (key: string) => {
    setSort((prev) => {
      if (prev === null || prev.key !== key) {
        return { key, desc: false };
      }
      // 第三下回到「不排序」：三种状态都要能回去，否则用户想看后端原始顺序
      // （通常是按更新时间来的）就没路了。
      return prev.desc ? null : { key, desc: true };
    });
  };

  const ariaSort = (key: string): "ascending" | "descending" | "none" => {
    if (sort === null || sort.key !== key) {
      return "none";
    }
    return sort.desc ? "descending" : "ascending";
  };

  return (
    <table className="table">
      {caption ? <caption className="sr-only">{caption}</caption> : null}
      <thead>
        <tr>
          {columns.map((c) => (
            <th
              key={c.key}
              // scope 取 col 让读屏把表头与整列关联起来：
              // 没有它时读屏只能逐格念数字，听的人不知道这一列是什么。
              scope="col"
              className={c.align === "right" ? "align-right" : undefined}
              aria-sort={c.sortValue ? ariaSort(c.key) : undefined}
            >
              {c.sortValue ? (
                <button type="button" className="th-sort" onClick={() => toggle(c.key)}>
                  {c.header}
                  <span className="th-sort-mark" aria-hidden="true">
                    {sort !== null && sort.key === c.key ? (sort.desc ? "▼" : "▲") : "↕"}
                  </span>
                </button>
              ) : (
                c.header
              )}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {sorted.map((r) => (
          <tr key={rowKey(r)}>
            {columns.map((c) => (
              <td key={c.key} className={c.align === "right" ? "align-right" : undefined}>
                {c.render(r)}
              </td>
            ))}
          </tr>
        ))}
      </tbody>
    </table>
  );
}
