// 运行状态：把「各端口是否正常」讲成人话——先看结论，再看明细。
import { useEffect, useState } from "react";
import { ErrorView } from "../../components/ErrorView";
import { t } from "../../lib/i18n";
import { health } from "../../lib/admin";
import type { HealthReport } from "../../lib/admin";
import { formatDateTime } from "../../lib/fmt";
import { useAutoRefresh } from "../../lib/autorefresh";

interface Row {
  name: string;
  status: string;
  detail?: string;
}

const CORE = ["agents", "distiller", "records", "resolver", "tagger", "transcriber", "media"];

export function AdminHealth() {
  const [rep, setRep] = useState<HealthReport | null>(null);
  const [error, setError] = useState<unknown>(null);

  const load = () => {
    setError(null);
    health().then(setRep).catch(setError);
  };

  useEffect(load, []);
  const auto = useAutoRefresh(load);

  const pill = (s: string) => {
    switch (s) {
      case "healthy":
        return "ok";
      case "degraded":
        return "warn";
      case "down":
        return "bad";
      default:
        return "muted";
    }
  };
  const label = (s: string) => {
    switch (s) {
      case "healthy":
        return t("admin.health.state.healthy");
      case "degraded":
        return t("admin.health.state.degraded");
      case "down":
        return t("admin.health.state.down");
      case "":
        return t("admin.health.state.none");
      default:
        return s;
    }
  };
  const checkLabel = (name: string) => {
    const key = `admin.health.check.${name}`;
    return t(key) === "—" ? name : t(key);
  };

  const rows: Row[] =
    rep === null
      ? []
      : (rep.checks ?? []).map((c) => ({ name: c.name, status: c.status, detail: c.detail }));
  const coreRows = rows.filter((r) => CORE.includes(r.name));
  const otherRows = rows.filter((r) => !CORE.includes(r.name));
  const okCount = rows.filter((r) => r.status === "healthy").length;
  const warnCount = rows.filter((r) => r.status === "degraded").length;
  const badCount = rows.filter((r) => r.status === "down").length;

  const renderRows = (list: Row[]) => (
    <div className="admin-table-wrap">
      <table className="admin-table">
        <thead>
          <tr>
            <th scope="col">{t("admin.health.component")}</th>
            <th scope="col">{t("admin.health.status")}</th>
            <th scope="col">{t("admin.health.reason")}</th>
          </tr>
        </thead>
        <tbody>
          {list.map((r) => (
            <tr key={r.name}>
              <td>
                <div className="admin-name-stack">
                  <strong>{checkLabel(r.name)}</strong>
                  <span className="admin-mono">{r.name}</span>
                </div>
              </td>
              <td>
                <span className={`admin-pill ${pill(r.status)}`}>
                  <span className={`admin-dot ${pill(r.status)}`} />
                  {label(r.status)}
                </span>
              </td>
              <td>{r.detail ?? ""}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );

  return (
    <section>
      <div className="admin-page-head">
        <div>
          <h1>{t("admin.nav.health")}</h1>
          <p>{t("admin.health.intro")}</p>
        </div>
        <div className="admin-page-head-actions">
          <button type="button" className="admin-btn" onClick={load}>
            {t("admin.metrics.refresh")}
          </button>
          <label className="admin-toggle">
            <input type="checkbox" checked={auto.on} onChange={auto.toggle} />
            {t("admin.metrics.auto_refresh")}
          </label>
        </div>
      </div>

      {error ? <ErrorView error={error} /> : null}

      <div className="admin-metrics">
        <div className="admin-metric">
          <div className="admin-metric-label"><span className="admin-dot ok" />{t("admin.health.state.healthy")}</div>
          <div className="admin-metric-value">{okCount}</div>
          <div className="admin-metric-sub">{t("admin.health.summary_ok")}</div>
        </div>
        <div className="admin-metric">
          <div className="admin-metric-label"><span className="admin-dot warn" />{t("admin.health.state.degraded")}</div>
          <div className="admin-metric-value">{warnCount}</div>
          <div className="admin-metric-sub">{t("admin.health.summary_warn")}</div>
        </div>
        <div className="admin-metric">
          <div className="admin-metric-label"><span className="admin-dot bad" />{t("admin.health.state.down")}</div>
          <div className="admin-metric-value">{badCount}</div>
          <div className="admin-metric-sub">{t("admin.health.summary_bad")}</div>
        </div>
      </div>

      {warnCount > 0 ? <div className="admin-callout info">{t("admin.health.degraded_hint")}</div> : null}

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.health.core_title")}</h2>
            <p>{t("admin.health.core_hint")}</p>
          </div>
        </div>
        {rep === null && error === null ? (
          <p className="admin-empty">{t("common.loading")}</p>
        ) : coreRows.length === 0 ? (
          <p className="admin-empty">{t("admin.health.empty")}</p>
        ) : (
          renderRows(coreRows)
        )}
      </div>

      {otherRows.length > 0 ? (
        <div className="admin-card">
          <div className="admin-card-head">
            <div>
              <h2>{t("admin.health.other_title")}</h2>
              <p>{t("admin.health.other_hint")}</p>
            </div>
          </div>
          {renderRows(otherRows)}
        </div>
      ) : null}

      {rep ? (
        <p className="admin-inline-note">
          {t("admin.metrics.collected_at")}：{formatDateTime(rep.checked_at)}
          {auto.on && auto.tickedAt !== null
            ? ` · ${t("admin.metrics.auto_refresh_at", { at: formatDateTime(auto.tickedAt) })}`
            : ""}
        </p>
      ) : null}
    </section>
  );
}
