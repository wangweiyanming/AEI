// 多行输入：与 FormField 同一套 label/description/error 结构与无障碍关联
import type { ReactNode, TextareaHTMLAttributes } from "react";

interface Props extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  label: string;
  error?: string;
  description?: ReactNode;
}

export function TextArea({ label, error, description, id, ...rest }: Props) {
  const errId = error ? `${String(id)}-error` : undefined;
  const descId = description ? `${String(id)}-desc` : undefined;
  const describedBy = [descId, errId].filter(Boolean).join(" ") || undefined;
  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      <textarea
        className={`field-input field-textarea${error ? " field-input-error" : ""}`}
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
