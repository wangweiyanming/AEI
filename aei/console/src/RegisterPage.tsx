// 注册页。两件事必须写在界面上而不是靠用户猜：
//   1) 注册成功不发会话——必须再登录一次（注册与会话是两个动作）；
//   2) 口令长度由服务端判定（12—128），前端不复刻这条判据——
//      复刻之后两侧一旦不同，用户看到的就是「界面说可以、提交说不行」。
// 租户必填且默认 default：服务端 RegisterRequest.Validate() 对 tenant_id
// 是硬性必填，前端留空提交只会得到 USP-400——与其让用户撞一次 400，
// 不如把单机形态的默认租户直接填上（与安装器建首个管理员同口径）。
import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { Button } from "./components/Button";
import { ErrorView } from "./components/ErrorView";
import { FormField, FormShell } from "./components/FormField";
import { t } from "./lib/i18n";
import { newKey, register } from "./lib/portal";

export function RegisterPage() {
  const navigate = useNavigate();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [tenant, setTenant] = useState("default");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [done, setDone] = useState(false);

  const submit = () => {
    setPending(true);
    setError(null);
    register({
      username,
      password,
      tenant_id: tenant,
      idempotency_key: newKey(),
    })
      .then(() => setDone(true))
      .catch(setError)
      .finally(() => setPending(false));
  };

  return (
    <div className="login-page">
      <div className="login-card">
        <h1>{t("site.register.title")}</h1>
        {done ? (
          <>
            <p className="notice">{t("site.register.done")}</p>
            <Button variant="primary" onClick={() => navigate("/login", { replace: true })}>
              {t("site.login.submit")}
            </Button>
          </>
        ) : (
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
              id="tenant"
              label={t("site.register.tenant")}
              value={tenant}
              onChange={(e) => setTenant(e.target.value)}
              required
            />
            <FormField
              id="password"
              label={t("site.login.password")}
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              autoComplete="new-password"
              required
            />
            <p className="muted">{t("site.register.password_hint")}</p>
            {error ? <ErrorView error={error} /> : null}
            {/* 必填门槛与「创建 Agent」同一范式。
                口令长度仍由服务端判（见页首注释），这里只挡「空」。 */}
            <Button
              variant="primary"
              type="submit"
              disabled={pending || username.trim() === "" || tenant.trim() === "" || password === ""}
            >
              {pending ? t("common.loading") : t("site.register.submit")}
            </Button>
            <Link to="/login">{t("site.register.to_login")}</Link>
          </FormShell>
        )}
      </div>
    </div>
  );
}
