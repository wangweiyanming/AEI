// 统一外壳的本地状态：主题、侧栏树、Agent 置顶、对话列表与消息。
//
// 权威数据仍在服务端（Agent 清单、专业范围、经验、任务回答），这里只存
// 后端暂无接口承载的界面状态：置顶、分组、对话历史、深浅色与树展开。
// 所有内容统一落在一个 localStorage 键里，读时逐项容错，写失败静默降级。

import { createContext, useCallback, useContext, useEffect, useMemo, useState } from "react";
import type { ReactNode } from "react";
import { useLocation } from "react-router-dom";
import { currentAgent, setCurrentAgent } from "./currentAgent";
import { formatTimeOfDay } from "./fmt";
import { t } from "./i18n";
import { listAssets, rememberedRecords, updateAgent } from "./portal";
import type { Assets, AgentSummary } from "./portal";
import { shouldProbeSession } from "./sessionprobe";

export type Theme = "light" | "dark";

export interface ChatMessage {
  id: string;
  role: "user" | "ai";
  text: string;
  time: string;
  failed?: boolean;
}

export interface ChatRow {
  id: string;
  agentId: string;
  title: string;
  // today / week / review 为内置分组键，其余为用户自定义分组名。
  group: string;
  pinned: boolean;
  time: string;
  messages: ChatMessage[];
}

interface Persisted {
  treeOpenAgents: boolean;
  treeOpenChats: boolean;
  pinnedAgents: string[];
  customGroups: string[];
  chats: ChatRow[];
  activeChatId: string;
  knowledgeOpen: boolean;
}

const SHELL_KEY = "aei_lite_shell_v1";
const THEME_KEY = "aei_theme";
export const BUILTIN_GROUPS = ["today", "week", "review"] as const;
export const DEFAULT_GROUPS = [...BUILTIN_GROUPS];

const EMPTY_PERSISTED: Persisted = {
  treeOpenAgents: true,
  treeOpenChats: true,
  pinnedAgents: [],
  customGroups: [],
  chats: [],
  activeChatId: "",
  knowledgeOpen: true,
};

function loadPersisted(): Persisted {
  try {
    const raw = globalThis.localStorage?.getItem(SHELL_KEY);
    if (!raw) {
      return EMPTY_PERSISTED;
    }
    const v = JSON.parse(raw) as Partial<Persisted>;
    return {
      treeOpenAgents: typeof v.treeOpenAgents === "boolean" ? v.treeOpenAgents : true,
      treeOpenChats: typeof v.treeOpenChats === "boolean" ? v.treeOpenChats : true,
      pinnedAgents: Array.isArray(v.pinnedAgents) ? v.pinnedAgents.map(String) : [],
      customGroups: Array.isArray(v.customGroups) ? v.customGroups.map(String) : [],
      chats: Array.isArray(v.chats) ? (v.chats as ChatRow[]) : [],
      activeChatId: typeof v.activeChatId === "string" ? v.activeChatId : "",
      knowledgeOpen: typeof v.knowledgeOpen === "boolean" ? v.knowledgeOpen : true,
    };
  } catch {
    return EMPTY_PERSISTED;
  }
}

function loadTheme(): Theme {
  try {
    return globalThis.localStorage?.getItem(THEME_KEY) === "dark" ? "dark" : "light";
  } catch {
    return "light";
  }
}

function uid(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `u-${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`;
}

function nowTime(): string {
  return formatTimeOfDay(new Date());
}

interface UiState {
  theme: Theme;
  setTheme: (t: Theme) => void;
  treeOpenAgents: boolean;
  treeOpenChats: boolean;
  toggleTreeAgents: () => void;
  toggleTreeChats: () => void;
  knowledgeOpen: boolean;
  setKnowledgeOpen: (v: boolean) => void;
  assets: Assets | null;
  assetsError: unknown;
  agents: AgentSummary[];
  reloadAssets: () => Promise<void>;
  renameAgent: (agentId: string, name: string) => Promise<void>;
  currentAgentId: string;
  setCurrentAgentId: (id: string) => void;
  pinnedAgents: string[];
  toggleAgentPin: (agentId: string) => void;
  groups: string[];
  addGroup: (name: string) => void;
  chats: ChatRow[];
  activeChatId: string;
  isNewChat: boolean;
  selectChat: (id: string) => void;
  startNewChat: (agentId?: string) => string;
  setChatAgent: (id: string, agentId: string) => void;
  renameChat: (id: string, title: string) => void;
  pinChat: (id: string) => void;
  groupChat: (id: string, group: string) => void;
  deleteChat: (id: string) => void;
  appendMessage: (chatId: string, msg: ChatMessage) => void;
  updateMessage: (chatId: string, msgId: string, patch: Partial<ChatMessage>) => void;
}

const UiCtx = createContext<UiState | null>(null);

export function UiStateProvider(props: { children: ReactNode }) {
  const { pathname } = useLocation();
  const protectedRoute = shouldProbeSession(pathname);
  const [persisted, setPersisted] = useState<Persisted>(loadPersisted);
  const [theme, setTheme] = useState<Theme>(loadTheme);
  const [assets, setAssets] = useState<Assets | null>(null);
  const [assetsError, setAssetsError] = useState<unknown>(null);
  const [currentAgentId, setCurrentAgentIdState] = useState<string>(
    () => currentAgent()?.agent_id ?? "",
  );

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    try {
      globalThis.localStorage?.setItem(THEME_KEY, theme);
    } catch {
      // ignore
    }
  }, [theme]);

  useEffect(() => {
    try {
      globalThis.localStorage?.setItem(SHELL_KEY, JSON.stringify(persisted));
    } catch {
      // ignore
    }
  }, [persisted]);

  const reloadAssets = useCallback(async () => {
    if (!shouldProbeSession(globalThis.location?.pathname ?? "/")) {
      return;
    }
    try {
      setAssetsError(null);
      setAssets(await listAssets());
    } catch (e) {
      setAssetsError(e);
    }
  }, []);

  useEffect(() => {
    if (protectedRoute) {
      void reloadAssets();
    }
  }, [protectedRoute, reloadAssets]);

  const agents = useMemo(() => {
    const all = assets?.agents ?? [];
    const pinned = new Set(persisted.pinnedAgents);
    return [...all].sort((a, b) => Number(pinned.has(b.agent_id)) - Number(pinned.has(a.agent_id)));
  }, [assets, persisted.pinnedAgents]);

  useEffect(() => {
    if (agents.length === 0) {
      return;
    }
    if (currentAgentId === "" || !agents.some((a) => a.agent_id === currentAgentId)) {
      const first = agents[0];
      setCurrentAgentIdState(first.agent_id);
      setCurrentAgent(first);
    }
  }, [agents, currentAgentId]);

  const setCurrentAgentId = useCallback(
    (id: string) => {
      setCurrentAgentIdState(id);
      const ag = agents.find((a) => a.agent_id === id);
      if (ag) {
        setCurrentAgent(ag);
      }
    },
    [agents],
  );

  const renameAgent = useCallback(
    async (agentId: string, name: string) => {
      await updateAgent(agentId, { name, reason: t("portal.center.rename_reason") });
      const ag = agents.find((a) => a.agent_id === agentId);
      if (ag) {
        setCurrentAgent({ ...ag, name, named: true });
      }
      await reloadAssets();
    },
    [agents, reloadAssets],
  );

  const patch = useCallback((fn: (prev: Persisted) => Persisted) => {
    setPersisted(fn);
  }, []);

  const value = useMemo<UiState>(() => {
    const groups = [...DEFAULT_GROUPS, ...persisted.customGroups.filter((g) => !(DEFAULT_GROUPS as readonly string[]).includes(g))];
    const startNewChat = (agentId?: string) => {
      const id = uid();
      const next: ChatRow = {
        id,
        agentId: agentId ?? currentAgentId,
        title: "",
        group: "today",
        pinned: false,
        time: nowTime(),
        messages: [],
      };
      patch((prev) => ({
        ...prev,
        chats: [next, ...prev.chats],
        activeChatId: id,
        treeOpenChats: true,
      }));
      return id;
    };
    return {
      theme,
      setTheme,
      treeOpenAgents: persisted.treeOpenAgents,
      treeOpenChats: persisted.treeOpenChats,
      toggleTreeAgents: () => patch((prev) => ({ ...prev, treeOpenAgents: !prev.treeOpenAgents })),
      toggleTreeChats: () => patch((prev) => ({ ...prev, treeOpenChats: !prev.treeOpenChats })),
      knowledgeOpen: persisted.knowledgeOpen,
      setKnowledgeOpen: (v) => patch((prev) => ({ ...prev, knowledgeOpen: v })),
      assets,
      assetsError,
      agents,
      reloadAssets,
      renameAgent,
      currentAgentId,
      setCurrentAgentId,
      pinnedAgents: persisted.pinnedAgents,
      toggleAgentPin: (agentId) =>
        patch((prev) => ({
          ...prev,
          pinnedAgents: prev.pinnedAgents.includes(agentId)
            ? prev.pinnedAgents.filter((x) => x !== agentId)
            : [...prev.pinnedAgents, agentId],
        })),
      groups,
      addGroup: (name) =>
        patch((prev) =>
          prev.customGroups.includes(name)
            ? prev
            : { ...prev, customGroups: [...prev.customGroups, name] },
        ),
      chats: persisted.chats,
      activeChatId: persisted.activeChatId,
      isNewChat: persisted.chats.find((c) => c.id === persisted.activeChatId)?.title === "",
      selectChat: (id) => patch((prev) => ({ ...prev, activeChatId: id })),
      startNewChat,
      setChatAgent: (id, agentId) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) => (c.id === id ? { ...c, agentId } : c)),
        })),
      renameChat: (id, title) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) => (c.id === id ? { ...c, title: title.trim() } : c)),
        })),
      pinChat: (id) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) => (c.id === id ? { ...c, pinned: !c.pinned } : c)),
        })),
      groupChat: (id, group) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) =>
            c.id === id ? { ...c, group, pinned: false } : c,
          ),
        })),
      deleteChat: (id) =>
        patch((prev) => {
          const rest = prev.chats.filter((c) => c.id !== id);
          return { ...prev, chats: rest, activeChatId: prev.activeChatId === id ? "" : prev.activeChatId };
        }),
      appendMessage: (chatId, msg) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) => {
            if (c.id !== chatId) {
              return c;
            }
            const messages = [...c.messages, msg];
            return {
              ...c,
              time: msg.time,
              title: c.title || (msg.role === "user" ? msg.text.slice(0, 28) : c.title),
              messages,
            };
          }),
        })),
      updateMessage: (chatId, msgId, upd) =>
        patch((prev) => ({
          ...prev,
          chats: prev.chats.map((c) =>
            c.id === chatId
              ? { ...c, messages: c.messages.map((m) => (m.id === msgId ? { ...m, ...upd } : m)) }
              : c,
          ),
        })),
    };
  }, [
    theme, persisted, assets, assetsError, agents, reloadAssets, renameAgent,
    currentAgentId, setCurrentAgentId, patch,
  ]);

  return <UiCtx.Provider value={value}>{props.children}</UiCtx.Provider>;
}

export function useUiState(): UiState {
  const s = useContext(UiCtx);
  if (!s) {
    throw new Error("useUiState must be used within UiStateProvider");
  }
  return s;
}

// groupLabel 内置分组走三语词条，用户自建分组直接显示其原名。
export function groupLabel(g: string): string {
  return (BUILTIN_GROUPS as readonly string[]).includes(g) ? t(`shell.group.${g}`) : g;
}

// 已录入经验摘要的本机记忆仍由 portal.ts 维护，这里只暴露只读访问给详情页。
export const localRecords = rememberedRecords;
