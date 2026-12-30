import { h } from "preact";
import htm from "htm";

import { useStore, setState, getState, toggleCtxPanel, toggleTrajPanel, toggleSummaryPanel } from "../lib/store.js";
import { selectSession, renameSession, loadChildren, loadJobs, loadTeam } from "../lib/actions.js";
import { fmtK } from "../lib/format.js";
import { TasksPanel } from "./panels/TasksPanel.js";
import { JobsPanel } from "./panels/JobsPanel.js";
import { TeamPanel } from "./panels/TeamPanel.js";

const html = htm.bind(h);

export function isFramelessUi() {
  return typeof document !== "undefined"
    && document.documentElement.classList.contains("frameless");
}

export function ModelChips() {
  const approvals = useStore((s) => s.approvals);
  const model = useStore((s) => s.model);
  const defaultModel = useStore((s) => s.defaultModel);
  const port = useStore((s) => s.port);
  const models = useStore((s) => s.models);
  const trajOpen = useStore((s) => s.trajOpen);
  const count = Object.keys(approvals || {}).length;

  const modelName = model || defaultModel || "未配置模型";
  const cur = (models || []).find((m) => m.name === (model || defaultModel));
  const sizeBadge = cur && cur.context_window ? fmtK(cur.context_window) : "";
  const loading = (models || []).length === 0 && !port;

  return html`<span class=${"hchip model-chip" + (loading ? " loading" : "")} id="status-pill"
    title=${"当前模型:" + modelName + (port ? " · 本地服务端口 " + port : "")}>
    <i class="mc-dot"></i>
    <b id="model-name-top">${loading ? "状态加载中…" : modelName}</b>
    ${!loading && sizeBadge ? html`<span class="mc-size">${sizeBadge}</span>` : null}
  </span>
  <button class=${"hchip traj-chip" + (trajOpen ? " on" : "")} id="btn-traj"
    title="轨迹:本会话逐步执行流(任务/助手/工具/压缩),含时间线与搜索"
    onClick=${() => toggleTrajPanel()}>
    <svg class="hc-ico" viewBox="0 0 24 24" aria-hidden="true">
      <path d="M3 16.5 8 10l4 4.5L16 6l5 7.5" />
      <circle cx="8" cy="10" r="1.5" fill="currentColor" stroke="none" />
      <circle cx="16" cy="6" r="1.5" fill="currentColor" stroke="none" />
    </svg>
    轨迹
  </button>
  <button class=${"approval-badge" + (count ? " show" : "")} id="btn-approval-badge"
    title="有待审批的危险操作"
    onClick=${() => {
      const ids = Object.keys(getState().approvals || {});
      if (ids.length) setState({ approvalShown: ids[0] });
    }}>🔔 审批 <span id="approval-count">${count}</span></button>`;
}

export function Topbar() {
  if (isFramelessUi()) return null;
  return html`<header>
    <${ModelChips} />
    <div class="spacer"></div>
  </header>`;
}

export function ChatHead() {
  const current = useStore((s) => s.current);
  const sessions = useStore((s) => s.sessions);
  const children = useStore((s) => s.children);
  const envOpen = useStore((s) => s.envOpen);
  const envSection = useStore((s) => s.envSection);
  const ctxOpen = useStore((s) => s.ctxOpen);
  const summaryOpen = useStore((s) => s.summaryOpen);
  const storedParentId = useStore((s) => s.parentId);
  const currentRole = useStore((s) => s.currentRole);
  const team = useStore((s) => s.team) || { enabled: false, tasks: [] };

  const cur = (sessions || []).find((s) => s.session_id === current);
  const parentId = (cur && cur.parent_id) || storedParentId || "";
  const isChild = !!parentId;
  // New sessions (current == null) can pre-select Team mode too: the draft is
  // stored in state.team and carried on the first message.
  const showTeam = !isChild && currentRole !== "super";
  const teamTasks = Array.isArray(team.tasks) ? team.tasks : [];
  const title = current ? (cur ? (cur.title || "会话 " + current.slice(0, 8)) : "会话 " + current.slice(0, 8)) : "新会话";

  const kids = children || [];
  const runningKids = kids.filter((c) => c.active).length;
  const jobsRunning = cur ? (cur.jobs_running || 0) : 0;
  const jobsTotal = cur ? (cur.jobs_total || 0) : 0;
  const teamActive = teamTasks.filter((t) => t.status === "in_progress").length;
  const envActive = runningKids + jobsRunning + teamActive;

  const loadEnv = () => {
    loadChildren();
    loadJobs();
    if (showTeam) loadTeam();
  };

  const toggleEnv = () => {
    const st = getState();
    if (st.envOpen) { setState({ envOpen: false }); return; }
    let sec = st.envSection || "children";
    if (sec === "team" && !showTeam) sec = "children";
    setState({ envOpen: true, envSection: sec });
    loadEnv();
  };

  const toggleEnvSection = (sec) => {
    const st = getState();
    if (st.envSection === sec) { setState({ envSection: "" }); return; }
    setState({ envSection: sec });
    if (sec === "children") loadChildren();
    else if (sec === "jobs") loadJobs();
    else if (sec === "team" && showTeam) loadTeam();
  };

  return html`<div class="chat-head">
    ${isFramelessUi() ? html`<${ModelChips} />` : null}
    <button class=${"back-btn" + (parentId ? " show" : "")} id="btn-back-parent" title="返回父会话"
      onClick=${() => { if (parentId) selectSession(parentId); }}>← 父会话</button>
    ${isFramelessUi() ? null : html`<span class="title" id="chat-title" title=${title + "(双击重命名)"}
      onDblClick=${() => { if (current) renameSession(current, cur ? cur.title : ""); }}>${title}</span>`}
    ${current ? null : html`<span id="chat-sub" class="chat-sub">发送后自动保存会话<span class="sub-info"
      title="第一条消息发出时自动创建会话并保存到左侧历史列表,不用手动保存">ⓘ</span></span>`}
    <span class="spacer"></span>
    <button class=${"tasks-btn show" + (envOpen ? " on" : "")} id="btn-env"
      title="环境:子智能体 / 共享任务 / 后台任务(合并入口)"
      onClick=${toggleEnv}>
      <svg class="tb-ico" viewBox="0 0 24 24" aria-hidden="true">
        <path d="M12 3.5 21 8l-9 4.5L3 8Z" />
        <path d="M3 12.5 12 17l9-4.5" />
        <path d="M3 16.5 12 21l9-4.5" />
      </svg>
      环境${envActive > 0 ? html`<span class="tb-n hot" id="env-count">${envActive}</span>` : null}
    </button>
    <button class=${"tasks-btn show" + (summaryOpen ? " on" : "")} id="btn-summary"
      title="摘要:本会话执行结果 / 相关文件 / 性能指标" onClick=${() => toggleSummaryPanel()}>
      <svg class="tb-ico" viewBox="0 0 24 24" aria-hidden="true">
        <path d="M5 4.5h14" /><path d="M5 9.5h14" /><path d="M5 14.5h9" /><path d="M5 19.5h6" />
      </svg>
      摘要
    </button>
    <button class=${"tasks-btn show" + (ctxOpen ? " on" : "")} id="btn-rail"
      title="上下文管理:占用 / 组成 / 轮次步 / 事件" onClick=${toggleCtxPanel}>
      <svg class="tb-ico" viewBox="0 0 24 24" aria-hidden="true">
        <rect x="3.5" y="4.5" width="17" height="4.2" rx="1.6" />
        <rect x="3.5" y="10.4" width="17" height="4.2" rx="1.6" />
        <rect x="3.5" y="16.3" width="10" height="4.2" rx="1.6" />
      </svg>
      上下文
    </button>
    <div class=${"tasks-panel env-panel" + (envOpen ? " open" : "")} id="env-panel">
      ${envOpen ? html`<div class="env-menu">
        <div class=${"env-sec" + (envSection === "children" ? " open" : "")} id="tasks-panel" data-sec="children">
          <div class="env-sec-head" id="env-sec-children" onClick=${() => toggleEnvSection("children")}>
            <span class="env-sec-title">子智能体</span>
            <span class=${"tb-n" + (runningKids ? " hot" : "")} id="tasks-count">${runningKids > 0 ? runningKids : kids.length}</span>
            <span class="env-chev">›</span>
          </div>
          ${envSection === "children" ? html`<div class="env-sec-body"><${TasksPanel} /></div>` : null}
        </div>
        ${showTeam ? html`<div class=${"env-sec" + (envSection === "team" ? " open" : "")} id="team-panel" data-sec="team">
          <div class="env-sec-head" id="env-sec-team" onClick=${() => toggleEnvSection("team")}>
            <span class="env-sec-title">共享任务</span>
            <span class=${"tb-n" + (team.enabled ? " hot" : "")} id="team-count">${teamTasks.length}</span>
            <span class="env-chev">›</span>
          </div>
          ${envSection === "team" ? html`<div class="env-sec-body"><${TeamPanel} /></div>` : null}
        </div>` : null}
        <div class=${"env-sec" + (envSection === "jobs" ? " open" : "")} id="jobs-panel" data-sec="jobs">
          <div class="env-sec-head" id="env-sec-jobs" onClick=${() => toggleEnvSection("jobs")}>
            <span class="env-sec-title">后台任务</span>
            <span class=${"tb-n" + (jobsRunning ? " hot" : "")} id="jobs-count">${jobsRunning > 0 ? jobsRunning : jobsTotal}</span>
            <span class="env-chev">›</span>
          </div>
          ${envSection === "jobs" ? html`<div class="env-sec-body"><${JobsPanel} /></div>` : null}
        </div>
      </div>` : null}
    </div>
  </div>`;
}
