// 轻提示：写操作成功/失败的一句话反馈。
//
// 此前写操作的结果只落在页面里的那块回执上——用户点完按钮，眼睛还在按钮附近，
// 而回执长在页面中部/底部。动作是「储存在文件里、重启才生效」这种话如果没被
// 看到，用户会以为一次点击什么都没发生，然后点第二次。
//
// 三条口径：
//   1. **只报结果，不替代回执**：回执里有 old/new、版本号、restart_required
//      这些要逐字核对的内容，toast 只说「改完了」并指向回执，不把回执搬进 toast；
//   2. 成功 5 秒、失败 8 秒：失败要看得更久——用户可能要照着那句话去查；
//   3. `role` 分开：成功是 status（读屏不打断），失败是 alert（读屏要打断）。
//
// 与 `ErrorView` 的分工：ErrorView 仍在原地呈现错误码与详情（那是取证用的），
// toast 只是让人**当场知道**「刚才那一下成没成」。
import { createContext, useCallback, useContext, useMemo, useRef, useState } from "react";
import type { ReactNode } from "react";
import { t } from "../lib/i18n";

export type ToastKind = "success" | "error";

interface Item {
  id: number;
  kind: ToastKind;
  text: string;
}

interface Api {
  // push 推一条。同一条文本重复推送会被折叠（见下面 why），
  // 免得轮询/重复点击把同一条错误刷成一面墙。
  push: (kind: ToastKind, text: string) => void;
}

const ToastCtx = createContext<Api | null>(null);

const SUCCESS_MS = 5_000;
const ERROR_MS = 8_000;

export function ToastProvider(props: { children: ReactNode }) {
  const [items, setItems] = useState<Item[]>([]);
  const seq = useRef(0);

  const drop = useCallback((id: number) => {
    setItems((prev) => prev.filter((x) => x.id !== id));
  }, []);

  const push = useCallback(
    (kind: ToastKind, text: string) => {
      setItems((prev) => {
        // 同一条文本还在屏上就只刷新它的计时，不再叠一条：
        // 「保存失败」刷三遍不会让人更明白，只会把别的提示挤出去。
        if (prev.some((x) => x.kind === kind && x.text === text)) {
          return prev;
        }
        seq.current += 1;
        const id = seq.current;
        const ttl = kind === "success" ? SUCCESS_MS : ERROR_MS;
        globalThis.setTimeout(() => drop(id), ttl);
        // 最多留 4 条：再多就变成一块遮住内容的浮层。
        return [...prev.slice(-3), { id, kind, text }];
      });
    },
    [drop],
  );

  const api = useMemo<Api>(() => ({ push }), [push]);

  return (
    <ToastCtx.Provider value={api}>
      {props.children}
      <div className="toast-stack">
        {items.map((x) => (
          <div
            key={x.id}
            className={`toast toast-${x.kind}`}
            role={x.kind === "error" ? "alert" : "status"}
            onClick={() => drop(x.id)}
          >
            <span className="toast-text">{x.text}</span>
            <button type="button" className="toast-close" aria-label={t("common.dismiss")} onClick={() => drop(x.id)}>
              ×
            </button>
          </div>
        ))}
      </div>
    </ToastCtx.Provider>
  );
}

// useToast 取推送器。没有 Provider 时返回一个空实现——
// 组件不该因为「恰好被单独渲染」而崩掉，测试里也是这样。
export function useToast(): Api {
  const api = useContext(ToastCtx);
  if (api) {
    return api;
  }
  return { push: () => undefined };
}
