// 对话页：中央对话流 + 输入区左下角「向哪个 Agent 提问」选择器 + 右侧知识依据。
// 回答走真实 ask / getTask 轮询；会话与消息落在本机，保证刷新后历史仍在。

import { useEffect, useRef, useState } from "react";
import { ErrorView } from "../../components/ErrorView";
import { useToast } from "../../components/Toast";
import { agentLabel } from "../../lib/agentLabel";
import { formatTimeOfDay } from "../../lib/fmt";
import { createGate } from "../../lib/gate";
import { t } from "../../lib/i18n";
import { useUiState } from "../../lib/uiState";
import { ask, getTask } from "../../lib/workbench";
import type { TaskHandle } from "../../lib/workbench";
import { useAgentPicker } from "./useAgentPicker";

const POLL_INTERVAL_MS = 2_000;
const POLL_MAX_TICKS = 150;

function isLive(state: string): boolean {
  return state === "queued" || state === "running";
}

function humanState(state: string): string {
  switch (state) {
    case "queued":
    case "running":
      return t("wbp.ask.human_thinking");
    case "succeeded":
      return t("wbp.ask.human_ready");
    case "failed":
      return t("wbp.ask.human_failed");
    case "paused":
      return t("wbp.ask.human_paused");
    case "aborted":
      return t("wbp.ask.human_aborted");
    default:
      return t("wbp.ask.human_generic");
  }
}

function uid(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `m-${Date.now().toString(16)}-${Math.random().toString(16).slice(2)}`;
}

const SUGGEST_KEYS = ["chat.suggest_1", "chat.suggest_2", "chat.suggest_3", "chat.suggest_4"] as const;

export function ChatThread() {
  const ui = useUiState();
  const toast = useToast();
  const picker = useAgentPicker("submit");
  const [question, setQuestion] = useState("");
  const [pickerOpen, setPickerOpen] = useState(false);
  const [sendError, setSendError] = useState<unknown>(null);
  const [sending, setSending] = useState(false);
  const gate = useRef(createGate());
  const pollTimer = useRef<number | null>(null);
  const runGen = useRef(0);
  const inputRef = useRef<HTMLTextAreaElement | null>(null);

  const active = ui.chats.find((c) => c.id === ui.activeChatId) ?? null;
  const agent = ui.agents.find((a) => a.agent_id === ui.currentAgentId) ?? null;
  const scope = ui.assets?.agent_scopes?.find((s) => s.agent_id === agent?.agent_id);
  const agentName = agent ? agentLabel(agent) : "";

  const stopPolling = () => {
    if (pollTimer.current !== null) {
      window.clearTimeout(pollTimer.current);
      pollTimer.current = null;
    }
  };

  useEffect(() => stopPolling, []);

  useEffect(() => {
    if (!ui.activeChatId && ui.agents.length > 0) {
      ui.startNewChat(ui.currentAgentId);
    }
  }, [ui.activeChatId, ui.currentAgentId, ui.agents.length, ui.startNewChat]);

  useEffect(() => {
    if (active && active.messages.length === 0) {
      inputRef.current?.focus();
    }
  }, [active?.id, active?.messages.length]);

  useEffect(() => {
    const close = (e: MouseEvent) => {
      const target = e.target as Element | null;
      if (pickerOpen && !target?.closest?.(".shell-agent-pick")) {
        setPickerOpen(false);
      }
    };
    document.addEventListener("click", close);
    return () => document.removeEventListener("click", close);
  }, [pickerOpen]);

  const follow = (h: TaskHandle, chatId: string, msgId: string) => {
    const gen = runGen.current;
    stopPolling();
    const write = (text: string, failed = false) => {
      if (gen === runGen.current) {
        ui.updateMessage(chatId, msgId, { text, failed });
      }
    };
    write(h.answer || humanState(h.state), h.state === "failed");
    if (!isLive(h.state)) {
      return;
    }
    let ticks = 0;
    const tick = () => {
      ticks += 1;
      if (ticks > POLL_MAX_TICKS) {
        stopPolling();
        write(t("wbp.ask.followed_out_human"), true);
        return;
      }
      getTask(h.task_id)
        .then((fresh) => {
          if (gen !== runGen.current) {
            return;
          }
          write(
            fresh.answer || (fresh.state === "failed" ? t("wbp.ask.error_human") : humanState(fresh.state)),
            fresh.state === "failed",
          );
          if (!isLive(fresh.state)) {
            stopPolling();
            return;
          }
          pollTimer.current = window.setTimeout(tick, POLL_INTERVAL_MS);
        })
        .catch(() => {
          if (gen !== runGen.current) {
            return;
          }
          stopPolling();
          write(t("wbp.ask.followed_out_human"), true);
        });
    };
    pollTimer.current = window.setTimeout(tick, POLL_INTERVAL_MS);
  };

  const submit = () => {
    const text = question.trim();
    if (text === "" || !agent) {
      return;
    }
    void gate.current.run(async () => {
      runGen.current += 1;
      stopPolling();
      setSending(true);
      setSendError(null);
      const chatId = ui.activeChatId || ui.startNewChat(agent.agent_id);
      ui.setChatAgent(chatId, agent.agent_id);
      const time = formatTimeOfDay(new Date());
      ui.appendMessage(chatId, { id: uid(), role: "user", text, time });
      const aiId = uid();
      ui.appendMessage(chatId, { id: aiId, role: "ai", text: t("wbp.ask.human_thinking"), time });
      setQuestion("");
      try {
        const res = await ask({ agent_id: agent.agent_id, question: text });
        follow(res.task, chatId, aiId);
      } catch (e) {
        ui.updateMessage(chatId, aiId, { text: t("wbp.ask.error_human"), failed: true });
        setSendError(e);
      } finally {
        setSending(false);
      }
    });
  };

  const pickAgent = (id: string) => {
    ui.setCurrentAgentId(id);
    if (ui.activeChatId) {
      ui.setChatAgent(ui.activeChatId, id);
    }
    setPickerOpen(false);
    const ag = ui.agents.find((a) => a.agent_id === id);
    if (ag) {
      toast.push("success", t("shell.toast_agent_switch", { name: agentLabel(ag) }));
    }
  };

  const messages = active?.messages ?? [];
  const isEmpty = messages.length === 0;

  return (
    <div className="shell-chat">
      <div className="shell-chat-main">
        <div className="shell-chat-top">
          <button
            type="button"
            className="shell-chat-agent"
            onClick={() => setPickerOpen((v) => !v)}
            aria-haspopup="menu"
            aria-expanded={pickerOpen}
          >
            <span className="shell-agent-ico" aria-hidden="true">◈</span>
            <span className="shell-chat-agent-body">
              <strong>{agentName || t("wbp.agent.none")}</strong>
              <span className="shell-chat-tags">
                {(scope?.specialties ?? []).slice(0, 3).map((tag) => (
                  <span className="ux-chip focus" key={tag}>{tag}</span>
                ))}
              </span>
            </span>
          </button>
          <div className="shell-chat-top-right">
            <span className="shell-ready"><i />{t("chat.ready")}</span>
            <button
              type="button"
              className="shell-pill-btn"
              onClick={() => ui.setKnowledgeOpen(!ui.knowledgeOpen)}
            >
              {t("shell.knowledge")}
            </button>
          </div>
        </div>

        <div className="shell-chat-scroll" id="chatScroll">
          <div className="shell-thread">
            {isEmpty ? (
              <div className="shell-welcome">
                <span className="shell-welcome-ico" aria-hidden="true">◈</span>
                <h2>{t("chat.empty_title", { name: agentName })}</h2>
                <p>{t("chat.empty_sub")}</p>
                <div className="shell-suggest">
                  {SUGGEST_KEYS.map((key) => (
                    <button
                      type="button"
                      className="shell-suggest-card"
                      key={key}
                      onClick={() => {
                        setQuestion(t(key));
                        inputRef.current?.focus();
                      }}
                    >
                      {t(key)}
                    </button>
                  ))}
                </div>
              </div>
            ) : (
              messages.map((m) =>
                m.role === "user" ? (
                  <div className="shell-msg user" key={m.id}>
                    <div className="shell-user-bubble">{m.text}</div>
                  </div>
                ) : (
                  <div className="shell-msg ai" key={m.id}>
                    <div className="shell-ai-head">
                      <span>{agentName}</span>
                      <span>{m.time}</span>
                    </div>
                    <div className={`shell-ai-card${m.failed ? " bad" : ""}`}>{m.text}</div>
                  </div>
                ),
              )
            )}
          </div>
        </div>

        <div className="shell-composer-wrap">
          <div className="shell-composer">
            <textarea
              id="chatInput"
              ref={inputRef}
              rows={2}
              value={question}
              placeholder={t("chat.placeholder", { name: agentName })}
              onChange={(e) => setQuestion(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !e.shiftKey) {
                  e.preventDefault();
                  submit();
                }
              }}
            />
            <div className="shell-composer-bar">
              <div className="shell-agent-pick">
                <button
                  type="button"
                  className="shell-pick-btn"
                  aria-haspopup="menu"
                  aria-expanded={pickerOpen}
                  onClick={(e) => {
                    e.stopPropagation();
                    setPickerOpen((v) => !v);
                  }}
                >
                  <span className="shell-agent-ico" aria-hidden="true">◈</span>
                  <span>{t("chat.ask_which", { name: agentName })}</span>
                </button>
                {pickerOpen ? (
                  <div className="shell-pick-menu" role="menu" aria-label={t("chat.ask_pick")}>
                    <div className="shell-pick-title">{t("chat.ask_pick")}</div>
                    {picker.options.map((opt) => (
                      <button
                        type="button"
                        key={opt.value}
                        className={`shell-pick-item${opt.value === ui.currentAgentId ? " on" : ""}`}
                        disabled={opt.disabled}
                        title={opt.reason}
                        onClick={() => pickAgent(opt.value)}
                      >
                        {opt.label}
                      </button>
                    ))}
                    {picker.error ? <ErrorView error={picker.error} /> : null}
                  </div>
                ) : null}
              </div>
              <span className="shell-composer-hint">{t("chat.hint")}</span>
              <button
                type="button"
                className="shell-send"
                disabled={sending || question.trim() === "" || !agent}
                onClick={submit}
              >
                {sending ? t("common.loading") : t("chat.send")}
              </button>
            </div>
          </div>
          {sendError ? <ErrorView error={sendError} /> : null}
          <p className="shell-disclaimer">{t("chat.disclaimer")}</p>
        </div>
      </div>

      {ui.knowledgeOpen ? (
        <aside className="shell-knowledge" aria-label={t("shell.knowledge")}>
          <div className="shell-kn-title">{t("chat.current_agent")}</div>
          <div className="shell-kn-card">
            <strong>{agentName || t("wbp.agent.none")}</strong>
            <div className="ux-tag-row">
              {(scope?.specialties ?? []).map((tag) => (
                <span className="ux-chip focus" key={tag}>{tag}</span>
              ))}
            </div>
            <div className="shell-muted">
              {scope ? t("portal.center.exp_count", { count: scope.experience_count }) : ""}
            </div>
          </div>
          <div className="shell-kn-title">{t("chat.cite_title")}</div>
          <p className="shell-kn-tip">
            {scope?.specialties?.length ? scope.specialties.join(" / ") : t("chat.cite_empty")}
          </p>
          <div className="shell-kn-title">{t("chat.tips_title")}</div>
          <ul className="shell-kn-tips">
            <li>{t("chat.tips_1")}</li>
            <li>{t("chat.tips_2")}</li>
            <li>{t("chat.tips_3")}</li>
          </ul>
        </aside>
      ) : null}
    </div>
  );
}
