// 命令面板：Ctrl/⌘+K 打开，输入即筛，回车跳转。
//
// 为什么值得做：三个站点加起来三十来个页面，找一个「上次见过的参数页」的路径是
// 顶栏（3 个）→ 子导航（9 个）→ 再扫一遍。页面多了以后，导航是**树**，
// 而找东西的人是**按名字找**的——两者不匹配时，用户只能靠记忆。
//
// 三条口径：
//   1. 只做**跳转**，不做动作：面板里出现的一切都是「去哪儿」。
//      把「删掉一个租户」这种写操作放进键盘直达的清单里，是给手滑加杠杆。
//   2. 清单来自 `lib/routes`（唯一登记处），不在这里另抄一份路径。
//   3. 管理员专属的入口照列：面板是导航不是权限，后端会拒；
//      在面板里藏掉只会让用户以为「这个功能不存在」。
import { useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { t } from "../lib/i18n";
import { ALL_DESTS } from "../lib/routes";

export function CommandPalette() {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const inputRef = useRef<HTMLInputElement>(null);
  const navigate = useNavigate();

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      // Ctrl+K（Windows/Linux）与 ⌘+K（macOS）都认。用 e.key 而不是 keyCode：
      // 后者已废弃，且在非美式键盘布局下对不上。
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setOpen((v) => !v);
        return;
      }
      if (e.key === "Escape") {
        setOpen(false);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  useEffect(() => {
    if (!open) {
      return;
    }
    setQuery("");
    // 打开即聚焦：按完快捷键还要再用鼠标点一下输入框，等于白按。
    inputRef.current?.focus();
  }, [open]);

  const items = useMemo(() => {
    const q = query.trim().toLowerCase();
    return ALL_DESTS.map((d) => ({ ...d, label: t(d.labelKey) })).filter((d) => {
      if (q === "") {
        return true;
      }
      // 同时按「显示名」与「路径」匹配：知道路径的人（改过配置的运维）
      // 直接敲 `/admin/params` 更快；只知道名字的人敲名字。
      return d.label.toLowerCase().includes(q) || d.path.toLowerCase().includes(q);
    });
  }, [query]);

  if (!open) {
    return null;
  }

  const go = (path: string) => {
    setOpen(false);
    navigate(path);
  };

  return (
    <div className="cmd-backdrop" onClick={() => setOpen(false)}>
      <div
        className="cmd"
        role="dialog"
        aria-modal="true"
        aria-label={t("cmd.title")}
        onClick={(e) => e.stopPropagation()}
      >
        <input
          ref={inputRef}
          className="field-input cmd-input"
          value={query}
          placeholder={t("cmd.placeholder")}
          aria-label={t("cmd.placeholder")}
          onChange={(e) => setQuery(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && items.length > 0) {
              go(items[0].path);
            }
          }}
        />
        {items.length === 0 ? (
          <p className="muted cmd-empty">{t("cmd.no_match")}</p>
        ) : (
          <ul className="cmd-list">
            {items.map((d) => (
              <li key={d.path}>
                <button type="button" className="cmd-item" onClick={() => go(d.path)}>
                  <span>{d.label}</span>
                  <code className="cmd-path">{d.path}</code>
                </button>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}
