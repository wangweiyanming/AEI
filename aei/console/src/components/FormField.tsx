// 表单字段：label + 输入 + 说明 + 错误提示的固定组合。
// label / description / error 一律由调用方经 t 取词后传入——组件不持有文案。
//
// 补了两件事：**无障碍关联**：错误与说明用 `aria-describedby` 绑到输入上，
//        错误态再加 `aria-invalid`。此前错误只是一段红字，读屏用户
//        既听不到「这个字段错了」，焦点落上去也听不到错在哪。**description 槽**：字段级说明（格式、单位、取值范围）此前只能塞进
//        placeholder——而 placeholder 一输入就消失，等于「填到一半就没人告诉
//        你格式要求」。说明要能一直在，且挨着字段。
import type { InputHTMLAttributes, ReactNode } from "react";

interface Props extends InputHTMLAttributes<HTMLInputElement> {
  label: string;
  error?: string;
  // description 字段级说明：一直在、挨着字段、不随输入消失。
  description?: ReactNode;
}

export function FormField({ label, error, description, id, ...rest }: Props) {
  const errId = error ? `${String(id)}-error` : undefined;
  const descId = description ? `${String(id)}-desc` : undefined;
  const describedBy = [descId, errId].filter(Boolean).join(" ") || undefined;
  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      <input
        className={`field-input${error ? " field-input-error" : ""}`}
        id={id}
        {...rest}
        aria-invalid={error ? true : undefined}
        aria-describedby={describedBy}
      />
      {description ? (
        <div className="field-desc" id={descId}>
          {description}
        </div>
      ) : null}
      {error ? (
        <div className="field-error" id={errId} role="alert">
          {error}
        </div>
      ) : null}
    </div>
  );
}

export function FormShell(props: {
  onSubmit: () => void;
  children: ReactNode;
}) {
  return (
    <form
      className="form"
      onSubmit={(e) => {
        e.preventDefault();
        props.onSubmit();
      }}
    >
      {props.children}
    </form>
  );
}
