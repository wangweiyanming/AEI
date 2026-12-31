// 统一外壳：顶栏只留品牌与全局搜索；用户站点、对话、管理台导航统一收进左侧栏。
// 身份、语言、主题与退出登录都在左下角「用户设置」里（见 ShellSidebar）。
import { Outlet } from "react-router-dom";
import { t, useLocale } from "../lib/i18n";
import { CommandPalette } from "./CommandPalette";
import { ShellSidebar } from "./ShellSidebar";

const SEARCH_ICON =
  '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>';

export function Layout() {
  // 订阅当前语言：顶栏的搜索提示随语言切换就地重渲。
  useLocale();
  const openPalette = () => {
    document.dispatchEvent(
      new KeyboardEvent("keydown", { key: "k", ctrlKey: true, bubbles: true }),
    );
  };

  return (
    <div className="shell-layout">
      <header className="shell-topbar">
        <span className="brand">AEI</span>
        <button type="button" className="shell-search-btn" onClick={openPalette} title={t("cmd.hint")}>
          <span aria-hidden="true" dangerouslySetInnerHTML={{ __html: SEARCH_ICON }} />
          <span>{t("shell.search")}</span>
          <kbd>Ctrl+K</kbd>
        </button>
      </header>
      <div className="shell-body">
        <ShellSidebar />
        <main className="shell-content">
          <Outlet />
        </main>
      </div>
      <CommandPalette />
    </div>
  );
}
