import { h } from "preact";
import { useState, useEffect, useRef } from "preact/hooks";
import htm from "htm";

import { useStore, setState, getState, toast, toggleCtxPanel } from "../lib/store.js";
import { ROUTES, api } from "../lib/api.js";
import {
  send, sendSteer, sendCompact, stop, loadContext, setModeTo,
  pickModel, persistReasoning, thinkScale, thinkIndex, thinkingSupported,
  reasoningLabel, currentProvider, setTeamEnabled,
} from "../lib/actions.js";
import { fsTokenAt, fsRecent, fsRemember } from "../lib/files.js";
import { fileToDataURL, MAX_IMAGES, MAX_IMAGE_BYTES } from "../lib/images.js";
import { fmtK, fmtK2, fmtTok, fmtDurMs, paintSpeed } from "../lib/format.js";
import { FsPicker } from "./FsPicker.js";

const html = htm.bind(h);

export function Composer() {
  const running = useStore((s) => s.running);
  const childrenActive = useStore((s) => s.childrenActive);
  const model = useStore((s) => s.model);
  const models = useStore((s) => s.models);
  const defaultModel = useStore((s) => s.defaultModel);
  const ctxWindow = useStore((s) => s.ctxWindow);
  const tokens = useStore((s) => s.tokens);
  const usageTokens = useStore((s) => s.usageTokens);
  const speed = useStore((s) => s.speed);
  const speedAccurate = useStore((s) => s.speedAccurate);
  const current = useStore((s) => s.current);
  const thinking = useStore((s) => s.thinking);
  const reasoningEffort = useStore((s) => s.reasoningEffort);
  const seed = useStore((s) => s.composerSeed);
  const mode = useStore((s) => s.mode);
  const compacting = useStore((s) => s.compacting);
  const parentId = useStore((s) => s.parentId);
  const currentRole = useStore((s) => s.currentRole);
  const team = useStore((s) => s.team) || { enabled: false };
  const showTeam = !parentId && currentRole !== "super";

  const [value, setValue] = useState("");
  const [images, setImages] = useState([]);
  const [modelMenu, setModelMenu] = useState(false);
  const [thinkPop, setThinkPop] = useState(false);
  const [modeMenu, setModeMenu] = useState(false);
  const sendMode = useStore((s) => s.sendMode);
  const inputTip = useStore((s) => s.inputTip);
  const [fs, setFs] = useState({ open: false, q: "", hits: [], sel: 0, indexing: false, err: "" });
  const [cmd, setCmd] = useState({ open: false, sel: 0 });

  const taRef = useRef(null);
  const fileRef = useRef(null);
  const clickTimer = useRef(null);
  const fsTimer = useRef(null);
  const fsSeq = useRef(0);
  const valueRef = useRef("");
  valueRef.current = value;

  useEffect(() => {
    const ta = taRef.current;
    if (!ta) return;
    ta.style.height = "auto";
    ta.style.height = Math.min(ta.scrollHeight, 160) + "px";
  }, [value]);

  useEffect(() => {
    if (!seed || !taRef.current) return;
    setValue(seed.text || "");
    taRef.current.focus();
    const n = (seed.text || "").length;
    taRef.current.setSelectionRange(n, n);
  }, [seed]);

  useEffect(() => {
    const onDoc = (e) => {
      if (e.target.closest && (e.target.closest(".model-menu-wrap") || e.target.closest("#think-pill"))) {  }
      else { setModelMenu(false); setThinkPop(false); }
      if (!(e.target.closest && e.target.closest(".mode-menu-wrap"))) setModeMenu(false);
    };
    document.addEventListener("click", onDoc);
    return () => document.removeEventListener("click", onDoc);
  }, []);

  const hasDraft = value.trim() !== "" || images.length > 0;
  const doSend = async () => {
    const text = value.trim();
    const imgs = images.slice();
    if (compacting) { toast("压缩进行中,输入暂不可用", "err"); return; }
    if (!text && imgs.length === 0) return;
    if (text === "@compact" || text.startsWith("@compact ") || text === "/compact" || text.startsWith("/compact ")) {
      setValue("");
      setImages([]);
      closeFs();
      await send(text, []);
      return;
    }
    if (running) {
      if (!text) return;
      if (imgs.length) { toast("插话不能带图片,请等任务结束后再发", "err"); return; }
      setValue("");
      closeFs();
      await sendSteer(text);
      return;
    }
    setValue("");
    setImages([]);
    closeFs();
    await send(text, imgs);
  };

  const onKeyDown = (e) => {
    if (cmd.open) {
      if (e.key === "Escape") { e.preventDefault(); setCmd({ open: false, sel: 0 }); return; }
      if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); cmdInsert(); return; }
      if (e.key === "Tab") { e.preventDefault(); cmdInsert(); return; }
    }
    if (fs.open) {
      if (e.key === "ArrowDown") { e.preventDefault(); fsMove(1); return; }
      if (e.key === "ArrowUp") { e.preventDefault(); fsMove(-1); return; }
      if (e.key === "Escape") { e.preventDefault(); closeFs(); return; }
      if (e.key === "Enter" && !e.shiftKey) {
        e.preventDefault();
        if (fs.hits.length) fsInsert(fs.sel);
        else { closeFs(); doSend(); } 
        return;
      }
    }
    const wantSend = sendMode === "shift" ? (e.key === "Enter" && e.shiftKey)
      : (e.key === "Enter" && !e.shiftKey);
    if (wantSend) { e.preventDefault(); doSend(); }
  };

  const addImageFiles = async (files) => {
    const next = images.slice();
    for (const f of files) {
      if (!f || !f.type || !f.type.startsWith("image/")) continue;
      if (next.length >= MAX_IMAGES) { toast("最多 " + MAX_IMAGES + " 张截图", "err"); break; }
      try {
        const dataUrl = await fileToDataURL(f);
        if (dataUrl.length > MAX_IMAGE_BYTES) { toast("图片过大,已跳过", "err"); continue; }
        next.push(dataUrl);
      } catch (e) { toast(e.message, "err"); }
    }
    setImages(next);
  };

  const onPaste = (e) => {
    const items = e.clipboardData && e.clipboardData.items;
    if (!items) return;
    const files = [];
    for (const it of items) {
      if (it.type && it.type.startsWith("image/")) {
        const f = it.getAsFile();
        if (f) files.push(f);
      }
    }
    if (files.length) { e.preventDefault(); addImageFiles(files); }
  };

  const openFs = (query) => {
    setFs((s) => ({ ...s, open: true, sel: 0, q: query, err: "" }));
    clearTimeout(fsTimer.current);
    fsTimer.current = setTimeout(() => fsDoFetch(query), 150);
  };
  const closeFs = () => {
    clearTimeout(fsTimer.current);
    fsSeq.current++;
    setFs((s) => (s.open ? { ...s, open: false } : s));
  };
  const fsCheckInput = () => {
    const ta = taRef.current;
    if (!ta) return;
    const tok = fsTokenAt(ta.value, ta.selectionStart);
    if (tok && "compact".startsWith(tok.query.toLowerCase()) && tok.query.length < 7) {
      closeFs();
      setCmd({ open: true, sel: 0 });
      return;
    }
    setCmd((c) => (c.open ? { ...c, open: false } : c));
    if (tok) openFs(tok.query);
    else if (fs.open) closeFs();
  };
  const cmdInsert = () => {
    const ta = taRef.current;
    if (!ta) return;
    const tok = fsTokenAt(ta.value, ta.selectionStart);
    const start = tok ? tok.start : ta.selectionStart;
    const nextValue = ta.value.slice(0, start) + "@compact " + ta.value.slice(ta.selectionStart);
    setValue(nextValue);
    setCmd({ open: false, sel: 0 });
    const pos = start + "@compact ".length;
    requestAnimationFrame(() => {
      const el = taRef.current;
      if (!el) return;
      el.focus();
      el.setSelectionRange(pos, pos);
    });
  };
  const fsDoFetch = async (query) => {
    const seq = ++fsSeq.current;
    let data;
    try {
      data = await api(ROUTES.fsSearch(query, 20));
    } catch (e) {
      if (seq === fsSeq.current) setFs((s) => ({ ...s, open: true, err: "搜索失败:" + e.message, hits: [] }));
      return;
    }
    if (seq !== fsSeq.current) return;
    let hits = data.dirs || [];
    if (query === "") {
      const rec = fsRecent().filter((p) => !hits.some((h) => h.path === p));
      hits = rec.map((p) => ({ path: p, name: p.split(/[\\/]/).filter(Boolean).pop() || p, parent: "" })).concat(hits);
    }
    setFs((s) => ({ ...s, open: true, hits, sel: 0, indexing: !!data.indexing, err: "" }));
    if (data.indexing) {
      fsTimer.current = setTimeout(() => { if (fsSeq.current === seq) fsDoFetch(query); }, 1500);
    }
  };
  const fsMove = (d) => {
    setFs((s) => {
      if (!s.hits.length) return s;
      const sel = (s.sel + d + s.hits.length) % s.hits.length;
      return { ...s, sel };
    });
  };
  const fsInsert = (i) => {
    const h = fs.hits[i];
    const ta = taRef.current;
    if (!h || !ta) return;
    const caret = ta.selectionStart;
    const tok = fsTokenAt(ta.value, caret);
    const start = tok ? tok.start : caret;
    const before = ta.value.slice(0, start);
    const after = ta.value.slice(caret);
    const nextValue = before + h.path + " " + after;
    setValue(nextValue);
    const pos = (before + h.path + " ").length;
    requestAnimationFrame(() => {
      const el = taRef.current;
      if (!el) return;
      el.focus();
      el.setSelectionRange(pos, pos);
    });
    fsRemember(h.path);
    closeFs();
  };

  const modelName = (models.find((m) => m.name === model) || {}).name || model || "默认";
  const cap = ctxWindow || 0;
  const ctxPct = cap > 0 ? Math.min(999, Math.round((tokens || 0) * 100 / cap)) : 0;
  const tokenWarn = cap > 0 && (tokens || 0) / cap >= 0.8;
  const meterTitle = "上下文占用:" + (tokens ? fmtK2(tokens) : "0") + (cap ? " / " + fmtK2(cap) : "")
    + "(" + ctxPct + "%),接近上限时自动压缩";
  const speedShort = speed > 0 ? (speed >= 100 ? Math.round(speed) : Math.round(speed * 10) / 10) + " tok/s" : "";
  const tokenPillText = fmtTok(usageTokens) || "0 tok";

  const openThinkingPop = () => {
    setThinkPop(true);
    setModelMenu(false);
  };

  const ctxInfo = useStore((s) => s.ctxInfo);
  const prevRun = useRef(false);
  useEffect(() => {
    if (prevRun.current && !running && getState().current) loadContext();
    prevRun.current = running;
  }, [running]);
  useEffect(() => {
    if (current && !getState().ctxInfo) loadContext();
  }, [current]);
  const stats = (ctxInfo && ctxInfo.stats) || {};
  const speedText = paintSpeed(speed, speedAccurate);
  const roundsN = ((ctxInfo && ctxInfo.rounds) || []).length;
  const stepsN = (ctxInfo && ctxInfo.steps) || 0;

  const [sessPop, setSessPop] = useState(false);
  useEffect(() => {
    if (!sessPop) return undefined;
    const onDoc = (e) => {
      if (!e.target || !e.target.closest || !e.target.closest(".sess-pop-wrap")) setSessPop(false);
    };
    document.addEventListener("click", onDoc, true);
    return () => document.removeEventListener("click", onDoc, true);
  }, [sessPop]);

  const scale = thinkScale();
  const idx = thinkIndex();
  const max = scale ? scale.length - 1 : 0;
  const pct = max > 0 ? Math.round(idx / max * 100) : 0;
  const provider = currentProvider();

  const onModelClick = () => {
    if (clickTimer.current) {
      clearTimeout(clickTimer.current);
      clickTimer.current = null;
      openThinkingPop();
      return;
    }
    clickTimer.current = setTimeout(() => {
      clickTimer.current = null;
      setModelMenu((v) => !v);
      setThinkPop(false);
    }, 230);
  };

  const onEffortInput = (e) => {
    if (!scale) return;
    let i = parseInt(e.target.value, 10);
    if (isNaN(i) || i < 0) i = 0;
    if (i >= scale.length) i = scale.length - 1;
    setState({ thinking: scale[i].thinking, reasoningEffort: scale[i].effort });
  };

  const modelTitle = (current
    ? "当前会话模型:" + modelName + "(切换后下次任务生效)"
    : "新会话使用的模型(下一条消息生效)") + " · 单击切换模型,双击调整思考强度";
  const modeTitle = (mode === "cautious" ? "当前:谨慎模式(危险操作需审批)" : "当前:完整模式(直接执行)")
    + (current ? "" : "(对新会话生效)");
  const modeLabel = mode === "cautious" ? "谨慎模式" : "完整模式";
  const teamTitle = current
    ? (team.enabled ? "团队协作已开启:点击菜单可关闭(下次代理步骤生效)" : "团队协作已关闭:点击菜单可开启,Lead 会拆分任务并并行委派子代理")
    : (team.enabled ? "新会话将开启团队协作:点击菜单可关闭" : "新会话可开启团队协作:Lead 拆分任务并并行委派子代理,首条消息生效");
  const modeButtonTitle = modeTitle + (showTeam ? " · " + teamTitle : "");

  const isCmdDraft = value.trimStart().startsWith("@compact");
  return html`<div class="composer">
    <${FsPicker} open=${fs.open} q=${fs.q} hits=${fs.hits} sel=${fs.sel}
      indexing=${fs.indexing} err=${fs.err} onPick=${fsInsert}
      onHover=${(i) => setFs((s) => ({ ...s, sel: i }))} />
    ${cmd.open ? html`<div class="fs-picker cmd-picker" id="cmd-picker">
      <div class="fs-head">
        <span>⚡ 命令</span>
        <span class="fs-hint">Enter/Tab 确认 · Esc 取消</span>
      </div>
      <div class="fs-list">
        <div class="fs-item sel" onMouseDown=${(e) => { e.preventDefault(); cmdInsert(); }}>
          <div class="fs-name"><span class="cmd-chip">@compact</span> 手动压缩上下文</div>
          <div class="fs-path">立即摘要重建;可空格后跟焦点指令 · 任务运行中则排队</div>
        </div>
      </div>
    </div>` : null}
    <div class="composer-box">
      <div class="img-previews" id="img-previews" hidden=${images.length === 0}>
        ${images.map((u, i) => html`<div class="img-prev" key=${i}>
          <img src=${u} alt="截图" />
          <button class="rm" title="移除" onClick=${() => setImages(images.filter((_, k) => k !== i))}>×</button>
        </div>`)}
      </div>
      <textarea id="input" rows="1" ref=${taRef} value=${value}
        disabled=${compacting}
        class=${(compacting ? "compacting " : "") + (isCmdDraft ? "cmd-draft" : "")}
        placeholder=${compacting ? (running ? "正在压缩上下文(排队中),完成前输入暂不可用…" : "正在压缩上下文,请稍候…") : running ? "插话一句,下一步生效…(Enter 注入) · @compact 手动压缩" : (inputTip || "输入任务…(@compact 手动压缩)")}
        onInput=${(e) => { setValue(e.target.value); fsCheckInput(); }}
        onKeyDown=${onKeyDown}
        onPaste=${onPaste}
        onBlur=${() => { closeFs(); setCmd({ open: false, sel: 0 }); }}></textarea>
      <div class="composer-row">
        <button class="plus-btn" id="btn-plus" title="添加图片(也可直接 Ctrl+V 粘贴)"
          onClick=${() => fileRef.current && fileRef.current.click()}>
          <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
            <path d="M8 2.5v11M2.5 8h11" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" />
          </svg>
        </button>
        <span class="mode-menu-wrap">
          <button class=${"chip-btn mode-chip" + (modeMenu ? " open" : "") + (showTeam && team.enabled ? " team-on" : "")}
            id="btn-mode" title=${modeButtonTitle} aria-haspopup="true" aria-expanded=${modeMenu ? "true" : "false"}
            onClick=${(e) => { e.stopPropagation(); setModeMenu((v) => !v); }}>
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor"
              stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M4 7.2A2.2 2.2 0 0 1 6.2 5h3.4l1.8 2.2H17.8A2.2 2.2 0 0 1 20 9.4v7.4A2.2 2.2 0 0 1 17.8 19H6.2A2.2 2.2 0 0 1 4 16.8V7.2Z" />
              <path d="M4 10.5h16" />
            </svg>
            <span id="mode-label">${modeLabel}</span>
            ${showTeam ? html`<span class="mode-chip-sep" aria-hidden="true"></span>
              <span id="team-label" class=${"mode-chip-team" + (team.enabled ? " on" : "")}>${team.enabled ? "团队开" : "团队关"}</span>` : null}
            <span class="chev">⌄</span>
          </button>
          ${modeMenu ? html`<div class="mode-menu" id="mode-menu">
            <div class="mdm-head">执行模式</div>
            <button class=${"mdm-item" + (mode === "full" ? " cur" : "")} onClick=${() => { setModeMenu(false); setModeTo("full"); }}>
              <svg class="mb-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M13 3 5.5 13.5H11L10 21l7.5-10.5H12L13 3Z" /></svg>
              <span class="mdm-name">完整模式</span><span class="mdm-sub">直接执行</span>
              ${mode === "full" ? html`<span class="mdm-tick">✓</span>` : null}
            </button>
            <button class=${"mdm-item" + (mode === "cautious" ? " cur" : "")} onClick=${() => { setModeMenu(false); setModeTo("cautious"); }}>
              <svg class="mb-ico" viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3 5 6v5c0 4.4 3 8.4 7 10 4-1.6 7-5.6 7-10V6l-7-3Z" /></svg>
              <span class="mdm-name">谨慎模式</span><span class="mdm-sub">危险操作需审批</span>
              ${mode === "cautious" ? html`<span class="mdm-tick">✓</span>` : null}
            </button>
            ${showTeam ? html`<div class="mdm-sep" aria-hidden="true"></div>
              <div class="mdm-head">团队协作</div>
              <button class=${"mdm-team-item" + (team.enabled ? " on" : "")} id="btn-team-mode"
                role="switch" aria-checked=${team.enabled ? "true" : "false"}
                title=${teamTitle}
                onClick=${() => setTeamEnabled(!team.enabled)}>
                <svg class="mb-ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" aria-hidden="true">
                  <circle cx="9" cy="8" r="3" />
                  <path d="M3.5 19a5.5 5.5 0 0 1 11 0" />
                  <circle cx="17.5" cy="9" r="2.2" />
                  <path d="M15.5 19a4.5 4.5 0 0 1 5-4.2" />
                </svg>
                <span class="mdm-team-text">
                  <span class="mdm-name">团队协作</span>
                  <span class="mdm-team-sub">${team.enabled ? "Lead 拆分任务并并行委派子代理" : "关闭时由单代理串行执行"}</span>
                </span>
                <span class="mdm-switch" aria-hidden="true"><i></i></span>
                <span class="sr-only" id="team-menu-state">${team.enabled ? "已开启" : "已关闭"}</span>
              </button>` : null}
          </div>` : null}
        </span>
        <span class="row-flex"></span>
        <div class="model-menu-wrap">
          <button class="model-inline-btn" id="btn-model" title=${modelTitle} onClick=${onModelClick}>
            <span id="model-name">${modelName}</span>
            <span class="chev">⌄</span>
          </button>
          <div class=${"model-menu" + (modelMenu ? " open" : "")} id="model-menu">
            ${modelMenu ? (models.length
              ? models.map((m) => html`<div class=${"mm-item" + (m.name === model ? " cur" : "")} data-name=${m.name}
                  key=${m.name} onClick=${() => { setModelMenu(false); pickModel(m.name); }}>
                  ${m.name}<span class="mm-sub">${m.name === defaultModel ? "默认" : fmtK(m.context_window)}</span>
                </div>`)
              : html`<div class="mm-item" style="cursor:default;color:var(--text3)">未配置模型(设置里添加)</div>`) : null}
          </div>
          <div class=${"think-pop" + (thinkPop ? " open" : "")} id="think-pop">
            <div class="tp-head">思考强度 · <b id="tp-model">${modelName}${provider ? " · " + provider : ""}</b></div>
            <div id="tp-body" style=${scale ? "" : "display:none"}>
              <input type="range" id="tp-effort" min="0" max=${max} step="1" value=${idx}
                style=${{ "--tp-pct": pct + "%" }} onInput=${onEffortInput} onChange=${persistReasoning} />
              <div class="tp-scale" id="tp-scale">
                ${scale ? scale.map((s) => html`<span key=${s.label}>${s.label}</span>`) : null}
              </div>
            </div>
            <div class="tp-note" id="tp-note">${scale
              ? (current ? "调整后从下次任务生效。" : "新会话将按此思考强度创建。")
              : "当前模型(" + (provider || "未知 provider") + ")不支持思考强度调整,仅 deepseek / sglang / vllm 支持。"}</div>
          </div>
        </div>
        <button class=${"think-pill" + (thinkingSupported() ? " on" : "")} id="think-pill"
          title=${thinkingSupported() ? "思考强度:" + scale[idx].label + "(点开滑条调整)" : "当前模型不支持思考强度调整"}
          onClick=${openThinkingPop}>
          <span id="think-badge">${thinkingSupported() ? reasoningLabel() : "思考模式"}</span>
          <span class="chev">⌄</span>
        </button>
        <button class="send-btn" id="btn-send" style=${(running && !hasDraft) || compacting ? "display:none" : ""} onClick=${doSend}>
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor"
            stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M3.5 12 20 4.5 15 20.5l-3.4-6.2L3.5 12Z" />
          </svg>
          ${running ? "插话" : "发送"}
        </button>
        <button class="stop-btn" id="btn-stop" style=${((running || childrenActive) && !(running && hasDraft)) || compacting ? "display:inline-block" : "display:none"}
          onClick=${stop}>停止</button>
      </div>
      <input type="file" id="file-shot" accept="image/*" multiple hidden ref=${fileRef}
        onChange=${(e) => { addImageFiles(Array.from(e.target.files || [])); e.target.value = ""; }} />
    </div>
    <!-- v3.12 输入卡下方一行(居中):会话统计(无边框)+ 占用小环% + 速度图标。
          「预估约」字样按用户要求删掉;接近上限 80% 整行变琥珀。 -->
    <div class=${"tu-line" + (tokenWarn ? " warn" : "")} id="token-usage" title=${meterTitle}>
      <span class="sess-pop-wrap">
        <button class="token-pill" id="ctx-total" title=${meterTitle + " · 点击打开上下文管理"}
          onClick=${() => toggleCtxPanel()}>
          <span id="token-pill-text">${tokenPillText}</span>
          <span class="tp-info" id="sess-stats" role="button"
            title="会话统计:轮次 / 步 / 模型用时 / 工具调用用时 / 首 token 平均"
            onClick=${(e) => { e.stopPropagation(); setSessPop(!sessPop); }}>ⓘ</span>
        </button>
        ${sessPop ? html`<div class="foot-pop" id="sess-pop">
          <div class="fp-title">会话统计</div>
          <div class="fp-row"><span>执行轮数</span><b>${roundsN}</b></div>
          <div class="fp-row"><span>执行步数</span><b>${stepsN}</b></div>
          <div class="fp-row"><span>模型用时</span><b>${stats.model_ms ? fmtDurMs(stats.model_ms) : "—"}</b></div>
          <div class="fp-row"><span>工具调用用时</span><b>${stats.tool_ms ? fmtDurMs(stats.tool_ms) : "—"}</b></div>
          <div class="fp-row"><span>首 token 平均(TTFT)</span><b>${stats.ttft_avg_ms ? fmtDurMs(stats.ttft_avg_ms) : "未测"}</b></div>
          <div class="fp-row"><span>输出速度(TPS)</span><b>${speedText || "—"}</b></div>
        </div>` : null}
      </span>
      ${cap > 0 ? html`<span class="ctx-gauge" style=${"--pct:" + Math.min(100, ctxPct)}><i class="gauge-ring"></i><b>${ctxPct + "%"}</b></span>` : html`<b>${"窗口未配置"}</b>`}
      ${compacting ? html`<span class="compact-live" title="压缩进行中,占用将在摘要完成后回落"><span class="cb-spin"></span>压缩中</span>` : null}
      ${speedShort ? html`<span class="tu-speed" title="输出速度(tok/s)">
        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor"
          stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M4.5 17.5a9 9 0 1 1 15 0" />
          <path d="M12 17.5l4-5.2" />
          <circle cx="12" cy="17.5" r="1.4" fill="currentColor" stroke="none" />
        </svg>${speedShort}</span>` : null}
      <button class=${"compact-btn" + (compacting ? " busy" : "")} id="btn-compact"
        disabled=${compacting || !current}
        title=${compacting ? "压缩进行中…" : "手动压缩上下文(/compact);任务运行中则排队到下一轮"}
        onClick=${() => sendCompact("")}>
        ${compacting ? html`<span class="cb-spin" aria-hidden="true"></span>压缩中…` : html`<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor"
          stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M4 9h16M4 15h16M9 4l3 5 3-5M9 20l3-5 3 5" />
        </svg>压缩`}
      </button>
    </div>
  </div>`;
}
