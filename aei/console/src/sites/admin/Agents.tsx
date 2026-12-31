// Agent 管理：查看已有 Agent，并把标识一键复制给停用 / 切换等操作使用。
import { useEffect, useState } from "react";
import { EmptyState } from "../../components/EmptyState";
import { ErrorView } from "../../components/ErrorView";
import { t } from "../../lib/i18n";
import { listAgents } from "../../lib/admin";
import type { AgentList, AgentRow } from "../../lib/admin";
import { formatDateTime } from "../../lib/fmt";

const STATES = [
  "draft",
  "configuring",
  "pending_tech",
  "ready",
  "active",
  "suspended",
  "retired",
  "discarded",
] as const;

export function AdminAgents() {
  const [data, setData] = useState<AgentList | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [keyword, setKeyword] = useState("");
  const [state, setState] = useState("");
  const [hideTerminal, setHideTerminal] = useState(true);
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState<string | null>(null);

  const load = () => {
    setBusy(true);
    setError(null);
    listAgents({
      states: state === "" ? [] : [state],
      keyword: keyword.trim(),
      excludeTerminal: hideTerminal,
    })
      .then(setData)
      .catch(setError)
      .finally(() => setBusy(false));
  };

  useEffect(load, []);

  const statePill = (s: string) => {
    switch (s) {
      case "active":
        return "ok";
      case "suspended":
        return "warn";
      case "retired":
      case "discarded":
        return "muted";
      default:
        return "brand";
    }
  };
  const stateLabel = (s: string) => {
    const key = `admin.agents.state.${s}`;
    return t(key) === "—" ? s : t(key);
  };
  const copyId = (id: string) => {
    void navigator.clipboard?.writeText(id).then(() => {
      setCopied(id);
      window.setTimeout(() => setCopied((cur) => (cur === id ? null : cur)), 2000);
    });
  };

  return (
    <section>
      <div className="admin-page-head">
        <div>
          <h1>{t("admin.nav.agents")}</h1>
          <p>{t("admin.agents.intro")}</p>
        </div>
      </div>

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.agents.title")}</h2>
            <p>{t("admin.agents.hint")}</p>
          </div>
        </div>

        <div className="admin-toolbar" style={{ marginBottom: 16 }}>
          <div className="admin-field">
            <label htmlFor="ad-agent-keyword">{t("admin.agents.keyword")}</label>
            <input
              id="ad-agent-keyword"
              className="admin-input"
              type="search"
              value={keyword}
              placeholder={t("admin.agents.keyword_hint")}
              onChange={(e) => setKeyword(e.target.value)}
              disabled={busy}
            />
          </div>
          <div className="admin-field">
            <label htmlFor="ad-agent-state">{t("admin.agents.col_state")}</label>
            <select
              id="ad-agent-state"
              className="admin-select"
              value={state}
              onChange={(e) => setState(e.target.value)}
              disabled={busy}
            >
              <option value="">{t("admin.agents.state_any")}</option>
              {STATES.map((s) => (
                <option key={s} value={s}>
                  {stateLabel(s)}
                </option>
              ))}
            </select>
          </div>
          <label className="admin-toggle">
            <input
              type="checkbox"
              checked={hideTerminal}
              onChange={(e) => setHideTerminal(e.target.checked)}
              disabled={busy}
            />
            {t("admin.agents.hide_terminal")}
          </label>
          <button type="button" className="admin-btn" onClick={load} disabled={busy}>
            {busy ? t("common.loading") : t("admin.agents.refresh")}
          </button>
        </div>

        {error !== null ? <ErrorView error={error} /> : null}

        {data === null ? (
          <p className="admin-empty">{t("common.loading")}</p>
        ) : data.items.length === 0 ? (
          <EmptyState text={t("admin.agents.empty")} hint={t("admin.agents.empty_hint")} />
        ) : (
          <>
            <p className="admin-inline-note" style={{ marginBottom: 12 }}>
              {t("admin.agents.scope", {
                tenant: data.tenant_id,
                count: String(data.items.length),
                limit: String(data.limit),
              })}
            </p>
            <div className="admin-table-wrap">
              <table className="admin-table">
                <thead>
                  <tr>
                    <th scope="col">{t("admin.agents.col_name")}</th>
                    <th scope="col">{t("admin.agents.col_state")}</th>
                    <th scope="col">{t("admin.agents.col_version")}</th>
                    <th scope="col">{t("admin.agents.col_owner")}</th>
                    <th scope="col">{t("admin.agents.col_updated")}</th>
                    <th scope="col">{t("admin.agents.col_id")}</th>
                  </tr>
                </thead>
                <tbody>
                  {data.items.map((r: AgentRow) => (
                    <tr key={r.agent_id}>
                      <td>
                        <div className="admin-name-stack">
                          <strong>{r.named ? r.name : t("admin.agents.unnamed")}</strong>
                          {r.named ? <span className="admin-mono">{r.agent_id}</span> : null}
                        </div>
                      </td>
                      <td>
                        <span className={`admin-pill ${statePill(r.state)}`}>
                          <span className={`admin-dot ${statePill(r.state)}`} />
                          {stateLabel(r.state)}
                        </span>
                      </td>
                      <td><span className="admin-mono">v{r.version}</span></td>
                      <td><span className="admin-mono">{r.owner_id || "—"}</span></td>
                      <td>{formatDateTime(r.updated_at)}</td>
                      <td>
                        <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
                          <span className="admin-mono" title={t("admin.agents.id_hint")}>{r.agent_id}</span>
                          <button
                            type="button"
                            className="admin-btn small"
                            onClick={() => copyId(r.agent_id)}
                            title={t("admin.agents.copy_hint")}
                          >
                            {copied === r.agent_id ? t("admin.agents.copied") : t("admin.agents.copy")}
                          </button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </div>
    </section>
  );
}
