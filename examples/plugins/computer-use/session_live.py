"""Session-oriented screen control for the MiniCode Omni console.

The old ``LiveStream/LiveAgent`` pair pushes JPEGs over HTTP and makes one
blocking sidecar /ask call per step.  This module is the session version:

* local capture: one chosen window, or the whole virtual desktop
* transport: one WebSocket to the gpu8 sidecar, carrying JPEG frames plus JSON
  instructions/actions
* execution: the local process is the only thing that touches the mouse and
  keyboard.  For every action it uses the geometry of the snapshot the model
  actually saw, not whatever geometry the window happens to have by then.

The sidecar owns the keyframe ring, the gate, the LLM calls, stale-result
handling and task state.  This process is deliberately small: capture, send,
look up geometry, execute, report.
"""
from __future__ import annotations

import ctypes
import io
import json
import os
import struct
import threading
import time
import uuid
from collections import deque
from typing import Any, Callable

import win32gui
from PIL import ImageGrab

import ax_tree as AX
import engine as E
import input_background as BI
import live as L
import window_watch as WW

FRAME_HEADER = struct.Struct("!dI")


def _truthy(v: Any) -> bool:
    if isinstance(v, str):
        return v.strip().lower() in ("1", "true", "yes", "on")
    return bool(v)


def _screen_rect() -> list[int]:
    """Virtual desktop rectangle (all monitors), from decoded window metrics."""
    u = ctypes.windll.user32
    x = int(u.GetSystemMetrics(76))   # SM_XVIRTUALSCREEN
    y = int(u.GetSystemMetrics(77))   # SM_YVIRTUALSCREEN
    w = int(u.GetSystemMetrics(78))   # SM_CXVIRTUALSCREEN
    h = int(u.GetSystemMetrics(79))   # SM_CYVIRTUALSCREEN
    if w <= 0 or h <= 0:
        w = int(u.GetSystemMetrics(0))
        h = int(u.GetSystemMetrics(1))
        x = y = 0
    return [x, y, x + w, y + h]


def _printwindow_safe(hwnd: int) -> bool:
    """Whether PrintWindow is reliable for this window's DPI awareness mode.

    A DPI-unaware window on a 200% monitor has a physical GetWindowRect like
    1672x1198, but PrintWindow can put its 1x layout in only the top-left
    836x599 part of that bitmap.  The model then sees half-size coordinates
    and its clicks miss.  Per-monitor aware windows render correctly; for
    other awareness modes SessionStream grabs the real screen rectangle.
    """
    try:
        u = ctypes.windll.user32
        get_context = u.GetWindowDpiAwarenessContext
        get_context.argtypes = [ctypes.c_void_p]
        get_context.restype = ctypes.c_void_p
        ctx = get_context(ctypes.c_void_p(int(hwnd)))
        if not ctx:
            return True
        awareness = u.GetAwarenessFromDpiAwarenessContext
        awareness.argtypes = [ctypes.c_void_p]
        awareness.restype = ctypes.c_int
        return int(awareness(ctx)) == 2  # DPI_AWARENESS_PER_MONITOR_AWARE
    except Exception:
        # Older Windows without the API keeps the previous PrintWindow path.
        return True


def _visible_frame_rect(hwnd: int) -> list[int] | None:
    """DWM extended frame bounds: exactly the pixels Windows Graphics Capture returns.

    GetWindowRect includes the invisible resize border / shadow margin.  With a
    DPI-unaware Tk window at 200%, GetWindowRect was 1672x1438 while WGC was
    1644x1424 and anchored at the DWM bounds.  Using the larger rect for input
    mapping would offset every click.  DwmGetWindowAttribute(DWMWA_EXTENDED_FRAME_BOUNDS)
    returns the visible bounds in physical pixels (the engine process is DPI aware).
    """
    try:
        from ctypes import wintypes
        rc = wintypes.RECT()
        hr = ctypes.windll.dwmapi.DwmGetWindowAttribute(
            wintypes.HWND(int(hwnd)), wintypes.DWORD(9), ctypes.byref(rc), ctypes.sizeof(rc))
        if hr == 0 and rc.right - rc.left > 30 and rc.bottom - rc.top > 30:
            return [int(rc.left), int(rc.top), int(rc.right), int(rc.bottom)]
    except Exception:
        pass
    return None


class SessionStream:
    """Capture a window (or the whole desktop) at ~10 fps and call ``on_frame``."""

    def __init__(
        self,
        hwnd: int | None = None,
        screen: bool = False,
        fps: float = 10.0,
        max_side: int = 1080,
        jpeg_quality: int = 72,
        grid: bool = True,
        on_frame: Callable[[float, int, bytes], None] | None = None,
        on_fatal: Callable[[str], None] | None = None,
        input_mode: str = "background",
    ) -> None:
        self.hwnd = int(hwnd or 0)
        self.screen = bool(screen or self.hwnd == 0)
        self.fps = max(1.0, min(20.0, float(fps or 10.0)))
        self.max_side = max(320, min(2560, int(max_side or 1080)))
        self.jpeg_quality = max(35, min(95, int(jpeg_quality or 72)))
        self.grid = bool(grid)
        # Last action's virtual pointer/key badge, burned into subsequent
        # frames until the next action.  It is intentionally kept in the
        # stream state (not the app) and is clearly labelled VIRTUAL.
        self._action_overlay: dict[str, Any] | None = None
        self.on_frame = on_frame
        self.on_fatal = on_fatal
        # "background" posts window messages (no host pointer, no foreground).
        # "system_gated" is only selected after the user explicitly enables
        # system keyboard/mouse, and is always gated on a quiet input gap.
        # The whole-desktop target has no window to post to; choosing it is
        # itself the explicit opt-in, but the quiet gap still applies.
        self.input_mode = str(input_mode or "background")

        self._stop = threading.Event()
        self._new = threading.Event()
        self._lock = threading.RLock()
        self._thread: threading.Thread | None = None
        self._sender: threading.Thread | None = None
        self._jpeg: bytes | None = None
        self._ts = 0.0
        self._seq = 0
        self._last_sent_ts = 0.0
        # ~2 minutes at 15 fps: the main MiniCode model may think for a while
        # between seeing a screenshot and calling omni_act with its token.
        self.metas: deque[dict[str, Any]] = deque(maxlen=2000)
        self.win: dict[str, Any] | None = None
        self.rect_frame: list[int] | None = None
        self.frame_size: list[int] | None = None
        self.captured = 0
        self.pushed = 0
        self.cap_ms_ema = 0.0
        self.push_ms_ema = 0.0
        self.fps_ema = 0.0
        self.ready = False
        self.error = ""
        self.push_error = ""
        self._window_gone = False
        self.started_at = 0.0
        self.window_screen_grab = False
        self.capture_backend = ""
        self._wgc_img = None
        self._wgc_size = None
        self._wgc_ts = 0.0
        self._wgc_error = ""
        self._wgc_ctrl = None
        self._wgc_cap = None
        self._wgc_lock = threading.Lock()
        # Window state watcher (WinEvent hook): the capture loop sleeps on it
        # while nothing changes and wakes immediately when the window changes,
        # so the frame pushed to the model right after an action is fresh.
        self.watcher: WW.WindowStateWatcher | None = None
        self.watch_wakeups = 0
        self.watch_events = 0

    # -- lifecycle ----------------------------------------------------------
    def start(self) -> None:
        if self.screen:
            self.win = {"hwnd": 0, "title": "整个桌面（所有屏幕）", "proc": "screen",
                        "class": "Desktop", "rect": _screen_rect(),
                        "w": _screen_rect()[2] - _screen_rect()[0],
                        "h": _screen_rect()[3] - _screen_rect()[1]}
        else:
            win = E.find_window(hwnd=self.hwnd)
            if win is None:
                raise RuntimeError("目标窗口不存在、已最小化或不可见（hwnd=%s）" % self.hwnd)
            if win.get("minimized") or win32gui.IsIconic(self.hwnd):
                raise RuntimeError("WINDOW_MINIMIZED: 目标窗口已最小化；"
                                   "后台模式不会把它恢复到前台，请先手动恢复窗口")
            self.window_screen_grab = not _printwindow_safe(self.hwnd)
            self.win = win
        BI.activity().ensure_started()
        if not self.screen:
            self._start_wgc()
            try:
                # Events decide *when* to look next; frames still come from WGC.
                self.watcher = WW.WindowStateWatcher(
                    self.hwnd, poll_ms=35, settle_ms=80,
                    thumb_fn=lambda _hwnd: None)
                self.watcher.start()
            except Exception:
                self.watcher = None
        self.started_at = time.time()
        self._stop.clear()
        self._thread = threading.Thread(target=self._capture_loop, daemon=True,
                                         name="omni-session-capture")
        self._sender = threading.Thread(target=self._send_loop, daemon=True,
                                        name="omni-session-send")
        self._thread.start()
        self._sender.start()

    def stop(self) -> None:
        self._stop.set()
        self._new.set()
        w = self.watcher
        self.watcher = None
        if w is not None:
            try:
                w.stop()
            except Exception:
                pass
        for t in (self._thread, self._sender):
            if t is not None and t.is_alive() and t is not threading.current_thread():
                t.join(timeout=1.0)
        ctrl = self._wgc_ctrl
        self._wgc_ctrl = None
        if ctrl is not None:
            try:
                ctrl.stop()
                ctrl.wait()
            except Exception:
                pass

    def _start_wgc(self) -> None:
        """Start Windows Graphics Capture for occluded windows, when available."""
        try:
            from windows_capture import WindowsCapture
        except Exception as e:
            self._wgc_error = "windows-capture unavailable: %s" % e
            return
        try:
            cap = WindowsCapture(window_hwnd=int(self.hwnd), cursor_capture=False,
                                 draw_border=False,
                                 minimum_update_interval=max(10, int(1000 / self.fps)))

            @cap.event
            def on_frame_arrived(frame, capture_control):
                try:
                    arr = frame.frame_buffer
                    if getattr(arr, "shape", None) is not None and len(arr.shape) == 3 and arr.shape[2] == 4:
                        im = E.Image.frombuffer("RGB", (int(frame.width), int(frame.height)),
                                                arr.tobytes(), "raw", "BGRX", 0, 1).copy()
                    else:
                        im = E.Image.fromarray(arr).convert("RGB")
                    with self._wgc_lock:
                        self._wgc_img = im
                        self._wgc_size = [int(frame.width), int(frame.height)]
                        self._wgc_ts = time.time()
                        self._wgc_error = ""
                except Exception as e:
                    self._wgc_error = "%s: %s" % (type(e).__name__, e)

            @cap.event
            def on_closed():
                self._wgc_error = "WINDOW_CLOSED: WGC capture session closed"

            self._wgc_cap = cap
            self._wgc_ctrl = cap.start_free_threaded()
        except Exception as e:
            self._wgc_error = "%s: %s" % (type(e).__name__, e)
            self._wgc_cap = None
            self._wgc_ctrl = None

    # -- capture ------------------------------------------------------------
    def _grab_window(self):
        hwnd = self.hwnd
        if win32gui.IsIconic(hwnd):
            self.error = "WINDOW_MINIMIZED: 窗口已最小化，不抓图也不自动恢复"
            return None
        try:
            l, t, r, b = [int(v) for v in win32gui.GetWindowRect(hwnd)]
        except Exception:
            return None
        w, h = r - l, b - t
        if w < 80 or h < 80:
            return None
        backend = "printwindow"
        with self._wgc_lock:
            wgc_im = self._wgc_img.copy() if self._wgc_img is not None else None
            wgc_age = time.time() - self._wgc_ts if self._wgc_ts else 1e9
        # WGC returns the DWM visible frame, which is smaller than
        # GetWindowRect by the invisible border/shadow margin.  Keep the
        # screenshot's true screen rectangle with the frame.
        wgc_rect = _visible_frame_rect(hwnd) or [l, t, r, b]
        wgc_w, wgc_h = wgc_rect[2] - wgc_rect[0], wgc_rect[3] - wgc_rect[1]
        # WGC captures a covered window's own surface, without touching the
        # foreground.  A frame older than 1.5 s is not a live observation.
        if wgc_im is not None and wgc_age < 1.5 and wgc_im.size == (wgc_w, wgc_h):
            im = wgc_im
            backend = "wgc"
            frame_rect = [int(v) for v in wgc_rect]
        else:
            im = E._print_window_bitmap(hwnd, w, h)
            if im is None or E._is_blank(im) or self.window_screen_grab:
                im = None
            frame_rect = [l, t, r, b]
        if im is None:
            return None
        self.capture_backend = backend
        try:
            title = win32gui.GetWindowText(hwnd)
            with self._lock:
                if self.win is not None:
                    self.win["title"] = title
                    self.win["rect"] = frame_rect
                    self.win["w"], self.win["h"] = frame_rect[2] - frame_rect[0], frame_rect[3] - frame_rect[1]
        except Exception:
            pass
        return im, frame_rect

    def _grab_screen(self):
        rect = _screen_rect()
        try:
            l, t, r, b = rect
            im = ImageGrab.grab(bbox=(l, t, r, b), all_screens=True)
        except Exception:
            return None
        self.capture_backend = "screen-grab"
        with self._lock:
            if self.win is not None:
                self.win["rect"] = rect
                self.win["w"], self.win["h"] = r - l, b - t
        return im, rect

    def _encode(self, im, rect):
        sw, sh = im.size
        if sw < 2 or sh < 2:
            return None
        scale = min(1.0, float(self.max_side) / float(max(sw, sh)))
        fw = max(64, int(round(sw * scale)))
        fh = max(64, int(round(sh * scale)))
        if (fw, fh) != (sw, sh):
            im = im.resize((fw, fh), E.Image.BILINEAR)
        if self.grid:
            im = L.draw_reference_grid(im.convert("RGB"))
        else:
            im = im.convert("RGB")
        with self._lock:
            overlay = dict(self._action_overlay) if self._action_overlay else None
        if overlay is not None:
            im = L.draw_action_overlay(im, overlay.get("action") or {},
                                       bool(overlay.get("executed", True)))
        buf = io.BytesIO()
        im.save(buf, format="JPEG", quality=self.jpeg_quality)
        return buf.getvalue(), [fw, fh], list(rect)

    def _capture_loop(self) -> None:
        period = 1.0 / self.fps
        next_t = time.time()
        misses = 0
        while not self._stop.is_set():
            t0 = time.time()
            im, rect = (self._grab_screen() if self.screen else self._grab_window()) or (None, None)
            enc = self._encode(im, rect) if im is not None else None
            if enc is not None:
                jpg, fs, rect_frame = enc
                misses = 0
                with self._lock:
                    self._jpeg = jpg
                    self._ts = t0
                    self._seq += 1
                    self._set_geometry_locked(fs, rect_frame, t0, self._seq)
                    self.captured += 1
                    self.ready = True
                    self.error = ""
                self._new.set()
                cap_ms = (time.time() - t0) * 1000.0
                self.cap_ms_ema = (cap_ms if self.cap_ms_ema == 0
                                   else 0.9 * self.cap_ms_ema + 0.1 * cap_ms)
                self.fps_ema = 0.9 * self.fps_ema + 0.1 * self.fps
            else:
                misses += 1
                self.error = "截屏失败（窗口已隐藏/最小化，或桌面不可见）"
                with self._lock:
                    self.ready = False
                if misses >= 8:
                    gone = True
                    if not self.screen:
                        try:
                            gone = not (win32gui.IsWindow(self.hwnd)
                                        and win32gui.IsWindowVisible(self.hwnd))
                        except Exception:
                            gone = True
                    if gone:
                        self._window_gone = True
                        self.error = "目标窗口已关闭，会话停止"
                        self._stop.set()
                        if self.on_fatal:
                            try:
                                self.on_fatal(self.error)
                            except Exception:
                                pass
                        break
            next_t += period
            delay = next_t - time.time()
            if delay < -period:
                next_t = time.time()
                delay = 0.0
            if delay > 0:
                if self._wait_next(delay):
                    # A window event woke us early: the frame grabbed above is
                    # already the fresh one, so schedule the next tick cleanly.
                    next_t = time.time()
                    with self._lock:
                        self.watch_wakeups += 1

    def _wait_next(self, delay: float) -> bool:
        """Sleep until the next capture tick or a WinEvent on the target window.

        Returns True when woken early by a matching window-state event.
        """
        w = self.watcher
        if w is None or not getattr(w, "hook_ok", False):
            self._stop.wait(delay)
            return False
        t0 = time.time()
        if w.wait_signal(delay):
            return True
        left = delay - (time.time() - t0)
        if left > 0:
            self._stop.wait(left)
        return False

    def _set_geometry_locked(self, fs, rect_frame, t0, seq) -> None:
        self.frame_size = list(fs)
        self.rect_frame = list(rect_frame)
        self.metas.append({
            "ts": t0, "seq": seq, "frame": list(fs),
            "rect": list(rect_frame), "hwnd": int(self.hwnd or 0),
            "screen": bool(self.screen),
            # WGC uses the DWM visible frame; PrintWindow uses GetWindowRect.
            # Keep which geometry space this exact snapshot came from so a
            # later action does not compare it with the other space.
            "backend": str(self.capture_backend or ""),
        })

    def _send_loop(self) -> None:
        period = 1.0 / self.fps
        while not self._stop.is_set():
            self._new.wait(0.2)
            self._new.clear()
            with self._lock:
                jpg = self._jpeg
                ts = self._ts
                seq = self._seq
            if not jpg or ts <= self._last_sent_ts:
                continue
            delay = self._last_sent_ts + period - time.time()
            if delay > 0:
                self._stop.wait(delay)
                with self._lock:
                    jpg, ts, seq = self._jpeg, self._ts, self._seq
                if not jpg or ts <= self._last_sent_ts:
                    continue
            if self.on_frame is None:
                continue
            try:
                t0 = time.time()
                self.on_frame(ts, seq, jpg)
                dt = (time.time() - t0) * 1000.0
                self.push_ms_ema = (dt if self.push_ms_ema == 0
                                     else 0.9 * self.push_ms_ema + 0.1 * dt)
                self.pushed += 1
                self._last_sent_ts = ts
                self.push_error = ""
            except Exception as e:
                self.push_error = "%s: %s" % (type(e).__name__, e)
                self._stop.wait(0.25)

    # -- helpers ------------------------------------------------------------
    def lookup_meta(self, ts: float) -> dict[str, Any] | None:
        with self._lock:
            for m in reversed(self.metas):
                if abs(float(m["ts"]) - float(ts)) < 0.0005:
                    return dict(m)
        return None

    def latest_meta(self) -> dict[str, Any] | None:
        with self._lock:
            return dict(self.metas[-1]) if self.metas else None

    def current_window(self):
        with self._lock:
            return dict(self.win) if self.win else None

    def current_jpeg(self) -> bytes | None:
        with self._lock:
            return self._jpeg

    def set_action_overlay(self, action: dict[str, Any], executed: bool = True) -> None:
        """Remember the last action for a visible VIRTUAL pointer/key badge.

        The next captured frame is re-rendered with this overlay; old frames
        and their metadata keep the exact pixels the model saw.  Replacing the
        dict is atomic under the lock, and an invalid action can never break
        the capture loop because draw_action_overlay catches its own errors.
        """
        at = time.time()
        with self._lock:
            self._action_overlay = {
                "action": dict(action or {}), "executed": bool(executed), "at": at,
            }

    def frame_with_meta(self):
        """The JPEG bytes and the exact geometry observation that produced them."""
        with self._lock:
            return self._jpeg, self._ts, self._seq

    def state(self) -> dict[str, Any]:
        with self._lock:
            ts = self._ts
            fs = self.frame_size
            win = dict(self.win) if self.win else None
            jt = ts
            err = self.error
            perr = self.push_error
        out = {
            "ready": bool(self.ready),
            "screen": bool(self.screen),
            "window": win,
            "frame": fs,
            "snapshot_ts": ts,
            "snapshot_seq": self._seq,
            "fps": round(min(self.fps_ema, self.fps), 2) if self.fps_ema else 0.0,
            "captured": self.captured,
            "pushed": self.pushed,
            "cap_ms": round(self.cap_ms_ema, 1),
            "push_ms": round(self.push_ms_ema, 1),
            "frame_age_s": round(time.time() - jt, 3) if jt else None,
            "grid": self.grid,
            "action_overlay": dict(self._action_overlay) if self._action_overlay else None,
            "capture_backend": self.capture_backend,
            "input_mode": self.input_mode,
            "allow_system_input": self.input_mode == "system_gated",
            "wgc": {"available": self._wgc_ctrl is not None,
                    "error": self._wgc_error,
                    "size": self._wgc_size,
                    "frame_age_s": round(time.time() - self._wgc_ts, 3) if self._wgc_ts else None},
            "window_gone": self._window_gone,
            "error": err,
            "push_error": perr,
            "meta_frames": len(self.metas),
        }
        w = self.watcher
        if w is not None:
            try:
                ws = w.stats()
                out["watch"] = {
                    "hook_ok": bool(ws.get("hook_ok")),
                    "events": int(ws.get("events") or 0),
                    "event_kinds": ws.get("event_kinds") or {},
                    "wakeups": int(self.watch_wakeups),
                    "drives_capture": True,
                }
            except Exception:
                out["watch"] = {"hook_ok": False, "events": 0, "wakeups": int(self.watch_wakeups)}
        else:
            out["watch"] = None
        return out


class SessionClient:
    """Small sync WebSocket client with a reader thread."""

    def __init__(self, ws_url: str, on_message: Callable[[dict], None],
                 on_disconnect: Callable[[str], None] | None = None,
                 on_reader_error: Callable[[str], None] | None = None) -> None:
        self.ws_url = ws_url
        self.on_message = on_message
        self.on_disconnect = on_disconnect
        self.on_reader_error = on_reader_error
        self.ws: Any = None
        self.connected = False
        self.error = ""
        self._stop = threading.Event()
        self._send_lock = threading.Lock()
        self._thread: threading.Thread | None = None

    def connect(self, timeout: float = 8.0) -> None:
        from websockets.sync.client import connect as ws_connect
        self.ws = ws_connect(
            self.ws_url,
            open_timeout=timeout,
            close_timeout=2,
            max_size=8 * 1024 * 1024,
            ping_interval=20,
            ping_timeout=20,
        )
        self.connected = True
        self.error = ""
        self._stop.clear()
        self._thread = threading.Thread(target=self._reader_loop, daemon=True,
                                        name="omni-session-ws-reader")
        self._thread.start()

    def _reader_loop(self) -> None:
        try:
            while not self._stop.is_set():
                try:
                    raw = self.ws.recv(timeout=0.5)
                except TimeoutError:
                    continue
                if isinstance(raw, bytes):
                    continue
                try:
                    obj = json.loads(raw)
                except Exception:
                    continue
                try:
                    self.on_message(obj)
                except Exception as e:
                    if self.on_reader_error:
                        self.on_reader_error("message handler: %s: %s" % (type(e).__name__, e))
        except Exception as e:
            if not self._stop.is_set():
                self.error = "%s: %s" % (type(e).__name__, e)
        finally:
            self.connected = False
            if self.on_disconnect and not self._stop.is_set():
                try:
                    self.on_disconnect(self.error or "连接已关闭")
                except Exception:
                    pass

    def send_json(self, obj: dict[str, Any]) -> None:
        if not self.connected or self.ws is None:
            raise RuntimeError(self.error or "WebSocket 未连接")
        text = json.dumps(obj, ensure_ascii=False, separators=(",", ":"))
        with self._send_lock:
            self.ws.send(text)

    def send_frame(self, ts: float, seq: int, jpeg: bytes) -> None:
        if not self.connected or self.ws is None:
            raise RuntimeError(self.error or "WebSocket 未连接")
        payload = FRAME_HEADER.pack(float(ts), int(seq) & 0xFFFFFFFF) + jpeg
        with self._send_lock:
            self.ws.send(payload)

    def close(self) -> None:
        self._stop.set()
        ws, self.ws = self.ws, None
        self.connected = False
        if ws is not None:
            try:
                ws.close()
            except Exception:
                pass
        t = self._thread
        if t is not None and t.is_alive() and t is not threading.current_thread():
            t.join(timeout=1.0)


class _AxUnavailable(Exception):
    """Local session cannot serve an accessibility-tree request."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(message)
        self.code = code
        self.message = message

    def payload(self) -> dict[str, Any]:
        out: dict[str, Any] = {"ok": False, "error": self.message}
        # Keep the existing public shape for session-level errors; structured
        # codes are reserved for snapshot/element conditions the model can fix.
        if self.code in ("WINDOW_CHANGED", "WINDOW_MINIMIZED", "NO_TREE_SNAPSHOT"):
            out["error_code"] = self.code
        return out


class SessionService:
    """The local half of an Omni control session, exposed as /live/session/*."""

    def __init__(self) -> None:
        self.lock = threading.RLock()
        self.stream: SessionStream | None = None
        self.client: SessionClient | None = None
        self.session_id = ""
        self.remote_state: dict[str, Any] = {}
        self.remote_ts = 0.0
        self.last_error = ""
        self.disconnected = ""
        self.started_at = 0.0
        self.events: deque[dict[str, Any]] = deque(maxlen=160)
        self._event_seq = 0
        self._last_action: dict[str, Any] = {}
        self._last_state_received = 0.0
        self._ws_url = ""
        # Last accessibility-tree snapshot (plain data only: paths/runtime ids,
        # never live UIA COM objects).  Cleared whenever the window changes,
        # the session stops, or a screenshot action is executed.
        self._ax_snapshot: dict[str, Any] | None = None

    def _event(self, kind: str, text: str, **extra: Any) -> None:
        self._event_seq += 1
        ev = {"seq": self._event_seq, "ts": round(time.time(), 3),
              "kind": kind, "text": text}
        ev.update(extra)
        self.events.append(ev)

    @staticmethod
    def _ws_base() -> str:
        explicit = os.environ.get("OMNI_SIDECAR_WS", "").strip()
        if explicit:
            return explicit.rstrip("/")
        base = (os.environ.get("OMNI_SIDECAR") or L.SIDECAR_DEFAULT).rstrip("/")
        if base.startswith("https://"):
            return "wss://" + base[len("https://"):]
        if base.startswith("http://"):
            return "ws://" + base[len("http://"):]
        return base

    # -- control ------------------------------------------------------------
    def start(self, body: dict[str, Any]) -> dict[str, Any]:
        raw_hwnd = body.get("hwnd")
        target_kind = str(body.get("target") or "").strip().lower()
        browser = (body.get("browser") is True
                   or target_kind in ("browser", "isolated_browser")
                   or str(raw_hwnd).lower() in ("browser", "isolated", "virtual"))
        screen = bool(body.get("screen")) or str(raw_hwnd).lower() in ("screen", "desktop", "0", "")
        allow_system_input = body.get("allow_system_input") is True
        hwnd = raw_hwnd
        if browser:
            screen = False
            hwnd = 0
            allow_system_input = False
        elif not screen:
            try:
                hwnd = int(hwnd)
            except Exception:
                return {"ok": False, "error": "hwnd 无效"}
        with self.lock:
            self._stop_locked()
            sid = "omni-" + uuid.uuid4().hex[:10]
            self.session_id = sid
            self.remote_state = {}
            self.remote_ts = 0.0
            self.started_at = time.time()
            self.last_error = ""
            self.disconnected = ""
            self._last_action = {}
            self.events.clear()
            self._event_seq = 0
            ws_url = self._ws_base() + "/ws/sessions/" + sid
            self._ws_url = ws_url
            client = SessionClient(ws_url, self._on_message,
                                   on_disconnect=self._on_disconnect,
                                   on_reader_error=lambda x: self._event("error", x))
            stream = None
            try:
                if browser:
                    from browser_live import BrowserStream, ensure_browser
                    # A dedicated Chrome process/profile, loopback CDP only.
                    # ensure_browser() returns quickly when it is already up;
                    # stopping an Omni session later leaves the window alive.
                    hb = body.get("browser_headless")
                    headless = bool(hb) if hb is not None else None
                    info = ensure_browser(headless=headless)
                    stream = BrowserStream(
                        url=str(body.get("browser_url") or body.get("url") or ""),
                        fps=float(body.get("fps") or 15.0),
                        max_side=int(body.get("max_side") or 1080),
                        jpeg_quality=int(body.get("jpeg_quality") or 72),
                        grid=body.get("grid", True) is not False,
                        on_frame=None,
                        on_fatal=lambda x: self._on_stream_fatal(x),
                        cdp_port=int(info.get("port") or 0) or None,
                        headless=(headless if headless is not None else bool(info.get("headless"))),
                    )
                else:
                    window_input_mode = ("system_gated" if (screen or allow_system_input)
                                         else "background")
                    stream = SessionStream(
                        hwnd=None if screen else hwnd, screen=screen,
                        fps=float(body.get("fps") or 15.0),
                        max_side=int(body.get("max_side") or 1080),
                        jpeg_quality=int(body.get("jpeg_quality") or 72),
                        grid=body.get("grid", True) is not False,
                        on_frame=None,
                        on_fatal=lambda x: self._on_stream_fatal(x),
                        input_mode=window_input_mode,
                    )
                client.connect(timeout=8.0)
                opts = {
                    "frame_tokens": int(body.get("frame_tokens") or 448),
                    "history_frames": int(body.get("history_frames", 4)),
                    "history_tokens": int(body.get("history_tokens") or 64),
                    "history_span_s": float(body.get("history_span_s", 30.0)),
                    "max_tokens": int(body.get("max_tokens") or 64),
                    "recent_steps": int(body.get("recent_steps", 4)),
                    "post_settle_s": float(body.get("post_settle_s", 0.2)),
                    "post_change_thresh": float(body.get("post_change_thresh", 0.012)),
                }
                target_payload = ({"browser": True, "kind": "browser", "cdp": stream.cdp}
                                  if browser else
                                  {"hwnd": 0 if screen else hwnd, "screen": screen,
                                   "input_mode": getattr(stream, "input_mode", ""),
                                   "allow_system_input": bool(allow_system_input or screen)})
                client.send_json({
                    "type": "hello", "client": "minicode-omni",
                    "protocol": 1, "options": opts,
                    "target": target_payload,
                })
                stream.on_frame = client.send_frame
                self.client = client
                self.stream = stream
                stream.start()
            except Exception as e:
                self.last_error = "启动会话失败: %s: %s" % (type(e).__name__, e)
                try:
                    client.close()
                except Exception:
                    pass
                if stream is not None:
                    try:
                        stream.stop()
                    except Exception:
                        pass
                self.client = None
                self.stream = None
                self._event("error", self.last_error)
                return {"ok": False, "error": self.last_error}
            self._event("session", "会话已建立: " + sid)
            return {"ok": True, "session_id": sid, "link": True,
                    "target": target_payload,
                    "input_mode": getattr(stream, "input_mode", "cdp" if browser else "")}

    def send_task(self, instruction: str) -> dict[str, Any]:
        text = (instruction or "").strip()
        if not text:
            return {"ok": False, "error": "指令为空"}
        with self.lock:
            client = self.client
            if client is None or not client.connected:
                return {"ok": False, "error": "会话未连接，请先开始会话"}
            try:
                client.send_json({"type": "task", "instruction": text})
            except Exception as e:
                return {"ok": False, "error": "发送指令失败: %s" % e}
            self._event("task", "已发送指令: " + text[:160])
            return {"ok": True, "sent": True, "instruction": text}

    def act_local(self, action: dict[str, Any], snapshot_ts: Any = None) -> dict[str, Any]:
        """Execute one action for the original MiniCode session's own tool loop.

        The sidecar is not asked to decide anything here.  Its WebSocket may
        still be connected (and idle), but the original chat session owns the
        model context; these results are returned into that same context.
        """
        with self.lock:
            stream = self.stream
            if stream is None:
                return {"ok": False, "error": "没有正在运行的 Omni 本地会话；先调用 omni_look 选窗口"}
            if getattr(stream, "virtual_input", False):
                return {"ok": False, "error": "本地会话工具只支持原生窗口；浏览器请使用 /omni 的隔离浏览器"}
            if getattr(stream, "input_mode", "background") != "background":
                return {"ok": False, "error": "原会话工具只执行后台窗口消息，"
                                               "不会使用 /omni 页面的系统输入授权"}
        if isinstance(action, str):
            try:
                action = json.loads(action)
            except Exception:
                return {"ok": False, "error": "action 必须是 JSON 对象"}
        if not isinstance(action, dict) or not str(action.get("action") or "").strip():
            return {"ok": False, "error": "action 缺少 action 字段"}
        if snapshot_ts in (None, ""):
            return {"ok": False, "error": "缺少 snapshot_ts；先看 omni_look 返回的截图和 token"}
        try:
            ts = float(snapshot_ts)
        except Exception:
            return {"ok": False, "error": "snapshot_ts 不是有效数字"}
        meta = stream.lookup_meta(ts)
        if meta is None:
            return {"ok": False, "error_code": "SNAPSHOT_STALE",
                    "error": "快照 token 已过期；请调用 omni_look 重新观察后再操作"}
        hwnd = int(meta.get("hwnd") or 0)
        if not hwnd or meta.get("screen"):
            return {"ok": False, "error": "本地会话只对具体窗口提供后台输入"}
        try:
            # The observation rect for a WGC frame is the DWM visible frame,
            # not GetWindowRect (which adds the invisible resize border).
            # A fallback PrintWindow frame's rect is GetWindowRect instead; do
            # not mix the two spaces or every action on a fallback snapshot
            # would look like WINDOW_CHANGED.
            backend = str(meta.get("backend") or "")
            if backend == "wgc":
                cur = _visible_frame_rect(hwnd) or [int(v) for v in win32gui.GetWindowRect(hwnd)]
            else:
                cur = [int(v) for v in win32gui.GetWindowRect(hwnd)]
        except Exception:
            return {"ok": False, "error_code": "WINDOW_CHANGED",
                    "error": "目标窗口已关闭；请调用 omni_windows 重新选择"}
        if any(abs(int(a) - int(b)) > 2 for a, b in zip(cur, meta.get("rect") or [])):
            return {"ok": False, "error_code": "WINDOW_CHANGED",
                    "error": "窗口位置/大小在快照后发生变化；请调用 omni_look 重新观察"}
        t0 = time.time()
        # The window content is about to change; any accessibility snapshot is
        # stale (paths/runtime ids are re-validated anyway, this just avoids
        # presenting an outdated element list as current).
        self._ax_snapshot = None
        try:
            res = E.execute_action(
                action, stream.current_window(), int(meta["frame"][0]), int(meta["frame"][1]),
                rect=list(meta["rect"]), fixed_rect=True, coord_space="norm1000",
                input_mode=getattr(stream, "input_mode", "background"),
            )
        except Exception as e:
            res = {"executed": False, "error": "%s: %s" % (type(e).__name__, e)}
        result = {
            "ok": bool(res.get("executed")),
            "executed": bool(res.get("executed")),
            "exec": res,
            "action": action,
            "snapshot_ts": meta["ts"],
            "snapshot_seq": meta["seq"],
            "snapshot_frame": list(meta["frame"]),
            "window": stream.current_window(),
            "input_mode": getattr(stream, "input_mode", "background"),
            "action_started_ts": t0,
            "action_ts": time.time(),
            "exec_ms": int(round((time.time() - t0) * 1000)),
        }
        if not result["ok"]:
            result["error"] = str(res.get("error") or "后台消息未分派")
        try:
            # The overlay is evidence of the model's own attempted action; it
            # is not part of the app's state.  Draw it even on failure so the
            # next screenshot cannot be mistaken for a successful click.
            stream.set_action_overlay(action, bool(result.get("executed")))
        except Exception:
            pass
        with self.lock:
            self._last_action = result
        return result

    # -- accessibility tree (UIA) ------------------------------------------
    def _ax_target_locked(self) -> tuple[Any, int, list[int], dict[str, Any]]:
        """Validate the local session and return (stream, hwnd, rect, window).

        Everything here is background-only: no system input, no browser/CDP
        session and no whole-desktop target.
        """
        stream = self.stream
        if stream is None:
            raise _AxUnavailable("no_session", "没有正在运行的 Omni 本地会话；先调用 omni_look 选窗口")
        if getattr(stream, "virtual_input", False):
            raise _AxUnavailable("unsupported",
                                 "本地会话工具只支持原生窗口；浏览器请使用 /omni 的隔离浏览器")
        if getattr(stream, "input_mode", "background") != "background":
            raise _AxUnavailable("unsupported",
                                 "原会话工具只执行后台窗口消息，不会使用 /omni 页面的系统输入授权")
        win = stream.current_window() or {}
        hwnd = int(win.get("hwnd") or 0)
        if not hwnd or win.get("screen"):
            raise _AxUnavailable("unsupported",
                                 "本地会话只对具体窗口提供无障碍树；整桌面请使用 omni_look 截图")
        try:
            if not win32gui.IsWindow(hwnd):
                raise _AxUnavailable("WINDOW_CHANGED", "目标窗口已关闭；请调用 omni_windows 重新选择")
            if win32gui.IsIconic(hwnd):
                raise _AxUnavailable("WINDOW_MINIMIZED", "目标窗口已最小化；请先手动恢复窗口")
            rect = [int(v) for v in win32gui.GetWindowRect(hwnd)]
        except _AxUnavailable:
            raise
        except Exception:
            raise _AxUnavailable("WINDOW_CHANGED", "目标窗口已关闭；请调用 omni_windows 重新选择")
        return stream, hwnd, rect, dict(win)

    def tree(self, body: dict[str, Any]) -> dict[str, Any]:
        """Read the UIA accessibility tree of the current background window."""
        body = body if isinstance(body, dict) else {}
        with self.lock:
            try:
                _, hwnd, rect, win = self._ax_target_locked()
            except _AxUnavailable as e:
                return e.payload()
            res = AX.capture_tree(
                hwnd,
                max_depth=body.get("max_depth", AX.DEFAULT_MAX_DEPTH),
                max_elements=body.get("max_elements", AX.DEFAULT_MAX_ELEMENTS),
                details=_truthy(body.get("details")),
            )
            if not res.get("ok"):
                return res
            self._ax_snapshot = {
                "tree_id": res["tree_id"], "hwnd": hwnd, "rect": list(rect),
                "captured_at": res.get("captured_at") or time.time(),
                "index": res.get("index") or {},
                "text": res.get("text") or "",
                "element_count": int(res.get("element_count") or 0),
                "truncated": bool(res.get("truncated")),
                "details": bool(res.get("details")),
                "max_depth": res.get("max_depth"),
                "max_elements": res.get("max_elements"),
            }
            return {
                "ok": True,
                "tree_id": res["tree_id"],
                "hwnd": hwnd,
                "window": {"hwnd": hwnd, "title": win.get("title") or "",
                           "proc": win.get("proc") or "", "rect": list(rect)},
                "text": self._ax_snapshot["text"],
                "element_count": self._ax_snapshot["element_count"],
                "truncated": self._ax_snapshot["truncated"],
                "details": self._ax_snapshot["details"],
                "max_depth": self._ax_snapshot["max_depth"],
                "max_elements": self._ax_snapshot["max_elements"],
                "capture_ms": int(res.get("capture_ms") or 0),
                "captured_at": round(float(self._ax_snapshot["captured_at"]), 3),
                "input_mode": "background",
            }

    def element(self, body: dict[str, Any]) -> dict[str, Any]:
        """Invoke one element of the latest accessibility tree snapshot."""
        body = body if isinstance(body, dict) else {}
        with self.lock:
            try:
                _, hwnd, rect, win = self._ax_target_locked()
            except _AxUnavailable as e:
                return e.payload()
            snap = self._ax_snapshot
            if snap is None:
                return {"ok": False, "error_code": "NO_TREE_SNAPSHOT",
                        "error": "尚无无障碍树快照；先调用 omni_tree，再对返回的元素调用 omni_element"}
            tree_id = str(body.get("tree_id") or "").strip()
            if tree_id and tree_id != snap.get("tree_id"):
                return {"ok": False, "error_code": "ELEMENT_STALE",
                        "error": "tree_id 与当前无障碍树快照不一致；请调用 omni_tree 重新获取"}
            if hwnd != int(snap.get("hwnd") or 0):
                self._ax_snapshot = None
                return {"ok": False, "error_code": "ELEMENT_STALE",
                        "error": "当前窗口已切换；请调用 omni_tree 重新获取无障碍树"}
            snap_rect = snap.get("rect") or []
            if snap_rect and any(abs(int(a) - int(b)) > 2 for a, b in zip(rect, snap_rect)):
                self._ax_snapshot = None
                return {"ok": False, "error_code": "WINDOW_CHANGED",
                        "error": "窗口位置/大小在获取无障碍树后发生变化；请重新调用 omni_tree"}
            eid = str(body.get("element_id") or "").strip()
            if not eid:
                return {"ok": False, "error": "缺少 element_id；从 omni_tree 文本树中选择元素编号",
                        "tree_id": snap.get("tree_id")}
            entry = (snap.get("index") or {}).get(eid)
            if entry is None:
                return {"ok": False, "error_code": "ELEMENT_STALE",
                        "error": "元素 %s 不在当前无障碍树快照中（%s）；请重新调用 omni_tree"
                                 % (eid, snap.get("tree_id")),
                        "tree_id": snap.get("tree_id")}
            op = str(body.get("op") or "invoke").strip().lower()
            if op not in ("invoke", "set_value"):
                return {"ok": False, "error_code": "UNSUPPORTED_ACTION",
                        "error": "op 只支持 invoke 或 set_value"}
            if op == "set_value" and body.get("text") is None:
                return {"ok": False, "error": "set_value 需要 text 字段（字符串；可传空字符串清空）",
                        "tree_id": snap.get("tree_id"), "element_id": eid}
            text = "" if body.get("text") is None else str(body.get("text"))
            t0 = time.time()
            res = AX.perform_action(hwnd, entry, op, text)
            exec_ms = int(res.get("exec_ms") if res.get("exec_ms") is not None
                          else round((time.time() - t0) * 1000))
            if not res.get("ok"):
                if res.get("error_code") in ("ELEMENT_STALE", "WINDOW_GONE", "UIA_ERROR"):
                    self._ax_snapshot = None
                out = dict(res)
                out.update({"ok": False, "tree_id": snap.get("tree_id"),
                            "element_id": eid, "op": op, "exec_ms": exec_ms,
                            "window": win, "input_mode": "background"})
                return out
            # An action may change the UI: force a fresh omni_tree before the
            # next element operation (the screenshot path is unaffected).
            self._ax_snapshot = None
            out = {
                "ok": True,
                "executed": True,
                "tree_id": snap.get("tree_id"),
                "element_id": eid,
                "op": op,
                "action": res.get("action"),
                "element": res.get("element") or {},
                "window": win,
                "input_mode": "background",
                "exec_ms": exec_ms,
                "ts": time.time(),
            }
            self._last_action = {"kind": "element", "action": out["action"],
                                 "element_id": eid, "result": out, "time": time.time()}
            return out

    def abort(self) -> dict[str, Any]:
        with self.lock:
            client = self.client
            if client is None or not client.connected:
                return {"ok": False, "error": "会话未连接"}
            try:
                client.send_json({"type": "stop"})
            except Exception as e:
                return {"ok": False, "error": str(e)}
            self._event("stopped", "已发送中止")
            return {"ok": True, "aborting": True}

    def stop(self) -> dict[str, Any]:
        with self.lock:
            was = self.session_id
            self._stop_locked()
            return {"ok": True, "stopped": True, "session_id": was}

    def _stop_locked(self) -> None:
        stream, client = self.stream, self.client
        self.stream = None
        self.client = None
        self.session_id = ""
        self.remote_state = {}
        self.remote_ts = 0.0
        self._ax_snapshot = None
        if stream is not None:
            try:
                stream.stop()
            except Exception:
                pass
        if client is not None:
            try:
                client.close()
            except Exception:
                pass

    def _on_stream_fatal(self, text: str) -> None:
        client = self.client
        if client is not None and client.connected:
            try:
                client.send_json({"type": "client_error", "fatal": True, "error": text})
            except Exception:
                pass
        self._event("error", text)

    # -- incoming sidecar messages -----------------------------------------
    def _on_disconnect(self, text: str) -> None:
        self.disconnected = text
        self._event("error", "sidecar 连接断开: " + text)
        stream = self.stream
        if stream is not None:
            try:
                stream.stop()
            except Exception:
                pass

    def _on_message(self, msg: dict[str, Any]) -> None:
        typ = msg.get("type")
        if typ == "state":
            self.remote_state = msg.get("state") or {}
            self.remote_ts = time.time()
            return
        if typ == "ready":
            self._event("session", "sidecar 已就绪: " + str(msg.get("session_id") or ""))
            self.remote_state["ready"] = True
            return
        if typ == "action":
            self._handle_action(msg)
            return
        if typ == "task_done":
            self._event("done", "任务完成: " + str(msg.get("summary") or ""))
            return
        if typ == "error":
            self.last_error = str(msg.get("error") or "sidecar error")
            self._event("error", self.last_error)
            return

    def _handle_action(self, msg: dict[str, Any]) -> None:
        aid = str(msg.get("action_id") or "")
        snap_ts = float(msg.get("snapshot_ts") or 0.0)
        action = msg.get("action") or {}
        stream = self.stream
        result: dict[str, Any] = {"type": "action_result", "action_id": aid,
                                  "task_id": msg.get("task_id")}
        t_done_before = time.time()
        if stream is None:
            result.update({"executed": False, "error": "本地会话流不存在"})
        else:
            meta = stream.lookup_meta(snap_ts)
            if meta is None:
                result.update({"executed": False, "error": "找不到该快照的几何信息（画面已过期）"})
            elif getattr(stream, "virtual_input", False):
                # CDP page-level input.  This path never calls SendInput,
                # SetCursorPos or bring_to_front; the app/window is not
                # required to be foreground and the host pointer stays free.
                t0 = time.time()
                try:
                    res = stream.execute_action(action, meta)
                    executed = bool(res.get("executed"))
                    result.update({
                        "executed": executed, "exec": res,
                        "action_ts": time.time(), "action_started_ts": t0,
                        "exec_ms": int(round((time.time() - t0) * 1000)),
                        "error": "" if executed else str(res.get("error") or ""),
                    })
                except Exception as e:
                    result.update({"executed": False, "error": "%s: %s" % (type(e).__name__, e),
                                   "action_ts": time.time()})
            else:
                win = stream.current_window()
                win_for_exec = None if meta.get("screen") else win
                # A moved/resized window invalidates the snapshot geometry.  Do
                # not click where the target *used to be*; ask again instead.
                moved = ""
                if not meta.get("screen") and win is not None:
                    try:
                        cur = list(win.get("rect") or [])
                        if any(abs(int(a) - int(b)) > 2 for a, b in zip(cur, meta["rect"])):
                            moved = "窗口位置/大小在快照后发生变化（%s → %s）" % (meta["rect"], cur)
                    except Exception:
                        moved = "无法确认窗口当前几何位置"
                if moved:
                    result.update({"executed": False, "error": moved})
                else:
                    t0 = time.time()
                    try:
                        res = E.execute_action(
                            action, win_for_exec, int(meta["frame"][0]), int(meta["frame"][1]),
                            rect=list(meta["rect"]), fixed_rect=True, coord_space="norm1000",
                            input_mode=getattr(stream, "input_mode", "system_gated"),
                        )
                        executed = bool(res.get("executed"))
                        result.update({
                            "executed": executed, "exec": res,
                            # Use completion time, not start time: for typing a
                            # long string, frames captured mid-action are not a
                            # valid "after" state for the next decision.
                            "action_ts": time.time(), "action_started_ts": t0,
                            "exec_ms": int(round((time.time() - t0) * 1000)),
                            "error": "" if executed else str(res.get("error") or ""),
                        })
                    except Exception as e:
                        result.update({"executed": False, "error": "%s: %s" % (type(e).__name__, e),
                                       "action_ts": time.time()})
        if stream is not None:
            try:
                stream.set_action_overlay(action, bool(result.get("executed")))
            except Exception:
                pass
        with self.lock:
            self._last_action = {"action_id": aid, "action": action,
                                 "result": result, "snapshot_ts": snap_ts,
                                 "time": time.time()}
            if result.get("executed"):
                self._ax_snapshot = None
        client = self.client
        if client is not None and client.connected:
            try:
                client.send_json(result)
            except Exception as e:
                self._event("error", "发送动作结果失败: %s" % e)

    # -- observed state -----------------------------------------------------
    def state(self) -> dict[str, Any]:
        with self.lock:
            stream, client = self.stream, self.client
            remote = self.remote_state
            active = bool(stream is not None and client is not None)
            out = {
                "ok": True,
                "active": active,
                "session_id": self.session_id,
                "link": {
                    "connected": bool(client and client.connected),
                    "ws_url": self._ws_url,
                    "error": (client.error if client else "") or self.disconnected,
                },
                "stream": stream.state() if stream is not None else None,
                "remote": remote,
                "remote_age_s": round(time.time() - self.remote_ts, 3) if self.remote_ts else None,
                "last_error": self.last_error or (client.error if client else ""),
                "started_at": self.started_at,
                "local_events": list(self.events)[-60:],
                "last_action": self._last_action,
                "ax_tree": ({"tree_id": self._ax_snapshot.get("tree_id"),
                             "element_count": self._ax_snapshot.get("element_count"),
                             "captured_at": self._ax_snapshot.get("captured_at")}
                            if self._ax_snapshot is not None else None),
            }
        return out

    def frame(self) -> bytes | None:
        stream = self.stream
        return stream.current_jpeg() if stream is not None else None

    def snapshot(self) -> dict[str, Any] | None:
        """Atomic-enough (JPEG, sequence, geometry) for the original-session tools."""
        with self.lock:
            stream = self.stream
            if stream is None:
                return None
            jpg, ts, seq = stream.frame_with_meta()
            if not jpg:
                return None
            meta = stream.lookup_meta(ts) or {}
            st = stream.state()
            win = st.get("window") or {}
            return {
                "jpeg": jpg, "ts": ts, "seq": seq,
                "frame": meta.get("frame") or st.get("frame") or [0, 0],
                "rect": meta.get("rect") or win.get("rect") or [],
                "hwnd": int(meta.get("hwnd") or win.get("hwnd") or 0),
                "input_mode": st.get("input_mode") or ("cdp" if st.get("virtual_input") else ""),
                "capture_backend": meta.get("backend") or st.get("capture_backend") or "",
            }
