import { api, postJSON, ROUTES } from "./api.js";
import { getState, setState, update, dispatch, toast } from "./store.js";
import { historyRows } from "./transcript.js";
import { nav } from "./nav.js";

export const LS_SESSION_KEY = "mini_code.current_session";
export const LS_WORKER_KEY = "mini_code.worker";
export const WK_OTHER = "w-other";
export const WK_ARCHIVED = "w-archived";

export function readSavedSession() {
  try { return localStorage.getItem(LS_SESSION_KEY); } catch (e) { return null; }
}
export function saveSession(id) {
  try { id ? localStorage.setItem(LS_SESSION_KEY, id) : localStorage.removeItem(LS_SESSION_KEY); } catch (e) {}
}

export function workerBuckets() {
  const state = getState();
  const list = (state.workers || []).filter((x) => !x.builtin || x.worker_id === WK_ARCHIVED).slice();
  // 显示顺序:普通工作区(后端按更新时间排) -> 其他 -> 已归档。
  // 「其他」是兜底分桶,不应该被挤到「已归档」下面。
  const other = list.filter((x) => x.worker_id === WK_OTHER);
  const archived = list.filter((x) => x.worker_id === WK_ARCHIVED);
  const rest = list.filter((x) => x.worker_id !== WK_OTHER && x.worker_id !== WK_ARCHIVED);
  return rest.concat(other, archived);
}

export function workerBucketId() {
  const id = getState().worker == null ? "" : getState().worker;
  return (id === "" || id === "*") ? WK_OTHER : id;
}

export function workerLabel(id) {
  if (id === "" || id == null || id === "*") id = WK_OTHER;
  const w = (getState().workers || []).find((x) => x.worker_id === id);
  return w ? w.name : "未知 worker";
}

export function workerEmptyHint() {
  if (workerBucketId() === WK_OTHER) return "这里还没有会话\n顶部「＋ 新建会话」建的会话默认落在这里";
  return "这个 worker 还没有会话\n先切到它再点顶部「＋ 新建会话」,新会话就落在这里";
}

export function restoreWorker() {
  try {
    const v = localStorage.getItem(LS_WORKER_KEY);
    if (v != null) setState({ worker: (v === "" || v === "*") ? WK_OTHER : v });
  } catch (e) {  }
}
export function rememberWorker(id) {
  try { localStorage.setItem(LS_WORKER_KEY, id); } catch (e) {}
}

export async function loadWorkers() {
  let got = true;
  try {
    const r = await api(ROUTES.workers);
    setState({
      workers: r.workers || [],
      unassigned: r.unassigned || 0,
      unassignedActive: r.unassigned_active || 0,
    });
  } catch (e) {
    got = false;
    const st = getState();
    setState({ workers: st.workers || [], unassigned: st.unassigned || 0, unassignedActive: 0 });
  }
  const id = workerBucketId();
  if (got && id !== WK_OTHER && !getState().workers.some((w) => w.worker_id === id)) {
    setState({ worker: WK_OTHER });
    rememberWorker(WK_OTHER);
  }
}

export function initWorkerBar() {
  restoreWorker();
}

export function beginSessionsRefresh() {
  setState({ sessions: [], sessionsLoading: true, sessionsError: "" });
}

export async function loadSessions(select, fresh) {
  if (fresh) beginSessionsRefresh();
  let sessions;
  try {
    const [visible, archived] = await Promise.all([
      api(ROUTES.sessions("*")),
      api(ROUTES.sessions(WK_ARCHIVED)).catch(() => []),
    ]);
    const seen = new Set();
    sessions = [];
    for (const list of [visible, archived]) {
      for (const s of list || []) {
        if (!s || !s.session_id || seen.has(s.session_id)) continue;
        seen.add(s.session_id);
        sessions.push(s);
      }
    }
  } catch (e) {
    if (fresh) setState({ sessionsLoading: false, sessionsError: (e && e.message) || String(e) });
    return;
  }
  const cur = getState();
  const keepSending = cur.sending &&
    (cur.pendingTask != null || sessions.some((x) => x.session_id === cur.current && x.active));
  setState({ sessions, sessionsLoading: false, sessionsError: "", sending: keepSending });
  syncRunning();
  if (getState().current) loadChildren();
  if (select && select !== getState().current) {
    if (getState().sending || getState().pendingTask) {
      setState({ sessions: getState().sessions.map((x) => x.session_id === select ? Object.assign({}, x, { active: true }) : x) });
    }
    selectSession(select);
  }
}

let listRefreshTimer = null;
export function scheduleListRefresh(delay) {
  if (listRefreshTimer) return;
  listRefreshTimer = setTimeout(() => {
    listRefreshTimer = null;
    loadSessions();
    loadWorkers(); 
  }, delay == null ? 1500 : delay);
  if (listRefreshTimer && typeof listRefreshTimer.unref === "function") listRefreshTimer.unref();
}

export function syncRunning() {
  const state = getState();
  if (!state.current) {
    if (!state.sending && !state.pendingTask) setState({ childrenActive: false, running: false });
    return;
  }
  const s = state.sessions.find((x) => x.session_id === state.current);
  if (!s) {
    if (state.sending || state.pendingTask) return;
    setState({ childrenActive: false, running: false, pending: null });
    return;
  }
  if (state.sending && state.running && s.active) return;
  setState({ childrenActive: !!s.children_active, running: !!s.active });
  if (!s.active && !state.live && state.pending) setState({ pending: null });
  if (s.active && !state.pending && !state.live) setState({ pending: { startedAt: Date.now() } });
}

export function resetToNew() {
  saveSession(null);
  dispatch({ type: "reset" });
}

let selectToken = null;

export async function selectSession(id) {
  const token = {};
  selectToken = token;
  setState({
    current: id, live: null, pending: null, jumpTick: getState().jumpTick + 1,
    parentId: "", envOpen: false, envSection: "", team: { enabled: false, tasks: [] },
  });
  try {
    const data = await api(ROUTES.session(id));
    if (getState().current !== id || selectToken !== token) return; 
    const s = data.session;
    let rows = historyRows(data.messages);
    const st = getState();
    let pending = null;
    if (s.active) {
      rows = rows.concat([{ key: "status-active", kind: "status", text: "⏳ 任务正在执行中 — 刷新前的已完成输出已回显,后续输出将实时显示" }]);
      pending = { startedAt: Date.now() };
      try {
        const ev = await api(ROUTES.sessionEvents(id, true));
        const list = (ev && ev.events) || [];
        if (list.length) {
          const t = Date.parse(String(list[list.length - 1].created_at || "").replace(/(\.\d{3})\d+/, "$1"));
          if (isFinite(t) && t > 0 && t <= Date.now()) pending = { startedAt: t };
        }
      } catch (e) {}
    }
    if (getState().current !== id || selectToken !== token) return;
    setState({
      workDir: s.work_dir || "",
      currentRole: s.agent_role || "",
      superOwned: false,   
      superTab: "sched",
      superDrawer: null,   
      rows,
      run: { steps: [] },
      live: null,
      pending,
      mode: s.mode === "cautious" ? "cautious" : "full",
      model: s.model || st.defaultModel || "",
      thinking: s.thinking || "",
      reasoningEffort: s.reasoning_effort || "",
      ctxWindow: data.context_window || st.ctxWindow,
      childrenActive: !!s.children_active,
      running: !!s.active,
      tokens: data.tokens || 0,
      usageTokens: data.usage_tokens || 0,
      envOpen: false,
      envSection: "",
      parentId: s.parent_id || "",
      team: { enabled: false, tasks: [] },
    });
    followSessionWorker(s.worker_id || "");
    loadChildren();
    loadTeam();
    const lu = data.last_usage;
    if (lu && (lu.prompt > 0 || lu.completion > 0)) {
      setState({ cacheHit: { prompt: lu.prompt, cached: lu.cached, reported: !!lu.reported }, speed: lu.speed || 0, speedAccurate: true });
    } else {
      restoreCacheHit(id);
      setState({ speed: 0, speedAccurate: false });
    }
    if (s.active) resyncRunning();
    saveSession(id);
  } catch (e) {
    toast("打开会话失败:" + e.message, "err");
  }
}

export async function openSuperSession() {
  try {
    const data = await postJSON(ROUTES.superEnsure, {});
    if (!data || !data.session_id) {
      toast("Super-Agent 暂不可用:" + ((data && data.error) || "未知错误"), "err");
      return;
    }
    await selectSession(data.session_id);
  } catch (e) {
    toast("打开 Super-Agent 失败:" + e.message, "err");
  }
}

export function adoptNewSession(sid) {
  setState((st) => ({
    ...st,
    current: sid,
    currentRole: "",
    parentId: "",
    pendingTask: null,
    rows: st.rows,
    tokens: 0,
    usageTokens: 0,
    cacheHit: null,
    speed: 0,
    speedAccurate: false,
  }));
  saveSession(sid);
  loadChildren();
  loadTeam();
}

export async function resyncRunning() {
  const state = getState();
  if (!state.current || !state.running) return;
  const sid = state.current;
  let data;
  try { data = await api(ROUTES.sessionEvents(sid, true)); } catch (e) { return; }
  if (getState().current !== sid) return; 
  dispatch({ type: "resync", events: data.events || [], active: !!data.active });
}

export async function followSessionWorker(workerID) {
  const id = workerID || WK_OTHER;
  if (!(getState().workers || []).some((w) => w.worker_id === id)) {
    await loadWorkers();
  }
  const expand = (st) => Object.assign({}, st.expandedWorkers || {}, { [id]: true });
  if (!(getState().workers || []).some((w) => w.worker_id === id)) {
    setState((st) => ({ expandedWorkers: expand(st) }));
    return false;
  }
  const same = id === workerBucketId();
  setState((st) => same ? { expandedWorkers: expand(st) } : { worker: id, expandedWorkers: expand(st) });
  rememberWorker(id);
  return !same;
}

export function setWorkerGroupOpen(workerID, open) {
  setState((st) => {
    const expandedWorkers = Object.assign({}, st.expandedWorkers || {}, { [workerID]: !!open });
    return open ? { expandedWorkers, worker: workerID } : { expandedWorkers };
  });
  if (open) rememberWorker(workerID);
}

export async function switchWorker(id) {
  setState((st) => ({
    worker: id,
    selMode: false,
    selIds: [],
    expandedWorkers: Object.assign({}, st.expandedWorkers || {}, { [id]: true }),
  }));
  rememberWorker(id);
}

export function detachWorkerForNewSession() {
  const id = workerBucketId();
  setState({ worker: id });
  rememberWorker(id);
}

export async function createWorker() {
  const name = (prompt("新建工作区:名称\n会在基础目录里创建 worker-<名字> 目录", "") || "").trim();
  if (!name) return;
  const summary = (prompt("这个工作区在做什么?(新会话判断归属时看这段)", "") || "").trim();
  try {
    const r = await api(ROUTES.workers, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, summary }),
    });
    toast("已创建:" + r.name, "ok");
    await loadWorkers();
    await switchWorker(r.worker_id);
    resetToNew();
  } catch (err) { toast("创建失败:" + err.message, "err"); }
}

export async function editSummary(workerID) {
  const w = (getState().workers || []).find((x) => x.worker_id === workerID);
  const cur = w ? w.summary || "" : "";
  const ans = prompt("工作区摘要(说明这个工作区在做什么,保持一两句)", cur);
  if (ans == null) return; 
  const s = ans.trim();
  if (s === cur) return;
  try {
    await api(ROUTES.worker(workerID) + "/summary", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ summary: s }),
    });
    toast("摘要已更新", "ok");
    await loadWorkers();
  } catch (err) { toast("更新失败:" + err.message, "err"); }
}

export async function renameWorker(workerID) {
  const w = (getState().workers || []).find((x) => x.worker_id === workerID);
  const cur = w ? w.name || "" : "";
  const ans = prompt("工作区改名。\n只改名字:共享目录的名字不动(会话、工具结果里已经写满了那条绝对路径),会话里显示的工作区名字会一起更新。", cur);
  if (ans == null) return; 
  const name = ans.trim();
  if (!name || name === cur) return;
  try {
    await api(ROUTES.worker(workerID) + "/rename", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name }),
    });
    toast("已改名为:" + name, "ok");
    await loadWorkers();
  } catch (err) { toast("改名失败:" + err.message, "err"); }
}

export async function deleteWorker(workerID) {
  const state = getState();
  const w = (state.workers || []).find((x) => x.worker_id === workerID);
  const n = w ? w.sessions || 0 : 0;
  if (!confirm(
    "确定删除工作区「" + (w ? w.name : workerID) + "」?\n里面的 " + n +
    " 个会话会一并删除(共享目录里的文件保留在磁盘)。"
  )) return;
  const shown = (state.sessions || []).find((x) => x.session_id === state.current);
  try {
    const r = await api(ROUTES.worker(workerID), { method: "DELETE" });
    toast("已删除(" + (r.deleted_sessions || 0) + " 个会话)", "ok");
    if (workerBucketId() === workerID) {
      setState({ worker: WK_OTHER });
      rememberWorker(WK_OTHER);
    }
    await loadWorkers();
    await loadSessions(null, true);
    if (shown && shown.worker_id === workerID) resetToNew();
  } catch (err) {
    toast("删除失败:" + err.message, "err");
    await loadSessions(null, true);
  }
}

let sendingTimer = null;

export async function send(text, images) {
  text = String(text == null ? "" : text).trim();
  images = (images || []).slice();
  const state = getState();
  if (text === "@compact" || text.startsWith("@compact ")) {
    return sendCompact(text.slice("@compact".length).trim());
  }
  if (text === "/compact" || text.startsWith("/compact ")) {
    return sendCompact(text.slice("/compact".length).trim());
  }
  if ((!text && images.length === 0) || state.running) return false;
  const st = state;
  const newSession = !st.current;
  dispatch({ type: "userMessage", text, images, started: !newSession });
  setState({ sending: true });
  clearTimeout(sendingTimer);
  sendingTimer = setTimeout(() => setState({ sending: false }), 8000);
  const body = { content: text };
  if (images.length) body.images = images;
  if (st.current) body.session_id = st.current;
  else {
    body.mode = st.mode;   
    body.model = st.model; 
    body.thinking = st.thinking || "";               
    body.reasoning_effort = st.reasoningEffort || ""; 
    if (state.worker) body.worker_id = state.worker;
    if (st.team && st.team.enabled) body.team = true;
  }
  try {
    const r = await api(ROUTES.messages, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (!getState().current) {
      const hit = getState().recentCreated.find((e) => e.task_id === r.task_id);
      if (hit) adoptNewSession(hit.session_id);
      else setState({ pendingTask: r.task_id });
    }
    return true;
  } catch (e) {
    update((s) => ({ ...s, rows: s.rows.concat([{ key: "err-send-" + Date.now(), kind: "error", text: "发送失败:" + e.message }]) }));
    setState({ sending: false, running: false, pending: null });
    return false;
  }
}

export async function sendCompact(instruction) {
  const st = getState();
  if (!st.current) { toast("先选中一个会话再压缩", "err"); return false; }
  if (st.compacting) { toast("压缩正在进行中", "err"); return false; }
  const sid = st.current;
  setState({ compacting: true });
  try {
    const r = await api(ROUTES.compact(sid), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ instruction: instruction || "" }),
    });
    if (r.mode === "queued") {
      setState({ compacting: false });
      toast("压缩已排队,下一轮开始前执行", "ok");
      return true;
    }
    dispatch({ type: "userMessage", text: "@compact" + (instruction ? " " + instruction : ""), images: [], started: true });
    toast("压缩已开始,正在生成摘要…", "ok");
    const deadline = Date.now() + 180000;
    const watch = () => {
      const cur = getState();
      if (!cur.compacting || cur.current !== sid) return;
      if (Date.now() > deadline) {
        setState({ compacting: false });
        toast("压缩超时,请查看会话状态", "err");
        selectSession(sid);
        return;
      }
      setTimeout(watch, 2000);
    };
    setTimeout(watch, 2000);
    return true;
  } catch (e) {
    setState({ compacting: false });
    toast("压缩失败:" + e.message, "err");
    return false;
  }
}

export async function sendSteer(text) {
  text = String(text == null ? "" : text).trim();
  const st = getState();
  if (!text || !st.current) return false;
  dispatch({ type: "userMessage", text, images: [], started: true });
  try {
    const r = await api(ROUTES.messages, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ content: text, session_id: st.current }),
    });
    if (r && r.mode === "steer") toast("已插话,将在下一步生效", "ok");
    else toast("任务刚好已结束,已按新消息发送", "");
    return true;
  } catch (e) {
    update((s) => ({ ...s, rows: s.rows.concat([{ key: "err-steer-" + Date.now(), kind: "error", text: "插话失败:" + e.message }] ) }));
    return false;
  }
}

export async function stop() {
  const state = getState();
  if (!state.current) { toast("会话尚未创建,无法停止", "err"); return; }
  try {
    const r = await api(ROUTES.cancel(state.current), { method: "POST" });
    if (r.canceled) {
      toast("已发送停止请求", "ok");
    } else if (r.children_canceled > 0) {
      toast("已停止该会话的 " + r.children_canceled + " 个后台子任务", "ok");
      setState({ childrenActive: false });
      loadChildren();
    } else {
      toast("该会话当前没有正在执行的任务", "");
      setState({ running: false, childrenActive: false });
    }
  } catch (e) { toast("停止失败:" + e.message, "err"); }
}

export async function renameSession(id, currentTitle) {
  const t = prompt("重命名会话", currentTitle || "");
  if (t == null) return; 
  const title = t.trim();
  if (!title) { toast("标题不能为空", "err"); return; }
  if ([...title].length > 60) { toast("标题过长(最多 60 字)", "err"); return; }
  try {
    const r = await api(ROUTES.rename(id), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ title }),
    });
    update((s) => ({ ...s, sessions: s.sessions.map((x) => x.session_id === id ? { ...x, title: r.title } : x) }));
    toast("已重命名", "ok");
  } catch (err) { toast("重命名失败:" + err.message, "err"); }
}

export async function deleteSession(id, title) {
  const s = (getState().sessions || []).find((x) => x.session_id === id);
  if (s && s.worker_id !== WK_ARCHIVED) {
    toast("只有已归档的会话才能删除;先点归档,再到「已归档」里删", "err");
    return;
  }
  if (!confirm("确定删除该会话?(消息将一并删除)")) return;
  try {
    await api(ROUTES.session(id), { method: "DELETE" });
    if (getState().current === id) resetToNew();
    await loadSessions();
    toast("会话已删除", "ok");
  } catch (err) { toast("删除失败:" + err.message, "err"); }
}

export async function archiveSession(id, archived) {
  try {
    await api(ROUTES.archive(id), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ archived: !!archived }),
    });
    if (getState().current === id) resetToNew();
    await loadSessions();
    await loadWorkers();
    toast(archived ? "已归档,可在「已归档」分桶里恢复或删除" : "已恢复到「其他」", "ok");
  } catch (err) {
    toast((archived ? "归档失败:" : "恢复失败:") + err.message, "err");
    await loadSessions();
  }
}

export function enterSelMode() {
  setState({ selMode: true, selIds: [] });
}

export function exitSelMode() {
  setState({ selMode: false, selIds: [] });
}

export function toggleSel(id) {
  const st = getState();
  if (!st.selMode) return;
  const has = st.selIds.includes(id);
  setState({ selIds: has ? st.selIds.filter((x) => x !== id) : st.selIds.concat([id]) });
}

export function selAllVisible(ids) {
  const st = getState();
  const allIn = ids.length > 0 && ids.every((id) => st.selIds.includes(id));
  setState({ selIds: allIn ? [] : ids.slice() });
}

function bulkSummary(r, verb) {
  const ok = r.ok_count || 0;
  const failed = r.failed || [];
  if (!failed.length) {
    toast(verb + "完成:" + ok + " 个会话", "ok");
    return;
  }
  const first = failed[0];
  toast(verb + "完成 " + ok + " 个,失败 " + failed.length + " 个:" + (first.error || ""), failed.length && !ok ? "err" : "");
}

export async function bulkAction(action) {
  const st = getState();
  const ids = st.selIds.slice();
  if (!ids.length || st.bulkBusy) return;
  const selected = ids.map((id) => (st.sessions || []).find((s) => s.session_id === id)).filter(Boolean);
  const allArchived = selected.length === ids.length && selected.every((s) => s.worker_id === WK_ARCHIVED);
  if (action === "delete") {
    if (!allArchived) {
      toast("只有已归档的会话才能删除;先批量归档,再到「已归档」里批量删除", "err");
      return;
    }
    if (!confirm("确定删除选中的 " + ids.length + " 个已归档会话?(消息将一并删除,不可恢复)")) return;
  }
  setState({ bulkBusy: true });
  try {
    const r = await api(ROUTES.sessionsBulk, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action, session_ids: ids }),
    });
    if ((r.ok || []).includes(getState().current)) resetToNew();
    setState({ selIds: [] });
    await loadSessions();
    await loadWorkers();
    bulkSummary(r, action === "delete" ? "删除" : action === "archive" ? "归档" : "恢复");
  } catch (err) {
    toast("批量操作失败:" + err.message, "err");
    await loadSessions();
  } finally {
    setState({ bulkBusy: false });
  }
}

export async function setModeTo(next) {
  const state = getState();
  if (state.mode === next) return;
  if (!state.current) {
    setState({ mode: next });
    toast(next === "cautious" ? "新会话将用谨慎模式:危险操作请求审批" : "新会话将用完整模式:直接执行", "ok");
    return;
  }
  const prev = state.mode;
  setState({ mode: next });
  try {
    const r = await api(ROUTES.mode(state.current), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ mode: next }),
    });
    setState({ mode: r.mode });
    toast(next === "cautious" ? "已切换为谨慎模式:危险操作将请求审批" : "已切换为完整模式:直接执行", "ok");
  } catch (e) {
    setState({ mode: prev });
    toast("切换模式失败:" + e.message, "err");
  }
}

export async function toggleMode() {
  const state = getState();
  return setModeTo(state.mode === "cautious" ? "full" : "cautious");
}

export async function pickModel(name) {
  const state = getState();
  if (name === state.model) return;
  const prev = state.model;
  setState({ model: name });
  syncReasoningToModel();
  if (!state.current) {
    const m = state.models.find((x) => x.name === name);
    if (m) setState({ ctxWindow: m.context_window || 0 });
    toast("新会话将使用模型 " + name, "");
    return;
  }
  try {
    const r = await api(ROUTES.model(state.current), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ model: name }),
    });
    if (r.context_window) setState({ ctxWindow: r.context_window });
    updateTokenUsage();
    toast("已切换模型 " + name + ",下次任务生效", "ok");
  } catch (e) {
    setState({ model: prev });
    toast("切换模型失败:" + e.message, "err");
  }
}

export function syncReasoningToModel() {
  const scale = thinkScale();
  const state = getState();
  let changed = false;
  if (!scale) {
    if (state.thinking || state.reasoningEffort) { setState({ thinking: "", reasoningEffort: "" }); changed = true; }
  } else if (!scale.some((s) => s.thinking === (state.thinking || "") && s.effort === (state.reasoningEffort || ""))) {
    setState({ thinking: "", reasoningEffort: "" });
    changed = true;
  }
  if (changed && state.current) persistReasoning();
}

export async function persistReasoning() {
  const state = getState();
  if (!state.current) return;
  try {
    await api(ROUTES.reasoning(state.current), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ thinking: state.thinking || "", reasoning_effort: state.reasoningEffort || "" }),
    });
    toast("思考强度已更新(下次任务生效)", "ok");
  } catch (e) {
    toast("更新思考强度失败:" + e.message, "err");
  }
}

export async function loadContext() {
  const state = getState();
  if (!state.current) { setState({ ctxInfo: null }); return null; }
  try {
    const r = await api(ROUTES.context(state.current));
    setState({ ctxInfo: r });
    return r;
  } catch (e) {
    setState({ ctxInfo: null });
    return null;
  }
}

export async function loadChildren() {
  const state = getState();
  if (!state.current) { setState({ children: [] }); return; }
  try {
    const children = await api(ROUTES.children(state.current));
    setState({ children, childrenActive: (children || []).some((c) => c.active) });
  } catch (e) { setState({ children: [] }); }
}

export async function loadJobs() {
  const state = getState();
  if (!state.current) { setState({ jobs: [] }); return; }
  try {
    const r = await api(ROUTES.jobs(state.current));
    setState({ jobs: r.jobs || [] });
  } catch (e) { setState({ jobs: [] }); }
}

function teamStateOf(r) {
  return {
    enabled: !!(r && r.enabled),
    tasks: (r && Array.isArray(r.tasks)) ? r.tasks : [],
    failure: (r && r.failure) || "",
  };
}

export async function loadTeam() {
  const id = getState().current;
  // No session yet: keep the new-session draft toggle as-is.
  if (!id) return null;
  try {
    const r = await api(ROUTES.team(id));
    if (getState().current !== id) return null;
    const team = teamStateOf(r);
    setState({ team });
    return team;
  } catch (e) {
    if (getState().current === id) {
      setState({ team: { enabled: false, tasks: [], failure: "任务板加载失败:" + (e && e.message ? e.message : String(e)) } });
    }
    return null;
  }
}

export async function setTeamEnabled(enabled) {
  const id = getState().current;
  if (!id) {
    // New session: remember the choice locally; send() carries it on the
    // first message so the created session starts with Team mode enabled.
    const team = { enabled: !!enabled, tasks: [], failure: "" };
    setState({ team });
    toast(team.enabled ? "新会话将开启团队模式（发送第一条消息时生效）" : "新会话将关闭团队模式", "ok");
    return team;
  }
  try {
    const r = await postJSON(ROUTES.team(id), { enabled: !!enabled });
    if (getState().current !== id) return null;
    const team = teamStateOf(r);
    setState({ team });
    toast(team.enabled ? "团队模式已开启(下次代理步骤生效)" : "团队模式已关闭", "ok");
    return team;
  } catch (e) {
    toast("切换团队模式失败:" + (e && e.message ? e.message : String(e)), "err");
    return null;
  }
}

export async function killJob(id) {
  try {
    const r = await api(ROUTES.jobKill(getState().current), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ job_id: id, reason: "从界面停止" }),
    });
    toast(r.killed ? "已请求停止,正在杀进程树" : "该命令已经不在运行了", r.killed ? "ok" : "");
  } catch (e) { toast("停止失败:" + e.message, "err"); }
  loadJobs();
}

export async function clearJobs() {
  try {
    await api(ROUTES.jobClear(getState().current), { method: "POST" });
  } catch (e) { toast("清除失败:" + e.message, "err"); return; }
  await loadJobs();
  if (!(getState().jobs || []).length) setState({ envOpen: false });
  loadSessions();
}

export async function decideApproval(id, decision) {
  try {
    await api(ROUTES.approval(id), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ decision }),
    });
  } catch (e) {
    toast("审批提交失败:" + e.message, "err");
    syncApprovals(); 
  }
}

export async function syncApprovals() {
  try {
    const list = await api(ROUTES.approvals);
    update((s) => {
      const serverIds = new Set((list || []).map((p) => p.id));
      const approvals = {};
      for (const id of Object.keys(s.approvals)) if (serverIds.has(id)) approvals[id] = s.approvals[id];
      for (const p of list || []) if (p && p.id) approvals[p.id] = p;
      let shown = s.approvalShown;
      if (!shown || !approvals[shown]) shown = Object.keys(approvals)[0] || null;
      return { ...s, approvals, approvalShown: shown };
    });
  } catch (e) {}
}

export async function loadStatus() {  try {
    const s = await api(ROUTES.status);
    const st = getState();
    const models = s.models || [];
    const defaultModel = s.default_model || (models[0] && models[0].name) || "";
    setState({
      port: s.web_port || 0,
      models,
      defaultModel,
      defaultCtxWindow: s.context_window || 0,
      model: (st.model && !models.some((x) => x.name === st.model)) ? defaultModel : st.model,
      ctxWindow: st.current ? st.ctxWindow : (s.context_window || 0),
      tokens: st.current ? st.tokens : 0,
    });
  } catch (e) {  }
}

export async function updateTokenUsage() {
  const state = getState();
  if (!state.current) { setState({ tokens: 0 }); return; }
  try {
    const data = await api(ROUTES.session(state.current));
    if (getState().current !== data.session.session_id) return; 
    setState({ tokens: data.tokens || 0, usageTokens: data.usage_tokens || 0 });
  } catch (e) {  }
}

const LS_CACHEHIT_KEY = "mini_code.cache_hit";
function cacheHitStore() {
  try { return JSON.parse(localStorage.getItem(LS_CACHEHIT_KEY) || "{}"); } catch (e) { return {}; }
}
export function rememberCacheHit(sid, prompt, cached, reported) {
  if (!sid || !prompt || prompt <= 0) return;
  const m = cacheHitStore();
  m[sid] = { p: prompt, c: cached || 0, r: !!reported };
  const keys = Object.keys(m);
  if (keys.length > 50) for (const k of keys.slice(0, keys.length - 50)) delete m[k]; 
  try { localStorage.setItem(LS_CACHEHIT_KEY, JSON.stringify(m)); } catch (e) {  }
}
function restoreCacheHit(sid) {
  const e = sid && cacheHitStore()[sid];
  setState({ cacheHit: e && e.p > 0 ? { prompt: e.p, cached: e.c, reported: e.r } : null });
}

export async function loadUserAvatar() {
  try {
    const r = await api(ROUTES.avatar);
    setState({ userAvatar: r.avatar || "" });
  } catch (e) {  }
}
export async function loadAgentAvatar() {
  try {
    const r = await api(ROUTES.agentAvatar);
    setState({ agentAvatar: r.avatar || "" });
  } catch (e) {  }
}
export async function saveUserAvatar(dataURL) {
  await api(ROUTES.avatar, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ avatar: dataURL }),
  });
  setState({ userAvatar: dataURL });
}
export async function saveAgentAvatar(dataURL) {
  await api(ROUTES.agentAvatar, {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ avatar: dataURL }),
  });
  setState({ agentAvatar: dataURL });
}

nav.selectSession = selectSession;

let notifyWanted = null;
let uiBooted = false;

export function markUIBooted() {
  uiBooted = true;
  flushNotifyJump();
}

export function openSessionFromNotify(sid) {
  if (!sid) return;
  notifyWanted = String(sid);
  flushNotifyJump();
}

function flushNotifyJump() {
  if (!uiBooted || !notifyWanted) return;
  const sid = notifyWanted;
  notifyWanted = null;
  selectSession(sid);
}

if (typeof window !== "undefined") {
  window.__mcOpenSession = openSessionFromNotify;
}

export const THINKING_PROVIDERS = new Set(["deepseek", "sglang", "vllm"]);
export const THINK_SCALE = {
  deepseek: [
    { label: "默认", thinking: "", effort: "" },
    { label: "off", thinking: "", effort: "off" },
    { label: "低", thinking: "", effort: "low" },
    { label: "中", thinking: "", effort: "high" },
    { label: "高", thinking: "", effort: "max" },
  ],
  sglang: [
    { label: "默认", thinking: "", effort: "" },
    { label: "off", thinking: "disabled", effort: "" },
    { label: "低", thinking: "", effort: "low" },
    { label: "中", thinking: "", effort: "medium" },
    { label: "高", thinking: "", effort: "xhigh" },
  ],
  vllm: [
    { label: "默认", thinking: "", effort: "" },
    { label: "off", thinking: "disabled", effort: "" },
    { label: "低", thinking: "", effort: "low" },
    { label: "中", thinking: "", effort: "medium" },
    { label: "高", thinking: "", effort: "xhigh" },
  ],
};

export function currentProvider() {
  const m = getState().models.find((x) => x.name === getState().model);
  return m ? m.provider : "";
}
export function thinkingSupported() { return THINKING_PROVIDERS.has(currentProvider()); }
export function thinkScale() { return THINK_SCALE[currentProvider()] || null; }
export function thinkIndex() {
  const scale = thinkScale();
  if (!scale) return 0;
  const st = getState();
  const i = scale.findIndex((s) => s.thinking === (st.thinking || "") && s.effort === (st.reasoningEffort || ""));
  return i < 0 ? 0 : i;
}
export function reasoningLabel() {
  const scale = thinkScale();
  if (!scale) return "";
  return "思考:" + scale[thinkIndex()].label;
}
