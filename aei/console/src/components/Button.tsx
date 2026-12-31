// 按钮。variant 只有三档，刻意不开放自由样式——
// 三站点共用同一套视觉语言的前提是「想不一样也没有入口」。
import type { ButtonHTMLAttributes } from "react";

interface Props extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: "primary" | "secondary" | "danger";
  // disabledReason 是禁用时鼠标悬停能读到的那句话。
  //
  // 为什么给它一个专门的入口而不是让调用方随手传 title：title 在触屏上没有，
  // aria-label 又会把按钮名顶掉——两样都得有，所以由这里一处统一处理。
  // 传了它而按钮其实是可用的，什么都不会发生（悬停提示只在禁用时挂）。
  disabledReason?: string;
}

export function Button({ variant = "secondary", className, disabledReason, ...rest }: Props) {
  const cls = ["btn", `btn-${variant}`, className].filter(Boolean).join(" ");
  const disabled = rest.disabled === true;
  return (
    <button
      className={cls}
      {...rest}
      // 原生 disabled 与 aria-disabled 都给：前者挡住点击与焦点，
      // 后者让辅助技术说得出「这个按钮现在不可用」——只给 disabled 时，
      // 读屏软件可能干脆跳过它，用户以为页面上没有这个操作。
      disabled={disabled}
      aria-disabled={disabled ? true : undefined}
      title={disabled ? disabledReason : undefined}
    />
  );
}
