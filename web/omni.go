package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Omni computer-use console.
//
// The console page (GET /omni) talks to a local computer-use engine
// (examples/plugins/computer-use/engine.py, listening on OMNI_ENGINE_URL,
// default http://127.0.0.1:9022). The engine:
//
//   * enumerates visible top-level windows on this desktop
//   * captures the chosen application window (PrintWindow / screen grab)
//   * asks the vision model (OpenAI-compatible /chat/completions, default the
//     gpu8 Qwen3.8-Flash-Next vLLM behind the 19007 tunnel) for ONE tiny JSON
//     control action
//   * executes it for real with SendInput / SetCursorPos / mouse_event
//
// All endpoints below are thin JSON proxies to that engine, so the browser
// page and the MiniCode plugin tools share exactly the same executor.
// ---------------------------------------------------------------------------

type omniConfig struct {
	EngineURL  string  `json:"engine_url"`
	BaseURL    string  `json:"base_url"`
	APIKey     string  `json:"api_key"`
	Model      string  `json:"model"`
	MaxTokens  int     `json:"max_tokens"`
	TimeoutSec int     `json:"timeout_sec"`
}

func omniDefaults() omniConfig {
	return omniConfig{
		EngineURL:  envOr("OMNI_ENGINE_URL", "http://127.0.0.1:9022"),
		BaseURL:    envOr("OMNI_BASE_URL", "http://127.0.0.1:19007/v1"),
		APIKey:     envOr("OMNI_API_KEY", "demo"),
		Model:      envOr("OMNI_MODEL", "qwen3.8-flash-next"),
		MaxTokens:  envInt("OMNI_MAX_TOKENS", 160),
		TimeoutSec: envInt("OMNI_TIMEOUT_SEC", 90),
	}
}

func envOr(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return d
}

var (
	omniMu  sync.RWMutex
	omniCfg = omniDefaults()
)

func omniGetConfig() omniConfig {
	omniMu.RLock()
	defer omniMu.RUnlock()
	return omniCfg
}

func omniSetConfig(patch map[string]interface{}) omniConfig {
	omniMu.Lock()
	defer omniMu.Unlock()
	if v, ok := patch["engine_url"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.EngineURL = strings.TrimRight(strings.TrimSpace(v), "/")
	}
	if v, ok := patch["base_url"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.BaseURL = strings.TrimSpace(v)
	}
	if v, ok := patch["api_key"].(string); ok {
		omniCfg.APIKey = v
	}
	if v, ok := patch["model"].(string); ok && strings.TrimSpace(v) != "" {
		omniCfg.Model = strings.TrimSpace(v)
	}
	if v, ok := patch["max_tokens"].(float64); ok && v > 0 {
		omniCfg.MaxTokens = int(v)
	}
	if v, ok := patch["timeout_sec"].(float64); ok && v > 0 {
		omniCfg.TimeoutSec = int(v)
	}
	return omniCfg
}

// omniEngineCall forwards one JSON request to the local computer-use engine.
func omniEngineCall(method, path string, body []byte, timeout time.Duration) (int, []byte, error) {
	cfg := omniGetConfig()
	url := strings.TrimRight(cfg.EngineURL, "/") + path
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: timeout}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

func (s *server) omniProxyWithBody(w http.ResponseWriter, r *http.Request, method, path string, timeout time.Duration) {
	var body []byte
	if method == http.MethodPost || method == http.MethodPut {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4*1024*1024))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		body = raw
	}
	code, raw, err := omniEngineCall(method, path, body, timeout)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"ok": false, "error": "computer-use 引擎不可达: " + err.Error(),
			"engine_url": omniGetConfig().EngineURL,
		})
		return
	}
	if code == http.StatusConflict {
		writeJSON(w, http.StatusConflict, json.RawMessage(raw))
		return
	}
	if len(raw) == 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(raw)
}

func (s *server) handleOmniConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var patch map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid request body")
			return
		}
		cfg := omniSetConfig(patch)
		// push the vision-model settings to the engine as well
		push := map[string]interface{}{
			"base_url": cfg.BaseURL, "api_key": cfg.APIKey, "model": cfg.Model,
			"max_tokens": cfg.MaxTokens, "timeout_sec": cfg.TimeoutSec,
		}
		if b, err := json.Marshal(push); err == nil {
			_, _, _ = omniEngineCall("POST", "/config", b, 5*time.Second)
		}
	}
	cfg := omniGetConfig()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"engine_url":  cfg.EngineURL,
		"base_url":    cfg.BaseURL,
		"model":       cfg.Model,
		"max_tokens":  cfg.MaxTokens,
		"timeout_sec": cfg.TimeoutSec,
		"has_key":     cfg.APIKey != "",
	})
}

func (s *server) handleOmniStatus(w http.ResponseWriter, r *http.Request) {
	cfg := omniGetConfig()
	out := map[string]interface{}{
		"ok":          true,
		"engine_url":  cfg.EngineURL,
		"base_url":    cfg.BaseURL,
		"model":       cfg.Model,
		"max_tokens":  cfg.MaxTokens,
		"timeout_sec": cfg.TimeoutSec,
	}
	// engine health
	if code, raw, err := omniEngineCall("GET", "/health", nil, 4*time.Second); err != nil {
		out["engine"] = false
		out["engine_error"] = err.Error()
	} else {
		var h map[string]interface{}
		_ = json.Unmarshal(raw, &h)
		out["engine"] = code == http.StatusOK && h["ok"] == true
		out["engine_pid"] = h["pid"]
		out["target"] = h["target"]
	}
	// vision model reachability
	req, err := http.NewRequest("GET", strings.TrimRight(cfg.BaseURL, "/")+"/models", nil)
	if err == nil {
		if cfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		hc := &http.Client{Timeout: 4 * time.Second}
		resp, err := hc.Do(req)
		if err != nil {
			out["reachable"] = false
			out["error"] = err.Error()
		} else {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			out["reachable"] = resp.StatusCode == http.StatusOK
			if resp.StatusCode != http.StatusOK {
				out["error"] = "models endpoint returned " + http.StatusText(resp.StatusCode)
			}
			var models struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if json.Unmarshal(body, &models) == nil {
				ids := make([]string, 0, len(models.Data))
				for _, d := range models.Data {
					ids = append(ids, d.ID)
				}
				out["models"] = ids
			}
		}
	} else {
		out["reachable"] = false
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleOmniWindows(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/windows", 8*time.Second)
}

func (s *server) handleOmniSelect(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/select", 8*time.Second)
}

func (s *server) handleOmniShot(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/shot", 15*time.Second)
}

func (s *server) handleOmniStep(w http.ResponseWriter, r *http.Request) {
	cfg := omniGetConfig()
	timeout := time.Duration(cfg.TimeoutSec+15) * time.Second
	s.omniProxyWithBody(w, r, "POST", "/step", timeout)
}

func (s *server) handleOmniRun(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/run", 10*time.Second)
}

func (s *server) handleOmniStop(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "POST", "/stop", 8*time.Second)
}

func (s *server) handleOmniState(w http.ResponseWriter, r *http.Request) {
	s.omniProxyWithBody(w, r, "GET", "/state"+r.URL.RawQuery, 8*time.Second)
}

func (s *server) handleOmniPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(omniPageHTML))
}

const omniPageHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<title>MiniCode Omni · Computer Use 控制台</title>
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
.wrap{display:grid;grid-template-columns:minmax(360px,1.35fr) minmax(320px,1fr);gap:12px;padding:12px}
@media(max-width:1000px){.wrap{grid-template-columns:1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:10px}
.card h2{font-size:13px;margin:0 0 8px;color:#9fb0c8;font-weight:500}
#shot{width:100%;border-radius:8px;background:#000;aspect-ratio:16/10;object-fit:contain;display:block;border:1px solid var(--line)}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:8px 0}
button{background:var(--acc);color:#fff;border:0;border-radius:6px;padding:7px 12px;font-size:13px;cursor:pointer}
button.ghost{background:#1e2531;border:1px solid #2f3a4c}
button.danger{background:#b62324}
button:disabled{opacity:.45;cursor:not-allowed}
input,select{background:#1e2531;color:var(--txt);border:1px solid #2f3a4c;border-radius:6px;padding:6px 9px;font-size:13px}
input[type=number]{width:76px}
.muted{color:var(--mut);font-size:12px}
#action{font:13px/1.6 ui-monospace,Consolas,monospace;white-space:pre-wrap;background:#101725;border:1px solid #22314d;padding:10px;border-radius:6px;min-height:40px;color:#9cdcfe}
.kv{display:grid;grid-template-columns:auto 1fr;gap:2px 10px;font-size:12px}
.kv span:nth-child(odd){color:var(--mut)}
#log{max-height:300px;overflow:auto;font-size:12px;line-height:1.55}
#log .e{border-left:3px solid #3d6bff;padding:3px 8px;margin:4px 0;background:#1a2130;border-radius:0 5px 5px 0;white-space:pre-wrap}
#log .e.act{border-left-color:#ff7a45}
#log .e.err{border-left-color:#f85149}
#log .e.ok{border-left-color:#2ea043}
#steps{max-height:300px;overflow:auto;font-size:12px}
#steps .st{border:1px solid var(--line);border-radius:6px;padding:6px 8px;margin:4px 0;background:#121821}
#steps .st b{color:#ffb86b}
#wins{max-height:230px;overflow:auto;font-size:12px;border:1px solid var(--line);border-radius:6px}
#wins .w{padding:5px 8px;border-bottom:1px solid var(--line);cursor:pointer;display:flex;gap:8px;align-items:center}
#wins .w:hover{background:#1a2130}
#wins .w.sel{background:#1c2a48}
#wins .w .t{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
#wins .w .p{color:var(--mut)}
label.chk{display:inline-flex;gap:6px;align-items:center;font-size:13px}
.warn{color:#ffb86b;font-size:12px}
</style></head><body>
<header>
 <h1>MiniCode Omni · Computer Use 控制台</h1>
 <span class="badge" id="svc">检测服务…</span>
 <span class="badge" id="eng">引擎…</span>
 <span class="badge" id="model"></span>
 <a href="/" style="color:#9fb0c8;font-size:12px;margin-left:auto">← 回到 MiniCode 主界面</a>
</header>
<div class="wrap">
 <div class="card">
  <h2>① 接管应用窗口（模型看它的画面，并对它真实点击/输入）</h2>
  <div class="row">
   <button class="ghost" id="btnWins" onclick="loadWins()">刷新可见窗口</button>
   <label class="chk"><input id="maxi" type="checkbox"> 接管时最大化</label>
   <span class="muted" id="targetNote">未接管</span>
  </div>
  <div id="wins"><div class="muted" style="padding:8px">点击「刷新可见窗口」…</div></div>
  <div class="row">
   <button id="btnTake" onclick="takeManual()">按标题/进程接管</button>
   <input id="manual" placeholder="窗口标题或进程名片段，如 Chrome / notepad" style="flex:1;min-width:160px">
   <button class="ghost" onclick="shotNow()">刷新画面</button>
  </div>
  <img id="shot" alt="window preview">
  <div class="row">
   <input id="goal" placeholder="操作指令：例如 在搜索框输入 上海天气 并回车 / 点击登录按钮" style="flex:1;min-width:220px">
   <select id="maxSide"><option value="768">768px</option><option value="1024" selected>1024px</option><option value="1280">1280px</option></select>
  </div>
  <div class="row">
   <label class="chk"><input id="exec" type="checkbox" checked> 真实执行动作(SendInput)</label>
   <label class="chk">最大步数 <input id="maxSteps" type="number" value="8" min="1" max="40"></label>
   <button id="btnStep" onclick="stepOnce()">单步（模型决策一步）</button>
   <button id="btnRun" onclick="runLoop()">自动循环</button>
   <button class="danger" id="btnStop" onclick="stopRun()" disabled>停止</button>
  </div>
  <div class="row">
   <span class="warn">⚠ 真实执行会在当前桌面移动鼠标、点击并把键盘输入发到被接管窗口；测试时把目标窗口放到副屏，不要碰主屏上正在用的应用。</span>
  </div>
 </div>

 <div class="card">
  <h2>② 模型输出的控制字段（极简 JSON）</h2>
  <div id="action" class="muted">尚未分析</div>
  <div class="row" style="margin-top:6px">
   <span class="badge" id="lat">延迟 -</span>
   <span class="badge" id="cap">截屏 -</span>
   <span class="badge" id="stt">状态 空闲</span>
  </div>
  <h2 style="margin-top:10px">步骤记录</h2>
  <div id="steps" class="muted">暂无</div>
  <h2 style="margin-top:10px">运行指标</h2>
  <div class="kv" id="kv"></div>
 </div>

 <div class="card" style="grid-column:1/-1">
  <h2>事件流</h2>
  <div id="log"><div class="muted">等待开始…</div></div>
 </div>
</div>
<script>
const $=id=>document.getElementById(id);
let wins=[], target=null, running=false, poll=null;
let metrics={steps:0,exec:0,lat:0,shot:0};

function log(kind,text){
  const box=$('log'); if(box.firstChild && box.firstChild.classList && box.firstChild.classList.contains('muted')) box.innerHTML='';
  const d=document.createElement('div'); d.className='e '+(kind||'');
  const t=new Date().toLocaleTimeString('zh-CN',{hour12:false});
  d.textContent='['+t+'] '+text; box.prepend(d);
  while(box.children.length>80) box.lastChild.remove();
}
function kv(){
  $('kv').innerHTML=[
    ['决策步数', metrics.steps],
    ['真实执行', metrics.exec],
    ['平均决策延迟', metrics.steps?(metrics.lat/metrics.steps).toFixed(0)+' ms':'-'],
  ].map(([a,b])=>'<span>'+a+'</span><span>'+b+'</span>').join('');
}
async function refreshStatus(){
  try{
    const s=await (await fetch('/api/omni/status')).json();
    const e=$('eng');
    if(s.engine){ e.className='badge ok'; e.textContent='引擎在线'+(s.engine_pid?(' · PID '+s.engine_pid):''); }
    else { e.className='badge bad'; e.textContent='引擎不可达: '+(s.engine_error||''); }
    const el=$('svc');
    if(s.reachable){ el.className='badge ok'; el.textContent='视觉服务在线'; }
    else { el.className='badge bad'; el.textContent='视觉服务不可达: '+(s.error||''); }
    $('model').textContent='模型: '+s.model;
  }catch(e){ $('svc').className='badge bad'; $('svc').textContent='状态查询失败'; }
}
async function post(path, body){
  const r=await fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body||{})});
  const j=await r.json().catch(()=>({ok:false,error:'invalid json'}));
  if(!r.ok && j && !j.error) j.error='HTTP '+r.status;
  return j;
}
async function loadWins(){
  const j=await post('/api/omni/windows',{});
  if(!j.ok){ log('err','枚举窗口失败: '+(j.error||'')); return; }
  wins=j.windows||[];
  wins.sort((a,b)=> (a.minimized?1:0)-(b.minimized?1:0) || (b.w*b.h)-(a.w*a.h));
  const box=$('wins'); box.innerHTML='';
  if(!wins.length) box.innerHTML='<div class="muted" style="padding:8px">没有可见窗口</div>';
  for(const w of wins){
    const d=document.createElement('div'); d.className='w'+(target&&target.hwnd===w.hwnd?' sel':'');
    d.innerHTML='<span class="t" title="'+esc(w.title)+'">'+esc(w.title)+'</span><span class="p">'+esc(w.proc)+' · '+w.w+'x'+w.h+(w.minimized?' · 最小化':'')+'</span>';
    d.onclick=()=>selectWin(w);
    box.appendChild(d);
  }
  log('','枚举到 '+wins.length+' 个可见窗口');
}
function esc(s){return String(s==null?'':s).replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));}
async function selectWin(w){
  const j=await post('/api/omni/select',{hwnd:w.hwnd, maximize:$('maxi').checked});
  if(!j.ok){ log('err','接管失败: '+(j.error||'')); return; }
  target=j.window; $('targetNote').textContent='已接管: '+target.title+' ('+target.proc+')';
  log('ok','已接管窗口: '+target.title+' · hwnd='+target.hwnd+' · rect='+JSON.stringify(target.rect));
  await shotNow();
  for(const el of $('wins').children){ if(el.dataset && el.dataset.h==w.hwnd) el.classList.add('sel'); }
  loadWins();
}
async function takeManual(){
  const q=$('manual').value.trim();
  if(!q){ log('err','请输入窗口标题或进程名片段'); return; }
  const j=await post('/api/omni/select',{window:q, maximize:$('maxi').checked});
  if(!j.ok){ log('err','接管失败: '+(j.error||'')); return; }
  target=j.window; $('targetNote').textContent='已接管: '+target.title+' ('+target.proc+')';
  log('ok','已接管窗口: '+target.title+' · '+target.proc+' · '+JSON.stringify(target.rect));
  await shotNow(); loadWins();
}
async function shotNow(){
  const t0=performance.now();
  const j=await post('/api/omni/shot',{max_side:+$('maxSide').value||1024});
  if(!j.ok){ log('err','截屏失败: '+(j.error||'')); return; }
  if(j.data_url) $('shot').src=j.data_url;
  if(j.window) { target=j.window; $('targetNote').textContent='已接管: '+target.title+' ('+target.proc+')'; }
  metrics.shot=j.capture_ms||Math.round(performance.now()-t0);
  $('cap').textContent='截屏 '+metrics.shot+'ms · '+j.frame_w+'x'+j.frame_h;
}
function showStep(st){
  if(!st) return;
  $('action').classList.remove('muted');
  const act=st.action;
  let txt=act?JSON.stringify(act,null,2):(st.answer||'(未能解析为控制字段)');
  if(st.exec && st.exec.describe) txt+='\n→ '+(st.exec.executed?'已执行: ':'未执行: ')+st.exec.describe+(st.exec.error?(' · 错误: '+st.exec.error):'');
  if(st.error) txt+='\n⚠ '+st.error;
  $('action').textContent=txt;
  metrics.steps++; if(st.executed) metrics.exec++; metrics.lat+=(st.latency_ms||0);
  $('lat').textContent='延迟 '+(st.latency_ms||0)+'ms (模型 '+st.model_ms+'ms)';
  kv();
  const box=$('steps'); if(box.firstChild && box.firstChild.classList && box.firstChild.classList.contains('muted')) box.innerHTML='';
  const d=document.createElement('div'); d.className='st';
  d.innerHTML='<b>#'+(st.index||metrics.steps)+'</b> '+(act?esc(act.action):'(无动作)')+' · 模型 '+st.model_ms+'ms · 总 '+st.latency_ms+'ms<br><span class="muted">'+(st.answer?esc(st.answer):'')+(st.exec&&st.exec.describe?('<br>→ '+esc(st.exec.describe)+(st.executed?' ✓':' ✗')):'')+'</span>';
  if(box.firstChild) box.prepend(d); else box.appendChild(d);
  log((st.executed?'act':'screen'), (act?JSON.stringify(act):'(无动作)')+' · 模型'+st.model_ms+'ms · 总'+st.latency_ms+'ms'+(st.exec&&st.exec.describe?(' · '+st.exec.describe):''));
}
async function stepOnce(){
  if(running) return;
  if(!target){ log('err','先接管一个窗口'); return; }
  const j=await post('/api/omni/step',{prompt:$('goal').value.trim(), execute:$('exec').checked, max_side:+$('maxSide').value||1024});
  if(!j.ok){ log('err','单步失败: '+(j.error||'')); return; }
  if(j.image) $('shot').src=j.image;
  j.index=metrics.steps+1;
  showStep(j);
  if(j.window) target=j.window;
}
async function runLoop(){
  if(running) return;
  if(!target){ log('err','先接管一个窗口'); return; }
  const goal=$('goal').value.trim();
  if(!goal){ log('err','自动循环需要操作指令'); return; }
  const j=await post('/api/omni/run',{goal:goal, max_steps:+$('maxSteps').value||8, execute:$('exec').checked, max_side:+$('maxSide').value||1024, hwnd:target.hwnd});
  if(!j.ok){ log('err','启动循环失败: '+(j.error||'')); return; }
  running=true; $('btnRun').disabled=true; $('btnStop').disabled=false; $('stt').className='badge run'; $('stt').textContent='状态 运行中';
  log('ok','自动循环启动: '+goal);
  let seen=0;
  const tick=async()=>{
    if(!running) return;
    const s=await post('/api/omni/state',{});
    if(s.ok){
      const steps=s.steps||[];
      for(; seen<steps.length; seen++){ const st=steps[seen]; st.index=seen+1; showStep(st); }
      if(s.image) $('shot').src=s.image;
      if(!s.running){
        running=false; $('btnRun').disabled=false; $('btnStop').disabled=true; $('stt').className='badge ok'; $('stt').textContent='状态 空闲';
        const res=s.result||{};
        log('ok','循环结束: '+(res.final||s.error||''));
        await shotNow();
        clearInterval(poll); poll=null; return;
      }
    } else { log('err','状态查询失败: '+(s.error||'')); }
    poll=setTimeout(tick,700);
  };
  tick();
}
async function stopRun(){
  const j=await post('/api/omni/stop',{});
  log(j.ok?'':'err', j.ok?'已请求停止':'停止失败: '+(j.error||''));
}
refreshStatus(); kv();
setInterval(refreshStatus,15000);
loadWins();
</script></body></html>`
