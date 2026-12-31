// 未保存改动的离开提醒。
//
// 场景是具体的：参数页改了七行、切到模型页看了一眼、回来发现改动没了。
// 页面之间是 SPA 跳转，浏览器不会问「你确定要离开吗」——它根本不知道
// 有「没保存」这回事，那是页面自己的状态。
//
// 两条路都要堵：
//   1. **关页/刷新**：`beforeunload`（浏览器给的是它自己的那句提示，
//      文案不可定制，这是浏览器的规矩，不是我们偷懒）；
//   2. **站内切页**：`navGuard` 由链接的 onClick 调，脏了就 confirm。
//      不用 react-router 的 useBlocker：那需要 data router，
//      本仓用的是 BrowserRouter（`App.tsx`），换路由类型只为这一个功能不值。
//
// 计数而不是布尔：同一时刻可能有两个表单都脏（门户页里嵌了抽屉），
// 一个卸载时不能把另一个的提醒也清掉。
import { useEffect } from "react";

let dirtyCount = 0;

export function useDirtyGuard(dirty: boolean): void {
  useEffect(() => {
    if (!dirty) {
      return;
    }
    dirtyCount += 1;
    const onBeforeUnload = (e: BeforeUnloadEvent) => {
      // 现代浏览器忽略自定义文案，但 returnValue 必须设，否则不弹。
      e.preventDefault();
      e.returnValue = "";
    };
    globalThis.addEventListener?.("beforeunload", onBeforeUnload);
    return () => {
      dirtyCount -= 1;
      globalThis.removeEventListener?.("beforeunload", onBeforeUnload);
    };
  }, [dirty]);
}

// hasUnsaved 现在有没有任何表单脏着。导航链接点击前问它一次。
export function hasUnsaved(): boolean {
  return dirtyCount > 0;
}

// confirmLeave 站内跳转前的确认。返回 true = 可以走。
// 文案由调用方经 t() 给出（本模块不持有文案，与组件同一个规矩）。
export function confirmLeave(message: string): boolean {
  if (!hasUnsaved()) {
    return true;
  }
  return globalThis.confirm?.(message) ?? true;
}
