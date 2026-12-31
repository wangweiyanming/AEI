// 单个 Agent 信息页：专业范围、统计、文字/语音录入与已录入经验。
import { useMemo, useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { Button } from "../../components/Button";
import { EmptyState } from "../../components/EmptyState";
import { ErrorView } from "../../components/ErrorView";
import { FormField, FormShell } from "../../components/FormField";
import { agentLabel } from "../../lib/agentLabel";
import { setCurrentAgent } from "../../lib/currentAgent";
import { formatDateTime } from "../../lib/fmt";
import { t } from "../../lib/i18n";
import { localRecords, useUiState } from "../../lib/uiState";
import { Experience } from "./Experience";

export function AgentDetail() {
  const { agentId } = useParams();
  const ui = useUiState();
  const navigate = useNavigate();
  const [renameOpen, setRenameOpen] = useState(false);
  const [renameDraft, setRenameDraft] = useState("");
  const [renamePending, setRenamePending] = useState(false);
  const [renameError, setRenameError] = useState<unknown>(null);

  const ag = ui.agents.find((a) => a.agent_id === agentId) ?? null;
  const scope = ui.assets?.agent_scopes?.find((s) => s.agent_id === ag?.agent_id);
  const domain = scope?.domain ?? (ag ? agentLabel(ag) : "");
  const localSummaries = localRecords();
  const ownRecords = useMemo(
    () => (ui.assets?.raw_records ?? []).filter((r) => r.domain === domain).slice(0, 8),
    [ui.assets, domain],
  );

  const submitRename = () => {
    if (!ag || renameDraft.trim() === "") {
      return;
    }
    const next = renameDraft.trim();
    setRenamePending(true);
    setRenameError(null);
    void ui.renameAgent(ag.agent_id, next)
      .then(() => {
        setRenameOpen(false);
        setRenameDraft("");
      })
      .catch(setRenameError)
      .finally(() => setRenamePending(false));
  };

  if (!ag) {
    return (
      <section className="ux-page shell-page">
        {ui.assetsError ? <ErrorView error={ui.assetsError} /> : null}
        {!ui.assets ? <p className="ux-hint">{t("common.loading")}</p> : null}
        {ui.assets ? (
          <div className="ux-card">
            <EmptyState
              text={t("portal.center.no_agents")}
              hint={t("portal.center.no_agents_hint")}
              action={{ label: t("portal.detail.back"), onClick: () => navigate("/portal/agents") }}
            />
          </div>
        ) : null}
      </section>
    );
  }

  const tags = scope?.specialties ?? [];

  return (
    <section className="ux-page shell-page">
      <div className="shell-page-head">
        <div>
          <h1 className="ux-title">{agentLabel(ag)}</h1>
          <p className="ux-lede">{t("portal.center.specialty")}</p>
        </div>
        <div className="shell-page-actions">
          <Button type="button" onClick={() => navigate("/portal/agents")}>
            {t("portal.detail.back")}
          </Button>
          <Button
            type="button"
            variant="primary"
            onClick={() => {
              ui.setCurrentAgentId(ag.agent_id);
              setCurrentAgent(ag);
              ui.startNewChat(ag.agent_id);
              navigate("/workbench");
            }}
          >
            {t("portal.detail.go_chat")}
          </Button>
        </div>
      </div>

      <div className="ux-card">
        <div className="shell-card-head">
          <div>
            <strong>{agentLabel(ag)}</strong>
            <span className="shell-muted"> · {t(`portal.state.${ag.state}`)}</span>
            {ui.pinnedAgents.includes(ag.agent_id) ? (
              <span className="ux-chip warn" style={{ marginLeft: 8 }}>{t("shell.pinned")}</span>
            ) : null}
          </div>
          {!renameOpen ? (
            <Button
              type="button"
              onClick={() => {
                setRenameDraft(ag.named ? ag.name : "");
                setRenameOpen(true);
              }}
              disabled={renamePending}
            >
              {t("portal.center.rename")}
            </Button>
          ) : null}
        </div>
        {renameOpen ? (
          <FormShell onSubmit={submitRename}>
            <FormField
              id="detail_rename"
              label={t("portal.center.rename_label")}
              description={t("portal.center.rename_hint")}
              value={renameDraft}
              onChange={(e) => setRenameDraft(e.target.value)}
            />
            {renameError ? <ErrorView error={renameError} /> : null}
            <div className="ux-actions">
              <Button variant="primary" type="submit" disabled={renamePending || renameDraft.trim() === ""}>
                {renamePending ? t("common.loading") : t("portal.center.rename_save")}
              </Button>
              <Button type="button" onClick={() => setRenameOpen(false)} disabled={renamePending}>
                {t("common.cancel")}
              </Button>
            </div>
          </FormShell>
        ) : null}
        <div className="shell-detail-tags">
          <span className="ux-specialty-label">{t("portal.detail.specialty")}</span>
          {tags.length > 0 ? (
            <div className="ux-tag-row">
              {tags.map((tag) => <span className="ux-chip focus" key={tag}>{tag}</span>)}
            </div>
          ) : (
            <p className="ux-hint">{t("portal.center.specialty_empty")}</p>
          )}
        </div>
        <div className="shell-stats">
          <div className="shell-stat">
            <div className="shell-stat-l">{t("portal.detail.exp_count")}</div>
            <div className="shell-stat-v">{scope?.experience_count ?? 0}</div>
          </div>
          <div className="shell-stat">
            <div className="shell-stat-l">{t("portal.detail.specialty")}</div>
            <div className="shell-stat-v">{tags.length}</div>
          </div>
          <div className="shell-stat">
            <div className="shell-stat-l">{t("portal.detail.state")}</div>
            <div className="shell-stat-v shell-stat-word">{t(`portal.state.${ag.state}`)}</div>
            <div className="shell-muted">{t("portal.detail.can_ask")}</div>
          </div>
        </div>
      </div>

      <div className="ux-card">
        <Experience key={ag.agent_id} agentId={ag.agent_id} domain={domain} onDone={() => void ui.reloadAssets()} />
      </div>

      <details className="ux-card">
        <summary>{t("portal.center.history", { count: scope?.experience_count ?? 0 })}</summary>
        {ownRecords.length === 0 ? (
          <p className="ux-hint">{t("portal.center.history_empty")}</p>
        ) : (
          <div className="ux-rec-list">
            {ownRecords.map((r) => {
              const hit = localSummaries.find((x) => x.id === r.id);
              const body = ui.assets?.record_contents?.[r.id] || hit?.summary || r.domain;
              return (
                <div className="ux-rec" key={r.id}>
                  <div>
                    <div className="ux-rt">{body}</div>
                    <div className="ux-rm">{formatDateTime(r.created_at)}</div>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </details>
    </section>
  );
}
