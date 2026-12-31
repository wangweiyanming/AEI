// 数据存储：默认开箱即用，外部库 / 缓存 / 对象存储收进「高级设置」按需展开。
// 口令与 DSN 只进不出；写盘后需重启生效；六个切换动作全部两步确认。
import { useEffect, useRef, useState } from "react";
import { ErrorView } from "../../components/ErrorView";
import { t } from "../../lib/i18n";
import { createGate } from "../../lib/gate";
import {
  listStorage,
  storageAct,
  storageConfirmToken,
  storageTest,
} from "../../lib/admin";
import type {
  StorageConfirmGrant,
  StorageActResult,
  StorageOp,
  StorageS3Input,
  StorageSlotView,
  StorageTestResult,
  StorageView,
} from "../../lib/admin";
import { newKey } from "../../lib/portal";
import { formatDateTime, formatTimeOfDay } from "../../lib/fmt";

interface Pending {
  op: StorageOp;
  postgres?: { dsn: string };
  redis?: { addr: string; username?: string; password?: string };
  s3?: StorageS3Input;
}

export function AdminStorage() {
  const [view, setView] = useState<StorageView | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [pending, setPending] = useState(false);
  const [receipt, setReceipt] = useState<StorageActResult | null>(null);
  const [danger, setDanger] = useState<Pending | null>(null);
  const [grant, setGrant] = useState<StorageConfirmGrant | null>(null);

  const [pg, setPG] = useState({ dsn: "" });
  const [redis, setRedis] = useState({ addr: "", password: "" });
  const [s3, setS3] = useState({
    endpoint: "", region: "", pathStyle: false, accessKey: "", secretKey: "",
  });
  const [reason, setReason] = useState("");
  const [test, setTest] = useState<StorageTestResult | null>(null);

  const reload = () => {
    setPending(true);
    listStorage()
      .then((v) => { setView(v); setError(null); })
      .catch(setError)
      .finally(() => setPending(false));
  };

  useEffect(reload, []);

  const reasonReady = reason.trim() !== "";
  const slotOf = (name: StorageSlotView["slot"]) => view?.slots.find((s) => s.slot === name);
  const locked = (name: StorageSlotView["slot"]) => slotOf(name)?.env_locked ?? false;

  const runTest = (req: Parameters<typeof storageTest>[0]) => {
    setError(null);
    storageTest(req).then((r) => { setTest(r); reload(); }).catch(setError);
  };

  const askToken = (p: Pending) => {
    setError(null);
    setTest(null);
    storageConfirmToken(p)
      .then((g) => { setGrant(g); setDanger(p); })
      .catch(setError);
  };

  const gate = useRef(createGate());

  const run = (p: Pending) => {
    void gate.current.run(async () => {
      setPending(true);
      setError(null);
      try {
        const r = await storageAct({
          ...p, confirm_token: grant?.token, reason: reason.trim(), idempotency_key: newKey(),
        });
        setReceipt(r);
        setGrant(null);
        setDanger(null);
        reload();
      } catch (e) {
        setError(e);
      } finally {
        setPending(false);
      }
    });
  };

  const slotLabel = (s: string) => {
    const key = `admin.storage.slot_label.${s}`;
    return t(key) === "—" ? s : t(key);
  };
  const slotStatus = (s: StorageSlotView) => {
    if (s.env_locked) return <span className="admin-pill warn">{t("admin.storage.env_locked")}</span>;
    if (s.pending) return <span className="admin-pill warn">{t("admin.storage.pending")}</span>;
    return <span className="admin-pill ok">{t("admin.health.state.healthy")}</span>;
  };

  const s3Input = (): StorageS3Input => ({
    endpoint: s3.endpoint.trim(),
    region: s3.region.trim() || undefined,
    path_style: s3.pathStyle || undefined,
    access_key: s3.accessKey || undefined,
    secret_key: s3.secretKey || undefined,
  });

  const slotTest = (slot: "postgres" | "redis" | "s3") =>
    test && test.slot === slot ? (
      <div className={`admin-callout ${test.ok ? "ok" : "bad"}`}>
        {test.ok ? t("admin.storage.test_ok", { slot }) : t("admin.storage.test_fail", { slot })}
        <div style={{ marginTop: 4 }}>{test.detail}</div>
      </div>
    ) : null;

  const f = view?.file;
  const dangerSummary = danger
    ? danger.postgres?.dsn || danger.redis?.addr || danger.s3?.endpoint || danger.op
    : "";

  return (
    <section>
      <div className="admin-page-head">
        <div>
          <h1>{t("admin.nav.storage")}</h1>
          <p>{t("admin.storage.intro")}</p>
        </div>
      </div>

      {error ? <ErrorView error={error} /> : null}

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.storage.slots_title")}</h2>
            <p>{t("admin.storage.slots_hint")}</p>
          </div>
        </div>

        {f ? (
          <p className="admin-inline-note" style={{ marginBottom: 12 }}>
            <span className="admin-mono">{f.path}</span>
            {f.exists ? "" : ` — ${t("admin.storage.no_file")}`}
          </p>
        ) : null}

        {f?.problems && f.problems.length > 0 ? (
          <div className="admin-callout bad">
            <strong>{t("admin.storage.problems_title")}</strong>
            <ul style={{ margin: "6px 0 0", paddingLeft: 18 }}>
              {f.problems.map((p, i) => <li key={i}>{p}</li>)}
            </ul>
          </div>
        ) : (
          <div className="admin-callout ok">{t("admin.storage.problems_ok")}</div>
        )}

        <div className="admin-table-wrap" style={{ marginTop: 14 }}>
          <table className="admin-table">
            <thead>
              <tr>
                <th scope="col">{t("admin.storage.slot")}</th>
                <th scope="col">{t("admin.storage.impl")}</th>
                <th scope="col">{t("admin.storage.hint")}</th>
                <th scope="col">{t("admin.storage.from")}</th>
                <th scope="col">{t("admin.storage.slot_status")}</th>
              </tr>
            </thead>
            <tbody>
              {(view?.slots ?? []).map((s) => (
                <tr key={s.slot}>
                  <td><strong>{slotLabel(s.slot)}</strong></td>
                  <td><span className="admin-mono">{s.impl}</span></td>
                  <td><span className="admin-mono">{s.hint}</span></td>
                  <td>{s.from}</td>
                  <td>{slotStatus(s)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </div>

      {receipt ? (
        <div className="admin-card">
          <div className="admin-callout ok">
            {t("admin.storage.result", { op: receipt.op, at: formatDateTime(receipt.at) })}
            {receipt.message ? <div style={{ marginTop: 4 }}>{receipt.message}</div> : null}
            {receipt.admin_secret ? (
              <div style={{ marginTop: 8 }}>
                {t("admin.storage.admin_secret_notice")}
                <div className="admin-mono" style={{ marginTop: 4 }}>{receipt.admin_secret}</div>
              </div>
            ) : null}
            {receipt.restart_required ? <div style={{ marginTop: 6 }}>{t("admin.cfg.restart")}</div> : null}
            {receipt.op.endsWith("_rm") ? <div style={{ marginTop: 6 }}>{t("admin.storage.rm_note")}</div> : null}
          </div>
        </div>
      ) : null}

      {danger ? (
        <div className="admin-card">
          <div className="admin-card-head">
            <div>
              <h2>{t("admin.storage.confirm_title")}</h2>
              <p>{t("admin.storage.danger_target", { op: danger.op, target: dangerSummary })}</p>
            </div>
          </div>
          {grant ? (
            <>
              <div className="admin-callout warn">
                {t("admin.storage.token_granted", { at: formatTimeOfDay(grant.expires_at) })}
              </div>
              <div style={{ display: "flex", gap: 8, marginTop: 12 }}>
                <button
                  type="button"
                  className="admin-btn danger"
                  disabled={pending || !reasonReady}
                  onClick={() => run(danger)}
                >
                  {t("admin.storage.confirm_exec")}
                </button>
                <button type="button" className="admin-btn" onClick={() => { setDanger(null); setGrant(null); }}>
                  {t("common.cancel")}
                </button>
              </div>
            </>
          ) : (
            <p className="admin-empty">{t("common.loading")}</p>
          )}
        </div>
      ) : null}

      <div className="admin-card">
        <div className="admin-card-head">
          <div>
            <h2>{t("admin.storage.advanced_title")}</h2>
            <p>{t("admin.storage.advanced_hint")}</p>
          </div>
        </div>
        <div className="admin-field" style={{ maxWidth: 560 }}>
          <label htmlFor="ad-storage-reason">{t("admin.cfg.reason")}</label>
          <input
            id="ad-storage-reason"
            className="admin-input"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder={t("admin.services.reason_placeholder")}
          />
          <span className="admin-field-hint">{t("admin.cfg.reason_hint")}</span>
        </div>

        {/* ---- 关系库 ---- */}
        <details className="admin-details">
          <summary>{t("admin.storage.pg_title")}</summary>
          <div className="admin-details-body">
            {f?.postgres ? (
              <p className="admin-inline-note">
                <span className="admin-mono">{f.postgres.dsn_hint}</span>
                {f.postgres.has_inline_cred ? ` — ${t("admin.storage.pg_inline_cred")}` : ""}
              </p>
            ) : null}
            {locked("rdbms") ? (
              <div className="admin-callout warn">{t("admin.storage.locked_notice")}</div>
            ) : (
              <>
                <div className="admin-field">
                  <label htmlFor="pg-dsn">{t("admin.storage.pg_dsn")}</label>
                  <input
                    id="pg-dsn"
                    className="admin-input"
                    value={pg.dsn}
                    placeholder="postgres://user:pass@host:5432/aei?sslmode=disable"
                    onChange={(e) => setPG({ ...pg, dsn: e.target.value })}
                  />
                </div>
                <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
                  <button
                    type="button"
                    className="admin-btn"
                    disabled={pending || !pg.dsn.trim()}
                    onClick={() => runTest({ postgres: { dsn: pg.dsn.trim() } })}
                  >
                    {t("admin.storage.test")}
                  </button>
                  <button
                    type="button"
                    className="admin-btn primary"
                    disabled={pending || !reasonReady || !pg.dsn.trim()}
                    onClick={() => askToken({ op: "storage.pg_set", postgres: { dsn: pg.dsn.trim() } })}
                  >
                    {t("admin.storage.pg_set")}
                  </button>
                  {f?.postgres ? (
                    <button
                      type="button"
                      className="admin-btn danger"
                      disabled={pending || !reasonReady}
                      onClick={() => askToken({ op: "storage.pg_rm" })}
                    >
                      {t("admin.storage.pg_rm")}
                    </button>
                  ) : null}
                </div>
                {slotTest("postgres")}
              </>
            )}
          </div>
        </details>

        {/* ---- 缓存与队列 ---- */}
        <details className="admin-details">
          <summary>{t("admin.storage.redis_title")}</summary>
          <div className="admin-details-body">
            {f?.redis ? (
              <p className="admin-inline-note">
                <span className="admin-mono">{f.redis.addr}</span>
                {f.redis.password_set || f.redis.username_set ? ` — ${t("admin.storage.redis_key_set")}` : ""}
              </p>
            ) : null}
            {locked("cache") ? (
              <div className="admin-callout warn">{t("admin.storage.locked_notice")}</div>
            ) : (
              <>
                <div className="admin-grid-2">
                  <div className="admin-field">
                    <label htmlFor="redis-addr">{t("admin.storage.redis_addr")}</label>
                    <input
                      id="redis-addr"
                      className="admin-input"
                      value={redis.addr}
                      placeholder="127.0.0.1:6379"
                      onChange={(e) => setRedis({ ...redis, addr: e.target.value })}
                    />
                  </div>
                  <div className="admin-field">
                    <label htmlFor="redis-password">{t("admin.storage.redis_password")}</label>
                    <input
                      id="redis-password"
                      className="admin-input"
                      type="password"
                      autoComplete="new-password"
                      value={redis.password}
                      onChange={(e) => setRedis({ ...redis, password: e.target.value })}
                    />
                  </div>
                </div>
                <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
                  <button
                    type="button"
                    className="admin-btn"
                    disabled={pending || !redis.addr.trim()}
                    onClick={() =>
                      runTest({ redis: { addr: redis.addr.trim(), password: redis.password.trim() || undefined } })
                    }
                  >
                    {t("admin.storage.test")}
                  </button>
                  <button
                    type="button"
                    className="admin-btn primary"
                    disabled={pending || !reasonReady || !redis.addr.trim()}
                    onClick={() =>
                      askToken({
                        op: "storage.redis_set",
                        redis: { addr: redis.addr.trim(), password: redis.password.trim() || undefined },
                      })
                    }
                  >
                    {t("admin.storage.redis_set")}
                  </button>
                  {f?.redis ? (
                    <button
                      type="button"
                      className="admin-btn danger"
                      disabled={pending || !reasonReady}
                      onClick={() => askToken({ op: "storage.redis_rm" })}
                    >
                      {t("admin.storage.redis_rm")}
                    </button>
                  ) : null}
                </div>
                {slotTest("redis")}
              </>
            )}
          </div>
        </details>

        {/* ---- 对象存储 ---- */}
        <details className="admin-details">
          <summary>{t("admin.storage.s3_title")}</summary>
          <div className="admin-details-body">
            {f?.s3 ? (
              <p className="admin-inline-note">
                <span className="admin-mono">{f.s3.endpoint}</span>
                {f.s3.access_key_set || f.s3.secret_key_set ? ` — ${t("admin.storage.s3_key_set")}` : ""}
              </p>
            ) : null}
            {locked("object") ? (
              <div className="admin-callout warn">{t("admin.storage.locked_notice")}</div>
            ) : (
              <>
                <div className="admin-grid-2">
                  <div className="admin-field">
                    <label htmlFor="s3-endpoint">{t("admin.storage.s3_endpoint")}</label>
                    <input
                      id="s3-endpoint"
                      className="admin-input"
                      value={s3.endpoint}
                      placeholder="https://minio.internal:9000"
                      onChange={(e) => setS3({ ...s3, endpoint: e.target.value })}
                    />
                  </div>
                  <div className="admin-field">
                    <label htmlFor="s3-region">{t("admin.storage.s3_region")}</label>
                    <input
                      id="s3-region"
                      className="admin-input"
                      value={s3.region}
                      placeholder="us-east-1"
                      onChange={(e) => setS3({ ...s3, region: e.target.value })}
                    />
                  </div>
                  <div className="admin-field">
                    <label htmlFor="s3-access">{t("admin.storage.s3_access_key")}</label>
                    <input
                      id="s3-access"
                      className="admin-input"
                      value={s3.accessKey}
                      onChange={(e) => setS3({ ...s3, accessKey: e.target.value })}
                    />
                  </div>
                  <div className="admin-field">
                    <label htmlFor="s3-secret">{t("admin.storage.s3_secret_key")}</label>
                    <input
                      id="s3-secret"
                      className="admin-input"
                      type="password"
                      autoComplete="new-password"
                      value={s3.secretKey}
                      onChange={(e) => setS3({ ...s3, secretKey: e.target.value })}
                    />
                  </div>
                </div>
                <label className="admin-toggle" style={{ paddingBottom: 0 }}>
                  <input
                    type="checkbox"
                    checked={s3.pathStyle}
                    onChange={(e) => setS3({ ...s3, pathStyle: e.target.checked })}
                  />
                  {t("admin.storage.s3_path_style")}
                </label>
                <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
                  <button
                    type="button"
                    className="admin-btn"
                    disabled={pending || !s3.endpoint.trim()}
                    onClick={() => runTest({ s3: s3Input() })}
                  >
                    {t("admin.storage.test")}
                  </button>
                  <button
                    type="button"
                    className="admin-btn primary"
                    disabled={pending || !reasonReady || !s3.endpoint.trim()}
                    onClick={() => askToken({ op: "storage.s3_set", s3: s3Input() })}
                  >
                    {t("admin.storage.s3_set")}
                  </button>
                  {f?.s3 ? (
                    <button
                      type="button"
                      className="admin-btn danger"
                      disabled={pending || !reasonReady}
                      onClick={() => askToken({ op: "storage.s3_rm" })}
                    >
                      {t("admin.storage.s3_rm")}
                    </button>
                  ) : null}
                </div>
                {slotTest("s3")}
              </>
            )}
          </div>
        </details>
      </div>
    </section>
  );
}
