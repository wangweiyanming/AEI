// 服务连接：以「端点卡片」替代密密麻麻的表格，让人先看清配了什么、再改。
// 所有改动共用底部的变更理由 + 保存按钮，保存即生效、无需重启。
import { useCallback, useEffect, useRef, useState } from "react";
import { ErrorView } from "../../components/ErrorView";
import { t } from "../../lib/i18n";
import { createGate } from "../../lib/gate";
import { listServices, saveServicePools, testServicePool } from "../../lib/admin";
import type {
  LLMPoolEntry,
  LLMPoolView,
  ServiceTestResult,
  TranscribePoolEntry,
  TranscribePoolView,
} from "../../lib/admin";

type KeyMode = "keep" | "key" | "env";
type LLMRow = LLMPoolEntry & {
  _key: string; _saved?: boolean; _editing?: boolean; _mode?: KeyMode;
  _credential?: string; _status?: string; _detail?: string;
};
type VoiceRow = TranscribePoolEntry & {
  _key: string; _saved?: boolean; _editing?: boolean; _mode?: KeyMode;
  _credential?: string; _status?: string; _detail?: string;
};

let rowSeq = 0;
const nextKey = () => `row-${++rowSeq}`;
const modeOf = (env: string): KeyMode => (env ? "env" : "keep");

function llmToRow(v: LLMPoolView): LLMRow {
  return {
    _key: nextKey(), id: v.id, name: v.name ?? "", endpoint: v.endpoint,
    model: v.model, api_key_env: v.api_key_env ?? "", api_key: "",
    priority: v.priority, enabled: v.enabled, timeout_seconds: v.timeout_seconds,
    _saved: true, _editing: false, _mode: modeOf(v.api_key_env ?? ""),
    _credential: v.credential, _status: v.status, _detail: v.detail,
  };
}

function voiceToRow(v: TranscribePoolView): VoiceRow {
  return {
    _key: nextKey(), id: v.id, name: v.name ?? "", endpoint: v.endpoint,
    api_key_env: v.api_key_env ?? "", api_key: "",
    priority: v.priority, enabled: v.enabled, timeout_seconds: v.timeout_seconds,
    _saved: true, _editing: false, _mode: modeOf(v.api_key_env ?? ""),
    _credential: v.credential, _status: v.status, _detail: v.detail,
  };
}

export function ServicePools() {
  const [llmRows, setLLMRows] = useState<LLMRow[]>([]);
  const [voiceRows, setVoiceRows] = useState<VoiceRow[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [receipt, setReceipt] = useState<string | null>(null);
  const [probes, setProbes] = useState<Partial<Record<string, ServiceTestResult>>>({});
  const [pending, setPending] = useState(false);
  const [reason, setReason] = useState("");
  const gate = useRef(createGate());

  const reload = useCallback(() => {
    setPending(true);
    listServices()
      .then((v) => {
        setLLMRows((v.llm_pool ?? []).map(llmToRow));
        setVoiceRows((v.transcribe_pool ?? []).map(voiceToRow));
        setError(null);
      })
      .catch(setError)
      .finally(() => setPending(false));
  }, []);

  useEffect(reload, [reload]);

  const run = (fn: () => Promise<void>) =>
    void gate.current.run(async () => {
      setPending(true);
      setError(null);
      setReceipt(null);
      try {
        await fn();
      } catch (e) {
        setError(e);
      } finally {
        setPending(false);
      }
    });

  const probe = (kind: "llm" | "transcribe", id: string) =>
    run(async () => {
      const out = await testServicePool({ kind, id });
      const key = `${kind}:${id}`;
      setProbes((prev) => ({ ...prev, [key]: out }));
      const patch = { _status: out.ok ? "ok" : "down", _detail: out.detail };
      if (kind === "llm") {
        setLLMRows((prev) => prev.map((r) => (r.id === id ? { ...r, ...patch } : r)));
      } else {
        setVoiceRows((prev) => prev.map((r) => (r.id === id ? { ...r, ...patch } : r)));
      }
    });

  const save = () =>
    run(async () => {
      const out = await saveServicePools({
        llm_pool: llmRows.map((r) => {
          const mode = r._mode ?? "keep";
          return {
            id: r.id, name: r.name, endpoint: r.endpoint, model: r.model,
            api_key_env: mode === "env" ? r.api_key_env : "",
            api_key: mode === "key" ? r.api_key : "",
            priority: Number(r.priority) || 0, enabled: r.enabled,
            timeout_seconds: r.timeout_seconds ? Number(r.timeout_seconds) : undefined,
          };
        }),
        transcribe_pool: voiceRows.map((r) => {
          const mode = r._mode ?? "keep";
          return {
            id: r.id, name: r.name, endpoint: r.endpoint,
            api_key_env: mode === "env" ? r.api_key_env : "",
            api_key: mode === "key" ? r.api_key : "",
            priority: Number(r.priority) || 0, enabled: r.enabled,
            timeout_seconds: r.timeout_seconds ? Number(r.timeout_seconds) : undefined,
          };
        }),
        reason: reason.trim(),
      });
      setReceipt(out.detail || t("admin.pools.saved"));
      setReason("");
      setProbes({});
      reload();
    });

  const addLLM = () => {
    const idx = llmRows.length + 1;
    setLLMRows((prev) => [...prev, {
      _key: nextKey(), id: `llm-${idx}`, name: "", endpoint: "", model: "",
      api_key_env: "", api_key: "", priority: idx * 10, enabled: true,
      _saved: false, _editing: true, _mode: "key",
    }]);
  };

  const addVoice = () => {
    const idx = voiceRows.length + 1;
    setVoiceRows((prev) => [...prev, {
      _key: nextKey(), id: `asr-${idx}`, name: "", endpoint: "",
      api_key_env: "", api_key: "", priority: idx * 10, enabled: true,
      _saved: false, _editing: true, _mode: "keep",
    }]);
  };

  const statusPill = (status?: string) => {
    const tone = status === "ok" ? "ok" : status === "down" ? "bad" : "muted";
    return (
      <span className={`admin-pill ${tone}`}>
        <span className={`admin-dot ${tone}`} />
        {t(`admin.pools.status.${status ?? "unknown"}`)}
      </span>
    );
  };

  const probeCallout = (kind: "llm" | "transcribe", id: string) => {
    const v = probes[`${kind}:${id}`];
    if (!v || v.ok) return null;
    return <div className="admin-callout bad">{t("admin.pools.probe_fail", { detail: v.detail })}</div>;
  };

  const keyModeField = (
    mode: KeyMode | undefined,
    setMode: (m: KeyMode) => void,
    envValue: string,
    setEnv: (s: string) => void,
    keyValue: string,
    setKey: (s: string) => void,
    saved: boolean,
  ) => (
    <div className="admin-grid-2">
      <div className="admin-field">
        <label>{t("admin.pools.credential_mode")}</label>
        <select
          className="admin-select"
          value={mode ?? "keep"}
          onChange={(e) => setMode(e.target.value as KeyMode)}
        >
          {saved ? <option value="keep">{t("admin.pools.mode_keep")}</option> : null}
          <option value="key">{t("admin.pools.mode_key")}</option>
          <option value="env">{t("admin.pools.mode_env")}</option>
        </select>
        <span className="admin-field-hint">{t("admin.pools.key_hint")}</span>
      </div>
      {mode === "env" ? (
        <div className="admin-field">
          <label>{t("admin.pools.key_env")}</label>
          <input
            className="admin-input"
            value={envValue}
            onChange={(e) => setEnv(e.target.value)}
            placeholder="DEEPSEEK_API_KEY2"
          />
        </div>
      ) : mode === "key" ? (
        <div className="admin-field">
          <label>{t("admin.pools.key_new")}</label>
          <input
            className="admin-input"
            type="password"
            autoComplete="off"
            value={keyValue}
            onChange={(e) => setKey(e.target.value)}
            placeholder={t("admin.pools.key_placeholder")}
          />
        </div>
      ) : (
        <div className="admin-field">
          <label>{t("admin.pools.key_current")}</label>
          <div className="admin-callout info" style={{ marginTop: 0 }}>{t("admin.pools.key_unchanged")}</div>
        </div>
      )}
    </div>
  );

  const llmForm = (row: LLMRow) => {
    const patch = (p: Partial<LLMRow>) =>
      setLLMRows((prev) => prev.map((r) => (r._key === row._key ? { ...r, ...p } : r)));
    return (
      <div className="admin-endpoint-form">
        <div className="admin-grid-2">
          <div className="admin-field">
            <label>{t("admin.pools.name")}</label>
            <input className="admin-input" value={row.name} onChange={(e) => patch({ name: e.target.value })} />
          </div>
          <div className="admin-field">
            <label>{t("admin.pools.model")}</label>
            <input className="admin-input" value={row.model} onChange={(e) => patch({ model: e.target.value })} />
          </div>
        </div>
        <div className="admin-field">
          <label>{t("admin.pools.endpoint")}</label>
          <input className="admin-input" value={row.endpoint} onChange={(e) => patch({ endpoint: e.target.value })} />
          <span className="admin-field-hint">{t("admin.pools.llm_endpoint_hint")}</span>
        </div>
        {keyModeField(
          row._mode, (m) => patch({ _mode: m }),
          row.api_key_env ?? "", (s) => patch({ api_key_env: s }),
          row.api_key ?? "", (s) => patch({ api_key: s }),
          Boolean(row._saved),
        )}
        <div className="admin-grid-2">
          <div className="admin-field">
            <label>{t("admin.pools.priority")}</label>
            <input
              className="admin-input"
              type="number"
              value={row.priority}
              onChange={(e) => patch({ priority: Number(e.target.value) })}
            />
            <span className="admin-field-hint">{t("admin.pools.priority_hint")}</span>
          </div>
          <div className="admin-field">
            <label>{t("admin.pools.timeout")}</label>
            <input
              className="admin-input"
              type="number"
              value={row.timeout_seconds ?? ""}
              onChange={(e) => patch({ timeout_seconds: e.target.value ? Number(e.target.value) : undefined })}
            />
          </div>
        </div>
        <label className="admin-toggle" style={{ paddingBottom: 0 }}>
          <input type="checkbox" checked={row.enabled} onChange={(e) => patch({ enabled: e.target.checked })} />
          {t("admin.pools.enabled_hint")}
        </label>
        <div className="admin-endpoint-form-actions">
          <button type="button" className="admin-btn" onClick={() => patch({ _editing: false })}>
            {t("admin.pools.done")}
          </button>
        </div>
      </div>
    );
  };

  const voiceForm = (row: VoiceRow) => {
    const patch = (p: Partial<VoiceRow>) =>
      setVoiceRows((prev) => prev.map((r) => (r._key === row._key ? { ...r, ...p } : r)));
    return (
      <div className="admin-endpoint-form">
        <div className="admin-field">
          <label>{t("admin.pools.name")}</label>
          <input className="admin-input" value={row.name} onChange={(e) => patch({ name: e.target.value })} />
        </div>
        <div className="admin-field">
          <label>{t("admin.pools.endpoint")}</label>
          <input className="admin-input" value={row.endpoint} onChange={(e) => patch({ endpoint: e.target.value })} />
          <span className="admin-field-hint">{t("admin.pools.voice_hint")}</span>
        </div>
        {keyModeField(
          row._mode, (m) => patch({ _mode: m }),
          row.api_key_env ?? "", (s) => patch({ api_key_env: s }),
          row.api_key ?? "", (s) => patch({ api_key: s }),
          Boolean(row._saved),
        )}
        <div className="admin-grid-2">
          <div className="admin-field">
            <label>{t("admin.pools.priority")}</label>
            <input
              className="admin-input"
              type="number"
              value={row.priority}
              onChange={(e) => patch({ priority: Number(e.target.value) })}
            />
            <span className="admin-field-hint">{t("admin.pools.priority_hint")}</span>
          </div>
          <div className="admin-field">
            <label>{t("admin.pools.timeout")}</label>
            <input
              className="admin-input"
              type="number"
              value={row.timeout_seconds ?? ""}
              onChange={(e) => patch({ timeout_seconds: e.target.value ? Number(e.target.value) : undefined })}
            />
          </div>
        </div>
        <label className="admin-toggle" style={{ paddingBottom: 0 }}>
          <input type="checkbox" checked={row.enabled} onChange={(e) => patch({ enabled: e.target.checked })} />
          {t("admin.pools.enabled_hint")}
        </label>
        <div className="admin-endpoint-form-actions">
          <button type="button" className="admin-btn" onClick={() => patch({ _editing: false })}>
            {t("admin.pools.done")}
          </button>
        </div>
      </div>
    );
  };

  return (
    <>
      {error ? <ErrorView error={error} /> : null}
      {receipt ? <div className="admin-callout ok" style={{ marginBottom: 18 }}>{receipt}</div> : null}

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.pools.llm_title")}</h2>
            <p>{t("admin.pools.llm_hint")}</p>
          </div>
          <button type="button" className="admin-btn" onClick={addLLM} disabled={pending}>
            {t("admin.pools.add_llm")}
          </button>
        </div>
        {llmRows.length === 0 ? (
          <p className="admin-empty">{t("admin.pools.empty")}</p>
        ) : (
          <div className="admin-endpoint-list">
            {llmRows.map((row) => (
              <div key={row._key} className={`admin-endpoint${row._editing ? " editing" : ""}`}>
                <div className="admin-endpoint-top">
                  {statusPill(row._status)}
                  <span className="admin-endpoint-name">{row.name || t("admin.pools.unnamed")}</span>
                  <span className="admin-pill accent">{t("admin.pools.priority_short", { n: String(row.priority) })}</span>
                  {!row.enabled ? <span className="admin-pill muted">{t("admin.pools.disabled")}</span> : null}
                  <div className="admin-endpoint-actions">
                    <button
                      type="button"
                      className="admin-btn small"
                      disabled={pending || !row._saved}
                      onClick={() => probe("llm", row.id)}
                    >
                      {t("admin.pools.probe")}
                    </button>
                    <button
                      type="button"
                      className="admin-btn small"
                      onClick={() => setLLMRows((prev) => prev.map((r) =>
                        r._key === row._key ? { ...r, _editing: !r._editing } : r))}
                    >
                      {row._editing ? t("admin.pools.cancel_edit") : t("admin.pools.edit")}
                    </button>
                    <button
                      type="button"
                      className="admin-btn small danger"
                      disabled={pending}
                      onClick={() => setLLMRows((prev) => prev.filter((r) => r._key !== row._key))}
                    >
                      {t("admin.pools.remove")}
                    </button>
                  </div>
                </div>
                {!row._editing ? (
                  <>
                    <div className="admin-endpoint-meta">
                      <span><strong>{t("admin.pools.endpoint")}：</strong><span className="admin-mono">{row.endpoint}</span></span>
                      <span><strong>{t("admin.pools.model")}：</strong>{row.model}</span>
                      <span><strong>{t("admin.pools.key_current")}：</strong>{llmCred(row)}</span>
                    </div>
                    {probeCallout("llm", row.id)}
                  </>
                ) : (
                  llmForm(row)
                )}
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.pools.voice_title")}</h2>
            <p>{t("admin.pools.voice_hint")}</p>
          </div>
          <button type="button" className="admin-btn" onClick={addVoice} disabled={pending}>
            {t("admin.pools.add_voice")}
          </button>
        </div>
        {voiceRows.length === 0 ? (
          <p className="admin-empty">{t("admin.pools.empty")}</p>
        ) : (
          <div className="admin-endpoint-list">
            {voiceRows.map((row) => (
              <div key={row._key} className={`admin-endpoint${row._editing ? " editing" : ""}`}>
                <div className="admin-endpoint-top">
                  {statusPill(row._status)}
                  <span className="admin-endpoint-name">{row.name || t("admin.pools.unnamed")}</span>
                  <span className="admin-pill accent">{t("admin.pools.priority_short", { n: String(row.priority) })}</span>
                  {!row.enabled ? <span className="admin-pill muted">{t("admin.pools.disabled")}</span> : null}
                  <div className="admin-endpoint-actions">
                    <button
                      type="button"
                      className="admin-btn small"
                      disabled={pending || !row._saved}
                      onClick={() => probe("transcribe", row.id)}
                    >
                      {t("admin.pools.probe")}
                    </button>
                    <button
                      type="button"
                      className="admin-btn small"
                      onClick={() => setVoiceRows((prev) => prev.map((r) =>
                        r._key === row._key ? { ...r, _editing: !r._editing } : r))}
                    >
                      {row._editing ? t("admin.pools.cancel_edit") : t("admin.pools.edit")}
                    </button>
                    <button
                      type="button"
                      className="admin-btn small danger"
                      disabled={pending}
                      onClick={() => setVoiceRows((prev) => prev.filter((r) => r._key !== row._key))}
                    >
                      {t("admin.pools.remove")}
                    </button>
                  </div>
                </div>
                {!row._editing ? (
                  <>
                    <div className="admin-endpoint-meta">
                      <span><strong>{t("admin.pools.endpoint")}：</strong><span className="admin-mono">{row.endpoint}</span></span>
                      <span><strong>{t("admin.pools.key_current")}：</strong>{voiceCred(row)}</span>
                    </div>
                    {probeCallout("transcribe", row.id)}
                  </>
                ) : (
                  voiceForm(row)
                )}
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="admin-reason-bar">
        <div className="admin-field">
          <label htmlFor="ad-services-reason">{t("admin.cfg.reason")}</label>
          <input
            id="ad-services-reason"
            className="admin-input"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder={t("admin.services.reason_placeholder")}
          />
          <span className="admin-field-hint">{t("admin.services.reason_hint")}</span>
        </div>
        <button
          type="button"
          className="admin-btn primary"
          disabled={pending || !reason.trim() || (llmRows.length === 0 && voiceRows.length === 0)}
          onClick={save}
        >
          {t("admin.pools.save")}
        </button>
      </div>
    </>
  );
}

function llmCred(row: LLMRow): string {
  if (row._mode === "env" && row.api_key_env) return t("admin.pools.cred_env", { name: row.api_key_env });
  if (row._mode === "key") return row.api_key ? t("admin.pools.cred_new") : t("admin.pools.cred_none");
  if (row._credential) return row._credential;
  return row.api_key_env ? t("admin.pools.cred_env", { name: row.api_key_env }) : t("admin.pools.cred_none");
}

function voiceCred(row: VoiceRow): string {
  if (row._mode === "env" && row.api_key_env) return t("admin.pools.cred_env", { name: row.api_key_env });
  if (row._mode === "key") return row.api_key ? t("admin.pools.cred_new") : t("admin.pools.cred_public");
  if (row._credential) return row._credential;
  return row.api_key_env ? t("admin.pools.cred_env", { name: row.api_key_env }) : t("admin.pools.cred_public");
}
