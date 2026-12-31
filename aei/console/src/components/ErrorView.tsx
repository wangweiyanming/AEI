// 错误视图：把 ApiError 如实呈现——错误码 + 服务端消息 + **原因**（后端已本地化）。
// 非 AEI 错误在传输层就是 500 通用结构，这里不猜、不粉饰。
//
// 此前只渲染 code 与一句通用 message，而真正说清
// 「为什么、改哪里」的那句话一直在 `details.why` / `details.problems` 里没人读。
// 典型症状：路由超时填 3000，界面只剩「配置值越界或未通过校验」——
// 操作者知道失败了，但不知道 3000 越的是哪条界。**有原因的失败必须把原因说出来。**
import { ApiError } from "../lib/api";
import { t } from "../lib/i18n";

// errorDetail 取后端给出的人类可读原因；没有就回空串（不编造）。
function errorDetail(e: ApiError): string {
  const d = e.details ?? {};
  for (const key of ["why", "problems"]) {
    const v = d[key];
    if (typeof v === "string" && v.trim() !== "") return v;
  }
  return "";
}

export function ErrorView(props: { error: unknown }) {
  const e = props.error;
  if (e instanceof ApiError) {
    const detail = errorDetail(e);
    // 拍板④：错误码是机器标识，收进默认收起的「技术详情」；主文案只说人话。
    return (
      <div className="error-view" role="alert">
        <span className="error-message">{e.message}</span>
        {detail ? <span className="error-detail">{detail}</span> : null}
        <details className="error-tech">
          <summary>{t("common.tech_details")}</summary>
          <code className="error-code">{e.code}</code>
        </details>
      </div>
    );
  }
  return (
    <div className="error-view" role="alert">
      <span className="error-message">{String(e)}</span>
    </div>
  );
}
