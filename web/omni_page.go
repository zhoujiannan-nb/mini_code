package web

// omniPageHTML is the single-page UI for the live video-stream computer-use
// agent served at GET /omni.  It is deliberately dependency-free (vanilla JS)
// and talks only to the /api/omni/* and /api/omni/live/* JSON endpoints.
//
// Layout:
//   * left  : the always-on video stream (grid-labelled reference frame)
//             + open-browser / start-stream / stop controls
//   * right : instruction box (the ONLY thing that triggers the model),
//             waiting heartbeat (16-token group cache eviction), step list
//   * bottom: event stream (task / actions / waiting pulses) + process list
const omniPageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>MiniCode Omni · 实时视频流 Agent</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
:root{--bg:#0f1218;--card:#161b24;--line:#232a36;--txt:#e6e9ef;--mut:#8b98ad;--acc:#2a5cff}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--txt);font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
header{display:flex;gap:10px;align-items:center;flex-wrap:wrap;padding:10px 16px;background:var(--card);border-bottom:1px solid var(--line)}
h1{font-size:15px;margin:0 10px 0 0;font-weight:600}
.badge{font-size:12px;padding:2px 8px;border-radius:99px;background:#1e2531;color:var(--mut);border:1px solid var(--line)}
.badge.ok{color:#7ee787;border-color:#2ea043}
.badge.bad{color:#ff7b72;border-color:#f85149}
.badge.run{color:#ffb86b;border-color:#d29922}
.wrap{display:grid;grid-template-columns:minmax(360px,1.3fr) minmax(320px,1fr);gap:12px;padding:12px}
@media(max-width:1000px){.wrap{grid-template-columns:1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:10px}
.card h2{font-size:13px;margin:0 0 8px;color:#9fb0c8;font-weight:500}
#shot{width:100%;border-radius:8px;background:#000;aspect-ratio:9/14;max-height:72vh;object-fit:contain;display:block;border:1px solid var(--line)}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:8px 0}
button{background:var(--acc);color:#fff;border:0;border-radius:6px;padding:7px 12px;font-size:13px;cursor:pointer}
button.ghost{background:#1e2531;border:1px solid #2f3a4c}
button.danger{background:#b62324}
button:disabled{opacity:.45;cursor:not-allowed}
input,select{background:#1e2531;color:var(--txt);border:1px solid #2f3a4c;border-radius:6px;padding:6px 9px;font-size:13px}
input[type=number]{width:76px}
.muted{color:var(--mut);font-size:12px}
.kv{display:grid;grid-template-columns:auto 1fr;gap:2px 10px;font-size:12px}
.kv span:nth-child(odd){color:var(--mut)}
#steps{max-height:240px;overflow:auto;font-size:12px}
#steps .st{border:1px solid var(--line);border-radius:6px;padding:6px 8px;margin:4px 0;background:#121821}
#steps .st b{color:#ffb86b}
#log{max-height:220px;overflow:auto;font-size:12px;line-height:1.55}
#log .e{border-left:3px solid #3d6bff;padding:3px 8px;margin:4px 0;background:#1a2130;border-radius:0 5px 5px 0;white-space:pre-wrap}
#log .e.wait{border-left-color:#2ea043;color:#7ee787}
#log .e.task{border-left-color:#ff7a45}
#log .e.err{border-left-color:#f85149}
#procs{max-height:180px;overflow:auto;font-size:12px}
#procs .p{display:flex;gap:8px;padding:2px 4px;border-bottom:1px solid var(--line)}
#procs .p .n{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.pulse{display:inline-block;width:8px;height:8px;border-radius:99px;background:#2ea043;margin-right:6px;animation:pl 1.4s infinite}
@keyframes pl{0%{opacity:.25}50%{opacity:1}100%{opacity:.25}}
.warn{color:#ffb86b;font-size:12px}
</style></head><body>
<header>
 <h1>MiniCode Omni · 实时视频流 Agent</h1>
 <span class="badge" id="svc">检测服务…</span>
 <span class="badge" id="eng">引擎…</span>
 <span class="badge" id="model"></span>
 <span class="badge" id="stt">空闲</span>
 <span class="badge" id="pulse" style="color:#7ee787"><span class="pulse"></span>等待信号</span>
 <a href="/" style="color:#9fb0c8;font-size:12px;margin-left:auto">← 回到 MiniCode 主界面</a>
</header>
<div class="wrap">
 <div class="card">
  <h2>① 实时视频流（10fps 抓窗 → gpu8 视觉得分；画面已叠坐标参考网格）</h2>
  <div class="row">
   <button class="ghost" id="btnBrowser" onclick="openBrowser()">打开我的 Chrome（可见）</button>
   <input id="url" value="https://www.zhihu.com/" style="flex:1;min-width:180px" placeholder="要打开的网址">
  </div>
  <div class="row">
   <button id="btnStart" onclick="startStream()">启动视频流</button>
   <button class="danger" id="btnStop" onclick="stopStream()" disabled>停止视频流</button>
   <span class="muted" id="targetNote">未接管窗口</span>
  </div>
  <img id="shot" alt="live frame">
  <div class="row">
   <div class="kv" id="streamKv" style="flex:1"></div>
  </div>
  <div class="row">
   <span class="warn">⚠ 真实执行会用 SendInput 移动鼠标/键盘点击被接管窗口；测试请用副屏，不要碰主屏正在用的应用。</span>
  </div>
 </div>

 <div class="card">
  <h2>② 指令（只有收到文本指令才会调用模型去行动）</h2>
  <div class="row">
   <input id="goal" placeholder="一句话指令，如：打开知乎刷一下，点赞2个并评论 / 点一下页面上的 XX" style="flex:1;min-width:200px">
   <button id="btnTask" onclick="runTask()">发送指令</button>
   <button class="danger" id="btnAbort" onclick="abortTask()">中止</button>
  </div>
  <h2 style="margin-top:10px">等待信号 / 等待缓存</h2>
  <div class="kv" id="waitKv"></div>
  <h2 style="margin-top:10px">步骤记录</h2>
  <div id="steps" class="muted">暂无</div>
  <h2 style="margin-top:10px">读取进程（Top 内存）</h2>
  <div id="procs" class="muted">点击刷新…</div>
  <div class="row"><button class="ghost" onclick="loadProcs()">刷新进程</button></div>
 </div>

 <div class="card" style="grid-column:1/-1">
  <h2>事件流（等待信号每 2s 一次，每次只保留最新一组 16 tokens 等待缓存）</h2>
  <div id="log"><div class="muted">等待开始…</div></div>
 </div>
</div>
<script>
const $=id=>document.getElementById(id);
let lastSeq=0, live=false, timerShot=null, timerState=null, stepsSeen=0, lastFrameAt=0;
let lastWaiting=null;

function log(kind,text){
  const box=$('log'); if(box.firstChild && box.firstChild.classList && box.firstChild.classList.contains('muted')) box.innerHTML='';
  const d=document.createElement('div'); d.className='e '+(kind||'');
  const t=new Date().toLocaleTimeString('zh-CN',{hour12:false});
  d.textContent='['+t+'] '+text; box.prepend(d);
  while(box.children.length>120) box.lastChild.remove();
}
async function jget(path){ const r=await fetch(path); return await r.json().catch(()=>({ok:false,error:'invalid json'})); }
async function jpost(path, body){
  const r=await fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body||{})});
  const j=await r.json().catch(()=>({ok:false,error:'invalid json'}));
  if(!r.ok && j && !j.error) j.error='HTTP '+r.status;
  return j;
}
function esc(s){return String(s==null?'':s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}

async function refreshStatus(){
  try{
    const s=await jget('/api/omni/status');
    const e=$('eng');
    if(s.engine){ e.className='badge ok'; e.textContent='引擎在线'+(s.engine_pid?(' · PID '+s.engine_pid):''); }
    else { e.className='badge bad'; e.textContent='引擎不可达'; }
    const el=$('svc');
    if(s.reachable){ el.className='badge ok'; el.textContent='视觉服务在线'; }
    else { el.className='badge bad'; el.textContent='视觉服务不可达'; }
    $('model').textContent='模型: '+s.model;
  }catch(e){ $('svc').className='badge bad'; $('svc').textContent='状态查询失败'; }
}

function renderWaiting(w){
  if(!w) return;
  lastWaiting=w;
  const last=w.last||{};
  const cache=last.cache||{};
  $('waitKv').innerHTML=[
    ['等待脉冲', w.active?('每 '+w.interval_s+'s 一次'):'未启动'],
    ['已发出脉冲', w.ticks],
    ['等待缓存分组', '每组 '+w.group_size+' tokens（丢弃上一组）'],
    ['当前保留', (w.kept_tokens||0)+' tokens'],
    ['已丢弃', (w.dropped_groups||0)+' 组 / '+(w.dropped_tokens||0)+' tokens'],
    ['最近信号', last.signal? (last.signal+' · '+last.reason+' · seq '+last.seq) : '-'],
    ['最近时间', last.ts? new Date(last.ts*1000).toLocaleTimeString('zh-CN',{hour12:false}) : '-'],
  ].map(([a,b])=>'<span>'+a+'</span><span>'+esc(b)+'</span>').join('');
}

async function pollState(){
  try{
    const s=await jget('/api/omni/live/state');
    if(!s.ok) return;
    live=!!(s.stream && s.stream.ready);
    $('btnStop').disabled=!live;
    $('btnStart').disabled=live;
    const st=s.stream||{};
    if(st.window){ $('targetNote').textContent='窗口: '+st.window.title+' ('+st.window.proc+')'; }
    $('streamKv').innerHTML=[
      ['视频流', live? '运行中 · '+(st.frame||[]).join('x') : '未启动'],
      ['采集帧率', (st.fps||0)+' fps'],
      ['已采集 / 推送', (st.captured||0)+' / '+(st.pushed||0)],
      ['抓帧耗时', (st.cap_ms||0)+' ms'],
      ['推帧耗时', (st.push_ms||0)+' ms'],
      ['坐标网格', st.grid? '已叠加' : '关闭'],
      ['编码关键帧', st.encode? (st.encode.encoded||0):'-'],
    ].map(([a,b])=>'<span>'+a+'</span><span>'+esc(b)+'</span>').join('');
    const ag=s.agent||{};
    const stt=$('stt');
    if(ag.running){ stt.className='badge run'; stt.textContent='运行中 · '+(ag.phase||''); }
    else { stt.className='badge ok'; stt.textContent='空闲 · '+(ag.phase||'待命'); }
    const steps=ag.steps||[];
    const box=$('steps');
    if(steps.length){
      box.classList.remove('muted');
      if(steps.length!==stepsSeen){ stepsSeen=steps.length; box.innerHTML=''; }
      for(let i=steps.length-1;i>=0;i--){
        const st=steps[i]; const a=st.action||{};
        const d=document.createElement('div'); d.className='st';
        d.innerHTML='<b>#'+st.i+'</b> '+(a.action?esc(a.action):'(无动作)')+' · '+esc(st.phase||'')+' · 模型 '+st.ask_ms+'ms · t='+st.t+'s<br><span class="muted">'+esc(st.answer||'')+(st.exec&&st.exec.describe?('<br>→ '+esc(st.exec.describe)+(st.exec.executed?' ✓':' ✗')):'')+'</span>';
        box.appendChild(d);
      }
    } else if(box.classList.contains('muted')){ box.textContent='暂无'; }
    renderWaiting(s.waiting);
  }catch(e){}
}

async function pollEvents(){
  try{
    const j=await jget('/api/omni/live/events?since='+lastSeq);
    if(!j.ok) return;
    for(const ev of (j.events||[])){
      lastSeq=Math.max(lastSeq, ev.seq||0);
      if(ev.kind==='waiting'){ /* keep the event log readable: skip per-pulse spam */ continue; }
      log(ev.kind==='task'?'task':'', ev.text||'');
    }
  }catch(e){}
}

function shotLoop(){
  if(timerShot) return;
  timerShot=setInterval(async()=>{
    try{
      const r=await fetch('/api/omni/live/frame?t='+Date.now());
      if(r.ok){
        const b=await r.blob();
        const u=URL.createObjectURL(b);
        const old=$('shot').src;
        $('shot').src=u;
        if(old && old.startsWith('blob:')) URL.revokeObjectURL(old);
        lastFrameAt=Date.now();
      }
    }catch(e){}
  }, 200);
}

async function openBrowser(){
  const url=$('url').value.trim() || 'https://www.zhihu.com/';
  log('task','打开 Chrome: '+url);
  const j=await jpost('/api/omni/live/browser',{url:url});
  if(!j.ok){ log('err','打开失败: '+(j.error||'')); return; }
  log('task','已打开窗口: '+(j.window? j.window.title : '(等待窗口)'));
  pollState();
}
async function startStream(){
  const j=await jpost('/api/omni/live/start',{});
  if(!j.ok){ log('err','启动视频流失败: '+(j.error||'')); return; }
  log('task','视频流已启动: '+JSON.stringify(j.window||{}));
  shotLoop(); pollState();
}
async function stopStream(){
  const j=await jpost('/api/omni/live/stop',{});
  log('', j.ok?'已停止视频流':'停止失败: '+(j.error||''));
  pollState();
}
async function runTask(){
  const goal=$('goal').value.trim();
  if(!goal){ log('err','请输入指令'); return; }
  const j=await jpost('/api/omni/live/task',{instruction:goal});
  if(!j.ok){ log('err','发送指令失败: '+(j.error||'')); return; }
  log('task','已发送指令: '+goal);
  pollState();
}
async function abortTask(){
  const j=await jpost('/api/omni/live/abort',{});
  log('', j.ok?'已请求中止':'中止失败: '+(j.error||''));
}
async function loadProcs(){
  try{
    const j=await jget('/api/omni/processes?limit=40');
    if(!j.ok){ $('procs').textContent='读取进程失败: '+(j.error||''); return; }
    const box=$('procs'); box.classList.remove('muted'); box.innerHTML='';
    for(const p of (j.processes||[])){
      const d=document.createElement('div'); d.className='p';
      d.innerHTML='<span class="n">'+esc(p.name)+'</span><span class="muted">PID '+p.pid+'</span><span class="muted">'+p.mem_mb+' MB</span>';
      box.appendChild(d);
    }
  }catch(e){}
}

refreshStatus();
shotLoop();
pollState();
setInterval(refreshStatus, 15000);
setInterval(pollState, 700);
setInterval(pollEvents, 900);
loadProcs();
</script></body></html>`
