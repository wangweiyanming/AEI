// 工作台：对话页（导航由统一左侧栏承载）。
// 守卫只挡「没登录」；数据边界由后端 C15 问 C26 与 C22 决定。
import { Navigate, Route, Routes } from "react-router-dom";
import { t, useLocale } from "../../lib/i18n";
import { useSession } from "../../lib/session";
import { ChatThread } from "./ChatThread";

export function WorkbenchSite() {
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
      <Route index element={<ChatThread />} />
      <Route path="*" element={<Navigate to="/workbench" replace />} />
    </Routes>
  );
}
