// 创建入口：对话式创建（Lite 三槽：scenario / materials / output）。
//
// 这个页面不做装配判定：不算「还缺几项」、不告诉后端在答第几槽、不预填配置。
// 槽位形态完全由后端返回决定：question 在就继续问，preview 在就出确认。
// 「起名」本身是对话里的一轮：开始创建后，系统先问名字，人用一句话回答
// （也可以先不命名），随后才进入 C14 的三问；预览阶段仍可改一次名字。
// 名字随 commit 一起交给站点，由 C31 唯一判重与落盘。
import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { Button } from "../../components/Button";
import { ErrorView } from "../../components/ErrorView";
import { FormField, FormShell } from "../../components/FormField";
import { TextArea } from "../../components/TextArea";
import { ANSWER_TIMEOUT_MS, ApiError } from "../../lib/api";
import { formatDateTime } from "../../lib/fmt";
import { agentLabel } from "../../lib/agentLabel";
import { createGate } from "../../lib/gate";
import { t } from "../../lib/i18n";
import { answerCreate, commitCreate, listAssets, rememberedRecords, startCreate } from "../../lib/portal";
import { setCurrentAgent } from "../../lib/currentAgent";
import type {
  AnswerResult,
  AssemblyPreview,
  CreatedAgent,
  Question,
  RawRecord,
  SessionRef,
} from "../../lib/portal";

const SLOW_AFTER_SECONDS = 8;
const ANSWER_LIMIT_SECONDS = Math.round(ANSWER_TIMEOUT_MS / 1000);

function isUnknownOutcome(e: unknown): boolean {
  return e instanceof ApiError && (e.code === "HTTP-0-TIMEOUT" || e.code === "HTTP-0-CANCELLED");
}

interface ChatTurn {
  role: "user" | "system";
  text: string;
}

function Dialog({ turns }: { turns: ChatTurn[] }) {
  if (turns.length === 0) {
    return null;
  }
  return (
    <div className="ux-dialog" role="log" aria-live="polite">
      {turns.map((turn, i) => (
        <div className={`ux-bubble ${turn.role}`} key={`${i}-${turn.role}`}>
          {turn.text}
        </div>
      ))}
    </div>
  );
}

function Waiting(props: { waited: number; onCancel: () => void }) {
  return (
    <div className="inline-fields">
      <span className="muted" role="status" aria-live="polite">
        {props.waited >= SLOW_AFTER_SECONDS
          ? t("portal.create.slow", { seconds: props.waited, limit: ANSWER_LIMIT_SECONDS })
          : t("portal.create.waiting", { seconds: props.waited })}
      </span>
      <Button type="button" onClick={props.onCancel}>
        {t("portal.create.cancel")}
      </Button>
    </div>
  );
}

// 完成卡的指称统一走 agentLabel（拍板⑤）：有名用名、没名用「未命名 · 创建时间」。
// 这样完成卡、下拉、问答页三处口径一致，不会出现「提示说按创建时间、卡片却说未命名」。
function outcomeLabel(created: CreatedAgent, name: string): string {
  const trimmed = name.trim();
  return agentLabel({
    agent_id: created.agent_id,
    name: trimmed,
    named: trimmed !== "" && created.name_status === "saved",
    state: created.status,
    version: created.version,
    created_at: created.created_at,
    updated_at: created.created_at,
    fingerprint: created.fingerprint,
  });
}

function NameOutcome(props: { created: CreatedAgent; name: string }) {
  if (props.created.name_status === "saved") {
    return <p>{t("portal.create.name_saved", { name: props.name.trim() })}</p>;
  }
  if (props.created.name_status === "failed") {
    return (
      <p className="notice" role="alert">
        {props.created.name_error ?? t("portal.create.name_failed")}
      </p>
    );
  }
  // 没起名：告诉用户它此刻在界面上怎么被指称，与下拉/问答页一致。
  return (
    <p className="muted">
      {t("portal.create.name_skipped", { name: outcomeLabel(props.created, props.name) })}
    </p>
  );
}

// 步骤条只读后端返回的 filled / slot：不另算一套进度。
const SLOTS = ["", "scenario", "materials", "output"] as const;
const STEP_LABELS = [
  "portal.create.step_scenario",
  "portal.create.step_materials",
  "portal.create.step_output",
  "portal.create.step_preview",
] as const;

function Stepper({ question, preview, created }: { question: Question | null; preview: AssemblyPreview | null; created: CreatedAgent | null }) {
  const now = created ? 4 : preview ? 4 : question ? Math.max(1, SLOTS.indexOf(question.slot as (typeof SLOTS)[number])) : 1;
  const filled = question?.filled ?? [];
  return (
    <div className="ux-stepper" aria-label={t("portal.create.step_preview")}>
      {STEP_LABELS.map((key, i) => {
        const n = i + 1;
        const state = created ? "done" : n < now || (question && filled.includes(SLOTS[n])) ? "done" : n === now ? "now" : "";
        return (
          <div className="ux-step-wrap" key={key}>
            <div className={`ux-step ${state}`}>
              <span className="ux-n">{state === "done" ? "✓" : String(n)}</span>
              {t(key)}
            </div>
            {n < STEP_LABELS.length ? <span className="ux-line" /> : null}
          </div>
        );
      })}
    </div>
  );
}

function MaterialPicker({
  records,
  onPick,
}: {
  records: RawRecord[];
  onPick: (text: string) => void;
}) {
  const remembered = rememberedRecords();
  const summaryOf = (r: RawRecord) => {
    const hit = remembered.find((x) => x.id === r.id);
    // 没有本机摘要时不再拿 domain 顶上，否则卡片会显示「领域 / 领域 · 时间」。
    return hit?.summary && hit.summary !== "" ? hit.summary : t("portal.create.material_no_summary");
  };
  if (records.length === 0) {
    return <p className="ux-hint">{t("portal.create.material_empty")}</p>;
  }
  return (
    <div>
      <p className="ux-hint">{t("portal.create.material_hint")}</p>
      {records.map((r) => (
        <button
          type="button"
          className="ux-pick"
          key={r.id}
          onClick={() =>
            onPick(
              t("portal.create.material_answer", {
                domain: r.domain,
                summary: summaryOf(r),
                time: formatDateTime(r.created_at),
              }),
            )
          }
        >
          <span className="ux-fic">📚</span>
          <span>
            <span className="ux-name">{r.domain}</span> / {summaryOf(r)}
            <span className="ux-desc"> · {formatDateTime(r.created_at)}</span>
          </span>
          <span className="ux-chip ok">{t("portal.create.material_link")}</span>
        </button>
      ))}
    </div>
  );
}

type Op = "start" | "answer" | "commit";

export function CreateAgent() {
  const navigate = useNavigate();
  const [intent, setIntent] = useState("");
  const [session, setSession] = useState<SessionRef | null>(null);
  const [question, setQuestion] = useState<Question | null>(null);
  const [preview, setPreview] = useState<AssemblyPreview | null>(null);
  const [created, setCreated] = useState<CreatedAgent | null>(null);
  const [turns, setTurns] = useState<ChatTurn[]>([]);
  const [naming, setNaming] = useState(false);
  const [namingFromPreview, setNamingFromPreview] = useState(false);
  const [nameDraft, setNameDraft] = useState("");
  const [name, setName] = useState("");
  const [utterance, setUtterance] = useState("");
  const [error, setError] = useState<unknown>(null);
  const [pending, setPending] = useState(false);
  const [waited, setWaited] = useState(0);
  const [lastOp, setLastOp] = useState<Op | null>(null);
  const [ackUnknown, setAckUnknown] = useState(false);
  const [records, setRecords] = useState<RawRecord[]>([]);
  const gate = useRef(createGate());
  const ctl = useRef<AbortController | null>(null);

  useEffect(() => {
    void listAssets()
      .then((a) => setRecords(a.raw_records ?? []))
      .catch(() => setRecords([]));
  }, []);

  useEffect(() => {
    if (!pending) {
      setWaited(0);
      return;
    }
    const started = Date.now();
    setWaited(0);
    const id = setInterval(() => setWaited(Math.floor((Date.now() - started) / 1000)), 1000);
    return () => clearInterval(id);
  }, [pending]);

  const act = (op: Op, fn: (signal: AbortSignal) => Promise<void>) =>
    gate.current.run(async () => {
      const c = new AbortController();
      ctl.current = c;
      setLastOp(op);
      setPending(true);
      setError(null);
      try {
        await fn(c.signal);
      } catch (e) {
        setError(e);
      } finally {
        ctl.current = null;
        setPending(false);
      }
    });

  const cancel = () => {
    ctl.current?.abort();
  };

  const say = (role: ChatTurn["role"], text: string) => {
    setTurns((prev) => [...prev, { role, text }]);
  };

  // apply 把一轮回答的结果接进对话：下一问还是预览，都让系统接着说一句。
  const apply = (res: AnswerResult) => {
    setQuestion(res.question ?? null);
    setPreview(res.preview ?? null);
    setUtterance("");
    setAckUnknown(false);
    if (res.question) {
      say("system", res.question.text);
    } else if (res.preview) {
      say("system", t("portal.create.preview_human"));
    }
  };

  // start 开一段对话，并把「给它起个名字」作为对话的第一轮提问。
  const start = () =>
    act("start", async (signal) => {
      const ref = await startCreate(intent, signal);
      const said = intent.trim();
      setSession(ref);
      setQuestion(ref.question ?? null);
      setTurns([]);
      say("user", said);
      say("system", t("portal.create.name_prompt"));
      setNameDraft("");
      setName("");
      setNaming(true);
      setNamingFromPreview(false);
      setAckUnknown(false);
    });

  // submitName 结束命名这一轮（给出名字或点「先不命名」），再接回创建对话。
  const submitName = (skip: boolean) => {
    const chosen = skip ? "" : nameDraft.trim();
    say("user", chosen || t("portal.create.name_skip"));
    setName(chosen);
    setNameDraft("");
    setNaming(false);
    setError(null);
    if (chosen) {
      say("system", t("portal.create.name_ack", { name: chosen }));
    }
    if (!namingFromPreview && question) {
      say("system", question.text);
    }
  };

  // editName 在预览确认前重新开一轮命名对话，改的是同一份待提交的名字。
  const editName = () => {
    setNameDraft(name);
    setNaming(true);
    setNamingFromPreview(true);
    setError(null);
    say("system", t("portal.create.name_prompt"));
  };

  const send = (text: string) => {
    if (!session) {
      return;
    }
    say("user", text);
    void act("answer", async (signal) => {
      apply(await answerCreate(session.session_id, { utterance: text }, signal));
    });
  };

  const commit = () => {
    if (!session) {
      return;
    }
    void act("commit", async (signal) => {
      const inst = await commitCreate(session.session_id, name, signal);
      setCreated(inst);
      setPreview(null);
      setQuestion(null);
      // 拍板①：建好助手即设为「当前助手」，之后录经验/提炼都归到它名下。
      setCurrentAgent({
        agent_id: inst.agent_id,
        name: name.trim(),
        named: name.trim() !== "" && inst.name_status === "saved",
        state: inst.status,
        version: inst.version,
        created_at: inst.created_at,
        updated_at: inst.created_at,
        fingerprint: inst.fingerprint,
      });
    });
  };

  const restart = () => {
    setIntent("");
    setSession(null);
    setQuestion(null);
    setPreview(null);
    setCreated(null);
    setTurns([]);
    setNaming(false);
    setNamingFromPreview(false);
    setNameDraft("");
    setName("");
    setUtterance("");
    setError(null);
    setAckUnknown(false);
    setLastOp(null);
  };

  const unknownAnswer = !ackUnknown && lastOp === "answer" && isUnknownOutcome(error);
  const waiting = pending ? <Waiting waited={waited} onCancel={cancel} /> : null;

  return (
    <section className="ux-page">
      <p className="ux-kicker">{t("portal.create.kicker")}</p>
      <h1 className="ux-title">{t("portal.nav.create")}</h1>
      <p className="ux-lede">{t("portal.create.lede")}</p>

      <div className="ux-card">
        <Stepper question={question} preview={preview} created={created} />

        {!session ? (
          <FormShell onSubmit={start}>
            <TextArea
              id="intent"
              label={t("portal.create.intent")}
              description={t("portal.create.intent_hint")}
              value={intent}
              rows={4}
              onChange={(e) => setIntent(e.target.value)}
            />
            {waiting}
            {error ? <ErrorView error={error} /> : null}
            <div className="ux-actions">
              <Button
                variant="primary"
                type="submit"
                disabled={pending || intent.trim() === ""}
                disabledReason={intent.trim() === "" ? t("portal.create.intent_hint") : undefined}
              >
                {pending ? t("common.loading") : t("portal.create.submit")}
              </Button>
            </div>
          </FormShell>
        ) : null}

        {session ? (
          <div>
            <Dialog turns={turns} />
            <p className="ux-hint">{t("portal.create.accepted_human")}</p>
            {waiting}

            {naming ? (
              <div className="ux-dialog-input">
                <FormShell onSubmit={() => submitName(false)}>
                  <FormField
                    id="create_name_chat"
                    label={t("portal.create.name_label")}
                    description={t("portal.create.name_hint")}
                    value={nameDraft}
                    onChange={(e) => setNameDraft(e.target.value)}
                  />
                  <div className="ux-actions">
                    <Button
                      variant="primary"
                      type="submit"
                      disabled={pending || nameDraft.trim() === ""}
                    >
                      {pending ? t("common.loading") : t("portal.create.name_use")}
                    </Button>
                    <Button type="button" onClick={() => submitName(true)} disabled={pending}>
                      {t("portal.create.name_skip_btn")}
                    </Button>
                  </div>
                </FormShell>
              </div>
            ) : null}

            {created ? (
              <div className="ux-status ok" role="status">
                <b>{t("portal.create.done_human", { name: outcomeLabel(created, name) })}</b>
                <NameOutcome created={created} name={name} />
                <details className="ux-details">
                  <summary>{t("common.tech_details")}</summary>
                  <code>{t("portal.create.done_tech", { agent: created.agent_id, version: created.version })}</code>
                </details>
                <div className="ux-actions">
                  <Button
                    type="button"
                    variant="primary"
                    onClick={() => navigate("/portal/agents")}
                  >
                    {t("portal.create.goto_center")}
                  </Button>
                  <Button type="button" onClick={restart}>
                    {t("portal.create.again")}
                  </Button>
                </div>
              </div>
            ) : null}

            {preview && !naming ? (
              <div>
                <h2>{t("portal.create.preview_human")}</h2>
                <ul className="ux-what">
                  <li>{t("portal.create.what_1")}</li>
                  <li>{t("portal.create.what_2")}</li>
                  <li>{t("portal.create.what_3")}</li>
                </ul>
                <p className="ux-hint">
                  {name.trim()
                    ? t("portal.create.name_chosen", { name: name.trim() })
                    : t("portal.create.name_none")}{" "}
                  <button type="button" className="ux-link" onClick={editName} disabled={pending}>
                    {t("portal.create.name_edit")}
                  </button>
                </p>
                <details className="ux-details">
                  <summary>{t("common.tech_details")}</summary>
                  <code>{t("portal.create.preview_tech", {
                    modules: preview.modules_order.join(" → "),
                    count: preview.components.length,
                  })}</code>
                </details>
                <div className="ux-actions">
                  <Button variant="primary" disabled={pending} onClick={commit}>
                    {pending ? t("common.loading") : t("portal.create.confirm")}
                  </Button>
                </div>
              </div>
            ) : null}

            {question && !naming ? (
              <div>
                <p className="ux-question">{question.text}</p>
                {question.slot ? (
                  <>
                    {question.slot === "materials" ? (
                      <MaterialPicker records={records} onPick={setUtterance} />
                    ) : null}
                    {unknownAnswer ? (
                      <>
                        <p className="notice">{t("portal.create.unknown_human")}</p>
                        <div className="inline-fields">
                          <Button
                            variant="primary"
                            onClick={() => {
                              setAckUnknown(true);
                              send(utterance);
                            }}
                            disabled={utterance.trim() === ""}
                          >
                            {t("portal.create.resend")}
                          </Button>
                          <Button onClick={() => setAckUnknown(true)}>
                            {t("portal.create.keep_answer")}
                          </Button>
                          <Button onClick={restart}>{t("portal.create.restart")}</Button>
                        </div>
                        <p className="ux-hint">{t("portal.create.restart_hint")}</p>
                      </>
                    ) : (
                      <>
                        {question.options && question.options.length ? (
                          <div className="inline-fields">
                            {question.options.map((o) => (
                              <Button key={o} onClick={() => setUtterance(o)}>
                                {o}
                              </Button>
                            ))}
                          </div>
                        ) : null}
                        <FormShell onSubmit={() => send(utterance)}>
                          <FormField
                            id="utterance"
                            label={t("portal.create.answer")}
                            value={utterance}
                            onChange={(e) => setUtterance(e.target.value)}
                          />
                          <div className="ux-actions">
                            <Button
                              variant="primary"
                              type="submit"
                              disabled={pending || utterance.trim() === ""}
                            >
                              {pending ? t("common.loading") : t("portal.create.send")}
                            </Button>
                          </div>
                        </FormShell>
                      </>
                    )}
                  </>
                ) : null}
              </div>
            ) : null}

            {!created && !naming && !preview && !question ? (
              <p className="notice">{t("portal.create.stalled")}</p>
            ) : null}

            {error ? <ErrorView error={error} /> : null}
          </div>
        ) : null}
      </div>
    </section>
  );
}
