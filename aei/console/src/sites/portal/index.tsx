// 用户站点：我的 Agent 列表 / 单 Agent 信息 / 对话式新建 Agent。
// 导航统一由左侧栏承载，这里只做登录守卫与路由分发。
import { Navigate, Route, Routes } from "react-router-dom";
import { t, useLocale } from "../../lib/i18n";
import { useSession } from "../../lib/session";
import { AgentDetail } from "./AgentDetail";
import { AgentList } from "./AgentList";
import { CreateAgent } from "./CreateAgent";

export function PortalSite() {
  useLocale();
  const session = useSession();
  if (session.status === "loading") {
    return <p className="muted">{t("common.loading")}</p>;
  }
  if (session.status === "anon") {
    return <Navigate to="/login" replace />;
  }
  return (
    <Routes>
      <Route index element={<Navigate to="/portal/agents" replace />} />
      <Route path="agents" element={<AgentList />} />
      <Route path="agents/:agentId" element={<AgentDetail />} />
      <Route path="create" element={<CreateAgent />} />
      <Route path="experience" element={<Navigate to="/portal/agents" replace />} />
      <Route path="distill" element={<Navigate to="/portal/agents" replace />} />
      <Route path="*" element={<Navigate to="/portal/agents" replace />} />
    </Routes>
  );
}
