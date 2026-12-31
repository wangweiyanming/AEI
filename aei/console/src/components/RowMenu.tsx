// 条目左侧「…」操作浮层：置顶 / 重命名 / 分组 / 永久删除。
// 用 fixed 定位并按锚点收敛到视口内，避免被侧栏的 overflow 裁剪。

import { useLayoutEffect, useRef, useState } from "react";
import { t } from "../lib/i18n";
import { groupLabel } from "../lib/uiState";

export interface RowMenuState {
  type: "agent" | "chat";
  id: string;
  label: string;
  pinned: boolean;
  group?: string;
  mode: "list" | "group" | "confirm";
  anchor: { left: number; right: number; top: number; bottom: number };
}

interface Props {
  menu: RowMenuState;
  groups: string[];
  onClose: () => void;
  onPin: () => void;
  onRename: () => void;
  onGroup: (group: string) => void;
  onOpenGroup: () => void;
  onDelete: () => void;
}

export function RowMenu({ menu, groups, onClose, onPin, onRename, onGroup, onOpenGroup, onDelete }: Props) {
  const ref = useRef<HTMLDivElement | null>(null);
  const [newGroup, setNewGroup] = useState("");

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) {
      return;
    }
    const w = el.offsetWidth || 160;
    const h = el.offsetHeight || 150;
    let left = menu.anchor.right + 6;
    if (left + w > window.innerWidth - 10) {
      left = Math.max(8, menu.anchor.left - w - 6);
    }
    let top = menu.anchor.top - 4;
    if (top + h > window.innerHeight - 10) {
      top = Math.max(8, window.innerHeight - h - 10);
    }
    el.style.left = `${left}px`;
    el.style.top = `${top}px`;
  }, [menu]);

  const stop = (fn: () => void) => (e: React.MouseEvent) => {
    e.stopPropagation();
    fn();
  };

  return (
    <div
      className="shell-row-menu open"
      ref={ref}
      role="menu"
      aria-label={t("shell.more")}
      onClick={(e) => e.stopPropagation()}
    >
      {menu.mode === "confirm" ? (
        <div className="shell-rm-confirm">
          <p>{t("shell.delete_confirm", { name: menu.label })}</p>
          <div className="shell-rm-btns">
            <button type="button" onClick={stop(onClose)}>
              {t("shell.cancel_delete")}
            </button>
            <button type="button" className="danger" onClick={stop(onDelete)}>
              {t("shell.confirm_delete")}
            </button>
          </div>
        </div>
      ) : menu.mode === "group" ? (
        <>
          <div className="shell-rm-title">{t("shell.group_move")}</div>
          {groups.map((g) => (
            <button
              type="button"
              className="shell-rm-item"
              key={g}
              onClick={stop(() => onGroup(g))}
            >
              <span>{groupLabel(g)}</span>
              {!menu.pinned && menu.group === g ? (
                <span className="shell-rm-check" aria-hidden="true">✓</span>
              ) : null}
            </button>
          ))}
          <div className="shell-rm-sep" />
          <input
            className="shell-rename-input"
            aria-label={t("shell.group_new")}
            placeholder={t("shell.group_new")}
            value={newGroup}
            onChange={(e) => setNewGroup(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && newGroup.trim() !== "") {
                e.preventDefault();
                onGroup(newGroup.trim());
              } else if (e.key === "Escape") {
                onClose();
              }
            }}
          />
        </>
      ) : (
        <>
          <div className="shell-rm-title">{menu.label}</div>
          <button type="button" className="shell-rm-item" onClick={stop(onPin)}>
            {menu.pinned ? t("shell.unpin") : t("shell.pin")}
          </button>
          <button type="button" className="shell-rm-item" onClick={stop(onRename)}>
            {t("shell.rename")}
          </button>
          {menu.type === "chat" ? (
            <>
              <div className="shell-rm-sep" />
              <button type="button" className="shell-rm-item" onClick={stop(onOpenGroup)}>
                {t("shell.group")}
              </button>
              <button
                type="button"
                className="shell-rm-item danger"
                onClick={stop(onDelete)}
              >
                {t("shell.delete_forever")}
              </button>
            </>
          ) : null}
        </>
      )}
    </div>
  );
}
