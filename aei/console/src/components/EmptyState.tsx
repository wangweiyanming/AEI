// 空态：一句「没有什么」+ 一句「接下来做什么」。
//
// 「暂无数据」只回答了第一个问题。用户看到它时的下一句心里话是「那我要干嘛」，
// 而界面上一个可点的东西都没有——于是只有两条路：自己猜，或者去找人问。
// 所以空态组件强制把「去处」画出来：`action` 给了就渲染按钮，没给就必须
// 显式传 `hint`（说明为什么这里是空的、以及这属于正常还是异常）。
//
// 只做呈现，不持有文案：`text` / `hint` / `action.label` 全由调用方经 t 取词。
import type { ReactNode } from "react";
import { Button } from "./Button";

interface Props {
  // text 空态主句。
  text: ReactNode;
  // hint 次要解释：为什么空、空是不是正常。
  hint?: ReactNode;
  // action 下一步动作（去创建 / 去导入 / 去检查上游）。
  action?: { label: string; onClick: () => void; disabledReason?: string };
  // secondary 次要动作（例如「刷新」）。
  secondary?: { label: string; onClick: () => void };
}

export function EmptyState({ text, hint, action, secondary }: Props) {
  return (
    <div className="empty-state">
      <p className="empty-state-text">{text}</p>
      {hint ? <p className="empty-state-hint">{hint}</p> : null}
      {action || secondary ? (
        <div className="empty-state-actions">
          {action ? (
            <Button variant="primary" onClick={action.onClick} disabledReason={action.disabledReason}>
              {action.label}
            </Button>
          ) : null}
          {secondary ? <Button onClick={secondary.onClick}>{secondary.label}</Button> : null}
        </div>
      ) : null}
    </div>
  );
}
