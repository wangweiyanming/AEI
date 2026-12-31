// 统一左侧栏：工作区双菜单 + 我的 Agent / 对话可展开树 + 权限管理台 + 左下角用户设置。
// 顶栏不再有站点切换；管理台按角色整组显隐，用户设置固定在左下角。

import { useEffect, useState } from "react";
import { NavLink, useLocation, useNavigate } from "react-router-dom";
import { useToast } from "./Toast";
import { RowMenu } from "./RowMenu";
import type { RowMenuState } from "./RowMenu";
import { agentLabel } from "../lib/agentLabel";
import { activeLocales, applyLocale, t, useLocale } from "../lib/i18n";
import { ADMIN_NAV, isAdminRole } from "../lib/routes";
import { useSession } from "../lib/session";
import { groupLabel, useUiState } from "../lib/uiState";
import type { ChatRow, Theme } from "../lib/uiState";

const ICONS = {
  chat: '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 11.5a8.4 8.4 0 0 1-9 8.4 9 9 0 0 1-3.8-.8L3 20l1.2-4.2A8.4 8.4 0 0 1 12 3.5a8.4 8.4 0 0 1 9 8Z"/></svg>',
  home: '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M3 10.5 12 3l9 7.5V20a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1Z"/><path d="M9 21v-7h6v7"/></svg>',
  plus: '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M12 5v14M5 12h14"/></svg>',
  caret: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 6 6 6-6 6"/></svg>',
  gear: '<svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.9l.1.1-2 2-.1-.1a1.7 1.7 0 0 0-1.9-.3 1.7 1.7 0 0 0-1 1.5V21h-2.8v-.1a1.7 1.7 0 0 0-1-1.5 1.7 1.7 0 0 0-1.9.3l-.1.1-2-2 .1-.1a1.7 1.7 0 0 0 .3-1.9 1.7 1.7 0 0 0-1.5-1H3v-2.8h.1a1.7 1.7 0 0 0 1.5-1 1.7 1.7 0 0 0-.3-1.9l-.1-.1 2-2 .1.1a1.7 1.7 0 0 0 1.9.3H9a1.7 1.7 0 0 0 1-1.5V3h2.8v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.9-.3l.1-.1 2 2-.1.1a1.7 1.7 0 0 0-.3 1.9V9a1.7 1.7 0 0 0 1.5 1H21v2.8h-.1a1.7 1.7 0 0 0-1.5 1Z"/></svg>',
  search: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>',
  pin: '<svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M16 3 21 8M9 15l-4 4 2 2 4-4M15 4l5 5-3 2-4 4-4-4 4-4 2-3Z"/></svg>',
};

function Icon({ html, className }: { html: string; className?: string }) {
  return <span className={className} aria-hidden="true" dangerouslySetInnerHTML={{ __html: html }} />;
}

function anchorOf(el: HTMLElement): RowMenuState["anchor"] {
  const r = el.getBoundingClientRect();
  return { left: r.left, right: r.right, top: r.top, bottom: r.bottom };
}

export function ShellSidebar() {
  const ui = useUiState();
  const session = useSession();
  const toast = useToast();
  const navigate = useNavigate();
  const { pathname } = useLocation();
  const current = useLocale();
  const [menu, setMenu] = useState<RowMenuState | null>(null);
  const [rename, setRename] = useState<{ type: "agent" | "chat"; id: string; draft: string } | null>(null);
  const [chatSearch, setChatSearch] = useState("");
  const [settingsOpen, setSettingsOpen] = useState(false);

  useEffect(() => {
    const close = (e: MouseEvent) => {
      const target = e.target as Element | null;
      const inMenu = target?.closest?.(".shell-row-menu");
      const inDots = target?.closest?.(".shell-dots");
      if (menu && !inMenu && !inDots) {
        setMenu(null);
      }
      const inSettings = target?.closest?.(".shell-user-menu");
      const inEntry = target?.closest?.(".shell-user-entry");
      if (settingsOpen && !inSettings && !inEntry) {
        setSettingsOpen(false);
      }
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setMenu(null);
        setSettingsOpen(false);
        setRename(null);
      }
    };
    document.addEventListener("click", close);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("click", close);
      document.removeEventListener("keydown", onKey);
    };
  }, [menu, settingsOpen]);

  const isAdmin = session.status === "authed" && isAdminRole(session.roles);
  const agentsActive = pathname === "/portal/agents" || pathname.startsWith("/portal/agents/");
  const chatsActive = pathname === "/workbench";

  const openMenu = (type: "agent" | "chat", id: string, label: string, pinned: boolean, group: string | undefined, el: HTMLElement) => {
    if (menu && menu.type === type && menu.id === id) {
      setMenu(null);
      return;
    }
    setRename(null);
    setMenu({ type, id, label, pinned, group, mode: "list", anchor: anchorOf(el) });
  };

  const commitRename = () => {
    if (!rename) {
      return;
    }
    const value = rename.draft.trim();
    const currentRename = rename;
    setRename(null);
    if (value === "") {
      return;
    }
    if (currentRename.type === "chat") {
      ui.renameChat(currentRename.id, value);
      toast.push("success", t("shell.toast_rename", { name: value }));
      return;
    }
    void ui.renameAgent(currentRename.id, value)
      .then(() => toast.push("success", t("shell.toast_rename", { name: value })))
      .catch(() => toast.push("error", t("shell.toast_rename_failed")));
  };

  const handlePin = () => {
    if (!menu) {
      return;
    }
    const label = menu.label;
    if (menu.type === "agent") {
      ui.toggleAgentPin(menu.id);
    } else {
      ui.pinChat(menu.id);
    }
    setMenu(null);
    toast.push("success", menu.pinned ? t("shell.toast_unpin", { name: label }) : t("shell.toast_pin", { name: label }));
  };

  const handleRename = () => {
    if (!menu) {
      return;
    }
    setRename({ type: menu.type, id: menu.id, draft: menu.label });
    setMenu(null);
  };

  const handleGroup = (group: string) => {
    if (!menu || menu.type !== "chat") {
      return;
    }
    ui.addGroup(group);
    ui.groupChat(menu.id, group);
    setMenu(null);
    toast.push("success", t("shell.toast_group", { name: groupLabel(group) }));
  };

  const handleDelete = () => {
    if (!menu || menu.type !== "chat") {
      return;
    }
    const label = menu.label;
    ui.deleteChat(menu.id);
    setMenu(null);
    toast.push("success", t("shell.toast_delete", { name: label }));
  };

  const sortedChats = () => {
    const pinned = ui.chats.filter((c) => c.pinned && (!chatSearch || c.title.includes(chatSearch)));
    const rest = ui.chats.filter((c) => !c.pinned && (!chatSearch || c.title.includes(chatSearch)));
    return { pinned, rest };
  };

  const chatRow = (c: ChatRow) => {
    const isEditing = rename?.type === "chat" && rename.id === c.id;
    const isMenu = menu?.type === "chat" && menu.id === c.id;
    const ag = ui.agents.find((a) => a.agent_id === c.agentId);
    return (
      <div
        key={c.id}
        className={`shell-tree-row${chatsActive && ui.activeChatId === c.id ? " active" : ""}${isEditing ? " editing" : ""}`}
      >
        <button
          type="button"
          className={`shell-dots${isMenu ? " on" : ""}`}
          title={t("shell.more")}
          aria-label={t("shell.more")}
          aria-haspopup="menu"
          onClick={(e) => {
            e.stopPropagation();
            openMenu("chat", c.id, c.title || t("chat.no_chats"), c.pinned, c.group, e.currentTarget);
          }}
        >
          …
        </button>
        {isEditing ? (
          <input
            className="shell-rename-input"
            aria-label={t("shell.rename_label")}
            autoFocus
            value={rename.draft}
            onChange={(e) => setRename({ ...rename, draft: e.target.value })}
            onBlur={commitRename}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                commitRename();
              } else if (e.key === "Escape") {
                setRename(null);
              }
            }}
          />
        ) : (
          <button
            type="button"
            className="shell-tree-main"
            onClick={() => {
              ui.selectChat(c.id);
              if (c.agentId) {
                ui.setCurrentAgentId(c.agentId);
              }
              navigate("/workbench");
            }}
          >
            <span className="shell-tree-name">
              {c.pinned ? <Icon html={ICONS.pin} className="shell-pin" /> : null}
              {c.title || t("chat.no_chats")}
            </span>
            <span className="shell-tree-sub">
              {ag ? agentLabel(ag) : ""} · {c.time}
            </span>
          </button>
        )}
      </div>
    );
  };

  const { pinned, rest } = sortedChats();

  return (
    <>
      <aside className="shell-sidebar" aria-label={t("shell.workspace")}>
        <div className="shell-side-head">
          <div className="shell-side-label">{t("shell.workspace")}</div>
          <div className="shell-ws-menu">
            <button
              type="button"
              className="shell-ws-item primary"
              onClick={() => {
                ui.startNewChat(ui.currentAgentId);
                navigate("/workbench");
              }}
            >
              <Icon html={ICONS.chat} />{t("shell.new_chat")}
            </button>
            <button type="button" className="shell-ws-item" onClick={() => navigate("/portal/create")}>
              <Icon html={ICONS.plus} />{t("portal.nav.create")}
            </button>
          </div>
        </div>

        <div className="shell-side-scroll">
          <div className="shell-tree">
            <div className={`shell-tree-head${ui.treeOpenAgents ? " open" : ""}${agentsActive ? " active" : ""}`}>
              <button
                type="button"
                className="shell-caret-btn"
                aria-label={t("shell.tree.toggle")}
                aria-expanded={ui.treeOpenAgents}
                onClick={ui.toggleTreeAgents}
              >
                <Icon html={ICONS.caret} className="shell-caret" />
              </button>
              <button type="button" className="shell-tree-nav" onClick={() => navigate("/portal/agents")}>
                <Icon html={ICONS.home} />
                <span className="shell-t-label">{t("portal.nav.agents")}</span>
                <span className="shell-count">{ui.agents.length}</span>
              </button>
            </div>
            {ui.treeOpenAgents ? (
              <div className="shell-tree-children">
                {ui.agents.map((a) => {
                  const isEditing = rename?.type === "agent" && rename.id === a.agent_id;
                  const isSelected = pathname === `/portal/agents/${encodeURIComponent(a.agent_id)}`;
                  const isMenu = menu?.type === "agent" && menu.id === a.agent_id;
                  const label = agentLabel(a);
                  return (
                    <div key={a.agent_id} className={`shell-tree-row${isSelected ? " active" : ""}${isEditing ? " editing" : ""}`}>
                      <button
                        type="button"
                        className={`shell-dots${isMenu ? " on" : ""}`}
                        title={t("shell.more")}
                        aria-label={t("shell.more")}
                        aria-haspopup="menu"
                        onClick={(e) => {
                          e.stopPropagation();
                          openMenu("agent", a.agent_id, label, ui.pinnedAgents.includes(a.agent_id), undefined, e.currentTarget);
                        }}
                      >
                        …
                      </button>
                      {isEditing ? (
                        <input
                          className="shell-rename-input"
                          aria-label={t("shell.rename_label")}
                          autoFocus
                          value={rename.draft}
                          onChange={(e) => setRename({ ...rename, draft: e.target.value })}
                          onBlur={commitRename}
                          onKeyDown={(e) => {
                            if (e.key === "Enter") {
                              e.preventDefault();
                              commitRename();
                            } else if (e.key === "Escape") {
                              setRename(null);
                            }
                          }}
                        />
                      ) : (
                        <button
                          type="button"
                          className="shell-tree-main"
                          onClick={() => {
                            ui.setCurrentAgentId(a.agent_id);
                            navigate(`/portal/agents/${encodeURIComponent(a.agent_id)}`);
                          }}
                        >
                          <span className="shell-tree-name">
                            {ui.pinnedAgents.includes(a.agent_id) ? <Icon html={ICONS.pin} className="shell-pin" /> : null}
                            {label}
                          </span>
                          <span className="shell-tree-sub">{t(`portal.state.${a.state}`)}</span>
                        </button>
                      )}
                    </div>
                  );
                })}
              </div>
            ) : null}

            <div className={`shell-tree-head${ui.treeOpenChats ? " open" : ""}${chatsActive ? " active" : ""}`} style={{ marginTop: 6 }}>
              <button
                type="button"
                className="shell-caret-btn"
                aria-label={t("shell.tree.toggle")}
                aria-expanded={ui.treeOpenChats}
                onClick={ui.toggleTreeChats}
              >
                <Icon html={ICONS.caret} className="shell-caret" />
              </button>
              <button
                type="button"
                className="shell-tree-nav"
                onClick={() => {
                  if (!ui.activeChatId) {
                    ui.startNewChat(ui.currentAgentId);
                  } else {
                    navigate("/workbench");
                  }
                }}
              >
                <Icon html={ICONS.chat} />
                <span className="shell-t-label">{t("chat.title")}</span>
                <span className="shell-count">{ui.chats.length}</span>
              </button>
            </div>
            {ui.treeOpenChats ? (
              <>
                <label className="shell-search">
                  <Icon html={ICONS.search} />
                  <input
                    value={chatSearch}
                    placeholder={t("shell.search_chats")}
                    onChange={(e) => setChatSearch(e.target.value)}
                  />
                </label>
                <div className="shell-tree-children">
                  {pinned.length > 0 ? (
                    <>
                      <div className="shell-subhead">{t("shell.pinned")}</div>
                      {pinned.map(chatRow)}
                    </>
                  ) : null}
                  {ui.groups.map((g) => {
                    const rows = rest.filter((c) => c.group === g);
                    if (rows.length === 0) {
                      return null;
                    }
                    return (
                      <div key={g}>
                        <div className="shell-subhead">{groupLabel(g)}</div>
                        {rows.map(chatRow)}
                      </div>
                    );
                  })}
                </div>
              </>
            ) : null}
          </div>

          {isAdmin ? (
            <>
              <div className="shell-side-group admin">
                {t("shell.admin_group")}
                <span className="shell-perm">{t("shell.admin_badge")}</span>
              </div>
              <nav className="shell-admin-nav" aria-label={t("shell.admin_group")}>
                {ADMIN_NAV.flatMap((g) => g.items).map((item) => (
                  <NavLink
                    key={item.path}
                    to={item.path}
                    className={({ isActive }) => `shell-nav-item${isActive ? " active" : ""}`}
                  >
                    {t(item.labelKey)}
                  </NavLink>
                ))}
              </nav>
            </>
          ) : null}
        </div>

        <button
          type="button"
          className={`shell-user-entry${settingsOpen ? " on" : ""}`}
          aria-haspopup="menu"
          aria-expanded={settingsOpen}
          onClick={(e) => {
            e.stopPropagation();
            setSettingsOpen((v) => !v);
          }}
        >
          <span className="shell-avatar">{session.subject ? session.subject.slice(0, 2).toUpperCase() : "AE"}</span>
          <span className="shell-who">
            <span className="shell-who-name">{session.subject}</span>
            <span className="shell-who-role">{session.roles.join(" / ")}</span>
          </span>
          <Icon html={ICONS.gear} className="shell-user-gear" />
        </button>
      </aside>

      {settingsOpen ? (
        <div className="shell-user-menu" role="menu">
          <div className="shell-um-head">
            <span className="shell-avatar">{session.subject ? session.subject.slice(0, 2).toUpperCase() : "AE"}</span>
            <span>
              <strong>{session.subject}</strong>
              <small>{session.roles.join(" / ")}</small>
            </span>
          </div>
          <div className="shell-um-sec">{t("shell.theme")}</div>
          <div className="shell-um-theme">
            {(["light", "dark"] as Theme[]).map((th) => (
              <button
                type="button"
                key={th}
                className={ui.theme === th ? "on" : ""}
                onClick={() => ui.setTheme(th)}
              >
                {t(th === "light" ? "shell.theme.light" : "shell.theme.dark")}
              </button>
            ))}
          </div>
          <div className="shell-um-sec">{t("site.lang.label")}</div>
          <div className="shell-um-lang">
            {activeLocales.map((l) => (
              <button
                type="button"
                key={l.code}
                className={current === l.code ? "on" : ""}
                onClick={() => void applyLocale(l.code)}
              >
                <span>{l.name}</span>
                {current === l.code ? <span aria-hidden="true">✓</span> : null}
              </button>
            ))}
          </div>
          <div className="shell-um-foot">
            <button
              type="button"
              onClick={() => {
                void session.logout().then(() => navigate("/login"));
              }}
            >
              {t("site.logout")}
            </button>
          </div>
        </div>
      ) : null}

      {menu ? (
        <RowMenu
          menu={menu}
          groups={ui.groups}
          onClose={() => setMenu(null)}
          onPin={handlePin}
          onRename={handleRename}
          onGroup={handleGroup}
          onOpenGroup={() => setMenu({ ...menu, mode: "group" })}
          onDelete={() => {
            if (menu.type === "chat" && menu.mode === "list") {
              setMenu({ ...menu, mode: "confirm" });
            } else {
              handleDelete();
            }
          }}
        />
      ) : null}
    </>
  );
}
