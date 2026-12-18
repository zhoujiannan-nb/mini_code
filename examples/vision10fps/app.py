"""FastAPI service: RTSP/video-stream sidecar for the
Qwen3.8-Flash-Next-W4A16 vision-10fps stack.

Endpoints
---------
POST   /streams                 create + start a stream
GET    /streams                 list streams
GET    /streams/{id}            stream state (capture/keyframe/events/metrics)
POST   /streams/{id}/stop       stop stream
POST   /streams/{id}/ask        ask a question (keyframes window + event timeline)
GET    /streams/{id}/snapshot   latest JPEG frame
GET    /streams/{id}/keyframes  recent keyframe JPEGs + metadata
GET    /streams/{id}/events     event timeline
POST   /agent/chat              agent demo (tool-use over streams)
GET    /demo                    web dashboard
GET    /health
"""
from __future__ import annotations

import asyncio
import base64
import json
import os
import time
from typing import Any

from fastapi import FastAPI, HTTPException, Request, WebSocket
from fastapi.responses import HTMLResponse, JSONResponse, Response
from pydantic import BaseModel, Field

from . import vllm_client
from .encoder import VisionEncoder
from .runtime import StreamRuntime
from .session import SessionManager

app = FastAPI(title="qwen3.8-flash-next vision 10fps", version="1.0")

_encoder: VisionEncoder | None = None
_streams: dict[str, StreamRuntime] = {}
_session_manager: SessionManager | None = None


def get_encoder() -> VisionEncoder:
    global _encoder
    if _encoder is None:
        _encoder = VisionEncoder()
    return _encoder


def get_session_manager() -> SessionManager:
    global _session_manager
    if _session_manager is None:
        _session_manager = SessionManager(get_encoder)
    return _session_manager


class StreamCreate(BaseModel):
    id: str | None = None
    url: str | None = None
    kind: str = "auto"
    name: str | None = None
    target_fps: float = 10.0
    frame_tokens: int = 64
    window: int = 3
    max_window_tokens: int = 512
    window_span: float = 4.0
    max_encode_fps: float = 3.0
    static_thresh: float = 0.040
    change_thresh: float = 0.120
    max_interval: float = 5.0
    narration_interval: float = 0.0
    keep_keyframes: int = 64


class AskBody(BaseModel):
    question: str
    k: int | None = None
    max_tokens: int = 96
    use_events: bool = True
    budget_tokens: int | None = None
    system_prompt: str | None = None
    span_s: float | None = None


class AgentChatBody(BaseModel):
    stream_id: str
    message: str
    history: list[dict[str, Any]] = Field(default_factory=list)


@app.on_event("startup")
def _startup() -> None:
    try:
        get_encoder()
    except Exception as e:  # pragma: no cover
        print(f"[warn] encoder init failed at startup: {e}", flush=True)


@app.get("/health")
def health() -> dict[str, Any]:
    return {
        "ok": True,
        "encoder_ready": _encoder is not None,
        "streams": len(_streams),
        "sessions": len(_session_manager.sessions) if _session_manager is not None else 0,
        "vllm_url": vllm_client.VLLM_URL,
        "model": vllm_client.VLLM_MODEL,
        "time": time.time(),
    }


@app.get("/sessions")
def list_sessions() -> dict[str, Any]:
    """Summaries of live WebSocket sessions (for diagnostics)."""
    mgr = get_session_manager()
    return {"sessions": mgr.states()}


@app.websocket("/ws/sessions/{sid}")
async def ws_session(websocket: WebSocket, sid: str):
    """Bidirectional frame/control session; see ``session.py`` for protocol."""
    import re
    if not re.fullmatch(r"[A-Za-z0-9_.-]{1,96}", sid or ""):
        await websocket.close(code=1008)
        return
    await websocket.accept()
    await get_session_manager().run(websocket, sid)


@app.get("/streams")
def list_streams() -> dict[str, Any]:
    return {"streams": [s.state() for s in _streams.values()]}


@app.post("/streams")
def create_stream(body: StreamCreate) -> dict[str, Any]:
    sid = body.id or f"stream-{len(_streams)+1}"
    if sid in _streams:
        raise HTTPException(400, f"stream {sid} already exists")
    try:
        enc = get_encoder()
    except Exception as e:
        raise HTTPException(500, f"encoder unavailable: {e}")
    rt = StreamRuntime(
        stream_id=sid,
        url=body.url,
        kind=body.kind,
        name=body.name,
        target_fps=body.target_fps,
        frame_tokens=body.frame_tokens,
        window=body.window,
        max_window_tokens=body.max_window_tokens,
        window_span=body.window_span,
        max_encode_fps=body.max_encode_fps,
        static_thresh=body.static_thresh,
        change_thresh=body.change_thresh,
        max_interval=body.max_interval,
        narration_interval=body.narration_interval,
        keep_keyframes=body.keep_keyframes,
        encoder=enc,
    )
    rt.start()
    _streams[sid] = rt
    return rt.state()


def _get(sid: str) -> StreamRuntime:
    rt = _streams.get(sid)
    if rt is None:
        raise HTTPException(404, f"no such stream: {sid}")
    return rt


@app.get("/streams/{sid}")
def stream_state(sid: str) -> dict[str, Any]:
    return _get(sid).state()


@app.post("/streams/{sid}/stop")
def stream_stop(sid: str) -> dict[str, Any]:
    rt = _get(sid)
    rt.close()
    _streams.pop(sid, None)
    return {"stopped": sid}


@app.post("/streams/{sid}/ask")
def stream_ask(sid: str, body: AskBody) -> dict[str, Any]:
    rt = _get(sid)
    out = rt.ask(
        body.question,
        k=body.k,
        max_tokens=body.max_tokens,
        use_events=body.use_events,
        budget_tokens=body.budget_tokens,
        system_prompt=body.system_prompt,
        span_s=body.span_s,
    )
    if "error" in out:
        raise HTTPException(409, out["error"])
    return out


@app.post("/streams/{sid}/frame")
async def stream_frame(sid: str, request: Request) -> dict[str, Any]:
    """Push one JPEG frame into a push stream (kind="push")."""
    rt = _get(sid)
    data = await request.body()
    if not data:
        raise HTTPException(400, "empty frame")
    try:
        seq = rt.push_jpeg(data)
    except Exception as e:
        raise HTTPException(400, f"{type(e).__name__}: {e}")
    return {"ok": True, "seq": seq, "captured": rt.captured, "encoded": rt.encoded}


@app.get("/streams/{sid}/events")
def stream_events(sid: str) -> dict[str, Any]:
    st = _get(sid).state()
    return {"stream_id": sid, "events": st["events"]}


@app.get("/streams/{sid}/snapshot")
def stream_snapshot(sid: str) -> Response:
    jpg = _get(sid).snapshot_jpeg()
    if not jpg:
        raise HTTPException(404, "no frame yet")
    return Response(content=jpg, media_type="image/jpeg")


@app.get("/streams/{sid}/keyframes")
def stream_keyframes(sid: str, n: int = 8) -> dict[str, Any]:
    items = _get(sid).keyframe_jpegs(n)
    out = []
    for it in items:
        out.append(
            {
                "meta": it["meta"],
                "jpeg_b64": base64.b64encode(it["jpeg"]).decode() if it["jpeg"] else None,
            }
        )
    return {"stream_id": sid, "keyframes": out}


# --------------------------------------------------------------------- agent
AGENT_SYSTEM = (
    "你是一个实时视频监控分析 Agent。你可以使用工具观察视频流的关键帧与事件时间线，然后简洁回答用户问题。\n"
    "工具说明：\n"
    "- ask_stream(question): 把问题连同当前关键帧窗口和事件时间线发给视频理解模型，返回简短回答。\n"
    "- get_state(): 获取流状态（编码关键帧数、编码频率、最近关键帧时间等）。\n"
    "规则：涉及画面内容的问题必须调用 ask_stream；需要确认流是否正常时可调用 get_state；"
    "最后用一句中文简洁作答，不要输出工具调用细节。"
)

AGENT_TOOLS = [
    {
        "type": "function",
        "function": {
            "name": "ask_stream",
            "description": "把问题连同当前关键帧窗口和事件时间线发给视频理解模型",
            "parameters": {
                "type": "object",
                "properties": {
                    "question": {"type": "string", "description": "要问视频理解模型的中文问题，尽量具体"},
                    "k": {"type": "integer", "description": "使用最近 k 个关键帧，缺省用流配置"},
                },
                "required": ["question"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "get_state",
            "description": "获取视频流状态：采集帧率、关键帧编码数/编码频率、最近关键帧",
            "parameters": {"type": "object", "properties": {}},
        },
    },
]


def _agent_tools_for(stream_id: str):
    def ask_stream(question: str, k: int | None = None) -> str:
        rt = _get(stream_id)
        out = rt.ask(question, k=k)
        if "error" in out:
            return json.dumps({"error": out["error"]}, ensure_ascii=False)
        return json.dumps(
            {
                "answer": out["answer"],
                "latency_s": out["latency_s"],
                "multimodal_tokens": out["multimodal_tokens"],
                "frames": len(out["frames"]),
            },
            ensure_ascii=False,
        )

    def get_state() -> str:
        st = _get(stream_id).state()
        return json.dumps(
            {
                "running": st["running"],
                "connected": st["connected"],
                "capture_fps": st["capture"]["fps"],
                "keyframes_encoded": st["keyframe"]["encoded"],
                "keyframes_skipped": st["keyframe"]["skipped"],
                "encode_fps": st["keyframe"]["encode_fps"],
                "encode_ms_ema": st["keyframe"]["encode_ms_ema"],
                "window_tokens": st["keyframe"]["window_tokens"],
                "last_keyframe": st["keyframe"]["last"],
            },
            ensure_ascii=False,
        )

    return {"ask_stream": ask_stream, "get_state": get_state}


@app.post("/agent/chat")
def agent_chat(body: AgentChatBody) -> dict[str, Any]:
    sid = body.stream_id
    _get(sid)  # 404 early
    tools_impl = _agent_tools_for(sid)
    messages: list[dict[str, Any]] = [{"role": "system", "content": AGENT_SYSTEM}]
    for h in body.history[-8:]:
        if h.get("role") in ("user", "assistant") and isinstance(h.get("content"), str):
            messages.append({"role": h["role"], "content": h["content"]})
    messages.append({"role": "user", "content": body.message})
    trace: list[dict[str, Any]] = []
    t0 = time.perf_counter()
    final: str | None = None
    for _ in range(4):
        raw = vllm_client.chat_text(messages, max_tokens=256, temperature=0.0, tools=AGENT_TOOLS)
        msg = ((raw.get("choices") or [{}])[0].get("message") or {})
        tcs = msg.get("tool_calls") or []
        if not tcs:
            final = (msg.get("content") or "").strip()
            break
        messages.append(
            {
                "role": "assistant",
                "content": msg.get("content") or "",
                "tool_calls": tcs,
            }
        )
        for tc in tcs:
            fn = (tc.get("function") or {}).get("name")
            try:
                args = json.loads((tc.get("function") or {}).get("arguments") or "{}")
            except Exception:
                args = {}
            impl = tools_impl.get(fn or "")
            if impl is None:
                result = json.dumps({"error": f"unknown tool {fn}"}, ensure_ascii=False)
            else:
                try:
                    result = impl(**args)
                except Exception as e:
                    result = json.dumps({"error": f"{type(e).__name__}: {e}"}, ensure_ascii=False)
            trace.append({"tool": fn, "args": args, "result": result[:800]})
            messages.append(
                {
                    "role": "tool",
                    "tool_call_id": tc.get("id") or f"call_{len(trace)}",
                    "content": result,
                }
            )
    if final is None:
        final = "（agent 未能在限定步数内给出最终回答）"
    return {
        "stream_id": sid,
        "answer": final,
        "trace": trace,
        "latency_s": round(time.perf_counter() - t0, 3),
    }


# --------------------------------------------------------------------- demo
@app.get("/demo", response_class=HTMLResponse)
def demo() -> str:
    return _DEMO_HTML


_DEMO_HTML = r"""<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>Qwen3.8-Flash-Next 视频理解 10fps 控制台</title>
<style>
 body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;background:#0f1218;color:#e6e9ef}
 header{padding:12px 18px;background:#161b24;border-bottom:1px solid #232a36;display:flex;gap:12px;align-items:center;flex-wrap:wrap}
 h1{font-size:16px;margin:0 12px 0 0;font-weight:600}
 input,select,button{background:#1e2531;color:#e6e9ef;border:1px solid #2f3a4c;border-radius:6px;padding:6px 9px;font-size:13px}
 button{cursor:pointer;background:#2a5cff;border-color:#2a5cff}
 button.ghost{background:#1e2531;border-color:#2f3a4c}
 .wrap{display:grid;grid-template-columns:minmax(320px,1.2fr) minmax(320px,1fr) minmax(320px,1fr);gap:12px;padding:12px}
 .card{background:#161b24;border:1px solid #232a36;border-radius:10px;padding:10px}
 .card h2{font-size:13px;margin:0 0 8px;color:#9fb0c8;font-weight:500}
 img#live{width:100%;border-radius:8px;background:#000;min-height:180px}
 .kfs{display:flex;gap:6px;overflow-x:auto;margin-top:6px}
 .kfs div{flex:0 0 auto;text-align:center;font-size:11px;color:#9fb0c8}
 .kfs img{height:56px;border-radius:5px;display:block;margin-bottom:2px;border:2px solid transparent}
 .kfs .chg img{border-color:#ff7a45}.kfs .mod img{border-color:#f5c542}.kfs .ka img{border-color:#4a7dff}
 .row{display:flex;gap:8px;flex-wrap:wrap;margin-bottom:6px}
 .kv{display:grid;grid-template-columns:auto 1fr;gap:2px 10px;font-size:12px}
 .kv span:nth-child(odd){color:#7d8ba1}
 .events{max-height:300px;overflow:auto;font-size:12px;line-height:1.5}
 .events .e{border-left:3px solid #3d6bff;padding:3px 8px;margin:4px 0;background:#1a2130;border-radius:0 5px 5px 0}
 .events .q{border-left-color:#ff7a45}
 #answer{white-space:pre-wrap;font-size:13px;background:#1a2130;padding:8px;border-radius:6px;min-height:40px}
 .muted{color:#7d8ba1;font-size:12px}
 @media(max-width:1000px){.wrap{grid-template-columns:1fr}}
</style></head><body>
<header>
 <h1>Qwen3.8-Flash-Next · 视频理解 10fps 控制台</h1>
 <label>流来源 <select id="src">
   <option value="synthetic">合成演示流（本地生成，10fps）</option>
   <option value="custom">自定义 URL / 文件</option>
 </select></label>
 <input id="url" placeholder="rtsp://user:pass@host:554/stream 或 /data/video.mp4" style="width:330px" disabled>
 <label>编码 token/帧 <input id="ftok" type="number" value="64" min="4" max="300" style="width:70px"></label>
 <label>窗口帧数 <input id="win" type="number" value="3" min="1" max="8" style="width:56px"></label>
 <label>最大编码fps <input id="mefps" type="number" value="3" min="0.2" max="10" step="0.2" style="width:64px"></label>
 <label>自动解说(秒) <input id="narr" type="number" value="0" min="0" max="60" style="width:60px"></label>
 <button onclick="start()">启动流</button>
 <button class="ghost" onclick="stop()">停止</button>
</header>
<div class="wrap">
 <div class="card">
  <h2>实时画面</h2>
  <img id="live" alt="live">
  <h2 style="margin-top:10px">最近关键帧（边框：蓝=保活 黄=一般变化 橙=显著变化）</h2>
  <div class="kfs" id="kfs"></div>
 </div>
 <div class="card">
  <h2>运行指标</h2>
  <div class="kv" id="kv"></div>
  <h2 style="margin-top:12px">提问</h2>
  <div class="row">
   <input id="q" placeholder="例如：画面里出现最多的是什么？" style="flex:1;min-width:220px">
   <button onclick="ask()">提问</button>
  </div>
  <div id="answer" class="muted">尚未提问</div>
  <h2 style="margin-top:12px">Agent 问答（工具调用）</h2>
  <div class="row">
   <input id="aq" placeholder="例如：现在画面在发生什么变化？" style="flex:1;min-width:220px">
   <button onclick="agentAsk()">Agent</button>
  </div>
  <div id="aanswer" class="muted">尚未提问</div>
  <div id="atrace" class="muted"></div>
 </div>
 <div class="card">
  <h2>事件时间线</h2>
  <div class="events" id="events"><div class="muted">事件将在这里出现</div></div>
 </div>
</div>
<script>
let SID=null, timer=null;
const $=id=>document.getElementById(id);
$('src').onchange=()=>{ $('url').disabled = $('src').value!=='custom'; };
function fmt(x,n=1){ return (x==null||isNaN(x)) ? '-' : Number(x).toFixed(n); }
async function jpost(u,b){ const r=await fetch(u,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(b||{})}); if(!r.ok) throw new Error(await r.text()); return r.json(); }
async function start(){
  try{
    const kind=$('src').value==='synthetic' ? 'synthetic' : 'auto';
    const url=$('src').value==='synthetic' ? 'synthetic' : $('url').value.trim();
    const r=await jpost('/streams',{url:url||'synthetic',kind:kind,target_fps:10,
      frame_tokens:+$('ftok').value, window:+$('win').value, max_encode_fps:+$('mefps').value,
      narration_interval:+$('narr').value, id:'demo'});
    SID=r.stream_id;
    if(timer) clearInterval(timer);
    timer=setInterval(refresh,700);
    refresh();
  }catch(e){ alert('启动失败: '+e.message); }
}
async function stop(){ if(!SID) return; try{ await jpost('/streams/'+SID+'/stop',{}); }catch(e){} if(timer){clearInterval(timer);timer=null;} }
async function refresh(){
  if(!SID) return;
  try{
    const st=await (await fetch('/streams/'+SID)).json();
    $('live').src='/streams/'+SID+'/snapshot?t='+Date.now();
    const k=st.keyframe, c=st.capture;
    $('kv').innerHTML = [
      ['运行', st.running+' / 连接 '+st.connected],
      ['采集帧率', fmt(c.fps,2)+' fps'],
      ['累计采集/编码/跳过', c.captured+' / '+k.encoded+' / '+k.skipped],
      ['编码帧率', fmt(k.encode_fps,2)+' fps'],
      ['关键帧构成', `显著变化 ${k.change} · 一般变化 ${k.moderate} · 保活 ${k.keepalive}`],
      ['单帧编码耗时(EMA)', fmt(k.encode_ms_ema,1)+' ms'],
      ['单帧视觉token', k.tokens_last],
      ['当前提问窗口token', k.window_tokens],
      ['最近编码', k.last ? `t=${fmt(k.last.rel_t,2)}s score=${fmt(k.last.score,3)} (${k.last.reason})` : '-'],
      ['错误', st.last_error || '无'],
    ].map(([a,b])=>`<span>${a}</span><span>${b}</span>`).join('');
    const kfs=await (await fetch('/streams/'+SID+'/keyframes?n=8')).json();
    $('kfs').innerHTML = kfs.keyframes.map(it=>{
      const m=it.meta, cls=m.reason==='change'?'chg':m.reason==='moderate'?'mod':'ka';
      return `<div class="${cls}"><img src="data:image/jpeg;base64,${it.jpeg_b64}"><div>t=${fmt(m.rel_t,1)}s</div><div>${m.reason}</div></div>`;
    }).join('');
    $('events').innerHTML = st.events.length? st.events.slice().reverse().map(e=>
      `<div class="e ${e.kind==='qa'?'q':''}"><b>t=${fmt(e.rel_t,1)}s</b> ${e.text}</div>`).join('') : '<div class="muted">暂无事件</div>';
  }catch(e){}
}
async function ask(){
  if(!SID){alert('请先启动流');return;}
  const q=$('q').value.trim(); if(!q) return;
  $('answer').textContent='思考中…';
  try{
    const r=await jpost('/streams/'+SID+'/ask',{question:q});
    $('answer').textContent=`【${r.answer}】\n延迟 ${r.latency_s}s · 视觉token ${r.multimodal_tokens} · 窗口 ${r.frames.length} 帧 · prompt ${r.prompt_tokens}`;
  }catch(e){ $('answer').textContent='失败: '+e.message; }
}
async function agentAsk(){
  if(!SID){alert('请先启动流');return;}
  const q=$('aq').value.trim(); if(!q) return;
  $('aanswer').textContent='Agent 思考中…'; $('atrace').textContent='';
  try{
    const r=await jpost('/agent/chat',{stream_id:SID,message:q});
    $('aanswer').textContent=`【${r.answer}】 (${r.latency_s}s)`;
    $('atrace').textContent = r.trace.map(t=>`→ ${t.tool}(${JSON.stringify(t.args)}) => ${t.result.slice(0,160)}`).join('\n');
  }catch(e){ $('aanswer').textContent='失败: '+e.message; }
}
</script></body></html>"""
