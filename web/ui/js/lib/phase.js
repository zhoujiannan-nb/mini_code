export const PHASES = ["idle", "prefill", "thinking", "generating", "tool", "compact"];

const GAP_MS = 8000;
const GAP_MAX_MS = 120000;

export function isWriteToolName(name) {
  return /write|append|edit|create|save|patch/.test(String(name || "").toLowerCase());
}

export function gapAfterWrite(st, now) {
  if (!st || !st.running) return false;
  if (st.compacting) return false;
  if (st.live && (st.live.content || st.live.reasoning)) return false;
  const steps = (st.run && st.run.steps) || [];
  let last = null;
  for (let i = steps.length - 1; i >= 0; i--) {
    const s = steps[i];
    if (s && s.kind !== "think") { last = s; break; }
  }
  if (!last || !isWriteToolName(last.name) || last.phase !== "done") return false;
  if (!last.t0) return false;
  const at = last.t0 + (last.durationSec || 0) * 1000;
  const since = (now || Date.now()) - at;
  return since >= GAP_MS && since <= GAP_MAX_MS;
}

export function activityOf(steps) {
  const list = steps || [];
  if (list.some((s) => s.kind !== "think" && (s.phase === "run" || s.phase === "prep"))) return "tool";
  if (list.some((s) => s.kind === "think" && !s.folded)) return "thinking";
  return "";
}

export function chatPhase(st, now) {
  if (!st.running && !st.sending && !st.compacting) return "idle";
  if (st.live && st.live.content) return "generating";
  if (st.live && st.live.reasoning) return "thinking";
  const act = activityOf(st.run && st.run.steps);
  if (act) return act;
  if (st.compacting) return "compact";
  if (gapAfterWrite(st, now)) return "tool";
  return "prefill";
}

export function phaseHeadline(phase) {
  if (phase === "thinking") return "思考中";
  if (phase === "generating") return "生成中";
  if (phase === "compact") return "压缩中";
  if (phase === "prefill") return "等待模型";
  return "正在执行";
}