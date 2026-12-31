// 服务连接：管理员只需要这一页配置大模型与语音转写，保存即生效。
import { t } from "../../lib/i18n";
import { ServicePools } from "./ServicePools";

export function AdminServices() {
  return (
    <section>
      <div className="admin-page-head">
        <div>
          <h1>{t("admin.nav.services")}</h1>
          <p>{t("admin.services.intro")}</p>
        </div>
      </div>
      <ServicePools />
    </section>
  );
}
