import { BrowserRouter, Navigate, Route, Routes } from "react-router-dom";
import { Layout } from "./components/Layout";
import { ToastProvider } from "./components/Toast";
import { SessionProvider } from "./lib/session";
import { UiStateProvider } from "./lib/uiState";
import { LoginPage } from "./LoginPage";
import { RegisterPage } from "./RegisterPage";
import { AdminSite } from "./sites/admin";
import { PortalSite } from "./sites/portal";
import { WorkbenchSite } from "./sites/workbench";

export function App() {
  return (
    // SessionProvider 必须在 BrowserRouter **里面**：启动探测要按当前路由决定
    // 探不探（登录页 / 注册页上探测只会得到一条注定 401 的记录）。
    <BrowserRouter>
      <SessionProvider>
        <UiStateProvider>
          {/* ToastProvider 包在路由外面：提示要能跨页面存活——
              提交成功之后马上跳页（或刚好被前端路由切走）时，
              提示不该跟着那个页面一起消失。 */}
          <ToastProvider>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/register" element={<RegisterPage />} />
            <Route element={<Layout />}>
              <Route path="/portal/*" element={<PortalSite />} />
              <Route path="/admin/*" element={<AdminSite />} />
              <Route path="/workbench/*" element={<WorkbenchSite />} />
              <Route path="*" element={<Navigate to="/portal" replace />} />
            </Route>
          </Routes>
          </ToastProvider>
        </UiStateProvider>
      </SessionProvider>
    </BrowserRouter>
  );
}
