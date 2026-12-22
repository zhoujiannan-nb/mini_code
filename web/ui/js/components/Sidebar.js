import { h, Fragment } from "preact";
import { useRef, useState, useEffect } from "preact/hooks";
import htm from "htm";

import { useStore, setState, toast } from "../lib/store.js";
import { relTime } from "../lib/format.js";
import { cycleThemeMode, themeLabel } from "../lib/theme.js";
import { openSettings } from "../lib/settings.js";
import {
  selectSession, renameSession, deleteSession, archiveSession, detachWorkerForNewSession, resetToNew,
  openSuperSession,
  workerEmptyHint, workerBuckets, workerBucketId, workerLabel, WK_OTHER, WK_ARCHIVED,
  enterSelMode, exitSelMode, toggleSel, selAllVisible, bulkAction, setWorkerGroupOpen,
  createWorker, editSummary, renameWorker, deleteWorker,
} from "../lib/actions.js";

const html = htm.bind(h);

export function sessSkeleton() {
  return html`<div class="sess-list-skeleton">
    ${[0, 1, 2].map((i) => html`<div class="sess-item sess-skeleton" aria-hidden="true" key=${i}>
      <div class="sk sk-title"></div><div class="sk sk-meta"></div>
    </div>`)}
  </div>`;
}

function tailPath(p) {
  if (!p) return "";
  const segs = p.replace(/\\/g, "/").split("/").filter(Boolean);
  return segs.slice(-2).join("/");
}

function SessionItem({ s, selMode, checked }) {
  const current = useStore((x) => x.current);
  const busy = s.active || !!s.children_active || (s.jobs_running > 0);
  const dotClass = busy ? "running" : (["completed", "failed", "interrupted"].includes(s.status) ? s.status : "idle");
  const statusText = s.active ? "执行中" : (s.children_active ? "子任务中"
    : (s.jobs_running > 0 ? "后台运行中"
      : ({ completed: "已完成", failed: "失败", interrupted: "已中断" }[s.status] || "")));
  const inArchived = (s.worker_id || WK_OTHER) === WK_ARCHIVED;
  const onRowClick = (e) => {
    if (e.target.closest("button")) return;
    if (selMode) { toggleSel(s.session_id); return; }
    selectSession(s.session_id);
  };
  return html`<div class=${"sess-item" + (s.session_id === current && !selMode ? " active" : "") + (selMode && checked ? " sel" : "")}
    data-sid=${s.session_id}
    title=${s.work_dir || ""}
    onClick=${onRowClick}>
    ${selMode ? html`<span class=${"sess-check" + (checked ? " on" : "")} aria-hidden="true">
      <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor"
        stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round">
        ${checked ? html`<path d="m5 12.5 4.5 4.5L19 7.5" />` : null}
      </svg>
    </span>` : null}
    <div class="sess-main">
      <div class="sess-title-row">
        <div class="sess-title">${s.title || "未命名会话"}</div>
        <span class="sess-time">${relTime(s.updated_at)}</span>
      </div>
      <div class="sess-meta">
        <span class=${"s " + dotClass}></span>
        ${s.mode === "cautious" ? html`<span title="谨慎模式">🛡</span>` : null}
        ${statusText ? html`<span>${statusText}</span>` : null}
        <span>${s.message_count || 0} 条</span>
      </div>
    </div>
    ${selMode ? null : html`<${Fragment}>
      <button class="arch-btn" title=${inArchived ? "恢复到「其他」" : "归档会话(归档后才能删除)"}
        onClick=${(e) => { e.stopPropagation(); archiveSession(s.session_id, !inArchived); }}>
        <svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor"
          stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          ${inArchived
            ? html`<path d="M12 3v10M8 7l4-4 4 4" /><path d="M4 13v6h16v-6" />`
            : html`<path d="M3.5 5h17v4h-17zM5 9v9.5h14V9M9.5 13h5" />`}
        </svg>
      </button>
      <button class="rename-btn" title="重命名会话"
        onClick=${(e) => { e.stopPropagation(); renameSession(s.session_id, s.title); }}>✎</button>
      <button class="del-btn" title=${inArchived ? "删除会话" : "只有已归档的会话才能删除"}
        onClick=${(e) => { e.stopPropagation(); deleteSession(s.session_id, s.title); }}>✕</button>
    <//>`}
  </div>`;
}

function BrandMark() {
  return html`<span class="brand-mark" aria-hidden="true">
    <svg viewBox="-26 64 564 384" fill="none">
      <defs>
        <linearGradient id="bm-g" x1="20" y1="343" x2="483" y2="213" gradientUnits="userSpaceOnUse">
          <stop offset="0" stop-color="#5ec5ff"/><stop offset="1" stop-color="#a06bff"/>
        </linearGradient>
        <radialGradient id="bm-sat" cx="0.5" cy="0.5" r="0.5">
          <stop offset="0" stop-color="#ffffff"/><stop offset="0.35" stop-color="#9fd0ff"/>
          <stop offset="1" stop-color="#4f7dff" stop-opacity="0"/>
        </radialGradient>
      </defs>
      <ellipse cx="256" cy="278" rx="236" ry="104" stroke="url(#bm-g)" stroke-opacity="0.38"
        stroke-width="18" transform="rotate(-16 256 278)"/>
      <rect x="64" y="64" width="384" height="384" rx="88" fill="var(--ink)"/>
      <rect x="65.5" y="65.5" width="381" height="381" rx="86.5" stroke="var(--border)"
        stroke-opacity="0.6" stroke-width="3"/>
      <g transform="translate(256 256) scale(0.66) skewX(-9) translate(-256 -256)">
        <polygon fill="var(--ink-fg)"
          points="148,356 148,156 212,156 256,244 300,156 364,156 364,356 316,356 316,232 256,320 196,232 196,356"/>
      </g>
      <path d="M482.8 213 A236 104 -16 0 1 29.2 343" stroke="url(#bm-g)" stroke-width="22" stroke-linecap="round"/>
      <circle cx="342" cy="358" r="40" fill="url(#bm-sat)"/>
      <circle cx="342" cy="358" r="15" fill="#f2f8ff"/>
    </svg></span>`;
}

const IS_MAC = typeof navigator !== "undefined"
  && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent || "");

function EmptyHistory({ sub }) {
  return html`<div class="sess-empty-state">
    <svg class="ses-art" viewBox="0 0 96 72" fill="none" aria-hidden="true">
      <path d="M10 20c0-3.3 2.7-6 6-6h16l6 7h32c3.3 0 6 2.7 6 6v27c0 3.3-2.7 6-6 6H16c-3.3 0-6-2.7-6-6V20Z"
        fill="var(--surface)" stroke="var(--border2)" stroke-width="2"/>
      <path d="M10 30h66" stroke="var(--border2)" stroke-width="2"/>
      <circle cx="66" cy="46" r="13" fill="var(--side)" stroke="var(--border2)" stroke-width="2"/>
      <path d="M66 39.5V46l4.5 3" stroke="var(--text3)" stroke-width="2" stroke-linecap="round"/>
    </svg>
    <div class="ses-title">还没有历史会话</div>
    <div class="ses-sub">${sub}</div>
  </div>`;
}

function WorkerCtxMenu() {
  const menu = useStore((s) => s.workerCtxMenu);
  if (!menu) return null;
  const close = () => setState({ workerCtxMenu: null });
  const run = (fn) => { close(); fn(); };
  const canEdit = !menu.builtin && !menu.reserved;
  const canDelete = !menu.builtin && !menu.reserved;
  return html`<div class="wk-ctx" id="worker-ctx-menu" style=${{ left: menu.x + "px", top: menu.y + "px" }}
    onClick=${(e) => e.stopPropagation()} onContextMenu=${(e) => e.preventDefault()}>
    <div class="wk-ctx-title">${menu.name}</div>
    ${canEdit ? html`<${Fragment}>
      <button class="wk-ctx-item" data-act="rename" onClick=${() => run(() => renameWorker(menu.workerId))}>✎ 改名</button>
      <button class="wk-ctx-item" data-act="summary" onClick=${() => run(() => editSummary(menu.workerId))}>✎ 编辑摘要</button>
    <//>` : null}
    ${canDelete ? html`<button class="wk-ctx-item danger" data-act="delete"
      onClick=${() => run(() => deleteWorker(menu.workerId))}>🗑 删除工作区</button>` : null}
    ${!canDelete ? html`<div class="wk-ctx-tip">${menu.reserved ? "固定工作区不能改名或删除" : "内置工作区不能改名或删除"}</div>` : null}
    <div class="wk-ctx-sep"></div>
    <button class="wk-ctx-item" data-act="new" onClick=${() => run(createWorker)}>＋ 新建工作区</button>
  </div>`;
}

export function Sidebar() {
  const sessions = useStore((s) => s.sessions);
  const workers = useStore((s) => s.workers);
  const expandedWorkers = useStore((s) => s.expandedWorkers);
  const loading = useStore((s) => s.sessionsLoading);
  const error = useStore((s) => s.sessionsError);
  const sessSort = useStore((s) => s.sessSort);
  const themeMode = useStore((s) => s.themeMode);
  const currentRole = useStore((s) => s.currentRole);
  const superOwned = useStore((s) => s.superOwned);
  const selMode = useStore((s) => s.selMode);
  const selIds = useStore((s) => s.selIds);
  const bulkBusy = useStore((s) => s.bulkBusy);
  const current = useStore((s) => s.current);
  const [query, setQuery] = useState("");
  const [searchOpen, setSearchOpen] = useState(false);
  const searchRef = useRef(null);

  useEffect(() => {
    if (!current) return;
    const list = document.getElementById("sess-list");
    if (!list) return;
    const row = Array.from(list.querySelectorAll(".sess-item")).find((el) => el.getAttribute("data-sid") === current);
    if (row && typeof row.scrollIntoView === "function") row.scrollIntoView({ block: "nearest" });
  }, [current, expandedWorkers]);

  const onTheme = () => {
    const next = cycleThemeMode();
    setState({ themeMode: next });
    toast("主题:" + themeLabel(next), "ok");
  };
  const tmode = themeMode || "system";

  const openGroupMenu = (e, g) => {
    e.preventDefault();
    e.stopPropagation();
    const vw = (typeof window !== "undefined" && window.innerWidth) || 1024;
    const vh = (typeof window !== "undefined" && window.innerHeight) || 768;
    const x = Math.max(8, Math.min(e.clientX || 0, vw - 200));
    const y = Math.max(8, Math.min(e.clientY || 0, vh - 190));
    setState({ workerCtxMenu: { workerId: g.id, name: g.name, builtin: g.builtin, reserved: g.reserved, x, y } });
  };
  const toggleSearch = () => {
    setSearchOpen((v) => {
      if (!v) requestAnimationFrame(() => searchRef.current && searchRef.current.focus());
      return !v;
    });
  };

  const q = query.trim().toLowerCase();
  const allSessions = sessions || [];
  let shown = q ? allSessions.filter((s) => String(s.title || "").toLowerCase().includes(q)) : allSessions.slice();
  if (sessSort === "oldest") shown.reverse();
  else if (sessSort === "title") shown.sort((a, b) => String(a.title || "").localeCompare(String(b.title || ""), "zh"));

  const byWorker = {};
  for (const s of shown) {
    const id = s.worker_id || WK_OTHER;
    if (!byWorker[id]) byWorker[id] = [];
    byWorker[id].push(s);
  }
  const groups = workerBuckets().map((w) => ({
    id: w.worker_id,
    name: w.name || workerLabel(w.worker_id),
    builtin: !!w.builtin,
    reserved: !!w.reserved,
  }));
  const seenGroups = new Set(groups.map((g) => g.id));
  for (const s of shown) {
    const id = s.worker_id || WK_OTHER;
    if (seenGroups.has(id)) continue;
    seenGroups.add(id);
    groups.push({ id, name: workerLabel(id), builtin: false, reserved: false });
  }
  const visibleGroups = groups.filter((g) => !q || (byWorker[g.id] && byWorker[g.id].length > 0));

  const shownIds = shown.map((s) => s.session_id);
  const selCount = selIds.length;
  const allChecked = shownIds.length > 0 && shownIds.every((id) => selIds.includes(id));
  const selectedSessions = selIds.map((id) => allSessions.find((s) => s.session_id === id)).filter(Boolean);
  const allArchivedSelected = selectedSessions.length > 0 && selectedSessions.every((s) => s.worker_id === WK_ARCHIVED);

  let list;
  if (loading) list = sessSkeleton();
  else if (error) {
    list = html`<div class="empty-hint">会话列表没刷出来：${error}<br />30s 轮询会自动重试</div>`;
  } else if (!allSessions.length) {
    const hint = workerEmptyHint();
    const sub = workerBucketId() === WK_OTHER ? "开始一个新的对话吧" : (hint.split("\n")[1] || "");
    list = html`<${EmptyHistory} sub=${sub} />`;
  } else if (q && !visibleGroups.length) {
    list = html`<div class="empty-hint">没有标题含「${query.trim()}」的会话</div>`;
  } else {
    list = visibleGroups.map((g) => {
      const open = q ? true : !!(expandedWorkers && expandedWorkers[g.id]);
      const items = byWorker[g.id] || [];
      const busyCount = items.filter((s) => s.active || s.children_active).length;
      return html`<details class="wk-group" key=${g.id} open=${open}>
        <summary class="wk-group-hd" title=${g.name}
          onClick=${(e) => { e.preventDefault(); setWorkerGroupOpen(g.id, !open); }}
          onContextMenu=${(e) => openGroupMenu(e, g)}>
          <svg class="wk-group-ico" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor"
            stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            ${g.id === WK_ARCHIVED
              ? html`<path d="M3.5 5h17v4h-17zM5 9v9.5h14V9M9.5 13h5" />`
              : g.id === WK_OTHER
                ? html`<path d="M4.2 4.2h15.6v15.6H4.2z" stroke-dasharray="3.6 3" />`
                : html`<path d="M4 7.2A2.2 2.2 0 0 1 6.2 5h3.4l1.8 2.2H17.8A2.2 2.2 0 0 1 20 9.4v7.4A2.2 2.2 0 0 1 17.8 19H6.2A2.2 2.2 0 0 1 4 16.8V7.2Z" />`}
          </svg>
          <span class="wk-group-name">${g.name}</span>
          ${busyCount ? html`<span class="wk-group-dot running" title=${busyCount + " 个会话执行中"}></span>` : null}
          <span class="wk-group-n">${items.length}</span>
          <svg class="wk-group-arrow" viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor"
            stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="m9 6 6 6-6 6" />
          </svg>
        </summary>
        <div class="wk-group-body">
          ${items.length
            ? items.map((s) => html`<${SessionItem} key=${s.session_id} s=${s}
              selMode=${selMode} checked=${selIds.includes(s.session_id)} />`)
            : html`<div class="wk-group-empty">还没有会话</div>`}
        </div>
      </details>`;
    });
  }

  return html`<aside>
    <div class="brand">
      <${BrandMark} />
      <div class="logo">Mini Code</div>
      <span class="brand-flex"></span>
      <button class="brand-theme" id="btn-theme" title=${"切换主题:浅色 / 深色 / 跟随系统(当前:" + themeLabel(tmode) + ")"}
        onClick=${onTheme}>
        ${tmode === "dark" ? html`<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor"
          stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M20 13.5A8.5 8.5 0 1 1 10.5 4 6.8 6.8 0 0 0 20 13.5Z" /></svg>`
          : tmode === "system" ? html`<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor"
          stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <rect x="3" y="4.5" width="18" height="12.5" rx="2" /><path d="M9 20.5h6" /></svg>`
          : html`<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor"
          stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <circle cx="12" cy="12" r="4.2" />
          <path d="M12 2.8v2.4M12 18.8v2.4M2.8 12h2.4M18.8 12h2.4M5.5 5.5l1.7 1.7M16.8 16.8l1.7 1.7M18.5 5.5l-1.7 1.7M7.2 16.8l-1.7 1.7" /></svg>`}
      </button>
    </div>
    <button class="new-btn" id="btn-new" title="新建会话（落在当前选中的工作区;快捷键 Ctrl/⌘+K）"
      onClick=${() => { detachWorkerForNewSession(); resetToNew(); }}>
      <span class="nb-plus">＋</span><span class="nb-label">新建会话</span>
      <kbd class="nb-kbd">${IS_MAC ? "⌘ K" : "Ctrl K"}</kbd>
    </button>
    <button class=${"super-entry" + (currentRole === "super" || superOwned ? " on" : "")} id="btn-super"
      title="Super-Agent:分派任务的总控会话(worker / 定时任务 / 消息通道 / 进程 / 审计)"
      onClick=${openSuperSession}>
      <svg class="nb-ico" viewBox="0 0 24 24" aria-hidden="true">
        <circle cx="12" cy="5" r="2.3" /><circle cx="5" cy="18" r="2.3" /><circle cx="19" cy="18" r="2.3" />
        <path d="M12 7.3 6.4 15.9M12 7.3l5.6 8.6M7.3 18h9.4" />
      </svg>
      Super-Agent
    </button>
    <div class="sess-head">
      <span class="sh-label" title="按工作区分组,点工作区展开或收起会话">工作区</span>
      <span class="sh-info" title=${"共 " + allSessions.length + " 个会话;顺序可点聊天区右上角「排序」切换"}>
        <svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor"
          stroke-width="1.8" stroke-linecap="round" aria-hidden="true">
          <circle cx="12" cy="12" r="8.6" /><path d="M12 11v5.2" /><circle cx="12" cy="7.8" r=".4" fill="currentColor" />
        </svg>
      </span>
      <span class="sh-flex"></span>
      <button class=${"sh-btn" + (selMode ? " on" : "")} id="btn-sel-mode"
        title=${selMode ? "退出批量管理" : "批量管理:勾选会话后批量归档 / 删除"}
        onClick=${() => { selMode ? exitSelMode() : enterSelMode(); }}>
        <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor"
          stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <rect x="3.5" y="3.5" width="17" height="17" rx="3.5" />
          <path d="m8 12.2 2.8 2.8L16.5 9" />
        </svg>
      </button>
      <button class="sh-btn" id="btn-search-toggle" title=${searchOpen ? "收起搜索" : "搜索会话标题"}
        onClick=${toggleSearch}>
        <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor"
          stroke-width="1.8" stroke-linecap="round" aria-hidden="true">
          <circle cx="11" cy="11" r="6.5" /><path d="m16 16 4.5 4.5" />
        </svg>
      </button>
      <button class="sh-btn" id="btn-new-worker" title="新建工作区" onClick=${createWorker}>
        <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor"
          stroke-width="2" stroke-linecap="round" aria-hidden="true">
          <path d="M12 5v14M5 12h14" />
        </svg>
      </button>
    </div>
    ${searchOpen ? html`<div class="sess-search">
      <input ref=${searchRef} type="text" value=${query} placeholder="搜索会话标题…"
        onInput=${(e) => setQuery(e.target.value)}
        onKeyDown=${(e) => { if (e.key === "Escape") { setQuery(""); setSearchOpen(false); } }} />
      ${query ? html`<button class="ss-clear" title="清空" onClick=${() => setQuery("")}>✕</button>` : null}
    </div>` : null}
    ${selMode ? html`<div class="sess-bulkbar">
      <button class="bb-all" title=${allChecked ? "取消全选" : "全选当前列表"}
        onClick=${() => selAllVisible(shownIds)}>${allChecked ? "全不选" : "全选"}</button>
      <span class="bb-count">已选 ${selCount} 个</span>
      <span class="bb-flex"></span>
      ${allArchivedSelected ? html`<${Fragment}>
        <button class="bb-btn" disabled=${bulkBusy || !selCount} title="把选中的已归档会话恢复到「其他」"
          onClick=${() => bulkAction("unarchive")}>恢复</button>
        <button class="bb-btn bb-danger" disabled=${bulkBusy || !selCount} title="删除选中的已归档会话(不可恢复)"
          onClick=${() => bulkAction("delete")}>删除</button>
      <//>` : html`<button class="bb-btn" disabled=${bulkBusy || !selCount} title="把选中的会话移入「已归档」"
        onClick=${() => bulkAction("archive")}>归档</button>`}
      <button class="bb-btn bb-exit" title="退出批量管理" onClick=${exitSelMode}>退出</button>
    </div>` : null}
    <div class=${"sess-list" + (selMode ? " selecting" : "")} id="sess-list">${list}</div>
    <button class="nav-btn" id="btn-settings" title="打开设置" onClick=${openSettings}>
      <svg class="nb-ico" viewBox="0 0 24 24" aria-hidden="true">
        <circle cx="12" cy="12" r="3.1" />
        <path d="M12 2.8v3M12 18.2v3M2.8 12h3M18.2 12h3M5.5 5.5l2.1 2.1M16.4 16.4l2.1 2.1M18.5 5.5l-2.1 2.1M7.6 16.4l-2.1 2.1" />
      </svg>
      设置
    </button>
    <${WorkerCtxMenu} />
  </aside>`;
}
