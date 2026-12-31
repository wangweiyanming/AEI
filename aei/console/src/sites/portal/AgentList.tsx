// 我的 Agent 列表页：点卡片进入单 Agent 信息页。
import { useNavigate } from "react-router-dom";
import { EmptyState } from "../../components/EmptyState";
import { ErrorView } from "../../components/ErrorView";
import { agentLabel } from "../../lib/agentLabel";
import { t } from "../../lib/i18n";
import { useUiState } from "../../lib/uiState";

export function AgentList() {
  const ui = useUiState();
  const navigate = useNavigate();
  const scopes = ui.assets?.agent_scopes ?? [];
  const records = ui.assets?.raw_records ?? [];
  const tagCount = scopes.reduce((n, s) => n + (s.specialties?.length ?? 0), 0);

  const open = (agentId: string) => {
    ui.setCurrentAgentId(agentId);
    navigate(`/portal/agents/${encodeURIComponent(agentId)}`);
  };

  return (
    <section className="ux-page shell-page">
      <div className="shell-page-head">
        <div>
          <h1 className="ux-title">{t("portal.nav.agents")}</h1>
          <p className="ux-lede">{t("portal.list.lede")}</p>
        </div>
      </div>
      {ui.assetsError ? <ErrorView error={ui.assetsError} /> : null}
      {!ui.assets && !ui.assetsError ? <p className="ux-hint">{t("common.loading")}</p> : null}

      {ui.assets && ui.agents.length === 0 ? (
        <div className="ux-card">
          <EmptyState
            text={t("portal.center.no_agents")}
            hint={t("portal.center.no_agents_hint")}
            action={{ label: t("portal.center.create"), onClick: () => navigate("/portal/create") }}
          />
        </div>
      ) : null}

      {ui.agents.length > 0 ? (
        <>
          <div className="shell-stats">
            <div className="shell-stat">
              <div className="shell-stat-l">{t("portal.center.agent_list")}</div>
              <div className="shell-stat-v">{ui.agents.length}</div>
            </div>
            <div className="shell-stat">
              <div className="shell-stat-l">{t("portal.detail.exp_count")}</div>
              <div className="shell-stat-v">{records.length}</div>
            </div>
            <div className="shell-stat">
              <div className="shell-stat-l">{t("portal.detail.specialty")}</div>
              <div className="shell-stat-v">{tagCount}</div>
            </div>
          </div>
          <div className="ux-card shell-agent-list">
            <div className="shell-card-head">
              <h2>{t("portal.center.agent_list")}</h2>
              <span className="ux-muted">{t("portal.list.open")}</span>
            </div>
            {ui.agents.map((ag) => {
              const sc = scopes.find((s) => s.agent_id === ag.agent_id);
              return (
                <button
                  type="button"
                  className="shell-agent-card"
                  key={ag.agent_id}
                  onClick={() => open(ag.agent_id)}
                >
                  <span className="shell-agent-ico" aria-hidden="true">◈</span>
                  <span className="shell-agent-body">
                    <span className="shell-agent-name">{agentLabel(ag)}</span>
                    <span className="shell-agent-meta">
                      {t("portal.center.exp_count", { count: sc?.experience_count ?? 0 })} · {t(`portal.state.${ag.state}`)}
                    </span>
                  </span>
                  <span className="shell-agent-tags">
                    {(sc?.specialties ?? []).slice(0, 3).map((tag) => (
                      <span className="ux-chip focus" key={tag}>{tag}</span>
                    ))}
                    {ui.pinnedAgents.includes(ag.agent_id) ? (
                      <span className="ux-chip warn">{t("shell.pinned")}</span>
                    ) : null}
                    <span className="shell-agent-open">{t("portal.list.open")}</span>
                  </span>
                </button>
              );
            })}
          </div>
        </>
      ) : null}
    </section>
  );
}
