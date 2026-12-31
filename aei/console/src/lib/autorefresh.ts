// 自动刷新。
//
// 默认**关**：管理页不是监控大屏，没人看着的时候持续拉接口只会白烧后端。
// 打开之后用 `setTimeout` 递归而不是 `setInterval`——固定间隔不看上一次回来没有，
// 后端慢的时候请求会自己乘起来（同一屏几秒钟攒出十几个在途请求）。
//
// 切换页面（组件卸载）必须停：否则离开页面之后还在后台拉，报错也没人看得见。
import { useCallback, useEffect, useRef, useState } from "react";

export interface AutoRefresh {
  on: boolean;
  toggle: () => void;
  /** 最近一次自动刷新的时刻，界面上用来回答「到底还在不在刷」。 */
  tickedAt: number | null;
}

export function useAutoRefresh(refresh: () => void, intervalMs = 15000): AutoRefresh {
  const [on, setOn] = useState(false);
  const [tickedAt, setTickedAt] = useState<number | null>(null);
  const cb = useRef(refresh);
  cb.current = refresh;

  useEffect(() => {
    if (!on) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    const step = () => {
      if (cancelled) return;
      timer = setTimeout(() => {
        if (cancelled) return;
        cb.current();
        setTickedAt(Date.now());
        step();
      }, intervalMs);
    };
    step();
    return () => {
      cancelled = true;
      if (timer !== null) clearTimeout(timer);
    };
  }, [on, intervalMs]);

  const toggle = useCallback(() => {
    setOn((v) => {
      if (v) setTickedAt(null);
      return !v;
    });
  }, []);

  return { on, toggle, tickedAt };
}
