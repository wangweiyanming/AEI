// 以 Agent 为中心的工作区（Lite 新口径）。
//
// 人在这里只做三件事：
//   1. 新建一个 Agent（创建对话里给它起名），或从自己创建的 Agent 里选一个 / 改名；
//   2. 在这个 Agent 名下写字或说话录经验；
//   3. 看系统根据这个 Agent 名下的经验自动标出的专业范围。
//
// 萃取、冲突排解与固化全由 AI 在录入后自动完成，人不需要逐条采纳/驳回；
// 「已录入的经验」只作只读追溯。Agent 清单、稳定归属域（domain）、
// 专业范围标签都来自服务端 ListAssets，页面不自己推导标签；
// 本机只记「上次选中的是哪一个」与输入摘要。
import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { Button } from "../../components/Button";
import { EmptyState } from "../../components/EmptyState";
import { ErrorView } from "../../components/ErrorView";
import { FormField, FormShell } from "../../components/FormField";
import { agentLabel } from "../../lib/agentLabel";
import { currentAgent, setCurrentAgent } from "../../lib/currentAgent";
import { formatDateTime } from "../../lib/fmt";
import { t } from "../../lib/i18n";
import { listAssets, rememberedRecords, updateAgent } from "../../lib/portal";
import type { AgentScope, AgentSummary, Assets } from "../../lib/portal";
import { Experience } from "./Experience";

function scopeOf(scopes: AgentScope[], agentId: string): AgentScope | undefined {
  return scopes.find((s) => s.agent_id === agentId);
}

interface RenameState {
  open: boolean;
  draft: string;
  pending: boolean;
  error: unknown;
  done: string;
}

function SpecialtyCard({
  scope,
  agent,
  rename,
  onStartRename,
  onCancelRename,
  onNameDraft,
  onSubmitRename,
}: {
  scope?: AgentScope;
  agent: AgentSummary;
  rename: RenameState;
  onStartRename: () => void;
  onCancelRename: () => void;
  onNameDraft: (v: string) => void;
  onSubmitRename: () => void;
}) {
  const tags = scope?.specialties ?? [];
  const source = scope?.specialty_source;
  return (
    <div className="ux-card ux-specialty">
      <div className="ux-specialty-head">
        <div>
          <p className="ux-kicker">{t("portal.center.selected")}</p>
          <h2>{agentLabel(agent)}</h2>
        </div>
        <div className="ux-specialty-tools">
          <span className="ux-chip ok">{t(`portal.state.${agent.state}`)}</span>
          {!rename.open ? (
            <Button type="button" onClick={onStartRename} disabled={rename.pending}>
              {t("portal.center.rename")}
            </Button>
          ) : null}
        </div>
      </div>
      {rename.done ? <p className="ux-hint">{rename.done}</p> : null}
      {rename.open ? (
        <FormShell onSubmit={onSubmitRename}>
          <FormField
            id="rename_agent"
            label={t("portal.center.rename_label")}
            description={t("portal.center.rename_hint")}
            value={rename.draft}
            onChange={(e) => onNameDraft(e.target.value)}
          />
          {rename.error ? <ErrorView error={rename.error} /> : null}
          <div className="ux-actions">
            <Button
              variant="primary"
              type="submit"
              disabled={rename.pending || rename.draft.trim() === ""}
            >
              {rename.pending ? t("common.loading") : t("portal.center.rename_save")}
            </Button>
            <Button type="button" onClick={onCancelRename} disabled={rename.pending}>
              {t("common.cancel")}
            </Button>
          </div>
        </FormShell>
      ) : null}
      <div className="ux-specialty-body">
        <span className="ux-specialty-label">{t("portal.center.specialty")}</span>
        {tags.length > 0 ? (
          <div className="ux-tag-row">
            {tags.map((tag) => (
              <span className="ux-chip focus" key={tag}>
                {tag}
              </span>
            ))}
          </div>
        ) : (
          <p className="ux-hint">{t("portal.center.specialty_empty")}</p>
        )}
      </div>
      <div className="ux-meta">
        <span>{t("portal.center.exp_count", { count: scope?.experience_count ?? 0 })}</span>
        {tags.length > 0 && (source === "llm" || source === "keyword") ? (
          <span> · {t(`portal.center.specialty_source.${source}`)}</span>
        ) : null}
      </div>
    </div>
  );
}

export function AgentCenter() {
  const navigate = useNavigate();
  const [assets, setAssets] = useState<Assets | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [agentId, setAgentId] = useState<string>(() => currentAgent()?.agent_id ?? "");
  const [rename, setRename] = useState<RenameState>({
    open: false,
    draft: "",
    pending: false,
    error: null,
    done: "",
  });

  const reload = useCallback(() => {
    setLoadError(null);
    void listAssets()
      .then(setAssets)
      .catch(setLoadError);
  }, []);

  useEffect(reload, [reload]);

  const agents = assets?.agents ?? [];
  const scopes = assets?.agent_scopes ?? [];
  const records = assets?.raw_records ?? [];
  const selected = agents.find((a) => a.agent_id === agentId) ?? agents[0] ?? null;
  const scope = selected ? scopeOf(scopes, selected.agent_id) : undefined;
  const domain = scope?.domain ?? (selected ? agentLabel(selected) : "");

  // 刷新页面后把实际选中的 Agent 同步到本机记忆，保证「上次选的」不撒谎。
  useEffect(() => {
    if (selected && currentAgent()?.agent_id !== selected.agent_id) {
      setCurrentAgent(selected);
    }
  }, [selected]);

  const selectAgent = (ag: AgentSummary) => {
    setAgentId(ag.agent_id);
    setCurrentAgent(ag);
    setRename({ open: false, draft: "", pending: false, error: null, done: "" });
  };

  const startRename = () => {
    if (!selected) {
      return;
    }
    setRename({
      open: true,
      draft: selected.named ? selected.name : "",
      pending: false,
      error: null,
      done: "",
    });
  };

  const cancelRename = () => {
    setRename((prev) => ({ ...prev, open: false, draft: "", error: null }));
  };

  const submitRename = () => {
    if (!selected) {
      return;
    }
    const next = rename.draft.trim();
    if (next === "") {
      return;
    }
    setRename((prev) => ({ ...prev, pending: true, error: null, done: "" }));
    void updateAgent(selected.agent_id, {
      name: next,
      reason: t("portal.center.rename_reason"),
    })
      .then(() => {
        setRename({
          open: false,
          draft: "",
          pending: false,
          error: null,
          done: t("portal.center.rename_done", { name: next }),
        });
        setCurrentAgent({ ...selected, name: next, named: true });
        reload();
      })
      .catch((err: unknown) => {
        setRename((prev) => ({ ...prev, pending: false, error: err }));
      });
  };

  const localSummaries = rememberedRecords();
  const ownRecords = records
    .filter((r) => r.domain === domain)
    .slice(0, 8);

  return (
    <section className="ux-page">
      <p className="ux-kicker">{t("portal.center.kicker")}</p>
      <h1 className="ux-title">{t("portal.nav.agents")}</h1>
      <p className="ux-lede">{t("portal.center.lede")}</p>

      {loadError ? <ErrorView error={loadError} /> : null}

      {assets && agents.length === 0 ? (
        <div className="ux-card">
          <EmptyState
            text={t("portal.center.no_agents")}
            hint={t("portal.center.no_agents_hint")}
            action={{
              label: t("portal.center.create"),
              onClick: () => navigate("/portal/create"),
            }}
          />
        </div>
      ) : null}

      {selected ? (
        <div className="ux-center-layout">
          <aside className="ux-card ux-agent-rail" aria-label={t("portal.center.agent_list")}>
            <div className="ux-rail-head">
              <h2>{t("portal.center.agent_list")}</h2>
              <span className="ux-chip">{agents.length}</span>
            </div>
            <div className="ux-rail-list">
              {agents.map((ag) => {
                const sc = scopeOf(scopes, ag.agent_id);
                const tags = sc?.specialties ?? [];
                return (
                  <button
                    type="button"
                    className={`ux-pick${ag.agent_id === selected.agent_id ? " sel" : ""}`}
                    key={ag.agent_id}
                    onClick={() => selectAgent(ag)}
                    aria-current={ag.agent_id === selected.agent_id ? "true" : undefined}
                  >
                    <span className="ux-fic" aria-hidden="true">
                      ◈
                    </span>
                    <span className="ux-pick-body">
                      <span className="ux-name">{agentLabel(ag)}</span>
                      <span className="ux-rail-meta">
                        {t("portal.center.exp_count", { count: sc?.experience_count ?? 0 })}
                      </span>
                      {tags.length > 0 ? (
                        <span className="ux-tag-row small">
                          {tags.slice(0, 3).map((tag) => (
                            <span className="ux-chip focus" key={tag}>
                              {tag}
                            </span>
                          ))}
                        </span>
                      ) : null}
                    </span>
                  </button>
                );
              })}
            </div>
            <div className="ux-actions">
              <Button type="button" variant="primary" onClick={() => navigate("/portal/create")}>
                {t("portal.center.create")}
              </Button>
            </div>
          </aside>

          <div className="ux-center-main">
            <SpecialtyCard
              scope={scope}
              agent={selected}
              rename={rename}
              onStartRename={startRename}
              onCancelRename={cancelRename}
              onNameDraft={(v) => setRename((prev) => ({ ...prev, draft: v }))}
              onSubmitRename={submitRename}
            />

            <div className="ux-card">
              <Experience
                key={selected.agent_id}
                agentId={selected.agent_id}
                domain={domain}
                onDone={reload}
              />
            </div>

            <details className="ux-card ux-history">
              <summary>{t("portal.center.history", { count: scope?.experience_count ?? 0 })}</summary>
              {ownRecords.length === 0 ? (
                <p className="ux-hint">{t("portal.center.history_empty")}</p>
              ) : (
                <div className="ux-rec-list">
                  {ownRecords.map((r) => {
                    const hit = localSummaries.find((x) => x.id === r.id);
                    const body = assets?.record_contents?.[r.id] || hit?.summary || r.domain;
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
          </div>
        </div>
      ) : null}
    </section>
  );
}
