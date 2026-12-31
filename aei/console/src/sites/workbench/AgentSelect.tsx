// 目标 Agent 选择器：三个页面共用一份。
//
// 取清单的事（C33 资产视图）交给 useAgentPicker，这里只负责把三种状态
// 如实画出来：加载中、取不到（附原因）、取到了但一个都没有。
// 后两种在界面上长得一模一样，混起来用户会去创建第 N 个 Agent。
//
// **未启用的 Agent 照列、只标注**：隐藏会让刚创建好的
// 复杂型 Agent 从清单里消失，用户会以为创建失败。标注之外还要给一句解释——
// 否则「未启用」三个字挂在一个照样能选的选项上，等于没说。
//
// **停用三态看得见但选不了**：`suspended` / `retired` / `discarded`
// 后端必拒，界面就置灰并写明原因（悬停提示 + 下面那句解释）。`purpose` 区分
// 用途——新建入口（请教、上传材料）置灰，查询入口（任务页筛任务）不置灰：
// 停用只拦新建，在途任务仍要能查到。
import { ErrorView } from "../../components/ErrorView";
import { Select } from "../../components/Select";
import { t } from "../../lib/i18n";
import { useAgentPicker } from "./useAgentPicker";
import type { PickerPurpose } from "./agentOptions";

interface Props {
  value: string;
  onChange: (value: string) => void;
  // purpose 默认 submit：新增的调用方几乎都是「发起新动作」，
  // 漏传时宁可按更严的那一档处理（灰掉停用态），也不能让它看起来可选。
  purpose?: PickerPurpose;
}

export function AgentSelect({ value, onChange, purpose = "submit" }: Props) {
  const { options, error, loading, notActive, blocked } = useAgentPicker(purpose);
  return (
    <>
      <Select
        id="agent"
        label={t("wbp.agent")}
        value={value}
        onChange={onChange}
        options={[{ value: "", label: t("wbp.agent.none") }, ...options]}
      />
      {error ? <ErrorView error={error} /> : null}
      {!loading && !error && options.length === 0 ? (
        <p className="notice">{t("wbp.agent.empty_human")}</p>
      ) : null}
      {!loading && !error && (notActive > 0 || blocked > 0) ? (
        <p className="notice">{t("wbp.agent.unavailable_human")}</p>
      ) : null}
    </>
  );
}
