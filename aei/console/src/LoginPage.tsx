// 登录页：用户名 + 口令 → POST /api/portal/login。
// 失败原因直接呈现服务端消息（后端经 C29 本地化），前端不另编一套错误文案。
import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Button } from "./components/Button";
import { ErrorView } from "./components/ErrorView";
import { FormField, FormShell } from "./components/FormField";
import { t } from "./lib/i18n";
import { useSession } from "./lib/session";

export function LoginPage() {
  const session = useSession();
  const navigate = useNavigate();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const submit = () => {
    setPending(true);
    setError(null);
    session
      .login(username, password)
      .then(() => navigate("/portal", { replace: true }))
      .catch(setError)
      .finally(() => setPending(false));
  };

  return (
    <div className="login-page">
      <div className="login-card">
        <h1>{t("site.login.title")}</h1>
        <FormShell onSubmit={submit}>
          <FormField
            id="username"
            label={t("site.login.account")}
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            autoComplete="username"
            required
          />
          <FormField
            id="password"
            label={t("site.login.password")}
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            autoComplete="current-password"
            required
          />
          {error ? <ErrorView error={error} /> : null}
          {/* 必填门槛与「创建 Agent」同一范式：
              空必填时禁用，而不是让用户撞一次服务端 400。 */}
          <Button variant="primary" type="submit" disabled={pending || username.trim() === "" || password === ""}>
            {pending ? t("common.loading") : t("site.login.submit")}
          </Button>
          <Link to="/register">{t("site.login.to_register")}</Link>
        </FormShell>
      </div>
    </div>
  );
}
