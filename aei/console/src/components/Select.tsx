// 下拉选择：选项文案由调用方经 t 取词后传入，组件不持有任何文案。
//
// **选项级禁用**：`disabled` 只关掉整个下拉，管不了「清单照列、
// 但其中某几个选不了」——工作台的停用 Agent 正是这种形状：按取舍
// 不隐藏（隐藏会让用户以为刚建好的 Agent 丢了），可停用之后后端一定会拒
// （`WBP-422-020`）。只标注不置灰，等于让用户选中、填完表单、点下去才吃闭门羹。
//
// 置灰仍然**留在清单里**：看得见 + 选不了 + 说得出为什么，三样缺一不可。
// `reason` 与 `Button.disabledReason` 同一口径，都挂在 title 上——不新造一套提示。
export interface SelectOption {
  value: string;
  label: string;
  // disabled 选中不了，但看得见。
  disabled?: boolean;
  // reason 它为什么选不了；只在 disabled 时挂上去。
  reason?: string;
}

interface Props {
  label: string;
  id: string;
  value: string;
  options: SelectOption[];
  onChange: (value: string) => void;
  disabled?: boolean;
  // reason 整个下拉为什么关着。只在 disabled 时用：挂 title，并在下方就近说明——
  // 置灰却不给理由，用户看到的是「这个控件坏了」，而不是「这个形态下它不适用」。
  reason?: string;
}

export function Select({ label, id, value, options, onChange, disabled, reason }: Props) {
  return (
    <div className="field">
      <label className="field-label" htmlFor={id}>
        {label}
      </label>
      <select
        className="field-input"
        id={id}
        value={value}
        disabled={disabled}
        title={disabled ? reason : undefined}
        onChange={(e) => onChange(e.target.value)}
      >
        {options.map((o) => (
          <option key={o.value} value={o.value} disabled={o.disabled === true} title={o.disabled ? o.reason : undefined}>
            {o.label}
          </option>
        ))}
      </select>
      {disabled && reason ? <p className="field-desc">{reason}</p> : null}
    </div>
  );
}
