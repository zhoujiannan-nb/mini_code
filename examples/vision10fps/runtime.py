"""Per-stream runtime: capture at ~10 fps, gate keyframes, encode only changed
frames with the vision sidecar, keep a bounded keyframe ring + text event
timeline, and answer questions with a small, KV-bounded frame window.
"""
from __future__ import annotations

import io
import threading
import time
from collections import deque
from dataclasses import dataclass, field
from typing import Any

import numpy as np
import torch

from .encoder import VisionEncoder
from .keyframe import GateDecision, KeyframeGate
from .source import Frame, OpenCVSource, PushSource, ReaderThread, SyntheticSource
from .vllm_client import AskResult, FrameSpec, ask_with_frames, chat_text


@dataclass
class Keyframe:
    ts: float  # wall clock
    rel_t: float  # seconds since stream start
    emb: torch.Tensor
    grid: list[int]
    tokens: int
    score: float
    reason: str
    jpeg: bytes | None = None
    g_score: float = 0.0
    l_score: float = 0.0

    def to_dict(self, include_meta: bool = True) -> dict[str, Any]:
        d = {
            "ts": round(self.ts, 3),
            "rel_t": round(self.rel_t, 2),
            "grid": self.grid,
            "tokens": self.tokens,
            "score": round(self.score, 4),
            "g_score": round(self.g_score, 4),
            "l_score": round(self.l_score, 4),
            "reason": self.reason,
        }
        return d


@dataclass
class Event:
    ts: float
    rel_t: float
    kind: str  # "event" | "qa"
    text: str
    meta: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "ts": round(self.ts, 3),
            "rel_t": round(self.rel_t, 2),
            "kind": self.kind,
            "text": self.text,
            "meta": self.meta,
        }


def _encode_jpeg(bgr: np.ndarray, quality: int = 80) -> bytes | None:
    try:
        import cv2

        ok, buf = cv2.imencode(".jpg", bgr, [cv2.IMWRITE_JPEG_QUALITY, quality])
        return buf.tobytes() if ok else None
    except Exception:
        return None


class StreamRuntime:
    def __init__(
        self,
        stream_id: str,
        url: str | None = None,
        kind: str = "auto",
        name: str | None = None,
        target_fps: float = 10.0,
        frame_tokens: int = 64,
        window: int = 3,
        max_window_tokens: int = 512,
        window_span: float = 4.0,
        max_encode_fps: float = 3.0,
        static_thresh: float = 0.040,
        change_thresh: float = 0.120,
        max_interval: float = 5.0,
        narration_interval: float = 0.0,
        keep_keyframes: int = 64,
        record_events: bool = True,
        encoder: VisionEncoder | None = None,
    ) -> None:
        self.stream_id = stream_id
        self.url = url
        self.name = name or stream_id
        self.kind = self._resolve_kind(kind, url)
        self._push_src: PushSource | None = PushSource() if self.kind == "push" else None
        self.target_fps = float(target_fps)
        self.frame_tokens = int(frame_tokens) if frame_tokens else None
        self.window = int(window)
        self.max_window_tokens = int(max_window_tokens)
        self.window_span = float(window_span or 0.0)
        self.max_encode_fps = float(max_encode_fps)
        self.narration_interval = float(narration_interval or 0.0)
        self.keep_keyframes = int(keep_keyframes)
        self.record_events = bool(record_events)
        self.encoder = encoder

        self._gate = KeyframeGate(
            min_interval=max(1.0 / max(self.max_encode_fps, 0.1), 0.2),
            min_interval_change=max(1.0 / max(self.max_encode_fps, 0.1), 0.05),
            max_interval=max_interval,
            static_thresh=static_thresh,
            change_thresh=change_thresh,
        )
        self._lock = threading.RLock()
        self._keyframes: deque[Keyframe] = deque(maxlen=self.keep_keyframes)
        self._events: deque[Event] = deque(maxlen=500)
        self._latest_frame: Frame | None = None
        self._latest_jpeg: bytes | None = None
        self._latest_jpeg_ts = 0.0
        self._last_seq = 0
        self._start_ts: float | None = None
        self._new_frame = threading.Event()
        self._stop = threading.Event()
        self._reader: ReaderThread | None = None
        self._worker: threading.Thread | None = None
        self._narrator: threading.Thread | None = None
        self._encode_busy = False
        self._last_encode_t = -1e9
        self._last_narration_t = 0.0
        # A post-action frame is control-loop state, not an optional keyframe:
        # force the first capture after this capture timestamp into the ring
        # even when the pixels are identical to the previous frame.
        self._force_after_ts: float | None = None

        # metrics
        self.captured = 0
        self.encoded = 0
        self.skipped = 0
        self.keepalive = 0
        self.change_cnt = 0
        self.moderate_cnt = 0
        self.action_cnt = 0
        self.worker_errors = 0
        self.encode_ms_ema = 0.0
        self.encode_lag_ms_ema = 0.0
        self.encode_fps_ema = 0.0
        self.last_error: str | None = None
        self.started_at: float | None = None
        self._enc_times: deque[float] = deque()

    @staticmethod
    def _resolve_kind(kind: str, url: str | None) -> str:
        if kind and kind != "auto":
            return kind
        if kind == "push":
            return "push"
        if not url or url == "synthetic":
            return "synthetic"
        low = url.lower()
        if low.startswith(("rtsp://", "rtsps://")):
            return "rtsp"
        if low.startswith(("rtmp://", "rtmps://", "http://", "https://", "udp://", "tcp://")):
            return "stream"
        if low.startswith("/dev/video"):
            return "device"
        return "file"

    # ------------------------------------------------------------------ lifecycle
    def start(self) -> None:
        if self._reader is not None:
            return
        self._start_ts = time.time()
        self.started_at = self._start_ts
        self._stop.clear()

        def factory():
            if self.kind == "synthetic":
                return SyntheticSource(fps=self.target_fps, warmup=getattr(self, "warmup", 0.0))
            if self.kind == "push":
                return self._push_src
            return OpenCVSource(self.url)  # type: ignore[arg-type]

        self._reader = ReaderThread(
            factory,
            target_fps=self.target_fps,
            on_frame=self._on_frame,
            stop_event=self._stop,
        )
        self._reader.start()
        self._worker = threading.Thread(target=self._work, name=f"enc-{self.stream_id}", daemon=True)
        self._worker.start()
        if self.narration_interval > 0:
            self._narrator = threading.Thread(target=self._narrate_loop, name=f"narr-{self.stream_id}", daemon=True)
            self._narrator.start()

    def push_jpeg(self, data: bytes, ts: float | None = None) -> int:
        """Feed one JPEG frame into a push stream; returns the push sequence.

        ``ts`` is the capture time on the producer.  Omit it for the legacy
        HTTP endpoints and the arrival time is used instead.
        """
        if self._push_src is None:
            raise RuntimeError("stream is not a push stream")
        import cv2

        arr = np.frombuffer(data, dtype=np.uint8)
        bgr = cv2.imdecode(arr, cv2.IMREAD_COLOR)
        if bgr is None:
            raise ValueError("cannot decode jpeg frame")
        return self._push_src.push(bgr, ts=ts)

    def request_keyframe(self, after_ts: float | None = None) -> None:
        """Force the first frame captured after ``after_ts`` into the ring.

        The normal gate is deliberately change-driven.  That is useful while
        idle, but wrong immediately after an action: a click that produces no
        visual change still needs a post-action frame so the agent can close
        the control loop instead of waiting for the keepalive interval.
        """
        target = time.time() if after_ts is None else float(after_ts)
        with self._lock:
            kfs = self._keyframes
            if kfs and kfs[-1].ts > target:
                return
            if self._force_after_ts is None or target < self._force_after_ts:
                self._force_after_ts = target
            self._new_frame.set()

    def stop(self) -> None:
        self._stop.set()
        self._new_frame.set()
        if self._push_src is not None:
            self._push_src.close()

    def close(self) -> None:
        self.stop()
        if self._reader is not None:
            self._reader.join(timeout=3.0)
        if self._worker is not None:
            self._worker.join(timeout=3.0)
        if self._narrator is not None:
            self._narrator.join(timeout=3.0)

    # ------------------------------------------------------------------ capture
    def _on_frame(self, frame: Frame) -> None:
        self.captured += 1
        self._new_frame.set()

    def _work(self) -> None:
        # The encoder worker must never die silently: losing this thread looks
        # exactly like "action executed, then no fresh frames ever arrive".
        while not self._stop.is_set():
            try:
                self._work_loop()
            except Exception as e:
                self.worker_errors += 1
                self.last_error = "encoder worker: %s: %s" % (type(e).__name__, e)
                if self.worker_errors <= 3:
                    print("[runtime %s] %s" % (self.stream_id, self.last_error), flush=True)
                self._stop.wait(0.05)

    def _work_loop(self) -> None:
        last_seq = 0
        while not self._stop.is_set():
            self._new_frame.wait(0.05)
            self._new_frame.clear()
            if self._stop.is_set():
                break
            reader = self._reader
            if reader is None:
                continue
            seq = reader.seq
            if seq == last_seq:
                continue
            last_seq = seq
            fr = reader.snapshot()
            if fr is None:
                continue
            with self._lock:
                force_target = self._force_after_ts
            self._latest_frame = fr
            # throttled JPEG snapshot for the UI
            now = time.time()
            if now - self._latest_jpeg_ts >= 0.15:
                self._latest_jpeg = _encode_jpeg(fr.bgr, quality=78)
                self._latest_jpeg_ts = now
            try:
                small = KeyframeGate.thumb(fr.bgr)
            except Exception as e:
                self.last_error = f"thumb: {e}"
                continue
            decision = self._gate.observe(small, now)
            force_due = force_target is not None and fr.ts > force_target
            if not decision.encode and not force_due:
                self.skipped += 1
                continue
            # hard rate cap on encoding (KV / GPU protection)
            if now - self._last_encode_t < 1.0 / max(self.max_encode_fps, 0.1):
                self.skipped += 1
                continue
            if force_due:
                # The gate may have called this frame a skip/keepalive.  It is
                # nevertheless the first post-action observation and must be
                # encoded and retained.
                if not decision.encode:
                    decision = GateDecision(
                        True, getattr(decision, "score", 0.0), "fresh",
                        getattr(decision, "global_score", 0.0),
                        getattr(decision, "local_score", 0.0),
                    )
                self.action_cnt += 1
            self._gate.commit(small, now)
            self._last_encode_t = now
            if force_due:
                with self._lock:
                    self._force_after_ts = None
            self._encode_frame(fr, decision, now)

    def _encode_frame(self, fr: Frame, decision, now: float) -> None:
        from PIL import Image

        score = getattr(decision, "score", 0.0)
        reason = getattr(decision, "reason", "unknown")
        g_score = getattr(decision, "global_score", 0.0)
        l_score = getattr(decision, "local_score", 0.0)
        enc = self.encoder
        if enc is None:
            self.last_error = "encoder not attached"
            return
        rgb = fr.bgr[:, :, ::-1]  # BGR -> RGB for PIL
        pil = Image.fromarray(np.ascontiguousarray(rgb))
        t0 = time.perf_counter()
        try:
            emb, grid, enc_ms = enc.encode(pil, self.frame_tokens)
        except Exception as e:
            self.last_error = f"encode: {type(e).__name__}: {e}"
            return
        total_ms = (time.perf_counter() - t0) * 1000.0
        ntok = len(emb)
        kf = Keyframe(
            ts=fr.ts,
            rel_t=fr.ts - (self._start_ts or fr.ts),
            emb=emb,
            grid=grid,
            tokens=ntok,
            score=score,
            reason=reason,
            jpeg=_encode_jpeg(fr.bgr, quality=82),
            g_score=g_score,
            l_score=l_score,
        )
        with self._lock:
            self._keyframes.append(kf)
            self.encoded += 1
            if reason == "keepalive":
                self.keepalive += 1
            elif reason == "change":
                self.change_cnt += 1
            elif reason == "moderate":
                self.moderate_cnt += 1
            if self.encode_ms_ema == 0:
                self.encode_ms_ema = total_ms
            else:
                self.encode_ms_ema = 0.9 * self.encode_ms_ema + 0.1 * total_ms
        # encode fps estimate over last 5s
        self._enc_times.append(now)
        while self._enc_times and now - self._enc_times[0] > 5.0:
            self._enc_times.popleft()
        # capture -> encoded-keyframe latency (includes gate + preprocessing + ViT + JPEG)
        lag_ms = max(0.0, (time.time() - fr.ts) * 1000.0)
        self.encode_lag_ms_ema = lag_ms if self.encode_lag_ms_ema == 0 else 0.9 * self.encode_lag_ms_ema + 0.1 * lag_ms

    # ------------------------------------------------------------------ memory
    def _pick_frames(
        self,
        k: int | None = None,
        budget_tokens: int | None = None,
        span_s: float = 0.0,
    ) -> list[Keyframe]:
        """Pick the newest keyframe plus up to ``k-1`` earlier ones.

        * ``budget_tokens`` caps the total visual tokens sent to the LLM (KV control)
        * ``span_s > 0`` spreads the picks over the last ``span_s`` seconds
          (spacing = span_s / (k-1)) instead of taking adjacent keyframes, so a
          dynamic scene's time window is covered by only a few frames.
        """
        k = self.window if k is None else int(k)
        k = max(k, 1)
        budget = self.max_window_tokens if budget_tokens is None else int(budget_tokens)
        with self._lock:
            kfs = list(self._keyframes)
        if not kfs:
            return []
        out: list[Keyframe] = [kfs[-1]]
        used = kfs[-1].tokens
        gap = (float(span_s) / (k - 1)) if (span_s and span_s > 0 and k > 1) else 0.0
        last_t = kfs[-1].rel_t
        for kf in reversed(kfs[:-1]):
            if len(out) >= k:
                break
            if gap > 0 and last_t - kf.rel_t < gap:
                continue
            if used + kf.tokens > budget:
                break
            out.append(kf)
            used += kf.tokens
            last_t = kf.rel_t
        out.reverse()
        return out

    def add_event(self, kind: str, text: str, meta: dict[str, Any] | None = None) -> None:
        if not self.record_events:
            return
        now = time.time()
        ev = Event(ts=now, rel_t=now - (self._start_ts or now), kind=kind, text=text, meta=meta or {})
        with self._lock:
            self._events.append(ev)

    def timeline_text(self, max_items: int = 12, max_chars: int = 120) -> str:
        with self._lock:
            evs = list(self._events)[-max_items:]
        lines = []
        for e in evs:
            t = e.text.replace("\n", " ").strip()
            if len(t) > max_chars:
                t = t[:max_chars] + "…"
            lines.append(f"- t={e.rel_t:.1f}s [{e.kind}] {t}")
        return "\n".join(lines)

    # ------------------------------------------------------------------ Q&A
    def ask(
        self,
        question: str,
        k: int | None = None,
        max_tokens: int = 96,
        use_events: bool = True,
        budget_tokens: int | None = None,
        system_prompt: str | None = None,
        span_s: float | None = None,
    ) -> dict[str, Any]:
        frames = self._pick_frames(k, budget_tokens, self.window_span if span_s is None else span_s)
        if not frames:
            return {"error": "no keyframes yet (stream not ready)", "stream_id": self.stream_id}
        specs = [
            FrameSpec(
                ts=kf.rel_t,
                emb=kf.emb,
                grid=kf.grid,
                label=f"t={kf.rel_t:.2f}秒 变化={kf.score:.2f}",
            )
            for kf in frames
        ]
        timeline = self.timeline_text() if use_events else ""
        sys = system_prompt
        if sys is None:
            sys = (
                "你是实时视频理解助手。用户会给出直播视频按时间顺序抽取的若干关键帧（每帧前标注相对时间与画面变化分数），"
                "以及从更早视频中提取的事件时间线（可能为空）。请优先依据关键帧回答；若涉及更早内容可参考时间线；"
                "信息不足时请直言。回答务必简短。"
            )
        if timeline:
            question = f"事件时间线（更早内容）：\n{timeline}\n\n{question}"
        res: AskResult = ask_with_frames(question, specs, system_prompt=sys, max_tokens=max_tokens)
        out = {
            "stream_id": self.stream_id,
            "answer": res.answer,
            "latency_s": round(res.latency_s, 3),
            "prompt_tokens": res.prompt_tokens,
            "multimodal_tokens": res.multimodal_tokens,
            "cached_tokens": res.cached_tokens,
            "completion_tokens": res.completion_tokens,
            "frames": [
                {"rel_t": kf.rel_t, "score": round(kf.score, 3), "reason": kf.reason, "tokens": kf.tokens}
                for kf in frames
            ],
            "window_tokens": sum(kf.tokens for kf in frames),
        }
        self.add_event(
            "qa",
            f"Q: {question[:120]} → A: {res.answer[:200]}",
            {"latency_s": out["latency_s"], "multimodal_tokens": res.multimodal_tokens, "frames": len(frames)},
        )
        return out

    # ------------------------------------------------------------------ narration
    def _narrate_loop(self) -> None:
        while not self._stop.wait(self.narration_interval):
            try:
                with self._lock:
                    kfs = list(self._keyframes)
                if not kfs:
                    continue
                last = kfs[-1]
                if last.ts <= self._last_narration_t + self.narration_interval * 0.5:
                    continue
                frames = self._pick_frames(k=2)
                if not frames:
                    continue
                specs = [
                    FrameSpec(ts=kf.rel_t, emb=kf.emb, grid=kf.grid, label=f"t={kf.rel_t:.2f}秒")
                    for kf in frames
                ]
                res = ask_with_frames(
                    "请用一句简短中文（不超过30字）描述当前画面主要内容或发生的变化。",
                    specs,
                    system_prompt="你是视频监控观察员，只输出一句简短中文描述。",
                    max_tokens=48,
                )
                if res.answer:
                    self.add_event("event", res.answer, {"latency_s": round(res.latency_s, 3)})
                self._last_narration_t = last.ts
            except Exception as e:
                self.last_error = f"narrate: {type(e).__name__}: {e}"

    # ------------------------------------------------------------------ state
    def snapshot_jpeg(self) -> bytes | None:
        with self._lock:
            return self._latest_jpeg

    def keyframe_jpegs(self, n: int = 8) -> list[dict[str, Any]]:
        with self._lock:
            kfs = list(self._keyframes)[-n:]
        return [{"meta": kf.to_dict(), "jpeg": kf.jpeg} for kf in kfs]

    def state(self) -> dict[str, Any]:
        with self._lock:
            kfs = list(self._keyframes)
            evs = list(self._events)
        now = time.time()
        enc_fps = len([t for t in self._enc_times if now - t <= 5.0]) / 5.0
        reader = self._reader
        return {
            "stream_id": self.stream_id,
            "name": self.name,
            "kind": self.kind,
            "url": self.url,
            "running": bool(self._reader is not None and not self._stop.is_set()),
            "connected": bool(reader and reader.connected),
            "uptime_s": round(now - (self._start_ts or now), 1) if self._start_ts else 0,
            "config": {
                "target_fps": self.target_fps,
                "frame_tokens": self.frame_tokens,
                "window": self.window,
                "max_window_tokens": self.max_window_tokens,
                "window_span": self.window_span,
                "max_encode_fps": self.max_encode_fps,
                "narration_interval": self.narration_interval,
            },
            "capture": {
                "fps": round(reader.read_fps, 2) if reader else 0.0,
                "captured": self.captured,
                "read_errors": reader.errors if reader else 0,
            },
            "keyframe": {
                "encoded": self.encoded,
                "skipped": self.skipped,
                "change": self.change_cnt,
                "moderate": self.moderate_cnt,
                "keepalive": self.keepalive,
                "fresh": self.action_cnt,
                "encode_fps": round(enc_fps, 2),
                "encode_ms_ema": round(self.encode_ms_ema, 1),
                "encode_lag_ms_ema": round(self.encode_lag_ms_ema, 1),
                "stored": len(kfs),
                "last": kfs[-1].to_dict() if kfs else None,
                "recent": [k.to_dict() for k in kfs[-12:]],
                "tokens_last": kfs[-1].tokens if kfs else 0,
                "window_tokens": sum(k.tokens for k in self._pick_frames()),
            },
            "worker_errors": self.worker_errors,
            "events": [e.to_dict() for e in evs[-30:]],
            "last_error": self.last_error,
        }
