"""Stateful WebSocket control sessions for GUI agents.

The legacy ``/streams`` API is request/response oriented: a caller asks a
question and gets one answer.  A real desktop agent needs a session instead:

* the producer keeps pushing JPEG frames over one WebSocket;
* the sidecar gates keyframes, keeps a short ring and sleeps while there is no
  instruction (the LLM is NOT called for idle frames);
* a text instruction starts a step loop.  Each step sees the current 448-token
  keyframe plus a few *low-resolution* history frames, calls the model once and
  returns one action for the local executor;
* while that call is in flight new frames keep updating the ring.  When the
  result arrives it is discarded if a material change appeared after the
  snapshot ("stale"), then the model sees the newer frame instead;
* after an action result the next step waits for a frame captured after the
  action.  Frames from the old round are never replayed as pending candidates.

Frames use a compact binary WebSocket message: ``!dI`` (capture epoch float,
producer sequence) followed by the JPEG bytes.  Control/channel messages are
JSON text.
"""
from __future__ import annotations

import asyncio
import json
import re
import struct
import time
import uuid
from collections import deque
from typing import Any, Callable

from .runtime import Keyframe, StreamRuntime
from .vllm_client import FrameSpec, ask_with_frames

PROTOCOL_VERSION = 1
FRAME_HEADER = struct.Struct("!dI")

ALLOWED_ACTIONS = (
    '{"action":"click","x":整数,"y":整数}',
    '{"action":"double_click","x":整数,"y":整数}',
    '{"action":"right_click","x":整数,"y":整数}',
    '{"action":"drag","x":整数,"y":整数,"x2":整数,"y2":整数}',
    '{"action":"type","text":"要输入的文字"}',
    '{"action":"key","key":"Enter|Tab|Ctrl+A|Win|Esc...","repeat":1}  （repeat 可省略，1..20）',
    '{"action":"scroll","x":整数,"y":整数,"dy":整数}',
    '{"action":"wait"}',
    '{"action":"done","summary":"一句话说明"}',
)

# vLLM guided decoding: keeps the latency-sensitive control loop from failing
# on prose, code fences, XML wrappers or an accidentally unquoted key.
ACTION_JSON_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "action": {"type": "string", "enum": [
            "click", "double_click", "right_click", "drag", "type",
            "key", "scroll", "wait", "done"]},
        "x": {"type": "integer"},
        "y": {"type": "integer"},
        "x2": {"type": "integer"},
        "y2": {"type": "integer"},
        "text": {"type": "string"},
        "key": {"type": "string"},
        "repeat": {"type": "integer", "minimum": 1, "maximum": 20},
        "dy": {"type": "integer"},
        "summary": {"type": "string"},
        # The action model's own persistent work log.  It is included in the
        # next prompt so long tasks do not forget which items are already done.
        "progress": {"type": "string"},
        # Optional plan rewrite.  Omitted in normal steps; the controller
        # otherwise keeps the plan established by the first progress update.
        "plan": {"type": "string"},
    },
    "required": ["action"],
    "additionalProperties": False,
}

ACTION_RESPONSE_FORMAT = {
    "type": "json_schema",
    "json_schema": {
        "name": "computer_action",
        "strict": True,
        "schema": ACTION_JSON_SCHEMA,
    },
}

# Generated once at task start.  A plan kept outside the latency-critical
# action loop gives the agent a stable definition of "done" (including counts)
# without making it rewrite that plan in every action response.
PLAN_JSON_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "plan": {"type": "string"},
        "criteria": {"type": "array", "items": {"type": "string"}},
    },
    "required": ["plan", "criteria"],
    "additionalProperties": False,
}

PLAN_RESPONSE_FORMAT = {
    "type": "json_schema",
    "json_schema": {
        "name": "task_plan",
        "strict": True,
        "schema": PLAN_JSON_SCHEMA,
    },
}

PLAN_SYSTEM = (
    "你是电脑操作 Agent 的任务规划器。先看当前屏幕，再为接下来的操作制定短计划。"
    "不要直接操作页面。\n"
    "用户任务里的数量、对象、每一个都要做的动作和验收条件必须写进 criteria；"
    "比如用户要收藏5篇，criteria 必须明确“5篇都收藏完成”，不能只写最后一步成功。"
    "步骤要少而具体，写成接下来可执行的子目标，不要只写“继续”或复述口号。"
    "只返回 JSON：{\"plan\":\"不超过120字的计划\",\"criteria\":[\"可核验的完成标准\",...]}。"
)


# A second, stricter model call is made only when the controller proposes
# `done`.  The action model is an optimist; completion needs independent
# evidence.  This schema is deliberately separate from ACTION_JSON_SCHEMA.
AUDIT_JSON_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": ["complete", "incomplete"]},
        "reason": {"type": "string"},
    },
    "required": ["verdict", "reason"],
    "additionalProperties": False,
}

AUDIT_RESPONSE_FORMAT = {
    "type": "json_schema",
    "json_schema": {
        "name": "completion_audit",
        "strict": True,
        "schema": AUDIT_JSON_SCHEMA,
    },
}

COMPLETION_AUDIT_SYSTEM = (
    "你是电脑操作 Agent 的严格验收员。你会收到原始用户任务、Agent 自己维护的进度备忘、"
    "最近的动作记录，以及当前屏幕截图。请独立判断：用户要求的全部动作是否真的已经完成。\n"
    "规则：\n"
    "1. Agent 自称完成、写在 summary 或进度备忘里的结论都不是证据；必须用当前画面和动作记录核对。\n"
    "2. 任务包含数量（如5篇、3个）时，必须逐项核对数量；任务包含每个对象都要处理时，"
    "不能只因为最后一个对象成功就判通过。\n"
    "3. 只找到/只打开/只选中/只完成一部分都不算完成；还需要用户操作但画面仍在过程中的不算完成。\n"
    "4. 只有当前画面和动作记录确实支持全部完成时才判 complete。拿不准或证据不足时判 incomplete，"
    "并在 reason 里具体说明缺什么。\n"
    "5. 不要为了安全无故拒绝明显已经完成的简单任务。\n"
    "只返回一个 JSON 对象：{\"verdict\":\"complete\"或\"incomplete\",\"reason\":\"具体依据或缺口\"}。"
)

SESSION_SYSTEM = (
    "你是电脑操作 Agent 的视觉控制模块。你会按时间顺序收到同一个屏幕/窗口的若干截图："
    "先是一些历史画面，可能还有一帧标注为‘动作前画面’，最后一张标为‘当前画面’。"
    "当前画面是唯一的执行依据，历史画面只用于理解变化；若历史与当前冲突，以当前画面为准。\n"
    "画面是缩放后的截图，坐标使用 0 到 1000 的归一化整数（x=0 最左、x=1000 最右；"
    "y=0 最上、y=1000 最下），画面上叠有参考网格。坐标应给元素中心。\n"
    "画面上会有大字的 VIRTUAL 鼠标指针或按键标记，这是系统对上一步动作的虚拟回显，不是网页内容，也不要点击它；"
    "若写着 NOT EXECUTED 表示该动作没有执行成功。\n"
    "只输出一个合法 JSON 对象，必须以 { 开头、以 } 结尾；所有键都加双引号。"
    "不要输出解释、markdown 代码围栏、XML 标签或思考过程。可选动作：\n"
    + "\n".join(ALLOWED_ACTIONS)
    + "\n任务开始时会给你一份计划与验收条件，必须逐项对照执行。"
      "progress 是可选字段：只有完成一个可核验的子目标、或进度计数发生变化时才填写，"
      "写当前状态，尽量不超过25个汉字（例如“已收藏1/5；下一步打开第2篇”）；"
      "普通单步动作可以省略，控制器会保留上一次进度。不要每轮重复计划。\n"
      "key 可加 repeat（1..20）：只在每一次按下效果可预测、不需要中间观察时使用（例如推箱子每按一次走一格），"
      "一次调用连续发送同一个键；不确定会走到哪、会弹窗或有副作用时用 repeat=1。"
      "批量后的画面会显示 VIRTUAL KEY ... xN。\n"
      "计划确实需要修改时，额外输出 plan 字段（非空字符串）覆盖旧计划；平时不要输出 plan。\n"
      "示例：{\"action\":\"click\",\"x\":300,\"y\":400,\"progress\":\"已收藏1/5；下一步点开第2篇\"}\n"
      "只有用户要求的全部动作和数量都真的完成，并在当前画面/操作结果中得到确认时，才能用 done。"
      "只完成一部分、只打开没收藏、只找到几条但没按要求处理、或只是汇报结果，都不能用 done。"
      "done 的 summary 必须写实际完成数量/证据。\n"
    "如果正在加载或需要等待，用 wait。不要在没有看到当前画面的情况下猜测。"
)


def _clamp_int(value: Any, default: int, lo: int, hi: int) -> int:
    try:
        n = int(value)
    except Exception:
        return default
    return max(lo, min(hi, n))


def parse_action(text: str) -> dict[str, Any] | None:
    """Extract the first JSON object with a non-empty ``action`` string."""
    t = (text or "").strip()
    if t.startswith("```"):
        i = t.find("\n")
        if i >= 0:
            t = t[i + 1 :]
        j = t.rfind("```")
        if j >= 0:
            t = t[:j]

    def extract(s: str) -> dict[str, Any] | None:
        dec = json.JSONDecoder()
        pos = 0
        while True:
            start = s.find("{", pos)
            if start < 0:
                return None
            try:
                obj, end = dec.raw_decode(s, start)
            except Exception:
                pos = start + 1
                continue
            if isinstance(obj, dict):
                action = str(obj.get("action") or "").strip()
                if action:
                    obj["action"] = action
                    return obj
            pos = max(end, start + 1)

    obj = extract(t)
    if obj is not None:
        return obj
    # Recover a common near-JSON form: a bare unquoted key such as
    # ``{"action":"click","x":400, y":300}``. Trailing text/XML after the
    # closing brace is harmless because raw_decode stops at the brace.
    repaired = re.sub(r'([,{]\s*)([A-Za-z_][A-Za-z0-9_-]*)"?\s*:', r'\1"\2":', t)
    repaired = re.sub(r',\s*([}\]])', r'\1', repaired)
    if repaired != t:
        return extract(repaired)
    return None


def parse_json_object(text: str) -> dict[str, Any] | None:
    """Extract a JSON object from a guided/JSON answer (audit responses)."""
    t = (text or "").strip()
    if t.startswith("```"):
        i = t.find("\n")
        if i >= 0:
            t = t[i + 1 :]
        j = t.rfind("```")
        if j >= 0:
            t = t[:j]
    dec = json.JSONDecoder()
    pos = 0
    while True:
        start = t.find("{", pos)
        if start < 0:
            return None
        try:
            obj, end = dec.raw_decode(t, start)
        except Exception:
            pos = start + 1
            continue
        if isinstance(obj, dict):
            return obj
        pos = max(end, start + 1)


def describe_action(action: dict[str, Any] | None) -> str:
    a = str((action or {}).get("action") or "")
    if a in ("click", "double_click", "right_click"):
        return "%s @ (%s,%s)" % (a, action.get("x"), action.get("y"))
    if a == "drag":
        return "drag (%s,%s)→(%s,%s)" % (
            action.get("x"), action.get("y"), action.get("x2"), action.get("y2"))
    if a == "type":
        text = str(action.get("text") or "")
        return "type %r" % (text[:80])
    if a == "key":
        try:
            repeat = max(1, min(20, int(action.get("repeat", 1))))
        except Exception:
            repeat = 1
        return "key %s%s" % (action.get("key"), (" x%d" % repeat) if repeat > 1 else "")
    if a == "scroll":
        return "scroll @ (%s,%s) dy=%s" % (action.get("x"), action.get("y"), action.get("dy"))
    if a == "wait":
        return "wait"
    if a == "done":
        return "done: %s" % str(action.get("summary") or "")[:120]
    return a or "(empty)"


def action_signature(action: dict[str, Any] | None) -> str:
    """Stable comparison key for repeated-action detection."""
    # `progress` is model bookkeeping, not part of the gesture.  Keep it out of
    # the signature or a self-note changing every step would bypass the repeat
    # and no-progress guards.
    payload = {k: v for k, v in (action or {}).items()
               if k not in ("progress", "plan")}
    return json.dumps(payload, sort_keys=True, ensure_ascii=False,
                      separators=(",", ":"), default=str)


def near_click(action: dict[str, Any] | None,
               prev: dict[str, Any] | None, radius: float = 30.0) -> bool:
    """True for the same mouse gesture nudged a few pixels after no change."""
    if not isinstance(action, dict) or not isinstance(prev, dict):
        return False
    name = str(action.get("action") or "")
    if name == "wait" or name != str(prev.get("action") or ""):
        return False
    if name not in ("click", "double_click", "right_click"):
        return False
    try:
        dx = float(action.get("x")) - float(prev.get("x"))
        dy = float(action.get("y")) - float(prev.get("y"))
    except (TypeError, ValueError):
        return False
    return (dx * dx + dy * dy) ** 0.5 <= radius


class ActionSession:
    """One isolated screen/application session."""

    def __init__(self, session_id: str, encoder: Any) -> None:
        self.session_id = session_id
        self.encoder = encoder
        self.ws: Any = None
        self.runtime: StreamRuntime | None = None
        self._closed = False
        self._send_lock = asyncio.Lock()
        self._wake = asyncio.Event()
        self._driver: asyncio.Task | None = None
        self._state_task: asyncio.Task | None = None

        # options, replaced by the client's hello message
        self.frame_tokens = 448
        # Defaults for callers that use raw hello options.  The normal MiniCode
        # hello also sends these values explicitly (see SessionService.start).
        self.history_frames = 4
        self.history_tokens = 64
        self.history_span_s = 30.0
        self.max_tokens = 64
        self.recent_steps = 4
        self.max_stale_retries = 5
        self.stale_thresh = 0.012
        self.fresh_grace_s = 0.05
        self.fresh_timeout_s = 2.0
        self.action_timeout_s = 30.0
        # After a repeated action, a keepalive emitted on max_interval may
        # arrive before the page has repainted.  Wait before calling it
        # "no effect".  Only applied to repeated actions; not to wait.
        self.post_settle_s = 0.2
        # Compare the action snapshot with the current frame directly.  The
        # gate's own reason compares against its last encoded frame, which may
        # already include a repaint that happened before action_ts.
        self.post_change_thresh = 0.012

        # session/task state
        self.task_id = 0
        self.instruction = ""
        self.task_active = False
        self.busy = False
        self.epoch = 0
        self.steps: list[dict[str, Any]] = []
        self.last_error = ""
        self.last_action_ts = 0.0
        self.last_action_before: Keyframe | None = None
        # One low-res anchor from each action decision, not every captured
        # animation frame.  This is what makes visual memory span multiple
        # steps; the runtime's 16-frame ring only spans the last ~1-2 seconds.
        self._step_history: deque[Keyframe] = deque(maxlen=24)
        self._task_initial: Keyframe | None = None
        self._repeat_note = ""
        self._invalid_note = ""
        self._progress = ""
        self._plan = ""
        self._plan_criteria: list[str] = []
        self._plan_ready = False
        self._audit_note = ""
        self._audit_rejections = 0
        self._await_fresh_after = 0.0
        self._pending_future: asyncio.Future | None = None
        self._pending_action: dict[str, Any] | None = None

        self.events: deque[dict[str, Any]] = deque(maxlen=160)
        self._event_seq = 0
        self.stats: dict[str, Any] = {
            "prompt_calls": 0,
            "stale_drops": 0,
            "invalid_outputs": 0,
            "actions_sent": 0,
            "actions_executed": 0,
            "action_failures": 0,
            "frames_received": 0,
            "frame_bytes": 0,
            "last_latency_s": None,
            "last_prompt_tokens": None,
            "last_multimodal_tokens": None,
            "last_completion_tokens": None,
            "last_history_frames": None,
            "last_history_tokens": None,
            "repeat_stops": 0,
            "repeat_blocks": 0,
            "completion_audits": 0,
            "done_rejections": 0,
            "last_audit_latency_s": None,
            "plan_calls": 0,
            "last_plan_latency_s": None,
        }
        self._low_cache: dict[int, tuple[Any, list[int], int, float]] = {}
        self._invalid_streak = 0
        self._exec_failure_streak = 0
        self._stale_streak = 0
        self._server_started = time.time()

    # ------------------------------------------------------------------ events
    def _event(self, kind: str, text: str, **extra: Any) -> dict[str, Any]:
        self._event_seq += 1
        ev = {"seq": self._event_seq, "ts": round(time.time(), 3),
              "kind": kind, "text": text}
        ev.update(extra)
        self.events.append(ev)
        return ev

    async def _emit(self, obj: dict[str, Any]) -> None:
        if self.ws is None:
            return
        try:
            async with self._send_lock:
                await self.ws.send_text(json.dumps(obj, ensure_ascii=False,
                                                   separators=(",", ":")))
        except Exception as e:
            # The receiver loop will close the session; do not kill the driver
            # with a secondary exception.
            self.last_error = "send: %s: %s" % (type(e).__name__, e)

    # ------------------------------------------------------------------ setup
    def _read_options(self, msg: dict[str, Any]) -> None:
        opts = msg.get("options") or {}
        self.frame_tokens = _clamp_int(opts.get("frame_tokens"), 448, 32, 1024)
        self.history_frames = _clamp_int(opts.get("history_frames"), 4, 0, 8)
        self.history_tokens = _clamp_int(opts.get("history_tokens"), 64, 16, 256)
        try:
            self.history_span_s = max(0.0, min(300.0, float(
                opts.get("history_span_s", 30.0))))
        except Exception:
            self.history_span_s = 30.0
        self.max_tokens = _clamp_int(opts.get("max_tokens"), 64, 16, 512)
        self.recent_steps = _clamp_int(opts.get("recent_steps"), 4, 0, 20)
        self.max_stale_retries = _clamp_int(opts.get("max_stale_retries"), 5, 0, 20)
        try:
            self.stale_thresh = max(0.0, float(opts.get("stale_thresh", 0.012)))
        except Exception:
            self.stale_thresh = 0.012
        try:
            self.fresh_grace_s = max(0.0, min(3.0, float(opts.get("fresh_grace_s", 0.05))))
        except Exception:
            self.fresh_grace_s = 0.05
        try:
            self.fresh_timeout_s = max(0.3, min(30.0, float(opts.get("fresh_timeout_s", 2.0))))
        except Exception:
            self.fresh_timeout_s = 2.0
        try:
            self.action_timeout_s = max(3.0, min(180.0, float(opts.get("action_timeout_s", 30.0))))
        except Exception:
            self.action_timeout_s = 30.0
        try:
            self.post_settle_s = max(0.0, min(3.0, float(opts.get("post_settle_s", 0.2))))
        except Exception:
            self.post_settle_s = 0.2
        try:
            self.post_change_thresh = max(0.0, min(0.2, float(
                opts.get("post_change_thresh", 0.012))))
        except Exception:
            self.post_change_thresh = 0.012

    def config_payload(self) -> dict[str, Any]:
        return {
            "frame_tokens": self.frame_tokens,
            "history_frames": self.history_frames,
            "history_tokens": self.history_tokens,
            "history_span_s": self.history_span_s,
            "max_tokens": self.max_tokens,
            "recent_steps": self.recent_steps,
            "max_stale_retries": self.max_stale_retries,
            "stale_thresh": self.stale_thresh,
            "fresh_grace_s": self.fresh_grace_s,
            "fresh_timeout_s": self.fresh_timeout_s,
            "action_timeout_s": self.action_timeout_s,
            "post_settle_s": self.post_settle_s,
            "post_change_thresh": self.post_change_thresh,
        }

    def _start_runtime(self) -> None:
        if self.runtime is not None:
            return
        rt = StreamRuntime(
            stream_id="ws-" + self.session_id,
            kind="push",
            target_fps=15.0,
            frame_tokens=self.frame_tokens,
            window=1,
            max_window_tokens=max(1024, self.frame_tokens * 2),
            window_span=0.0,
            max_encode_fps=12.0,
            static_thresh=0.012,
            change_thresh=0.04,
            max_interval=0.20,
            narration_interval=0.0,
            keep_keyframes=16,
            record_events=False,
            encoder=self.encoder,
        )
        rt.start()
        self.runtime = rt

    # ------------------------------------------------------------------ wire
    async def run(self, ws: Any) -> None:
        self.ws = ws
        self._driver = asyncio.create_task(self._drive_loop())
        self._state_task = asyncio.create_task(self._state_loop())
        await self._emit({"type": "hello_ack", "session_id": self.session_id,
                          "protocol": PROTOCOL_VERSION, "need": "hello"})
        try:
            while not self._closed:
                msg = await ws.receive()
                if msg.get("type") == "websocket.disconnect":
                    break
                if msg.get("bytes") is not None:
                    self._on_binary(msg["bytes"])
                elif msg.get("text") is not None:
                    try:
                        obj = json.loads(msg["text"])
                    except Exception:
                        self._event("error", "收到非 JSON 控制消息")
                        continue
                    await self._on_control(obj)
        except Exception as e:
            # Includes WebSocketDisconnect and send failures.
            if not self._closed and not isinstance(e, (ConnectionError, OSError)):
                self.last_error = "%s: %s" % (type(e).__name__, e)
        finally:
            await self.close()

    def _on_binary(self, data: bytes) -> None:
        if self.runtime is None:
            return
        if len(data) <= FRAME_HEADER.size:
            self._event("error", "空帧/帧头不完整")
            return
        try:
            ts, _seq = FRAME_HEADER.unpack(data[:FRAME_HEADER.size])
            jpeg = data[FRAME_HEADER.size:]
            self.runtime.push_jpeg(jpeg, ts=float(ts) if ts > 0 else None)
            self.stats["frames_received"] += 1
            self.stats["frame_bytes"] += len(jpeg)
        except Exception as e:
            self.last_error = "frame: %s: %s" % (type(e).__name__, e)

    async def _on_control(self, msg: dict[str, Any]) -> None:
        typ = str(msg.get("type") or "")
        if typ == "hello":
            if self.runtime is not None:
                await self._emit({"type": "error", "error": "hello already completed"})
                return
            self._read_options(msg)
            try:
                self._start_runtime()
            except Exception as e:
                self.last_error = "runtime: %s: %s" % (type(e).__name__, e)
                await self._emit({"type": "error", "error": self.last_error})
                return
            self._event("session", "WebSocket 会话就绪（帧只在有指令时送 LLM）")
            await self._emit({
                "type": "ready",
                "session_id": self.session_id,
                "protocol": PROTOCOL_VERSION,
                "config": self.config_payload(),
            })
            return
        if typ in ("task", "instruction"):
            self._start_task(str(msg.get("instruction") or msg.get("text") or "").strip())
            return
        if typ == "stop":
            self._stop_task("用户中止")
            return
        if typ == "action_result":
            fut = self._pending_future
            pa = self._pending_action or {}
            if (fut is not None and not fut.done()
                    and (not msg.get("action_id") or msg.get("action_id") == pa.get("action_id"))):
                fut.set_result(msg)
            return
        if typ == "client_error":
            self.last_error = str(msg.get("error") or "client error")[:500]
            if msg.get("fatal"):
                self._stop_task("客户端错误: " + self.last_error)
            else:
                self._event("error", self.last_error)
            return
        if typ == "ping":
            await self._emit({"type": "pong", "t": time.time()})
            return
        await self._emit({"type": "error", "error": "unknown message type: %s" % typ})

    # ------------------------------------------------------------------ task lifecycle
    def _start_task(self, instruction: str) -> None:
        if self.runtime is None:
            self._event("error", "会话尚未 hello，指令被忽略")
            return
        if not instruction:
            self._event("error", "空指令被忽略")
            return
        self.task_id += 1
        self.instruction = instruction[:2000]
        self.task_active = True
        self.instruction_started = time.time()
        self.steps = []
        self.epoch += 1
        self.last_action_ts = 0.0
        self.last_action_before = None
        self._step_history.clear()
        self._task_initial = None
        self._repeat_note = ""
        self._invalid_note = ""
        self._progress = ""
        self._plan = ""
        self._plan_criteria = []
        self._plan_ready = False
        self._audit_note = ""
        self._audit_rejections = 0
        self._await_fresh_after = 0.0
        self._invalid_streak = 0
        self._exec_failure_streak = 0
        self._stale_streak = 0
        self._event("task", "开始指令: " + self.instruction[:160], task_id=self.task_id)
        fut = self._pending_future
        if fut is not None and not fut.done():
            fut.set_result({"preempted": True})
        self._wake.set()

    def _stop_task(self, reason: str = "用户中止") -> None:
        self.task_active = False
        self.busy = False
        self.task_id += 1
        self.epoch += 1
        self._event("stopped", reason)
        fut = self._pending_future
        if fut is not None and not fut.done():
            fut.set_result({"preempted": True})
        self._wake.set()

    # ------------------------------------------------------------------ frames / staleness
    def _keyframes(self) -> list[Keyframe]:
        rt = self.runtime
        if rt is None:
            return []
        with rt._lock:
            return list(rt._keyframes)

    async def _wait_for_any_keyframe(self, tid: int, timeout: float = 3.0) -> Keyframe | None:
        deadline = time.time() + timeout
        while not self._closed and self.task_id == tid and time.time() < deadline:
            kfs = self._keyframes()
            if kfs:
                return kfs[-1]
            await asyncio.sleep(0.01)
        return None

    async def _wait_for_fresh_keyframe(self, tid: int, after_ts: float) -> Keyframe | None:
        want = float(after_ts) + self.fresh_grace_s
        deadline = time.time() + self.fresh_timeout_s
        while not self._closed and self.task_id == tid and time.time() < deadline:
            kfs = self._keyframes()
            if kfs and kfs[-1].ts > want:
                return kfs[-1]
            await asyncio.sleep(0.01)
        return None

    @staticmethod
    def _gray_thumb(k: Keyframe):
        """Small grayscale thumbnail for action-snapshot comparison."""
        cached = getattr(k, "_gray_thumb", None)
        if cached is not None:
            return cached
        if not k.jpeg:
            return None
        try:
            import cv2
            import numpy as np
            arr = cv2.imdecode(np.frombuffer(k.jpeg, np.uint8), cv2.IMREAD_GRAYSCALE)
            if arr is None:
                return None
            arr = cv2.resize(arr, (64, 36), interpolation=cv2.INTER_AREA).astype(
                np.float32) / 255.0
            setattr(k, "_gray_thumb", arr)
            return arr
        except Exception:
            return None

    def _post_delta_score(self, before: Keyframe | None, after: Keyframe) -> float | None:
        """Tile-difference score between the action snapshot and a later frame.

        Deliberately not based on ``after.reason``: the gate may have already
        encoded the repaint (with a ts before ``action_ts``), making the first
        frame after the action a keepalive even though the screen changed.
        """
        if before is None:
            return None
        a = self._gray_thumb(before)
        b = self._gray_thumb(after)
        if a is None or b is None or a.shape != b.shape:
            return None
        try:
            import numpy as np
            diff = np.abs(a - b)
            th, tw = diff.shape[0] // 6, diff.shape[1] // 8
            tiles = diff.reshape(6, th, 8, tw).mean(axis=(1, 3))
            return max(float(diff.mean()), float(tiles.max()))
        except Exception:
            return None

    def _did_action_change_screen(self, k: Keyframe) -> bool:
        score = self._post_delta_score(self.last_action_before, k)
        if score is not None:
            return score >= self.post_change_thresh
        # Old frames without JPEG: fall back to the gate's own label.
        return k.reason in ("change", "moderate")

    async def _wait_for_post_settle(self, tid: int, first: Keyframe) -> Keyframe:
        """Give a delayed UI repaint a chance before calling an action no-op.

        The gate's max_interval forces keepalive frames even when nothing
        changed.  Immediately after a click that can precede an async page
        update.  This short wait applies only when the new frame is keepalive
        and the previous action was a repeat; a change/moderate returns at
        once.  It is time-based, not sensitivity-based: if the page never
        changes, the caller still records a keepalive after the settle wait.
        """
        if self.post_settle_s <= 0:
            return first
        k = first
        deadline = time.monotonic() + self.post_settle_s
        while not self._closed and self.task_id == tid and time.monotonic() < deadline:
            await asyncio.sleep(0.01)
            kfs = self._keyframes()
            if kfs and kfs[-1].ts > k.ts:
                k = kfs[-1]
                if self._did_action_change_screen(k):
                    break
        return k

    def _is_stale(self, snapshot: Keyframe) -> bool:
        """True when the *current* screen materially differs from the action snapshot.

        Compare the two images directly instead of trusting a gate frame's
        reason/score: one reason compares against the gate's previous encoded
        frame, not against the frame the model actually saw.  Cumulative small
        changes while loading a page also become visible in this comparison.
        """
        kfs = self._keyframes()
        if not kfs or kfs[-1].ts <= snapshot.ts + 1e-6:
            return False
        delta = self._post_delta_score(snapshot, kfs[-1])
        if delta is not None:
            return delta >= self.stale_thresh
        # Old frames without JPEG: fall back to the gate label of each frame.
        for k in kfs:
            if k.ts <= snapshot.ts + 1e-6:
                continue
            if k.reason in ("change", "moderate") and k.score >= self.stale_thresh:
                return True
        return False

    # ------------------------------------------------------------------ context/model
    def _get_lowres(self, kf: Keyframe):
        key = id(kf)
        hit = self._low_cache.get(key)
        if hit is not None:
            return hit
        if not kf.jpeg:
            return None
        try:
            emb, grid, ms = self.encoder.encode_pil_bytes(kf.jpeg, self.history_tokens)
        except Exception:
            return None
        val = (emb, grid, len(emb), float(ms))
        self._low_cache[key] = val
        while len(self._low_cache) > 48:
            self._low_cache.pop(next(iter(self._low_cache)))
        return val

    def _select_context(self):
        """Return FrameSpecs (oldest first) + small metadata for one LLM step."""
        kfs = self._keyframes()
        if not kfs:
            return None
        latest = kfs[-1]
        hist: list[Keyframe] = []
        if self.history_frames > 0:
            def add_anchor(k: Keyframe | None) -> bool:
                if k is None or k.ts >= latest.ts - 1e-6:
                    return False
                if any(abs(k.ts - h.ts) < 1e-6 for h in hist):
                    return False
                if len(hist) >= self.history_frames:
                    return False
                hist.append(k)
                return True

            # The immediate pre-action state is the most useful comparison.
            # The first decision snapshot is the task's starting state and is
            # kept even for long tasks; raw recent animation frames used to
            # crowd both out because their span was only ~1.2 seconds.
            add_anchor(self.last_action_before)
            add_anchor(self._task_initial)
            left = self.history_frames - len(hist)
            if left > 0:
                candidates: list[Keyframe] = []
                for k in reversed(self._step_history):
                    if latest.ts - k.ts > self.history_span_s:
                        continue
                    if k.ts >= latest.ts - 1e-6:
                        continue
                    if any(abs(k.ts - h.ts) < 1e-6 for h in hist):
                        continue
                    if any(abs(k.ts - c.ts) < 1e-6 for c in candidates):
                        continue
                    candidates.append(k)  # newest first, then reverse below
                candidates.reverse()  # chronological for an even spread
                if len(candidates) > left:
                    # Spread the remaining slots across the recent window,
                    # biased toward the newest end (1/left .. 1.0).
                    n = len(candidates)
                    picked: list[int] = []
                    for i in range(left):
                        idx = int(round((i + 1) / float(left) * (n - 1)))
                        while idx in picked and idx > 0:
                            idx -= 1
                        picked.append(idx)
                    candidates = [candidates[i] for i in sorted(picked)]
                hist.extend(candidates)
            hist.sort(key=lambda k: k.ts)
        specs: list[FrameSpec] = []
        hist_tokens = 0
        for k in hist:
            low = self._get_lowres(k)
            if low is None:
                continue
            age = max(0.0, latest.ts - k.ts)
            if k is self.last_action_before:
                role = "动作前画面"
            elif k is self._task_initial:
                role = "任务起点"
            else:
                role = "历史步快照"
            specs.append(FrameSpec(
                ts=-age, emb=low[0], grid=low[1],
                label="%s t=-%.2fs 变化=%.2f" % (role, age, k.score),
            ))
            hist_tokens += int(low[2])
        specs.append(FrameSpec(
            ts=0.0, emb=latest.emb, grid=latest.grid,
            label="当前画面（最新，执行依据） t=0.00s 变化=%.2f" % latest.score,
        ))
        return specs, latest, {
            "history_sent": len(specs) - 1,
            "history_tokens": hist_tokens,
            "current_tokens": int(latest.tokens),
            "window_tokens": hist_tokens + int(latest.tokens),
        }

    def _question(self) -> str:
        lines = ["用户任务：" + self.instruction]
        if self._plan:
            lines.append("任务计划（开局制定，后续每步对照；若与当前画面冲突，以画面为准并更新计划）：")
            lines.append(self._plan)
            if self._plan_criteria:
                lines.append("完成标准：")
                lines.extend("- " + c for c in self._plan_criteria)
        if self._progress and self._progress != self._plan:
            lines.append("当前进度（你上一轮自己写的，先用当前画面核对）：")
            lines.append(self._progress)
        elif self._plan:
            lines.append("当前进度：尚未更新。只有出现可核验的子目标进展时，才用简短 progress 更新；"
                         "普通动作可省略，不要复述计划。")
        else:
            lines.append("当前任务进度：规划没有生成。请先用简短 progress 写目标数量和完成条件，"
                         "不要只写“继续”。")
        if self._repeat_note:
            lines.append("系统拦截：" + self._repeat_note)
        if self._invalid_note:
            lines.append(self._invalid_note)
        if self._audit_note:
            lines.append("系统验收：" + self._audit_note)
        recent = self.steps[-self.recent_steps:] if self.recent_steps else []
        if recent:
            lines.append("最近动作（越靠后越新）：")
            for st in recent:
                lines.append("- 第%d步：%s" % (st.get("step", 0), describe_action(st.get("action"))))
                if st.get("executed") is False:
                    lines.append("  结果：未执行（%s）" % st.get("error", "unknown"))
                elif st.get("executed") is True:
                    lines.append("  结果：已执行")
                    changed = st.get("post_changed")
                    if changed is None:
                        changed = st.get("post_reason") in ("change", "moderate")
                    if changed is False:
                        if str((st.get("action") or {}).get("action") or "") == "wait":
                            lines.append("  动作后画面仍无明显变化（等待后可继续观察）")
                        else:
                            lines.append("  动作后未检测到明显画面变化。不要原样重复这个动作；"
                                         "先确认目标是否真的在那里；如果拿不准，用滚动/返回/换控件或换策略，"
                                         "不要只挪几个像素再点同一块区域。")
                    elif changed is True:
                        delta = st.get("post_delta")
                        if delta is not None:
                            lines.append("  动作后画面有变化（前后差分=%s）。" % delta)
                        else:
                            lines.append("  动作后画面有变化（score=%s）。" % st.get("post_score"))
        lines.extend([
            "请依据最后一张[当前画面]决定下一步，只输出一个动作 JSON。",
            "如果已完成，输出 {\"action\":\"done\",\"summary\":\"...\",\"progress\":\"...\"}。",
        ])
        return "\n".join(lines)

    async def _generate_action(self, tid: int) -> dict[str, Any]:
        # Low-resolution history embeddings are computed only now.  Keep that
        # (and the blocking HTTP model call) off the WebSocket event loop so
        # frames/instructions continue to arrive while the model is thinking.
        gen_started = time.perf_counter()
        ctx = await asyncio.to_thread(self._select_context)
        select_s = round(time.perf_counter() - gen_started, 3)
        if ctx is None:
            return {"kind": "no_frames"}
        specs, snap, ctxmeta = ctx
        question = self._question()
        self.stats["prompt_calls"] += 1
        t0 = time.perf_counter()
        try:
            res = await asyncio.to_thread(
                ask_with_frames, question, specs,
                system_prompt=SESSION_SYSTEM, max_tokens=self.max_tokens,
                response_format=ACTION_RESPONSE_FORMAT, timeout=120.0,
            )
        except Exception as e:
            self.last_error = "model: %s: %s" % (type(e).__name__, e)
            return {"kind": "error", "error": self.last_error}
        latency = time.perf_counter() - t0
        if self.task_id != tid:
            return {"kind": "preempted"}
        self.stats["last_latency_s"] = round(latency, 3)
        self.stats["last_prompt_tokens"] = int(getattr(res, "prompt_tokens", 0) or 0)
        self.stats["last_multimodal_tokens"] = int(getattr(res, "multimodal_tokens", 0) or 0)
        self.stats["last_completion_tokens"] = int(getattr(res, "completion_tokens", 0) or 0)
        self.stats["last_history_frames"] = ctxmeta["history_sent"]
        self.stats["last_history_tokens"] = ctxmeta["history_tokens"]
        if self._is_stale(snap):
            return {"kind": "stale", "snap": snap, "latency": latency,
                    "answer": getattr(res, "answer", "")}
        action = parse_action(getattr(res, "answer", ""))
        if action is None:
            return {"kind": "invalid", "answer": getattr(res, "answer", ""),
                    "latency": latency, "snap": snap}
        return {
            "kind": "action", "action": action, "answer": getattr(res, "answer", ""),
            "latency": latency, "select_s": select_s, "snap": snap, "ctx": ctxmeta,
            "prompt_tokens": int(getattr(res, "prompt_tokens", 0) or 0),
            "multimodal_tokens": int(getattr(res, "multimodal_tokens", 0) or 0),
            "completion_tokens": int(getattr(res, "completion_tokens", 0) or 0),
        }

    async def _generate_plan(self, tid: int) -> None:
        """Make the plan once, before the first action.

        Progress made per action is intentionally free-form and optional in
        normal action responses.  This one-time call keeps the explicit
        requirements (especially counts like "5 articles") in every later
        action prompt without paying for it in the action loop.
        """
        if self._plan_ready:
            return
        self._plan_ready = True
        ctx = await asyncio.to_thread(self._select_context)
        if self.task_id != tid:
            return
        if ctx is None:
            self._event("error", "还没有当前画面，无法生成任务计划；先按用户原话执行")
            return
        specs, _snap, _ctxmeta = ctx
        self.stats["plan_calls"] = int(self.stats.get("plan_calls", 0)) + 1
        self.stats["prompt_calls"] += 1
        q = (
            "用户任务：" + self.instruction + "\n"
            "请先根据当前屏幕确定完成标准，再给出可执行计划。"
            "用户任务中明确的数量和对象必须出现在 criteria 中；"
            "数量任务必须把“全部完成”作为可核验条目，而不是用最终页面出现某个按钮代替。"
        )
        t0 = time.perf_counter()
        try:
            res = await asyncio.to_thread(
                ask_with_frames, q, specs, system_prompt=PLAN_SYSTEM,
                max_tokens=220, response_format=PLAN_RESPONSE_FORMAT, timeout=120.0,
            )
        except Exception as e:
            self._event("error", "任务规划调用失败：%s: %s" % (type(e).__name__, e))
            self.last_error = "plan: %s: %s" % (type(e).__name__, e)
            return
        if self.task_id != tid:
            return
        self.stats["last_plan_latency_s"] = round(time.perf_counter() - t0, 3)
        obj = parse_json_object(getattr(res, "answer", ""))
        if not isinstance(obj, dict):
            self._event("error", "任务规划返回无效 JSON；先按用户原话执行")
            return
        plan = str(obj.get("plan") or "").strip()
        raw_criteria = obj.get("criteria") or []
        if isinstance(raw_criteria, str):
            raw_criteria = [raw_criteria]
        criteria = []
        if isinstance(raw_criteria, list):
            for item in raw_criteria:
                text = str(item).strip()
                if text:
                    criteria.append(text[:240])
        criteria = criteria[:8]
        if not plan and not criteria:
            self._event("error", "任务规划没有返回内容；先按用户原话执行")
            return
        self._plan = plan[:800]
        self._plan_criteria = criteria
        display = self._plan
        if criteria:
            display += "\n完成标准：\n" + "\n".join("- " + c for c in criteria)
        self._event("plan", "任务计划：" + display[:900])

    async def _audit_completion(self, tid: int, summary: str,
                                proposed_progress: str) -> dict[str, Any] | None:
        """Strict second-opinion audit before accepting a model's ``done``.

        The normal action prompt is optimised for moving the agent forward.  It
        has repeatedly cut multi-item tasks short (one bookmarked article out of
        five).  Only the terminal decision pays for this extra call, so the
        per-action latency is unchanged.  Any uncertainty or absence of enough
        evidence means incomplete.
        """
        if self.task_id != tid:
            return None
        self.stats["completion_audits"] = int(self.stats.get("completion_audits", 0)) + 1
        trace = self.steps[-16:]
        lines = [
            "原始用户任务：" + self.instruction,
            "Agent 开局计划：" + (self._plan or "(无)"),
            "Agent 当前过程备忘：" + (proposed_progress or self._progress or "(无)"),
            "Agent 现在宣称完成：" + str(summary or "(无 summary)"),
            "最近 %d 步真实动作记录（越靠后越新）：" % len(trace),
        ]
        if self._plan_criteria:
            lines.insert(2, "开局验收条件：" + "；".join(self._plan_criteria))
        for st in trace:
            lines.append("- 第%s步：%s；%s" % (
                st.get("step", "?"), describe_action(st.get("action")),
                ("已执行" if st.get("executed") else
                 ("未执行：" + str(st.get("error") or "unknown") if st.get("executed") is False
                  else "状态未知"))))
            changed = st.get("post_changed")
            if changed is True:
                lines.append("  动作后画面有变化。")
            elif changed is False:
                lines.append("  动作后画面无明显变化。")
        lines.extend([
            "请严格验收：用户要求的每一件事、每一个对象、任务中明确的数量是否全部完成？",
            "不要接受“已完成”的自述；只有当前画面和上述动作记录确实支持全部完成才判 complete。",
            "如果只完成一部分、只打开但没有后续处理、数量不足、还需要操作、或证据不足，判 incomplete，"
            "并具体说明还缺什么。",
        ])
        ctx = await asyncio.to_thread(self._select_context)
        if self.task_id != tid:
            return None
        if ctx is None:
            return {"verdict": "incomplete", "reason": "当前没有可用画面，无法验收"}
        specs, _snap, _ctxmeta = ctx
        self.stats["prompt_calls"] += 1
        t0 = time.perf_counter()
        try:
            res = await asyncio.to_thread(
                ask_with_frames, "\n".join(lines), specs,
                system_prompt=COMPLETION_AUDIT_SYSTEM, max_tokens=160,
                response_format=AUDIT_RESPONSE_FORMAT, timeout=120.0,
            )
        except Exception as e:
            self.last_error = "audit: %s: %s" % (type(e).__name__, e)
            return {"verdict": "incomplete", "reason": "验收模型调用失败：" + self.last_error}
        latency = time.perf_counter() - t0
        if self.task_id != tid:
            return None
        self.stats["last_audit_latency_s"] = round(latency, 3)
        obj = parse_json_object(getattr(res, "answer", ""))
        if not isinstance(obj, dict) or obj.get("verdict") not in ("complete", "incomplete"):
            return {"verdict": "incomplete",
                    "reason": "验收输出无效：%s" % str(getattr(res, "answer", ""))[:200]}
        return {
            "verdict": str(obj.get("verdict")),
            "reason": str(obj.get("reason") or "").strip()[:500],
            "latency": round(latency, 3),
        }

    # ------------------------------------------------------------------ driver
    async def _drive_loop(self) -> None:
        while not self._closed:
            if not self.task_active:
                self._wake.clear()
                try:
                    await self._wake.wait()
                except asyncio.CancelledError:
                    raise
                continue
            tid = self.task_id
            try:
                await self._run_task(tid)
            except asyncio.CancelledError:
                raise
            except Exception as e:
                self.last_error = "driver: %s: %s" % (type(e).__name__, e)
                self._event("error", self.last_error)
                if self.task_id == tid:
                    self.task_active = False
                    self.busy = False

    async def _run_task(self, tid: int) -> None:
        self.busy = True
        stale = 0
        invalid = 0
        exec_fail = 0
        last_action_key = ""
        last_action_name = ""
        last_action_obj: dict[str, Any] | None = None
        no_change_streak = 0
        action_was_repeat = False
        repeat_blocked = 0
        try:
            while (not self._closed and self.task_id == tid and self.task_active):
                t_cycle = time.perf_counter()
                k = await self._wait_for_any_keyframe(tid)
                if self.task_id != tid:
                    return
                if k is None:
                    self._task_error(tid, "还没有收到关键帧（请检查画面是否在变化/是否发送了帧）")
                    return
                if self._await_fresh_after:
                    k = await self._wait_for_fresh_keyframe(tid, self._await_fresh_after)
                    if self.task_id != tid:
                        return
                    if k is None:
                        self._task_error(tid, "动作后 %.1fs 内没有新的关键帧（窗口可能被关闭/最小化/遮挡）"
                                         % self.fresh_timeout_s)
                        return
                    changed = self._did_action_change_screen(k)
                    delta = self._post_delta_score(self.last_action_before, k)
                    if (not changed and action_was_repeat
                            and last_action_name != "wait"):
                        k = await self._wait_for_post_settle(tid, k)
                        if self.task_id != tid:
                            return
                        changed = self._did_action_change_screen(k)
                        delta = self._post_delta_score(self.last_action_before, k)
                    self._await_fresh_after = 0.0
                    if self.steps:
                        prev = self.steps[-1]
                        prev["post_reason"] = k.reason
                        prev["post_score"] = round(float(k.score), 4)
                        prev["post_delta"] = None if delta is None else round(delta, 4)
                        prev["post_changed"] = bool(changed)
                        if changed:
                            no_change_streak = 0
                            repeat_blocked = 0
                        elif last_action_name == "wait":
                            pass
                        elif action_was_repeat:
                            no_change_streak += 1
                        else:
                            # The action just executed was a fresh gesture that
                            # produced no visible change.  Allow one alternative
                            # gesture, but do not let the model retry the same
                            # spot (or its immediate neighbour) indefinitely.
                            no_change_streak = 1

                if not self._plan_ready:
                    await self._generate_plan(tid)
                    if self.task_id != tid:
                        return
                t_wait_done = time.perf_counter()
                out = await self._generate_action(tid)
                t_gen_done = time.perf_counter()
                kind = out.get("kind")
                if kind == "preempted" or self.task_id != tid:
                    return
                if kind in ("error", "no_frames"):
                    invalid += 1
                    self._event("error", "模型调用失败: %s" % out.get("error", kind))
                    if invalid > 2:
                        self._task_error(tid, "模型连续调用失败")
                        return
                    await asyncio.sleep(0.2)
                    continue
                if kind == "stale":
                    self.stats["stale_drops"] += 1
                    stale += 1
                    # A material change appeared while the model was thinking,
                    # so a previous keepalive is not evidence of no progress.
                    no_change_streak = 0
                    repeat_blocked = 0
                    if stale <= self.max_stale_retries:
                        self._event("stale", "画面仍在变化，丢弃本次结果；等待后按最新画面重试")
                        await asyncio.sleep(0.20)
                        continue
                    self._task_error(tid, "画面持续变化，已丢弃过期动作；请稍后重新发送指令")
                    return
                if kind == "invalid":
                    self.stats["invalid_outputs"] += 1
                    invalid += 1
                    self._event("error", "模型没有返回合法动作 JSON: %s"
                                % str(out.get("answer") or "")[:240])
                    self._invalid_note = (
                        "系统提示：你上一次的输出不是合法动作 JSON（%s）。"
                        "请只输出一个纯 JSON 对象，所有键名都用双引号，不要输出 XML 标签或代码围栏。"
                        % str(out.get("answer") or "").replace("\n", " ")[:180]
                    )
                    if invalid > 2:
                        self._task_error(tid, "模型连续没有返回合法 JSON")
                        return
                    continue
                if kind != "action":
                    return

                # a fresh, non-stale action from here on
                stale = 0
                invalid = 0
                self._invalid_note = ""
                action = out["action"]
                snap = out["snap"]
                step_no = len(self.steps) + 1
                if action.get("action") == "done":
                    proposed_progress = str(action.get("progress") or "").strip()[:800]
                    summary = str(action.get("summary") or "已完成")
                    audit = await self._audit_completion(tid, summary, proposed_progress)
                    if self.task_id != tid or audit is None:
                        return
                    if audit.get("verdict") != "complete":
                        self.stats["done_rejections"] = int(
                            self.stats.get("done_rejections", 0)) + 1
                        self._audit_rejections += 1
                        reason = str(audit.get("reason") or "没有通过完成验收")
                        self._audit_note = (
                            "你刚才提交的 done 没有生效，验收未通过。"
                            "缺少/问题：" + reason +
                            " 请继续操作补齐。只有把用户要求的全部动作和数量都完成后才能再次 done；"
                            "不要只重复 done，也不要把部分完成说成完成。"
                        )
                        self._event("done_rejected",
                                    "完成验收未通过（%d/3）：%s"
                                    % (self._audit_rejections, reason))
                        if self._audit_rejections >= 3:
                            self._task_error(
                                tid, "Agent 连续 3 次宣布完成但未通过验收：%s" % reason)
                            return
                        await asyncio.sleep(0.15)
                        continue
                    if proposed_progress:
                        if not self._plan:
                            self._plan = proposed_progress
                        self._progress = proposed_progress
                    proposed_plan = str(action.get("plan") or "").strip()[:800]
                    if proposed_plan:
                        self._plan = proposed_plan
                    self._audit_note = ""
                    self._event("audit", "完成验收通过：" +
                                str(audit.get("reason") or ""))
                    self.steps.append({
                        "step": step_no, "task_id": tid,
                        "action": action, "action_id": uuid.uuid4().hex[:12],
                        "answer": out.get("answer", "")[:600],
                        "latency_s": round(float(out.get("latency", 0.0)), 3),
                        "prompt_tokens": out.get("prompt_tokens"),
                        "multimodal_tokens": out.get("multimodal_tokens"),
                        "completion_tokens": out.get("completion_tokens"),
                        "history_frames": out["ctx"].get("history_sent"),
                        "window_tokens": out["ctx"].get("window_tokens"),
                        "snapshot_ts": round(snap.ts, 3),
                        "audit_reason": str(audit.get("reason") or "")[:500],
                    })
                    self._event("done", summary)
                    self.task_active = False
                    self.busy = False
                    await self._emit({"type": "task_done", "task_id": tid,
                                      "summary": summary,
                                      "steps": len(self.steps)})
                    return

                action_id = uuid.uuid4().hex[:12]
                action_name = str(action.get("action") or "")
                action_key = action_signature(action)
                if action_name != "wait":
                    same_gesture = action_key == last_action_key
                    nearby = near_click(action, last_action_obj)
                    if (same_gesture or nearby) and no_change_streak >= 1:
                        repeat_blocked += 1
                        self.stats["repeat_blocks"] = int(self.stats.get("repeat_blocks", 0)) + 1
                        self._event("repeat_rejected",
                                    "重复/邻近动作未执行（%d/3）：%s"
                                    % (repeat_blocked, describe_action(action)),
                                    action_id=action_id)
                        what = ("与上一步完全相同" if same_gesture
                                else "与上一步几乎点在同一个区域")
                        self._repeat_note = (
                            "你刚才提出的 %s %s，且上一步执行后画面没有明显变化；"
                            "这次动作已被系统拦截、没有执行（不是任务完成）。"
                            "需要等页面加载就用 wait；否则请重新核对目标，换控件/动作或滚动/返回，"
                            "不要只挪几个像素再点同一区域。"
                            "不要再次提交同一个/相邻坐标的同一动作。"
                            % (describe_action(action), what)
                        )
                        if repeat_blocked >= 3:
                            self.stats["repeat_stops"] = int(self.stats.get("repeat_stops", 0)) + 1
                            self._event("repeat_stopped",
                                        "模型连续 3 次提交同一个/相邻的无效动作，已停止本轮任务")
                            self._task_error(tid, "模型连续 3 次提交同一个/相邻区域的无效动作，已停止本轮任务；"
                                                  "任务尚未完成，请重新发送指令或换个说法")
                            return
                        await asyncio.sleep(0.15)
                        continue
                    repeat_blocked = 0
                    self._repeat_note = ""
                    action_was_repeat = action_key == last_action_key
                    if not action_was_repeat:
                        no_change_streak = 0
                    last_action_key = action_key
                    last_action_name = action_name
                    last_action_obj = dict(action)
                else:
                    action_was_repeat = False
                    last_action_name = "wait"
                    self._repeat_note = ""
                proposed_progress = str(action.get("progress") or "").strip()[:800]
                if proposed_progress:
                    if not self._plan:
                        self._plan = proposed_progress
                    self._progress = proposed_progress
                proposed_plan = str(action.get("plan") or "").strip()[:800]
                if proposed_plan:
                    self._plan = proposed_plan
                rec = {
                    "step": step_no, "task_id": tid, "action_id": action_id,
                    "action": action, "answer": out.get("answer", "")[:600],
                    "latency_s": round(float(out.get("latency", 0.0)), 3),
                    "wait_s": round(t_wait_done - t_cycle, 3),
                    "gen_s": round(t_gen_done - t_wait_done, 3),
                    "select_s": out.get("select_s"),
                    "prompt_tokens": out.get("prompt_tokens"),
                    "multimodal_tokens": out.get("multimodal_tokens"),
                    "completion_tokens": out.get("completion_tokens"),
                    "history_frames": out["ctx"].get("history_sent"),
                    "window_tokens": out["ctx"].get("window_tokens"),
                    "snapshot_ts": round(snap.ts, 3),
                    "progress": proposed_progress,
                }
                self.steps.append(rec)
                self.stats["actions_sent"] += 1

                fut = asyncio.get_running_loop().create_future()
                self._pending_future = fut
                self._pending_action = {"action_id": action_id, "snapshot": snap,
                                        "step": rec, "task_id": tid}
                await self._emit({
                    "type": "action", "task_id": tid, "step": step_no,
                    "action_id": action_id, "action": action,
                    "snapshot_ts": snap.ts, "latency_s": rec["latency_s"],
                    "window_tokens": rec["window_tokens"],
                    "history_frames": rec["history_frames"],
                })
                try:
                    result = await asyncio.wait_for(fut, timeout=self.action_timeout_s)
                except asyncio.TimeoutError:
                    rec["executed"] = False
                    rec["error"] = "等待本地执行结果超时"
                    self._task_error(tid, "等待本地执行结果超时")
                    return
                finally:
                    self._pending_future = None
                    self._pending_action = None
                if self.task_id != tid or result.get("preempted"):
                    return
                rec["executed"] = bool(result.get("executed"))
                rec["error"] = str(result.get("error") or "")
                rec["action_ts"] = result.get("action_ts")
                if result.get("exec") is not None:
                    rec["exec"] = result.get("exec")
                    self.stats["actions_executed"] += int(bool(result.get("executed")))
                if result.get("executed"):
                    self._exec_failure_streak = 0
                    if snap is not None:
                        if self._task_initial is None:
                            self._task_initial = snap
                        self._step_history.append(snap)
                    self._last_action_before = snap
                    self.last_action_before = snap
                    self.last_action_ts = float(result.get("action_ts") or time.time())
                    self._await_fresh_after = self.last_action_ts
                    if self.runtime is not None:
                        # Even an unchanged screen must produce a post-action
                        # keyframe so the next decision sees an explicit
                        # action result, rather than waiting for the gate's
                        # keepalive interval to happen to fire.
                        self.runtime.request_keyframe(
                            self.last_action_ts + self.fresh_grace_s)
                    self.epoch += 1
                    self._event("action", "执行: %s" % describe_action(action),
                                action_id=action_id)
                else:
                    self.stats["action_failures"] += 1
                    exec_fail += 1
                    no_change_streak = 0
                    self._event("error", "本地未执行: %s"
                                % (result.get("error") or describe_action(action)))
                    if exec_fail >= 3:
                        self._task_error(tid, "连续 3 次动作没有执行成功")
                        return
                    await asyncio.sleep(0.1)
                rec["ack_s"] = round(time.perf_counter() - t_gen_done, 3)
                rec["cycle_s"] = round(time.perf_counter() - t_cycle, 3)
        finally:
            if self.task_id == tid:
                self.busy = False

    def _task_error(self, tid: int, text: str) -> None:
        if self.task_id != tid:
            return
        self.task_active = False
        self.busy = False
        self.last_error = text[:500]
        self._event("error", text)

    # ------------------------------------------------------------------ state
    def _compact_stream(self) -> dict[str, Any]:
        rt = self.runtime
        if rt is None:
            return {"ready": False}
        st = rt.state()
        kf = st.get("keyframe") or {}
        return {
            "ready": bool(st.get("running")),
            "capture": st.get("capture"),
            "keyframe": {k: kf.get(k) for k in (
                "encoded", "skipped", "change", "moderate", "keepalive", "fresh", "encode_fps",
                "encode_ms_ema", "encode_lag_ms_ema", "stored", "last",
                "tokens_last", "window_tokens")},
            "worker_errors": st.get("worker_errors"),
            "last_error": st.get("last_error"),
        }

    def snapshot_state(self) -> dict[str, Any]:
        kfs = self._keyframes()
        last = kfs[-1] if kfs else None
        return {
            "session_id": self.session_id,
            "protocol": PROTOCOL_VERSION,
            "config": self.config_payload(),
            "task": {
                "id": self.task_id,
                "instruction": self.instruction,
                "active": self.task_active,
                "busy": self.busy,
                "epoch": self.epoch,
                "last_action_ts": self.last_action_ts,
                "progress": self._progress,
                "plan": self._plan,
                "plan_criteria": self._plan_criteria,
                "audit_rejections": self._audit_rejections,
            },
            "stream": self._compact_stream(),
            "latest": last.to_dict() if last else None,
            "age_s": round(time.time() - last.ts, 3) if last else None,
            "ring_frames": len(kfs),
            "stats": dict(self.stats),
            "steps": self.steps[-20:],
            "events": list(self.events)[-60:],
            "last_error": self.last_error,
            "uptime_s": round(time.time() - self._server_started, 1),
        }

    async def _state_loop(self) -> None:
        try:
            while not self._closed:
                await self._emit({"type": "state", "state": self.snapshot_state()})
                await asyncio.sleep(0.4)
        except asyncio.CancelledError:
            pass

    async def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        self.task_active = False
        fut = self._pending_future
        if fut is not None and not fut.done():
            fut.set_result({"preempted": True})
        self._wake.set()
        for t in (self._state_task, self._driver):
            if t is not None and not t.done():
                t.cancel()
        await asyncio.gather(*(t for t in (self._state_task, self._driver) if t is not None),
                             return_exceptions=True)
        if self.runtime is not None:
            try:
                self.runtime.close()
            except Exception:
                pass
        self.ws = None


class SessionManager:
    """Maps WebSocket paths to isolated sessions for the FastAPI app."""

    def __init__(self, encoder_getter: Callable[[], Any], max_keep: int = 0) -> None:
        self.encoder_getter = encoder_getter
        self.sessions: dict[str, ActionSession] = {}

    async def run(self, ws: Any, session_id: str) -> None:
        old = self.sessions.pop(session_id, None)
        if old is not None:
            try:
                await old.close()
            except Exception:
                pass
        try:
            encoder = self.encoder_getter()
        except Exception as e:
            try:
                await ws.send_text(json.dumps({"type": "error",
                    "error": "encoder unavailable: %s: %s" % (type(e).__name__, e)}))
            finally:
                try:
                    await ws.close(code=1011)
                except Exception:
                    pass
            return
        sess = ActionSession(session_id, encoder)
        self.sessions[session_id] = sess
        try:
            await sess.run(ws)
        finally:
            if self.sessions.get(session_id) is sess:
                self.sessions.pop(session_id, None)

    def states(self) -> list[dict[str, Any]]:
        return [s.snapshot_state() for s in self.sessions.values()]
