import { h } from "preact";
import { useState } from "preact/hooks";
import htm from "htm";

import { useStore } from "../../lib/store.js";
import { loadTeam, setTeamEnabled } from "../../lib/actions.js";

const html = htm.bind(h);

const TEAM_STATUS = { pending: "待处理", in_progress: "进行中", completed: "已完成", deleted: "已删除" };
const TEAM_DOT = { pending: "idle", in_progress: "running", completed: "completed", deleted: "idle" };

export function TeamPanel() {
  const team = useStore((s) => s.team) || { enabled: false, tasks: [] };
  const current = useStore((s) => s.current);
  const [busy, setBusy] = useState(false);

  const tasks = Array.isArray(team.tasks) ? team.tasks : [];
  const active = tasks.filter((t) => t.status === "in_progress").length;
  const ready = tasks.filter((t) => t.ready).length;
  const done = tasks.filter((t) => t.status === "completed").length;

  const toggle = async () => {
    if (busy) return;
    setBusy(true);
    try { await setTeamEnabled(!team.enabled); } finally { setBusy(false); }
  };

  return html`<div class="team-panel-body">
    <div class="team-head">
      <span class="team-title">共享任务板</span>
      <span class="team-stat" id="team-stat">${tasks.length} 项 · 进行中 ${active} · 可认领 ${ready} · 完成 ${done}</span>
      <button class="team-refresh" id="team-refresh" title="刷新任务板" onClick=${() => loadTeam()}>刷新</button>
      <button class=${"team-toggle" + (team.enabled ? " on" : "")} id="team-toggle" disabled=${busy}
        title=${current ? "开启或关闭团队模式（下次代理步骤生效）" : "开启或关闭团队模式（新会话发送第一条消息时生效）"}
        onClick=${toggle}>${team.enabled ? "已开启" : "已关闭"}</button>
    </div>
    ${team.failure ? html`<div class="team-failure" id="team-failure">任务板状态异常：${team.failure}</div>` : null}
    ${!team.enabled ? html`<div class="empty-hint team-empty" id="team-disabled-hint">${current
      ? "团队模式未开启 — 开启后 Lead 与子代理共享任务板（下次代理步骤生效）"
      : "团队模式未开启 — 开启后新会话的 Lead 与子代理共享任务板（发送第一条消息时生效）"}</div>` : null}
    ${team.enabled && !tasks.length ? html`<div class="empty-hint team-empty" id="team-empty">${current
      ? "暂无共享任务"
      : "团队模式已开启 — 发送第一条消息后生效"}</div>` : null}
    ${tasks.map((t) => html`<div class=${"team-task st-" + (t.status || "pending")} key=${t.id} data-id=${t.id}>
      <div class="team-task-head">
        <span class=${"s " + (TEAM_DOT[t.status] || "idle")}></span>
        <span class="team-task-id">${t.id} · r${t.revision}</span>
        <span class="team-task-subject">${t.subject || "(无标题)"}</span>
        <span class=${"team-task-status " + (t.status || "")}>${TEAM_STATUS[t.status] || t.status || ""}</span>
      </div>
      <div class="team-task-meta">
        <span class="team-owner">${t.ownerName || t.ownerId || "未认领"}</span>
        ${t.ready ? html`<span class="team-ready">可认领</span>` : null}
        ${(t.blockedBy || []).length ? html`<span class="team-blocked">依赖 ${t.blockedBy.join(", ")}</span>` : null}
        ${(t.writeScopes || []).length ? html`<span class="team-scopes">写入域 ${t.writeScopes.join(", ")}</span>` : null}
      </div>
      ${(t.writeScopeWarnings || []).map((w) => html`<div class="team-warn">⚠ ${w}</div>`)}
      ${t.description ? html`<div class="team-task-desc">${t.description}</div>` : null}
    </div>`)}
  </div>`;
}
