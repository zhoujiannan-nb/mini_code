package web

// omniPageHTML is the single-page UI for the Omni screen-control agent served
// at GET /omni. It is dependency-free (vanilla JS) and talks to the local
// engine through /api/omni/session/*.
//
// One session chooses either a window or the whole virtual desktop. Frames are
// streamed to the gpu8 sidecar over a WebSocket; the model is called only for
// a text instruction. The page polls the engine for state, shows the local
// capture view, the sidecar's latest keyframe/gating data, short action
// history and events. It deliberately does not expose the old fake "waiting
// heartbeat" cache sweep.
const omniPageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>MiniCode Omni · 屏幕控制会话</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
:root{--bg:#0f1218;--card:#161b24;--line:#232a36;--txt:#e6e9ef;--mut:#8b98ad;--acc:#2a5cff}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--txt);font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
header{display:flex;gap:8px;align-items:center;flex-wrap:wrap;padding:10px 16px;background:var(--card);border-bottom:1px solid var(--line)}
h1{font-size:15px;margin:0 10px 0 0;font-weight:600}
.badge{font-size:12px;padding:2px 8px;border-radius:99px;background:#1e2531;color:var(--mut);border:1px solid var(--line)}
.badge.ok{color:#7ee787;border-color:#2ea043}
.badge.bad{color:#ff7b72;border-color:#f85149}
.badge.run{color:#ffb86b;border-color:#d29922}
.wrap{display:grid;grid-template-columns:minmax(380px,1.4fr) minmax(340px,1fr);gap:12px;padding:12px}
@media(max-width:1000px){.wrap{grid-template-columns:1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:11px;min-width:0}
.card.wide{grid-column:1/-1}
.card h2{font-size:13px;margin:12px 0 7px;color:#9fb0c8;font-weight:500}
.card h2:first-child{margin-top:0}
#shot{width:100%;border-radius:8px;background:#05070b;max-height:72vh;object-fit:contain;display:none;border:1px solid var(--line)}
.screen{position:relative;min-height:180px;display:flex;align-items:center;justify-content:center}
#placeholder{color:var(--mut);font-size:13px;text-align:center;padding:30px 10px}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:8px 0}
button{background:var(--acc);color:#fff;border:0;border-radius:6px;padding:7px 12px;font-size:13px;cursor:pointer}
button.ghost{background:#1e2531;border:1px solid #2f3a4c}
button.danger{background:#b62324}
button:disabled{opacity:.4;cursor:not-allowed}
input,select,textarea{background:#1e2531;color:var(--txt);border:1px solid #2f3a4c;border-radius:6px;padding:7px 9px;font-size:13px;font-family:inherit}
textarea{width:100%;resize:vertical;min-height:62px}
.muted{color:var(--mut);font-size:12px}
.kv{display:grid;grid-template-columns:auto 1fr;gap:2px 10px;font-size:12px;flex:1;min-width:220px}
.kv span:nth-child(odd){color:var(--mut)}
#notice{min-height:20px;margin:5px 0;font-size:12px;white-space:pre-wrap}
.errtext{color:#ff7b72}
.steps{max-height:320px;overflow:auto;font-size:12px}
.steps .st{border:1px solid var(--line);border-radius:6px;padding:6px 8px;margin:4px 0;background:#121821}
.steps .st b{color:#ffb86b}
#log{max-height:260px;overflow:auto;font-size:12px;line-height:1.55}
#log .e{border-left:3px solid #3d6bff;padding:3px 8px;margin:4px 0;background:#1a2130;border-radius:0 5px 5px 0;white-space:pre-wrap}
#log .e.task{border-left-color:#ff7a45}
#log .e.error{border-left-color:#f85149;color:#ffb4ae}
#log .e.stale{border-left-color:#d29922;color:#ffd38a}
#log .e.done{border-left-color:#2ea043;color:#7ee787}
.warn{color:#ffb86b;font-size:12px}
</style></head><body>
<header>
 <h1>MiniCode Omni · 屏幕控制会话</h1>
 <span class="badge" id="engine">引擎检测中</span>
 <span class="badge" id="link">未连接</span>
 <span class="badge" id="task">空闲</span>
 <span class="badge" id="view">无画面</span>
 <a href="/" style="color:#9fb0c8;font-size:12px;margin-left:auto">← 回到 MiniCode 主界面</a>
</header>
<main class="wrap">
 <section class="card">
  <h2>① 选择可控制的目标</h2>
  <div class="row">
   <select id="target" onchange="targetChanged()" style="flex:1;min-width:260px"></select>
   <button class="ghost" id="btnWin" onclick="loadWindows()">刷新窗口</button>
  </div>
  <div class="row">
   <button id="btnStart" onclick="startSession()">开始会话</button>
   <button class="danger" id="btnStop" onclick="stopSession()" disabled>结束会话</button>
   <span class="muted" id="targetNote">未开始</span>
  </div>
  <div class="row" id="browserRow" style="display:none">
   <input id="browserUrl" type="text" style="flex:1;min-width:320px"
    placeholder="隔离浏览器启动网址，例如 https://lichess.org/（留空沿用当前页面）">
  </div>
  <div class="row" id="inputPolicyRow" style="display:none">
   <label class="muted" style="display:flex;gap:6px;align-items:center">
    <input id="allowSystemInput" type="checkbox">
    允许窗口目标使用系统鼠标键盘
   </label>
   <span class="muted" id="inputPolicyHint">默认关闭：只用后台窗口消息，不移动系统指针、不抢前台。</span>
  </div>
  <div class="screen">
   <img id="shot" alt="最新实时画面">
    <div id="placeholder">选择窗口、“整个桌面”或“隔离浏览器”，然后点击“开始会话”。</div>
  </div>
  <div class="row"><div class="kv" id="streamKv"></div></div>
  <p class="warn">窗口目标默认走后台窗口消息：只向所选窗口投递点击/拖动/键入/按键，不移动系统指针，也不抢前台；UWP、WPF、WinUI 等可能不响应这种输入。勾选“允许窗口目标使用系统鼠标键盘”才会短暂使用真实指针/键盘：目标须在前台，且会先等待你 0.5 秒无键鼠输入（最多等 1 秒；仍在操作则拒绝本次动作）。整个桌面没有窗口消息路径，始终按系统输入并带同样的让路检查。“隔离浏览器”用 CDP 页面级输入，不受此开关影响；窗口最小化不会自动恢复，抓帧需要窗口保持可见（可以不在前台）。</p>
 </section>

 <section class="card">
  <h2>② 一句话指令</h2>
  <textarea id="goal" rows="3" placeholder="例如：帮我打开 XX 网页 / 玩下扫雷 / 操作 XX 软件"></textarea>
  <div class="row">
   <button id="btnTask" onclick="sendTask()">发送指令</button>
   <button class="danger" id="btnAbort" onclick="abortTask()" disabled>中止任务</button>
  </div>
  <div id="notice" class="muted"></div>
  <p class="muted">空闲时只抓帧、不调用模型。每步只看最新关键帧、少量历史低清帧和当前指令；新指令会替换旧任务。</p>
  <h2>运行数据</h2>
  <div class="kv" id="statsKv"></div>
  <h2>最近动作</h2>
  <div id="steps" class="steps muted">暂无</div>
 </section>

 <section class="card wide">
  <h2>事件（sidecar 会话）</h2>
  <div id="log" class="muted">等待开始…</div>
 </section>
</main>
<script>
const $ = function(id){ return document.getElementById(id); };
let st = null;
let frameUrl = '';
let frameBusy = false;
let starting = false;
let lastLogSig = '';
let lastNotice = '';

async function jget(path){
 const r = await fetch(path, {cache:'no-store'});
 return await r.json().catch(function(){ return {ok:false, error:'invalid json'}; });
}
async function jpost(path, body){
 const r = await fetch(path, {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body||{})});
 const j = await r.json().catch(function(){ return {ok:false, error:'invalid json'}; });
 if(!r.ok && j && !j.error) j.error = 'HTTP ' + r.status;
 return j;
}
function esc(s){
 return String(s == null ? '' : s).replace(/[&<>"']/g, function(c){
  return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];
 });
}
function badge(id, text, cls){
 const e = $(id); e.textContent = text; e.className = 'badge' + (cls ? ' ' + cls : '');
}
function kvRows(pairs){
 return pairs.map(function(p){ return '<span>' + esc(p[0]) + '</span><span>' + esc(p[1]) + '</span>'; }).join('');
}
function notice(text, isErr){
 text = text || '';
 if(text === lastNotice && text) return;
 lastNotice = text;
 const e = $('notice');
 e.textContent = text;
 e.className = 'muted' + (isErr ? ' errtext' : '');
}
function tsText(ts){
 if(!ts) return '-';
 try{ return new Date(ts*1000).toLocaleTimeString('zh-CN',{hour12:false}); }catch(e){ return String(ts); }
}
function actionText(a){
 a = a || {};
 const n = a.action || '?';
 if(n === 'click' || n === 'double_click' || n === 'right_click') return n + ' @ (' + a.x + ',' + a.y + ')';
 if(n === 'drag') return 'drag (' + a.x + ',' + a.y + ') → (' + a.x2 + ',' + a.y2 + ')';
 if(n === 'type') return 'type ' + JSON.stringify(String(a.text||'').slice(0,60));
 if(n === 'key') return 'key ' + String(a.key||'');
 if(n === 'scroll') return 'scroll @ (' + a.x + ',' + a.y + ') dy=' + a.dy;
 if(n === 'wait') return 'wait';
 if(n === 'done') return 'done: ' + String(a.summary||'');
 return n;
}

async function refreshStatus(){
 try{
  const s = await jget('/api/omni/status');
  if(s.engine) badge('engine', '引擎在线' + (s.engine_pid ? ' · PID ' + s.engine_pid : ''), 'ok');
  else badge('engine', '引擎不可达', 'bad');
 }catch(e){ badge('engine', '状态查询失败', 'bad'); }
}

async function loadWindows(){
 try{
  const j = await jget('/api/omni/windows');
  const sel = $('target');
  const prev = sel.value;
  if(!j.ok){ notice('读取窗口失败: ' + (j.error||''), true); return; }
  sel.innerHTML = '';
  const all = document.createElement('option');
  all.value = 'screen'; all.textContent = '整个桌面（所有屏幕，可跨应用操作）';
  sel.appendChild(all);
  const iso = document.createElement('option');
  iso.value = 'browser'; iso.textContent = '隔离浏览器（虚拟鼠标/键盘，不抢真实鼠标）';
  sel.appendChild(iso);
  for(const w of (j.windows||[])){
   const o = document.createElement('option');
   o.value = String(w.hwnd);
   o.textContent = (w.title||'(无标题)') + ' · ' + (w.proc||'?') + ' · ' + w.w + '×' + w.h;
   sel.appendChild(o);
  }
  if(prev && Array.from(sel.options).some(function(o){return o.value===prev;})) sel.value = prev;
  targetChanged();
 }catch(e){ notice('读取窗口失败: ' + e, true); }
}

function targetChanged(){
 const v = $('target').value;
 $('browserRow').style.display = (v === 'browser') ? 'flex' : 'none';
 $('inputPolicyRow').style.display = (v !== 'browser' && v !== 'screen') ? 'flex' : 'none';
 if(v === 'screen') $('inputPolicyHint').textContent = '整个桌面没有窗口消息路径：会使用系统输入，并先等待你停止操作。';
 else $('inputPolicyHint').textContent = '默认关闭：只用后台窗口消息，不移动系统指针、不抢前台。';
}

async function startSession(){
 if(starting) return;
 const v = $('target').value;
  let body;
  if(v === 'screen') body = {screen:true};
  else if(v === 'browser') body = {browser:true, browser_url:($('browserUrl').value||'').trim()};
  else body = {hwnd:Number(v), allow_system_input: !!($('allowSystemInput').checked)};
  starting = true; notice(v === 'browser' ? '正在打开/连接隔离浏览器 → gpu8 sidecar…' : '正在建立本地画面 → gpu8 sidecar 的长连接…', false);
 try{
  const j = await jpost('/api/omni/session/start', body);
  if(!j.ok){ notice('开始会话失败: ' + (j.error||''), true); return; }
  lastLogSig = '';
  notice('会话已创建，等待 sidecar 状态…', false);
  setTimeout(pollState, 120);
 }catch(e){ notice('开始会话失败: ' + e, true); }
 finally{ starting = false; pollState(); }
}
async function stopSession(){
 if(starting) return;
 const j = await jpost('/api/omni/session/stop', {});
 if(!j.ok) notice('结束会话失败: ' + (j.error||''), true);
 else notice('会话已结束。', false);
 pollState();
}
async function sendTask(){
 const text = $('goal').value.trim();
 if(!text){ notice('请输入一句话指令。', true); return; }
 if(!st || !st.active){ notice('请先选择目标并开始会话。', true); return; }
 const j = await jpost('/api/omni/session/task', {instruction:text});
 if(!j.ok){ notice('发送指令失败: ' + (j.error||''), true); return; }
 notice('已发送指令: ' + text, false);
 $('goal').value = '';
}
async function abortTask(){
 const j = await jpost('/api/omni/session/abort', {});
 if(!j.ok) notice('中止失败: ' + (j.error||''), true);
 else notice('已请求中止当前任务。', false);
}

function renderSteps(remote){
 const box = $('steps');
 const steps = remote.steps || [];
 if(!steps.length){ box.className = 'steps muted'; box.textContent = '暂无'; return; }
 box.className = 'steps';
 const parts = [];
 for(let i=steps.length-1;i>=0;i--){
  const s = steps[i], a = s.action || {};
  let line = '<div class="st"><b>#' + esc(s.step) + '</b> ' + esc(actionText(a));
  line += '<br><span class="muted">模型 ' + esc(s.latency_s != null ? s.latency_s + 's' : '-')
        + ' · ' + esc(s.window_tokens != null ? s.window_tokens + ' tokens' : '-')
        + ' · 历史 ' + esc(s.history_frames != null ? s.history_frames + ' 帧' : '-') + '</span>';
  if(a.action === 'done') line += '<br><span class="muted">' + esc(a.summary||'') + '</span>';
  else if(s.executed === true) line += '<br><span style="color:#7ee787">✓ 已执行</span>';
  else if(s.executed === false) line += '<br><span class="errtext">✗ ' + esc(s.error||'未执行') + '</span>';
  line += '</div>';
  parts.push(line);
 }
 box.innerHTML = parts.join('');
}
function renderEvents(s){
 const remote = s.remote || {};
 const evs = (remote.events || []).slice().sort(function(a,b){return (a.ts||0)-(b.ts||0);});
 if(!evs.length && !s.last_error){
  if(lastLogSig !== ''){ $('log').innerHTML = '<div class="muted">等待事件…</div>'; lastLogSig = ''; }
  return;
 }
 const sig = JSON.stringify(evs) + '|' + (s.last_error||'');
 if(sig === lastLogSig) return;
 lastLogSig = sig;
 const parts = [];
 for(const e of evs){
  let k = e.kind || '';
  let cls = (k === 'task') ? 'task' : (k === 'error' || k === 'stopped') ? 'error'
          : (k === 'stale') ? 'stale' : (k === 'done') ? 'done' : '';
  parts.push('<div class="e ' + cls + '">[' + esc(tsText(e.ts)) + '] ' + esc(e.text||'') + '</div>');
 }
 if(s.last_error) parts.push('<div class="e error">[' + esc(new Date().toLocaleTimeString('zh-CN',{hour12:false})) + '] ' + esc(s.last_error) + '</div>');
 $('log').innerHTML = parts.join('');
}
function renderState(s){
 const active = !!s.active;
 const remote = s.remote || {};
 const task = remote.task || {};
 const link = s.link || {};
 const stream = s.stream || {};
 const ready = !!(stream.ready && active);

 badge('link', active ? (link.connected ? 'WebSocket 已连接' : 'WebSocket 已断开') : '未连接',
       active ? (link.connected ? 'ok' : 'bad') : '');
 if(task.active) badge('task', task.busy ? 'Agent 运行中' : '任务进行中', 'run');
 else badge('task', '空闲', active ? 'ok' : '');
 if(ready) badge('view', '实时画面', 'ok');
 else if(active) badge('view', '等待首帧', 'run');
 else badge('view', '无画面', '');

 $('btnStart').disabled = starting || active;
 $('btnStop').disabled = starting || !active;
 $('btnAbort').disabled = starting || !active || !task.active;
 $('btnTask').disabled = starting || !active || !link.connected;
 if(active && stream.window){
  if(stream.kind === 'browser'){
   const b = stream.browser || {};
   $('targetNote').textContent = (stream.window.title || '隔离浏览器')
    + (b.url ? ' · ' + b.url : '') + (b.headless ? ' · 无头（测试）' : ' · 虚拟输入');
  } else {
   const modeText = stream.input_mode === 'background' ? ' · 后台窗口消息' :
    (stream.input_mode === 'system_gated' ? ' · 系统输入（用户让路）' : '');
   $('targetNote').textContent = '目标: ' + (stream.window.title || '') + (stream.screen ? ' · 整个桌面' : '') + modeText;
  }
 } else if(active){
  $('targetNote').textContent = '会话 ' + (s.session_id||'');
 } else { $('targetNote').textContent = '未开始'; }

 const kf = (remote.stream && remote.stream.keyframe) || {};
 const latest = remote.latest || {};
 const stats = remote.stats || {};
 const localFrame = stream.frame ? stream.frame.join('×') : '-';
 let pairs = [
  ['本地采集', active ? (stream.fps||0) + ' fps · ' + (stream.captured||0) + ' 帧 · 推送 ' + (stream.pushed||0) : '未启动'],
  ['画面', localFrame + ' · ' + (stream.frame_age_s != null ? stream.frame_age_s + 's 前' : '-') + ' · ' + (stream.cap_ms||0) + ' ms/帧' + (stream.capture_backend ? ' · ' + stream.capture_backend : '')],
  ['侧车门控', active ? ((kf.encoded||0) + ' 编码 / ' + (kf.skipped||0) + ' 跳过 · 环 ' + (kf.stored||0) + ' 帧') : '-'],
  ['最新关键帧', latest.reason ? (latest.reason + ' · 变化 ' + latest.score + ' · ' + latest.tokens + ' tokens · age ' + (remote.age_s!=null ? remote.age_s+'s' : '-')) : '-'],
  ['上步上下文', stats.last_history_frames != null ? ('历史 ' + stats.last_history_frames + ' 低清帧/' + stats.last_history_tokens + ' tok · 视觉 ' + (stats.last_multimodal_tokens||0) + ' tok') : '-'],
  ['模型调用', (stats.prompt_calls||0) + ' 次 · 过期丢弃 ' + (stats.stale_drops||0) + ' · 重复拦截 ' + (stats.repeat_blocks||0) + ' · 上次 ' + (stats.last_latency_s!=null ? stats.last_latency_s+'s' : '-')],
  ['历史步快照', active ? ('最多 ' + (remote.config && remote.config.history_frames) + ' 张低清步锚点 · 回溯 ' + (remote.config && remote.config.history_span_s) + 's + 任务起点 · 每张 ' + (remote.config && remote.config.history_tokens) + ' tok') : '-']
 ];
 if(stream.kind === 'browser'){
  pairs.unshift(['输入隔离', 'CDP 页面级输入' + (stream.browser && stream.browser.headless ? ' · 当前无头（测试）' : ' · 不移动系统指针')]);
 } else if(stream.input_mode === 'background'){
  pairs.splice(2, 0, ['输入隔离', '后台窗口消息 · 不移动系统指针 · 不抢前台']);
 } else if(stream.input_mode === 'system_gated'){
  pairs.splice(2, 0, ['输入隔离', stream.screen ? '整个桌面系统输入 · 用户操作时让路' : '系统输入（已显式允许） · 用户操作时让路']);
 } else {
  pairs.splice(2, 0, ['输入隔离', '旧系统输入路径']);
 }
 $('streamKv').innerHTML = kvRows(pairs);
 $('statsKv').innerHTML = kvRows(pairs.slice(3));
 renderSteps(remote);
 renderEvents(s);
 if(s.last_error) notice(s.last_error, true);
 else if(link.error) notice(link.error, true);
 else if(remote.last_error) notice(remote.last_error, true);
}

async function pollState(){
 try{
  const s = await jget('/api/omni/session/state');
  if(!s.ok) return;
  st = s;
  renderState(s);
 }catch(e){}
}

async function frameLoop(){
 if(frameBusy) return;
 if(!st || !st.active || !st.stream || !st.stream.ready){ return; }
 frameBusy = true;
 try{
  const r = await fetch('/api/omni/session/frame?t=' + Date.now(), {cache:'no-store'});
  if(!r.ok) return;
  const blob = await r.blob();
  const u = URL.createObjectURL(blob);
  $('shot').src = u;
  $('shot').style.display = 'block';
  $('placeholder').style.display = 'none';
  if(frameUrl) URL.revokeObjectURL(frameUrl);
  frameUrl = u;
 }catch(e){} finally{ frameBusy = false; }
}

refreshStatus();
loadWindows();
pollState();
setInterval(refreshStatus, 15000);
setInterval(pollState, 700);
setInterval(frameLoop, 250);
</script>
</body></html>`
