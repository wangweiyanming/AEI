// 经验录入组件：以 Agent 为中心的工作区里，人只做两件事——写字或说话、提交。
//
// 归属域（domain）由后端按 agent_id 固定，用户不再手填；改过 Agent 名字或
// 刷新页面都不会断链。语音在这里仍是输入法：录音 → 转写 → 追加到文本框 →
// 按「文字」提交，语音不是独立的经验形态。
//
// 机器细节（media_ref / content_type / 错误原文）一律不进主界面：
// 录音与转写的原始错误收进默认收起的「技术详情（供排查）」。
import { useEffect, useRef, useState } from "react";
import { Button } from "../../components/Button";
import { ErrorView } from "../../components/ErrorView";
import { FormShell } from "../../components/FormField";
import { Select } from "../../components/Select";
import { TextArea } from "../../components/TextArea";
import { t } from "../../lib/i18n";
import { createGate } from "../../lib/gate";
import {
  autoConfirmDraft,
  distillExperience,
  newKey,
  rememberDraft,
  rememberRecord,
  submitExperience,
  transcribe,
  uploadMedia,
} from "../../lib/portal";
import type { DistillHint, ExperienceKind, ExperienceRef } from "../../lib/portal";

// 界面上的两种录入方式。后端形态仍用 ExperienceKind，但这里只暴露 text / voice。
type InputMode = "text" | "voice";

// DistillHintText 把服务端给的失败类别翻成「谁该动手」的一句提示。
function DistillHintText({ hint }: { hint?: DistillHint }) {
  switch (hint) {
    case "model_output":
      return <>{t("portal.exp.distill.hint.model_output")}</>;
    case "raw_not_textual":
      return <>{t("portal.exp.distill.hint.raw_not_textual")}</>;
    case "dependency":
      return <>{t("portal.exp.distill.hint.dependency")}</>;
    default:
      return null;
  }
}

function readAsBase64(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      const out = reader.result;
      if (typeof out === "string") {
        resolve(out.slice(out.indexOf(",") + 1));
      } else {
        reject(new Error("reader"));
      }
    };
    reader.onerror = () => reject(reader.error ?? new Error("reader"));
    reader.readAsDataURL(blob);
  });
}

// pickAudioMime 挑一个浏览器真能产、转写服务也收得住的音频格式。
function pickAudioMime(): string {
  if (typeof MediaRecorder === "undefined") {
    return "";
  }
  const candidates = ["audio/webm;codecs=opus", "audio/webm", "audio/ogg;codecs=opus", "audio/mp4"];
  for (const c of candidates) {
    if (MediaRecorder.isTypeSupported(c)) {
      return c;
    }
  }
  return "";
}

// 把新转的一段接到已有正文后面：一段经验可以分几次录完。
// 段与段之间留一个换行，一眼看出分了几次说；已有内容末尾或新段自身
// 已经带换行时不重复加。用函数式更新时的 prev 是最新值，录音期间
// 用户手改过文本框也不会丢。
function appendTranscript(existing: string, next: string): string {
  const head = existing.replace(/\s+$/u, "");
  const tail = next.replace(/^\s+/u, "");
  if (head === "") {
    return tail;
  }
  if (tail === "") {
    return head;
  }
  return `${head}\n${tail}`;
}

export interface ExperienceProps {
  agentId: string;
  domain: string;
  onDone?: () => void;
  onDraft?: (draftId: string) => void;
}

export function Experience(props: ExperienceProps) {
  const [mode, setMode] = useState<InputMode>("text");
  const [content, setContent] = useState("");
  const [recording, setRecording] = useState(false);
  const [micBusy, setMicBusy] = useState(false);
  const [micError, setMicError] = useState<string | null>(null);
  const [micTech, setMicTech] = useState<string | null>(null);
  const [transcribed, setTranscribed] = useState(false);
  const [recognized, setRecognized] = useState("");
  const [ref, setRef] = useState<ExperienceRef | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [pending, setPending] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [autoRetried, setAutoRetried] = useState(false);
  // 麦克风自检：录音时当场判定设备状态，不用等转写完才发现全是底噪。
  // 真机踩过坑——Chrome 录了 9 秒全是底噪，转写完才发现，白等一场。
  const [micLevel, setMicLevel] = useState(0);
  const [micHealth, setMicHealth] = useState<"checking" | "dead" | "noise" | "voice">("checking");
  // 输入设备：Chrome 默认麦可能是远控/会议软件装出来的虚拟设备，它有底噪却接不到
  // 真人说话（真机踩过：ToDesk Virtual Audio 被默认选中，录满 10 秒全是底噪）。
  // 让人能当面挑到真实麦克风，而不是去系统设置里翻默认设备。
  const [micDevices, setMicDevices] = useState<{ id: string; label: string }[]>([]);
  const [micDeviceId, setMicDeviceId] = useState("");
  const recorder = useRef<MediaRecorder | null>(null);
  const stream = useRef<MediaStream | null>(null);
  const chunks = useRef<Blob[]>([]);
  const gate = useRef(createGate());
  const audioCtx = useRef<AudioContext | null>(null);
  const analyser = useRef<AnalyserNode | null>(null);
  const meterTimer = useRef<number | null>(null);
  const micDead = useRef(false); // 观察期全程接近数字静音 → 麦克风无输入
  const meterStats = useRef({ floor: 0, peak: 0 }); // 实测电平，供技术详情排查

  const releaseMic = () => {
    if (meterTimer.current !== null) {
      clearInterval(meterTimer.current);
      meterTimer.current = null;
    }
    void audioCtx.current?.close().catch(() => undefined);
    audioCtx.current = null;
    analyser.current = null;
    setMicLevel(0);
    setMicHealth("checking");
    stream.current?.getTracks().forEach((track) => track.stop());
    stream.current = null;
    recorder.current = null;
  };

  // 枚举输入设备：只有拿到麦克风权限后浏览器才肯给设备名，所以先短暂开一条流
  // 再立即释放。默认优先挑真实设备，避开虚拟音频（远控/会议软件装的虚拟麦
  // 会一直输出底噪，却接不到耳麦里说的话）。用户仍可手动改选。
  const probeMicDevices = async () => {
    if (typeof navigator === "undefined" || !navigator.mediaDevices?.enumerateDevices) {
      return;
    }
    try {
      const probe = await navigator.mediaDevices.getUserMedia({ audio: true });
      const activeId = probe.getAudioTracks()[0]?.getSettings().deviceId ?? "";
      probe.getTracks().forEach((track) => track.stop());
      const list = await navigator.mediaDevices.enumerateDevices();
      const inputs = list
        .filter((d) => d.kind === "audioinput" && d.deviceId && d.label)
        .map((d) => ({ id: d.deviceId, label: d.label }));
      setMicDevices(inputs);
      const virtual = /virtual|todesk|obs|vb-?cable|stereo mix/i;
      const preferred = inputs.find((d) => !virtual.test(d.label)) ?? inputs.find((d) => d.id === activeId) ?? inputs[0];
      setMicDeviceId(preferred?.id ?? activeId);
    } catch {
      // 权限还没给就静默，点「开始说话」时会走正常报错路径。
    }
  };

  // 录音时只刷新设备清单，不再另开一条流抢占麦克风。
  const refreshMicDevices = () => {
    void navigator.mediaDevices
      .enumerateDevices()
      .then((list) => {
        const inputs = list
          .filter((d) => d.kind === "audioinput" && d.deviceId && d.label)
          .map((d) => ({ id: d.deviceId, label: d.label }));
        setMicDevices(inputs);
      })
      .catch(() => undefined);
  };

  // 麦克风自检：从同一条麦克风流取实时电平，只读不改录音数据。
  // 关键是「扣掉底噪」——先采一小段环境噪声当基线，音量条只显示超过基线的
  // 净电平，底噪本身不会再让条乱动；并把设备状态分成三级如实告诉人。
  // 检测失败不影响录音与转写主链路——它只是给人看的反馈。
  const startLevelMeter = (media: MediaStream) => {
    try {
      const W = window as unknown as { webkitAudioContext?: typeof AudioContext };
      const Ctor = window.AudioContext ?? W.webkitAudioContext;
      if (!Ctor) {
        return;
      }
      const ctx = new Ctor();
      const source = ctx.createMediaStreamSource(media);
      const an = ctx.createAnalyser();
      an.fftSize = 1024;
      source.connect(an);
      audioCtx.current = ctx;
      analyser.current = an;
      const buf = new Uint8Array(an.fftSize);

      // 观察前 10 帧（约 1 秒）测底噪。关键教训：不能用「最小 RMS」判无输入——
      // 安静环境里某一帧低于阈值很正常（真机踩过：腾讯会议能用，这里却误判没输入）。
      // 改成看「最大 RMS」：只有整段都接近数字静音才是真没输入；底噪基线取中位数，
      // 不被单个静音帧或说话峰值带偏。
      const CALIBRATION_FRAMES = 10;
      const DIGITAL_SILENCE = 0.0015; // 整段最大值都低于此值 = 麦克风确实没采到任何东西
      // 「有没有人说话」只用于界面提示，绝不拦截转写——转写服务才是判据。
      // 判据用「相对底噪的倍数」而非固定绝对值：麦克风灵敏度差异极大，
      // 固定阈值会冤枉小声说话、低灵敏度设备（真机踩过：说话了却提示只有环境声）。
      const VOICE_FACTOR = 1.5; // 电平达到底噪的 1.5 倍算说话
      const VOICE_MIN = 0.002; // 且至少高出底噪这么多，避免纯底噪抖动误判
      const VOICE_HOLD_MS = 900; // 停用这么久没再检测到人声，状态就退回「还在听」
      const samples: number[] = [];
      let noiseFloor = 0;
      let calibLeft = CALIBRATION_FRAMES;
      let lastVoiceAt = 0;
      let health: "checking" | "dead" | "noise" | "voice" = "checking";
      micDead.current = false;
      meterStats.current = { floor: 0, peak: 0 };
      setMicLevel(0);
      setMicHealth("checking");

      meterTimer.current = window.setInterval(() => {
        an.getByteTimeDomainData(buf);
        let sum = 0;
        for (let i = 0; i < buf.length; i += 1) {
          const v = (buf[i] - 128) / 128;
          sum += v * v;
        }
        const rms = Math.sqrt(sum / buf.length);

        if (calibLeft > 0) {
          samples.push(rms);
          calibLeft -= 1;
          if (calibLeft === 0) {
            const sorted = [...samples].sort((a, b) => a - b);
            noiseFloor = sorted[Math.floor(sorted.length / 2)] ?? 0; // 中位数作底噪
            const peak = Math.max(...samples, 0);
            meterStats.current = { floor: noiseFloor, peak };
            // 只有整段最大值都接近数字静音，才判「无输入」；安静但活着的环境不会误判。
            micDead.current = peak < DIGITAL_SILENCE;
            health = micDead.current ? "dead" : "noise";
            setMicHealth(health);
          }
          return;
        }

        // 状态可恢复：判过 dead 后如果出现明显电平（例如关掉占用麦的程序、或开始说话），
        // 就撤销 dead，把它当成活着的麦克风继续用。
        if (micDead.current && rms > DIGITAL_SILENCE * 2) {
          micDead.current = false;
          noiseFloor = rms;
        }
        const peak = Math.max(meterStats.current.peak, rms);
        meterStats.current = { floor: noiseFloor, peak };

        // 净电平 = 当前电平 - 底噪基线（留一点余量），底噪本身不再让条动。
        const net = Math.max(0, rms - noiseFloor * 1.15);
        // 相对判据：达到底噪的倍数且高出一点，就算「有人说话」。
        const speaking = rms > noiseFloor * VOICE_FACTOR && net > VOICE_MIN;
        if (speaking) {
          lastVoiceAt = Date.now();
        }
        // 状态要能回落：瞬时噪声触发过「听到声音」后，若持续没再检测到人声，
        // 就退回「还在听」，让音量条（已归零）和文字提示始终对得上。
        const want: typeof health =
          micDead.current ? "dead" : speaking || Date.now() - lastVoiceAt < VOICE_HOLD_MS ? "voice" : "noise";
        if (want !== health) {
          health = want;
          setMicHealth(health);
        }
        setMicLevel(Math.min(100, Math.round(net * 400)));
      }, 100);
    } catch {
      // 音量条是辅助反馈，失败就静默降级，不打扰主流程。
    }
  };

  // 离开页面时必须放开麦克风：否则录音指示灯一直亮，像在偷听。
  useEffect(() => releaseMic, []);

  const switchMode = (v: InputMode) => {
    if (v === mode) {
      return;
    }
    if (recorder.current && recorder.current.state !== "inactive") {
      recorder.current.onstop = null;
      recorder.current.stop();
    }
    releaseMic();
    setRecording(false);
    setMicError(null);
    setMicTech(null);
    setMicBusy(false);
    setTranscribed(false);
    setRecognized("");
    setMode(v);
    if (v === "voice") {
      void probeMicDevices();
    }
  };

  const toText = (blob: Blob, mime: string) => {
    void gate.current.run(async () => {
      setMicBusy(true);
      setMicError(null);
      setMicTech(null);
      try {
        const up = await uploadMedia({
          kind: "voice" as ExperienceKind,
          content_type: mime,
          data_base64: await readAsBase64(blob),
          idempotency_key: newKey(),
        });
        const out = await transcribe({ media_ref: up.media_ref, content_type: up.content_type });
        const text = (out.text ?? "").trim();
        // 「成功」必须等于「拿到能读的文字」。只识别出 🎼。 这类标点/符号时
        // 不能当成功——否则人看到绿字、文本框却还是空的，比直接报错更困惑。
        // 这里只按「有没有字母或数字」判，中文/英文/数字都算，纯符号不算。
        const hasWords = /[\p{L}\p{N}]/u.test(text);
        if (!hasWords) {
          setRecognized("");
          setTranscribed(false);
          setMicError(t("portal.exp.mic_empty_result"));
          setMicTech(text === "" ? "transcriber returned empty text" : `transcriber returned symbols only: ${text}`);
          return;
        }
        // 一段经验可分几次录完：新转的这段接在已有正文后面，不覆盖。
        // 函数式更新拿最新正文——录音期间用户手改过也不会被冲掉。
        // 「识别到 X」只显示本次这一段，文本框里是累积的全文，两者各有各的用途。
        setContent((prev) => appendTranscript(prev, text));
        setRecognized(text);
        setTranscribed(true);
        // 结果文本框在麦克风卡片下方，转写成功后滚过去，让人一眼看到、
        // 直接在此基础上改，而不是停在绿字上以为没内容。
        window.requestAnimationFrame(() => {
          document.getElementById("content")?.scrollIntoView({ behavior: "smooth", block: "center" });
        });
      } catch (e) {
        setRecognized("");
        setTranscribed(false);
        setMicError(t("portal.exp.mic_failed"));
        setMicTech(e instanceof Error ? e.message : String(e));
      } finally {
        setMicBusy(false);
      }
    });
  };

  const startRecording = () => {
    setMicError(null);
    setMicTech(null);
    setTranscribed(false);
    setRecognized("");
    if (typeof navigator === "undefined" || !navigator.mediaDevices?.getUserMedia) {
      setMicError(t("portal.exp.mic_unsupported"));
      return;
    }
    const mime = pickAudioMime();
    if (mime === "") {
      setMicError(t("portal.exp.mic_unsupported"));
      return;
    }
    void gate.current.run(async () => {
      try {
        // 不强制开 Chrome 的回声消除/降噪/自动增益：真机对比证实，直录耳麦有清晰
        // 人声（rms 0.04），一旦交给这几项处理就只剩底噪（0.003），等于把人声当噪声
        // 消掉了。设备用 exact 严格锁定，挑中的设备不在时明确报错，不静默退回虚拟麦。
        const audio: MediaTrackConstraints = {};
        if (micDeviceId) {
          audio.deviceId = { exact: micDeviceId };
        }
        let media: MediaStream;
        try {
          media = await navigator.mediaDevices.getUserMedia({ audio });
        } catch (e) {
          if (micDeviceId && e instanceof Error && e.name === "OverconstrainedError") {
            setMicDeviceId("");
            media = await navigator.mediaDevices.getUserMedia({ audio: true });
          } else {
            throw e;
          }
        }
        refreshMicDevices();
        const track = media.getAudioTracks()[0];
        const actual = track?.getSettings?.();
        if (actual?.deviceId) {
          setMicDeviceId(actual.deviceId);
          setMicTech(`device: ${track?.label || actual.deviceId}; sampleRate=${actual.sampleRate ?? "?"} channelCount=${actual.channelCount ?? "?"}`);
        }
        stream.current = media;
        startLevelMeter(media);
        chunks.current = [];
        const rec = new MediaRecorder(media, { mimeType: mime });
        recorder.current = rec;
        rec.ondataavailable = (e) => {
          if (e.data.size > 0) {
            chunks.current.push(e.data);
          }
        };
        rec.onstop = () => {
          const blob = new Blob(chunks.current, { type: mime });
          // 先留下自检结论，releaseMic 会重置状态，取值要在它之前。
          const dead = micDead.current;
          const stats = { ...meterStats.current };
          releaseMic();
          setRecording(false);
          if (blob.size === 0) {
            setMicError(t("portal.exp.mic_empty"));
            return;
          }
          // 只有「整段数字静音」才当场拦下——那是设备确实没采到任何东西的硬故障。
          // 除此之外一律送去转写：有没有人说话，由转写服务（真正懂语音的那一层）判定。
          // 前端音量判据只做实时提示，绝不再拦转写——真机踩过它冤枉正常说话的坑。
          if (dead) {
            setMicError(t("portal.exp.mic_nodevice"));
            setMicTech(`no input: peak rms ${stats.peak.toFixed(5)} below silence threshold`);
            return;
          }
          toText(blob, mime);
        };
        rec.start();
        setRecording(true);
      } catch (e) {
        const denied = e instanceof Error && (e.name === "NotAllowedError" || e.name === "PermissionDeniedError");
        setMicError(denied ? t("portal.exp.mic_denied") : t("portal.exp.mic_failed"));
        setMicTech(e instanceof Error ? e.message : String(e));
        releaseMic();
      }
    });
  };

  const stopRecording = () => {
    if (recorder.current && recorder.current.state !== "inactive") {
      recorder.current.stop();
    }
  };

  const canSubmit = content.trim() !== "" && !pending && !micBusy && !recording;

  const summary = () => content.trim().slice(0, 60) + (content.trim().length > 60 ? "…" : "");

  const submit = () => {
    void gate.current.run(async () => {
      setPending(true);
      setError(null);
      setRef(null);
      setAutoRetried(false);
      try {
        // 语音转成的文字与手打的文字走同一条文字经验入口：形态对人只有一种。
        // agent_id 是归属权威，服务端据此解析稳定的 domain 与专业范围。
        const r = await submitExperience({
          kind: "text",
          domain: props.domain,
          agent_id: props.agentId,
          content: content.trim(),
          idempotency_key: newKey(),
        });
        setRef(r);
        rememberRecord({
          id: r.record_id,
          domain: props.domain,
          summary: summary(),
          created_at: r.archived_at,
        });
        if (r.distill_status === "drafted" && r.distill_draft_id) {
          rememberDraft({
            id: r.distill_draft_id,
            domain: props.domain,
            created_at: r.archived_at,
          });
        }
        // 归档已完成：清空正文，让提交按钮自然回到不可用；录入方式保留。
        setContent("");
        setTranscribed(false);
        setRecognized("");
        props.onDone?.();
      } catch (e) {
        setRef(null);
        setError(e);
      } finally {
        setPending(false);
      }
    });
  };

  // 自动链路偶发失败时让 AI 重跑「排解冲突 → 固化」，不把人拉回逐条决策。
  const retryAuto = () => {
    if (!ref) {
      return;
    }
    void gate.current.run(async () => {
      setRetrying(true);
      setError(null);
      try {
        let draftId = ref.distill_draft_id || "";
        if (draftId === "") {
          const d = await distillExperience({
            domain: props.domain,
            agent_id: props.agentId,
            raw_ids: [ref.record_id],
            idempotency_key: newKey(),
          });
          draftId = d.id;
          rememberDraft({ id: d.id, domain: props.domain, created_at: d.created_at });
        }
        await autoConfirmDraft(draftId);
        setAutoRetried(true);
        props.onDone?.();
      } catch (e) {
        setError(e);
      } finally {
        setRetrying(false);
      }
    });
  };

  const pendingText = ref?.distill_status === "pending_transcript";
  const confirmed = ref?.distill_status === "confirmed" || autoRetried;
  const failedText = ref?.distill_status === "failed" && !confirmed;
  const drafted = ref?.distill_status === "drafted" && !confirmed;

  return (
    <div>
      <h2>{t("portal.exp.form_title")}</h2>
      <p className="ux-sub">{t("portal.exp.form_sub")}</p>
      <FormShell onSubmit={submit}>
        <Select
          id="kind"
          label={t("portal.exp.kind")}
          value={mode}
          onChange={(v) => switchMode(v as InputMode)}
          options={[
            { value: "text", label: t("portal.exp.kind_text") },
            { value: "voice", label: t("portal.exp.kind_voice") },
          ]}
        />
        {mode === "voice" ? (
            <div className="ux-mic">
              {micDevices.length > 1 ? (
                <Select
                  id="mic-device"
                  label={t("portal.exp.mic_device")}
                  value={micDeviceId}
                  onChange={setMicDeviceId}
                  disabled={recording || micBusy}
                  options={micDevices.map((d) => ({ value: d.id, label: d.label }))}
                />
              ) : null}
              <div className="ux-microw">
                <button
                  type="button"
                  className={`ux-micbtn${recording ? " ux-mic-on" : ""}`}
                  onClick={recording ? stopRecording : startRecording}
                  disabled={micBusy}
                >
                  <span className="ux-micico" aria-hidden="true">
                    {recording ? "■" : "🎙"}
                  </span>
                  <span>
                    {recording
                      ? t("portal.exp.mic_stop")
                      : micBusy
                        ? t("portal.exp.mic_transcribing")
                        : t("portal.exp.mic_start")}
                  </span>
                </button>
                {recording ? <span className="ux-miclive">{t("portal.exp.mic_recording")}</span> : null}
              </div>
              {recording ? (
                <div className="ux-micmeter" role="status" aria-live="polite">
                  <div className="ux-micmeter-track" aria-hidden="true">
                    <div
                      className={`ux-micmeter-fill${micHealth === "voice" ? " ux-micmeter-live" : ""}`}
                      style={{ width: `${micLevel}%` }}
                    />
                  </div>
                  <span
                    className={`ux-micmeter-tip${
                      micHealth === "voice" ? " ok" : micHealth === "checking" ? " checking" : " quiet"
                    }`}
                  >
                    {micHealth === "checking"
                      ? t("portal.exp.mic_checking")
                      : micHealth === "dead"
                        ? t("portal.exp.mic_nodevice")
                        : micHealth === "noise"
                          ? t("portal.exp.mic_silent")
                          : t("portal.exp.mic_hearing")}
                  </span>
                </div>
              ) : null}
              <p className="ux-s">{t("portal.exp.mic_hint")}</p>
              {transcribed ? (
                <div className="ux-hint ok">
                  <div>{t("portal.exp.mic_done")}</div>
                  <div className="ux-mic-recognized">{t("portal.exp.mic_recognized", { text: recognized })}</div>
                </div>
              ) : null}
              {micError ? <p className="ux-hint bad">{micError}</p> : null}
              {micTech ? (
                <details className="ux-details">
                  <summary>{t("common.tech_details")}</summary>
                  <code>{micTech}</code>
                </details>
              ) : null}
            </div>
          ) : null}
          <TextArea
            id="content"
            label={mode === "voice" ? t("portal.exp.content_voice") : t("portal.exp.content")}
            description={mode === "voice" ? t("portal.exp.content_voice_hint") : t("portal.exp.content_hint")}
            value={content}
            rows={8}
            onChange={(e) => {
              setContent(e.target.value);
              setTranscribed(false);
            }}
          />
          {error && !ref ? <ErrorView error={error} /> : null}
          <div className="ux-actions">
            <Button
              variant="primary"
              type="submit"
              disabled={!canSubmit}
              disabledReason={t("portal.exp.need_content")}
            >
              {pending ? t("common.loading") : t("portal.exp.submit")}
            </Button>
          </div>
        </FormShell>

      {ref ? (
        <div className={`ux-status ${pendingText || drafted ? "warn" : failedText ? "bad" : "ok"}`} role="status">
          <b>
            {confirmed
              ? t("portal.exp.result_auto")
              : pendingText
                ? t("portal.exp.result_pending")
                : failedText
                  ? t("portal.exp.result_failed")
                  : drafted
                    ? t("portal.exp.result_drafted")
                    : t("portal.exp.result_text")}
          </b>
          {!confirmed && ref.distill_hint ? <DistillHintText hint={ref.distill_hint} /> : null}
          <details className="ux-details">
            <summary>{t("common.tech_details")}</summary>
            <code>{t("portal.exp.record", { record: ref.record_id })}</code>
            {!confirmed && ref.distill_reason ? <code>{ref.distill_reason}</code> : null}
          </details>
          {failedText || drafted ? (
            <div className="ux-actions">
              <Button type="button" onClick={retryAuto} disabled={retrying}>
                {retrying ? t("common.loading") : t("portal.exp.retry_auto")}
              </Button>
            </div>
          ) : null}
        </div>
      ) : null}
      {!ref && error ? <ErrorView error={error} /> : null}
    </div>
  );
}
