// 会话上下文：cookie（aei_session，HttpOnly）由浏览器持有，前端不碰令牌本体。
//
// 登录态的探测口径：GET /api/portal/prefs —— 200 即已登录（顺带取回语言偏好），
// 401 即未登录。不单独发明一个 /me 端点：前端与 C16 共用同一套契约，
// 不享有特权接口；prefs 恰好是「必须登录才能读」的最轻入口。
//
// **但只在受保护路由上探测**：登录页 / 注册页上「还没有
// 会话」是正常状态，在那儿问一次等于问一个已知答案的问题——换来的是一条红色
// 401 记录，把登录转换期的排障线索搅浑。取舍见 `sessionprobe.ts`。
//
// roles 是**登录回执里的角色**，缓存在 sessionStorage——与 C26 的会话语义
// 一致：GrantRole 后须重新登录才会变，因此「登录时看到的角色」恰好就是
// 服务端会话携带的角色。探测不到缓存（清了存储）时为空数组，视为未知，
// 调用方不得把「未知」当「无权限」。

import { createContext, useCallback, useContext, useEffect, useState } from "react";
import type { ReactNode } from "react";
import { useLocation } from "react-router-dom";
import { api, setUnauthorizedHandler } from "./api";
import { setLocale, setLocalePersister } from "./i18n";
import { newKey, setPrefs } from "./portal";
import { shouldProbeSession } from "./sessionprobe";

export type SessionStatus = "loading" | "authed" | "anon";

interface SessionState {
  status: SessionStatus;
  subject: string;
  roles: string[];
  login: (username: string, password: string) => Promise<void>;
  logout: () => Promise<void>;
}

const SessionCtx = createContext<SessionState | null>(null);

interface LoginResponse {
  subject: string;
  tenant_id: string;
  roles: string[];
  expires_at: string;
}

interface PrefsResponse {
  locale: string;
}

const ROLES_KEY = "aei_login_roles";
const SUBJECT_KEY = "aei_login_subject";

const readRoles = (): string[] => {
  try {
    const raw = sessionStorage.getItem(ROLES_KEY);
    const v = raw ? JSON.parse(raw) : [];
    return Array.isArray(v) ? v.map(String) : [];
  } catch {
    return [];
  }
};

// 刷新恢复：/prefs 只能证明「已登录」，回执里没有账号名。
// 账号名在登录时记到 sessionStorage，探测成功时读回来——
// 否则刷新后顶栏只剩角色（operator），账号名（uxdemo）凭空消失。
const readSubject = (): string => sessionStorage.getItem(SUBJECT_KEY) ?? "";

export function SessionProvider(props: { children: ReactNode }) {
  const [status, setStatus] = useState<SessionStatus>("loading");
  const [subject, setSubject] = useState("");
  const [roles, setRoles] = useState<string[]>([]);
  // 探测与否取决于**打开这一页时的路由**。SessionProvider 因此必须挂在
  // BrowserRouter 里面（App.tsx）——挂在外面拿不到 location，就只能无条件探测。
  const { pathname } = useLocation();
  // 用初始化器把「打开时的路由」定格：站内跳转不再重复探测。
  // 每次导航都问一次 prefs，等于把一种噪音换成另一种噪音；而且登录之后
  // 状态已经由 login() 落定，再探测只会覆盖掉登录回执里的角色。
  const [probe] = useState(() => shouldProbeSession(pathname));

  useEffect(() => {
    setUnauthorizedHandler(() => {
      setStatus("anon");
      setSubject("");
    });
    if (!probe) {
      // 公开路由：登录态就是「未登录」。**不发那个注定 401 的请求**，
      // 但状态必须落定——停在 loading 会让登录页永远显示加载中。
      setStatus("anon");
      setSubject("");
      setRoles([]);
      return;
    }
    // 启动探测：能读到偏好就是已登录；401 会被 api 层抛成 ApiError
    api<PrefsResponse>("/api/portal/prefs")
      .then((p) => {
        if (p.locale) {
          setLocale(p.locale);
        }
        setStatus("authed");
        setSubject(readSubject());
        setRoles(readRoles());
      })
      .catch(() => setStatus("anon"));
  }, [probe]);

  // 语言写回的注册：顶栏与偏好页共用 applyLocale 一个入口，
  // 由这里把它接到 C33 的用户偏好上。未登录时注册空实现——语言对这台浏览器
  // 依然生效，只是没有账号可写。
  useEffect(() => {
    if (status !== "authed") {
      setLocalePersister(null);
      return;
    }
    setLocalePersister(async (code: string) => {
      // 写偏好是 PUT，契约要求带幂等键（每次换语言是一次独立的意图，
      // 不重试、也不需要跨次复用同一把键）。
      await setPrefs({ locale: code, idempotency_key: newKey() });
    });
    return () => setLocalePersister(null);
  }, [status]);

  const login = useCallback(async (username: string, password: string) => {
    const sess = await api<LoginResponse>("/api/portal/login", {
      method: "POST",
      body: { username, password },
    });
    setSubject(sess.subject);
    setRoles(sess.roles ?? []);
    sessionStorage.setItem(SUBJECT_KEY, sess.subject);
    sessionStorage.setItem(ROLES_KEY, JSON.stringify(sess.roles ?? []));
    setStatus("authed");
  }, []);

  const logout = useCallback(async () => {
    try {
      // LogoutRequest 需要合法 JSON 体（内嵌 AuthRequest），空体在传输层就是 400
      await api<void>("/api/portal/logout", { method: "POST", body: {} });
    } finally {
      setStatus("anon");
      setSubject("");
      setRoles([]);
      sessionStorage.removeItem(SUBJECT_KEY);
      sessionStorage.removeItem(ROLES_KEY);
    }
  }, []);

  return (
    <SessionCtx.Provider value={{ status, subject, roles, login, logout }}>
      {props.children}
    </SessionCtx.Provider>
  );
}

export function useSession(): SessionState {
  const s = useContext(SessionCtx);
  if (!s) {
    throw new Error("useSession must be used within SessionProvider");
  }
  return s;
}
