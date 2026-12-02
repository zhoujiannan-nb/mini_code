export const PHASES = ["idle", "prefill", "thinking", "generating", "tool", "compact"];

export function activityOf(steps) {
  const list = steps || [];
  if (list.some((s) => s.kind !== "think" && (s.phase === "run" || s.phase === "prep"))) return "tool";
  if (list.some((s) => s.kind === "think" && !s.folded)) return "thinking";
  return "";
}

export function chatPhase(st) {
  if (!st.running && !st.sending && !st.compacting) return "idle";
  if (st.live && st.live.content) return "generating";
  if (st.live && st.live.reasoning) return "thinking";
  const act = activityOf(st.run && st.run.steps);
  if (act) return act;
  return st.compacting ? "compact" : "prefill";
}

export function phaseHeadline(phase) {
  if (phase === "thinking") return "思考中";
  if (phase === "generating") return "生成中";
  if (phase === "compact") return "压缩中";
  if (phase === "prefill") return "等待模型";
  return "正在执行";
}