// 请教：选 Agent → 提问 → 拿到任务句柄（Lite：只保留问答，无附件、无幂等键）。
//
// 目标 Agent 从 C33 的资产视图取（一次 ListAssets），不另做一份清单——
// 工作台不持有 Agent 台账，那是 C31 的。
//
// 提交后的等待：ask 返回的往往是一个还没到
// 终态的句柄（queued / running / paused）。提交完界面既不说结果在哪、
// 也不给入口，黑盒实测用户以为提交卡死、转去任务页还得重新选一遍
// Agent。这里补三件事：
//   - 防重闸换同步 gate（与全站同一形态，见 lib/gate 的注释——pending
//     是状态，挡不住同一帧里的第二次触发）；
//   - 非终态句柄就地轮询：queued / running 每 2 秒问一次 getTask，
//     到终态或 paused 停——paused 等的是外部回执，轮询问不出新状态，
//     把「为什么停」摆出来比一直转圈诚实；
//   - 非终态时在本页展示任务句柄，可刷新查看最新状态。
//
// 修了四处：
//   1. 轮询会叠请求——固定间隔的 setInterval 不管上一次还没回来，
//      后端慢时 2 秒内可以压进十几条 getTask。改成「这一次回来再排下一次」。
//   2. 跟丢（超过上限仍未终态）时什么都不说，用户看到的是最后一句话停在那里。
//      现在如实说「本地不再跟了，任务仍在服务端跑」。
//   3. 问句为空也能点提交（只判了 Agent），撞服务端 400 才报错（同族）。
//   4. 刚写完的一整段问题，切页就没了——接上未保存提醒。
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Button } from "../../components/Button";
import { ErrorView } from "../../components/ErrorView";
import { FormShell } from "../../components/FormField";
import { TextArea } from "../../components/TextArea";
import { useToast } from "../../components/Toast";
import { t } from "../../lib/i18n";
import { useDirtyGuard } from "../../lib/dirty";
import { createGate } from "../../lib/gate";
import { ask, getTask } from "../../lib/workbench";
import type { TaskHandle } from "../../lib/workbench";
import { AgentSelect } from "./AgentSelect";

// 轮询节奏：2 秒一拍、最长跟 5 分钟——与 ask 自己的 LONG 档（300s）同量级。
// 到点停下，把最后拿到的状态留在屏上：等不到终态的原因要看后端，不是这页能答的。
const POLL_INTERVAL_MS = 2_000;
const POLL_MAX_TICKS = 150;

// live 状态：还在跑（要轮询）还是已停。
function isLive(state: string): boolean {
  return state === "queued" || state === "running";
}

// 拍板④：把后端 state 翻成人话，不露原始状态词；静态键，三语齐全由门禁保证。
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

// 回答正文里把模型的轻量 Markdown 就地渲染成 React 元素，不走 innerHTML。
// 只认两类，其余一律原样当文字——模型偶尔吐 HTML 标签也不能变成可执行节点：
//   - 行首 1~6 个 # 加空格 → 小标题（<strong> 加样式，不用 h1~h6 破坏文档层级）
//   - 成对 **加粗** → <strong>；只对成对且中间不含 * 的生效，落单的 ** 留作文字。
// 逐行处理：标题只在行首认，行内的 # 当普通字（比如「C# 语言」不能被误判）。
function renderInline(part: string, keyPrefix: string): ReactNode[] {
  const pieces = part.split(/(\*\*[^*]+\*\*)/g);
  return pieces.map((piece, i) =>
    piece.length > 4 && piece.startsWith("**") && piece.endsWith("**") ? (
      <strong key={`${keyPrefix}-${i}`}>{piece.slice(2, -2)}</strong>
    ) : (
      piece
    ),
  );
}

function renderAnswer(text: string): ReactNode {
  const lines = text.split("\n");
  const out: ReactNode[] = [];
  lines.forEach((line, i) => {
    const heading = /^(#{1,6})\s+(.+)$/.exec(line);
    if (heading) {
      out.push(
        <strong className="ux-answer-h" key={`h${i}`}>
          {renderInline(heading[2], `h${i}`)}
        </strong>,
      );
    } else {
      out.push(<span key={`l${i}`}>{renderInline(line, `l${i}`)}</span>);
    }
    // split 吃掉了换行，补回文本节点，配合 .ux-answer p 的 pre-wrap 保留分段。
    if (i < lines.length - 1) {
      out.push("\n");
    }
  });
  return out;
}

export function WorkbenchAsk() {
  const [agentID, setAgentID] = useState("");
  const [question, setQuestion] = useState("");
  const [task, setTask] = useState<TaskHandle | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [pending, setPending] = useState(false);
  // followedOut 本地不再跟了（到上限/轮询失败）：界面上要说出来，
  // 否则用户以为「还在转」而实际上这一页早就停了。
  const [followedOut, setFollowedOut] = useState(false);
  const gate = useRef(createGate());
  const pollTimer = useRef<number | null>(null);
  // 代次：每次提交或换助手都 +1。在途 getTask 的回执带着发起时的代次，
  // 回来发现已过期就丢弃，避免旧任务的回答在换助手后又被写回结果区。
  const runGen = useRef(0);
  const toast = useToast();

  // 有未保存的问句时，关页/切页前提醒。
  useDirtyGuard(question.trim() !== "");

  const stopPolling = () => {
    if (pollTimer.current !== null) {
      window.clearTimeout(pollTimer.current);
      pollTimer.current = null;
    }
  };
  // 组件卸载（切页）必须停轮询：留着它，一个看不见的页面会一直问后端。
  useEffect(() => stopPolling, []);

  // follow 跟一个未终态的句柄到终态。
  //
  // 用「回来再排下一次」（setTimeout 递归）而不是固定间隔的 setInterval：
  // 后者不看上一次有没有回来，后端一慢就叠请求，叠出来的每一条都还会
  // 再叠下一次——真正压垮接口的是这个自乘效应，不是那一条慢请求。
  const follow = (h: TaskHandle) => {
    const gen = runGen.current;
    setTask(h);
    setFollowedOut(false);
    stopPolling();
    if (!isLive(h.state)) {
      return;
    }
    let ticks = 0;
    const tick = () => {
      ticks += 1;
      if (ticks > POLL_MAX_TICKS) {
        stopPolling();
        setFollowedOut(true);
        return;
      }
      getTask(h.task_id)
        .then((fresh) => {
          // 换助手/重新提交后，这一拍的回执已过期：连状态带回答一起丢掉。
          if (gen !== runGen.current) {
            return;
          }
          setTask(fresh);
          if (!isLive(fresh.state)) {
            stopPolling();
            return;
          }
          pollTimer.current = window.setTimeout(tick, POLL_INTERVAL_MS);
        })
        .catch(() => {
          // 问不到就停：把最后一次拿到的状态留在屏上，并说明已停。
          if (gen !== runGen.current) {
            return;
          }
          stopPolling();
          setFollowedOut(true);
        });
    };
    pollTimer.current = window.setTimeout(tick, POLL_INTERVAL_MS);
  };

  const submit = () => {
    void gate.current.run(async () => {
      runGen.current += 1;
      setPending(true);
      setError(null);
      try {
        const r = await ask({ agent_id: agentID, question });
        toast.push("success", t("wbp.ask.submitted_human"));
        follow(r.task);
      } catch (e) {
        setError(e);
      } finally {
        setPending(false);
      }
    });
  };

  const canSubmit = !pending && agentID !== "" && question.trim() !== "";

  // 换目标助手时把上一次的结果一起清掉（N4）：否则结果区还挂着上个助手的
  // 回答正文，用户很容易误读成新选助手的答案。同时停掉在途轮询，避免旧任务
  // 的回执晚到又把已清空的回答写回来。问句保留——没发出去的字不该替用户删。
  const changeAgent = (next: string) => {
    if (next === agentID) {
      return;
    }
    runGen.current += 1;
    stopPolling();
    setAgentID(next);
    setTask(null);
    setError(null);
    setFollowedOut(false);
  };

  return (
    <section className="ux-page">
      <h1 className="ux-title">{t("wbp.nav.ask")}</h1>
      <div className="ux-card">
      <AgentSelect value={agentID} onChange={changeAgent} />
      <FormShell onSubmit={submit}>
        <TextArea
          id="question"
          label={t("wbp.ask.question")}
          value={question}
          rows={5}
          onChange={(e) => setQuestion(e.target.value)}
        />
        {error ? <ErrorView error={error} /> : null}
        <Button
          variant="primary"
          type="submit"
          disabled={!canSubmit}
          disabledReason={
            agentID === ""
              ? t("wbp.ask.need_agent")
              : question.trim() === ""
                ? t("wbp.ask.need_question")
                : undefined
          }
        >
          {pending ? t("common.loading") : t("wbp.ask.submit")}
        </Button>
      </FormShell>

      {task ? (
        <div className={`ux-status${task.state === "failed" ? " bad" : isLive(task.state) ? " warn" : " ok"}`}>
          <p>{humanState(task.state)}</p>
          {task.answer ? (
            <div className="ux-answer">
              <b>{t("wbp.ask.answer_label")}</b>
              <p>{renderAnswer(task.answer)}</p>
            </div>
          ) : null}
          {followedOut ? <p className="muted">{t("wbp.ask.followed_out_human")}</p> : null}
          {task.error ? <p className="muted">{t("wbp.ask.error_human")}</p> : null}
          <details className="ux-details">
            <summary>{t("common.tech_details")}</summary>
            <code>{t("wbp.ask.result_tech", { task: task.task_id, state: humanState(task.state) })}</code>
            {task.error ? <code>{task.error}</code> : null}
          </details>
        </div>
      ) : null}
      </div>
    </section>
  );
}
