"""Video source abstraction: RTSP/HTTP/RTMP via OpenCV+FFmpeg, local files,
and an in-process synthetic source for demos/tests.

Capture is decoupled from encoding: a reader thread grabs frames at a target
fps, keeps only the latest frame per stream, and signals the processing loop.
"""
from __future__ import annotations

import os
import threading
import time
from dataclasses import dataclass, field
from typing import Callable

import numpy as np

try:
    import cv2
except Exception:  # pragma: no cover
    cv2 = None


@dataclass
class Frame:
    ts: float  # epoch seconds when captured
    bgr: np.ndarray


class BaseSource:
    def open(self) -> None: ...
    def close(self) -> None: ...
    def read(self) -> Frame | None: ...


class PushSource(BaseSource):
    """Frames are pushed in over HTTP (POST /streams/{id}/frame) instead of
    being pulled from RTSP/OpenCV. Used for "always-on" screen/video streams
    coming from a remote desktop agent: the producer keeps POSTing JPEG frames
    at ~10 fps while the reader thread hands the newest one to the gate."""

    def __init__(self, wait_s: float = 5.0):
        self._cond = threading.Condition()
        self._frame = None
        self._seq = 0
        self._closed = False
        self._ts = 0.0
        self.wait_s = wait_s

    def open(self) -> None:
        pass

    def close(self) -> None:
        with self._cond:
            self._closed = True
            self._cond.notify_all()

    def push(self, bgr, ts: float | None = None) -> int:
        with self._cond:
            self._frame = bgr
            self._seq += 1
            # Callers that only have a JPEG (the legacy HTTP endpoints) do not
            # pass ``ts``; in that case stamp the frame when it reaches the
            # sidecar.  A WebSocket client can pass the *capture* timestamp so
            # freshness checks after an action are not fooled by a frame that
            # was already in flight when the action happened.
            self._ts = float(ts) if ts is not None else time.time()
            self._cond.notify_all()
            return self._seq

    def read(self) -> Frame | None:
        with self._cond:
            if self._frame is None and not self._closed:
                self._cond.wait(self.wait_s)
            if self._closed and self._frame is None:
                return None
            if self._frame is None:
                return None
            fr = self._frame
            ts = self._ts or time.time()
        return Frame(ts=ts, bgr=fr)


class OpenCVSource(BaseSource):
    """RTSP / RTMP / HTTP / file / device via cv2.VideoCapture.

    Low-latency settings: small internal buffer (CAP_PROP_BUFFERSIZE=1) and TCP
    transport for RTSP when the ffmpeg backend supports it.
    """

    def __init__(self, url: str, options: list[int] | None = None, open_timeout: float | None = None):
        if cv2 is None:
            raise RuntimeError("opencv (cv2) is not available")
        self.url = url
        self.options = options
        self.open_timeout = open_timeout
        self.cap = None

    def open(self) -> None:
        params: list[int] = []
        if self.url.lower().startswith("rtsp"):
            # prefer TCP (more reliable across networks); honour an explicit user override
            os.environ.setdefault("OPENCV_FFMPEG_CAPTURE_OPTIONS", "rtsp_transport;tcp")
            params += [cv2.CAP_PROP_OPEN_TIMEOUT_MSEC, int((self.open_timeout or 10.0) * 1000),
                       cv2.CAP_PROP_READ_TIMEOUT_MSEC, int((self.open_timeout or 10.0) * 1000)]
        if self.options:
            params += self.options
        try:
            self.cap = cv2.VideoCapture(self.url, cv2.CAP_FFMPEG, params) if params else cv2.VideoCapture(self.url)
        except TypeError:
            self.cap = cv2.VideoCapture(self.url)
        if not self.cap.isOpened():
            self.cap.release()
            self.cap = None
            raise RuntimeError(f"cannot open video source: {self.url}")
        try:
            self.cap.set(cv2.CAP_PROP_BUFFERSIZE, 1)
        except Exception:
            pass

    def read(self) -> Frame | None:
        if self.cap is None:
            return None
        ok, bgr = self.cap.read()
        if not ok or bgr is None:
            return None
        return Frame(ts=time.time(), bgr=bgr)

    def close(self) -> None:
        if self.cap is not None:
            try:
                self.cap.release()
            finally:
                self.cap = None


class SyntheticSource(BaseSource):
    """Generates a moving scene at a chosen fps (for demos / tests).

    Scene: blue background, a white box moving horizontally, a colored status
    dot that changes colour every ``color_switch_s`` seconds, and a text label.
    """

    def __init__(self, width: int = 640, height: int = 480, fps: float = 10.0, color_switch_s: float = 3.0,
                 warmup: float = 0.0):
        self.width = width
        self.height = height
        self.fps = fps
        self.color_switch_s = color_switch_s
        self.warmup = warmup
        self._t0 = time.time()
        self._next = time.time()
        self._idx = 0

    def open(self) -> None:
        self._t0 = time.time()
        self._next = self._t0

    def close(self) -> None:
        pass

    def read(self) -> Frame | None:
        if cv2 is None:
            return None
        now = time.time()
        if now < self._next:
            time.sleep(self._next - now)
        t = time.time() - self._t0
        if t < self.warmup:
            t = self.warmup + t
        self._next = max(self._next + 1.0 / max(self.fps, 0.1), time.time() - 0.5)
        self._idx += 1
        img = np.zeros((self.height, self.width, 3), np.uint8)
        img[:] = (120, 60, 20)
        # moving box
        x = int((self.width - 120) * (0.5 + 0.5 * np.sin(2 * np.pi * t / 6.0)))
        cv2.rectangle(img, (x, 180), (x + 120, 300), (250, 250, 250), -1)
        # color-changing circle
        colors = [(30, 30, 220), (30, 200, 30), (220, 140, 30), (200, 30, 200)]
        c = colors[int(t / max(self.color_switch_s, 0.1)) % len(colors)]
        cv2.circle(img, (self.width - 80, 70), 36, c, -1)
        cv2.putText(img, f"t={t:6.2f}s", (20, 40), cv2.FONT_HERSHEY_SIMPLEX, 0.9, (255, 255, 255), 2)
        return Frame(ts=time.time(), bgr=img)


class ReaderThread(threading.Thread):
    """Reads frames from a source at a target fps and hands the newest frame to
    ``on_frame``; keeps an FPS estimate and reconnects on failure."""

    def __init__(self, source_factory: Callable[[], BaseSource], target_fps: float = 10.0,
                 on_frame: Callable[[Frame], None] | None = None,
                 reconnect_s: float = 2.0,
                 stop_event: threading.Event | None = None):
        super().__init__(daemon=True)
        self.source_factory = source_factory
        self.target_fps = target_fps
        self.on_frame = on_frame
        self.reconnect_s = reconnect_s
        self.stop_event = stop_event or threading.Event()
        self._lock = threading.Lock()
        self.latest: Frame | None = None
        self.seq = 0
        self.read_fps = 0.0
        self.errors = 0
        self.connected = False

    def run(self) -> None:
        src: BaseSource | None = None
        last_t = 0.0
        ema = 0.0
        while not self.stop_event.is_set():
            try:
                if src is None:
                    src = self.source_factory()
                    src.open()
                    self.connected = True
                    last_t = time.time()
                    ema = 0.0
                f = src.read()
                if f is None:
                    raise RuntimeError("source read None")
                now = time.time()
                dt = now - last_t
                if dt > 0:
                    ema = 0.9 * ema + 0.1 * (1.0 / dt) if ema else 1.0 / dt
                last_t = now
                with self._lock:
                    self.latest = f
                    self.seq += 1
                    self.read_fps = ema
                if self.on_frame is not None:
                    self.on_frame(f)
                # pace for sources faster than target_fps
                period = 1.0 / max(self.target_fps, 0.1)
                sleep = period - (time.time() - now)
                if sleep > 0:
                    self.stop_event.wait(sleep)
            except Exception:
                self.errors += 1
                self.connected = False
                if src is not None:
                    try:
                        src.close()
                    except Exception:
                        pass
                    src = None
                self.stop_event.wait(self.reconnect_s)
        if src is not None:
            try:
                src.close()
            except Exception:
                pass

    def snapshot(self) -> Frame | None:
        with self._lock:
            return self.latest
