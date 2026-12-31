// 管理控制台：四页内容路由。
// 导航由统一左侧栏按管理员权限显隐；角色门槛在后端（admin / tenant_admin），
// 这里只挡「没登录」。
import { Navigate, Route, Routes } from "react-router-dom";
import { t, useLocale } from "../../lib/i18n";
import { useSession } from "../../lib/session";
import { AdminAgents } from "./Agents";
import { AdminHealth } from "./Health";
import { AdminServices } from "./Services";
import { AdminStorage } from "./Storage";
import "./admin.css";

export function AdminSite() {
  useLocale();
  const session = useSession();

  if (session.status === "loading") {
    return <p className="muted">{t("common.loading")}</p>;
  }
  if (session.status === "anon") {
    return <Navigate to="/login" replace />;
  }

  return (
    <div className="admin-shell">
      <div className="admin-main">
        <Routes>
          <Route index element={<Navigate to="/admin/health" replace />} />
          <Route path="health" element={<AdminHealth />} />
          <Route path="agents" element={<AdminAgents />} />
          <Route path="services" element={<AdminServices />} />
          <Route path="models" element={<Navigate to="/admin/services" replace />} />
          <Route path="storage" element={<AdminStorage />} />
          <Route path="*" element={<Navigate to="/admin/health" replace />} />
        </Routes>
      </div>
    </div>
  );
}
