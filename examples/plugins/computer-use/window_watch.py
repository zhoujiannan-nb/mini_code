#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Event-driven window state observation for computer-use steps.

The old plugin path slept a fixed ``settle_ms`` after every action and captured
whatever the screen happened to show.  Worse, the live streams captured at a
fixed fps and pushed every frame.  This module watches a target window instead:

* a thread installs a ``SetWinEventHook`` (out-of-context, global range) and
  filters events that belong to the target window's thread/process.  The hook
  is only a low-latency wake-up signal: an event says "maybe something
  changed", it does not have to be trusted as proof.
* the watcher captures a tiny grayscale thumbnail of the window and compares it
  with the baseline (global mean + 8x6 tile maximum, like the sidecar's stale
  gate).  Pixels are the source of truth, so caret blinking or a spurious
  UIA notification cannot trigger a false "changed" and a window that paints
  without sending notifications is still detected.
* ``wait_change`` returns as soon as the window *settles*: a visible pixel
  change happened and neither the thumbnail nor the window geometry/title
  changed for ``settle_ms``.  If nothing changed it returns at ``timeout_ms``
  with ``changed=False`` so the caller can tell the model "no visible change"
  instead of asking it against a stale assumption.

No input is generated here and the target window is never activated.  The
module only reads window state/pixels, so it is safe to run while the user
keeps using mouse and keyboard.
"""
from __future__ import annotations

import ctypes
import threading
import time
from ctypes import wintypes

try:
    import win32gui
    import win32process
except Exception:  # pragma: no cover - non-Windows import for docs/tests
    win32gui = None
    win32process = None

user32 = ctypes.WinDLL("user32", use_last_error=True)
kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)

LRESULT = ctypes.c_ssize_t
WINEVENTPROC = ctypes.WINFUNCTYPE(None, wintypes.HANDLE, wintypes.DWORD, wintypes.HWND,
                                  wintypes.LONG, wintypes.LONG, wintypes.DWORD, wintypes.DWORD)
HOOKPROC = ctypes.WINFUNCTYPE(LRESULT, ctypes.c_int, wintypes.WPARAM, wintypes.LPARAM)

EVENT_MIN = 0x00000001
EVENT_MAX = 0x7FFFFFFF
WINEVENT_OUTOFCONTEXT = 0x0000
WINEVENT_SKIPOWNPROCESS = 0x0002

WM_QUIT = 0x0012

user32.SetWinEventHook.argtypes = [wintypes.DWORD, wintypes.DWORD, wintypes.HMODULE,
                                   WINEVENTPROC, wintypes.DWORD, wintypes.DWORD,
                                   wintypes.DWORD]
user32.SetWinEventHook.restype = wintypes.HANDLE
user32.UnhookWinEvent.argtypes = [wintypes.HANDLE]
user32.UnhookWinEvent.restype = wintypes.BOOL
user32.PeekMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND,
                                wintypes.UINT, wintypes.UINT, wintypes.UINT]
user32.PeekMessageW.restype = wintypes.BOOL
user32.GetMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND,
                               wintypes.UINT, wintypes.UINT]
user32.GetMessageW.restype = ctypes.c_int
user32.TranslateMessage.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.DispatchMessageW.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.DispatchMessageW.restype = LRESULT
user32.PostThreadMessageW.argtypes = [wintypes.DWORD, wintypes.UINT,
                                      wintypes.WPARAM, wintypes.LPARAM]
user32.PostThreadMessageW.restype = wintypes.BOOL
user32.IsWindow.argtypes = [wintypes.HWND]
user32.IsWindow.restype = wintypes.BOOL
user32.IsWindowVisible.argtypes = [wintypes.HWND]
user32.IsWindowVisible.restype = wintypes.BOOL
user32.IsIconic.argtypes = [wintypes.HWND]
user32.IsIconic.restype = wintypes.BOOL
user32.GetWindowRect.argtypes = [wintypes.HWND, ctypes.POINTER(wintypes.RECT)]
user32.GetWindowRect.restype = wintypes.BOOL
user32.GetWindowTextW.argtypes = [wintypes.HWND, wintypes.LPWSTR, ctypes.c_int]
user32.GetWindowTextW.restype = ctypes.c_int
user32.GetAncestor.argtypes = [wintypes.HWND, wintypes.UINT]
user32.GetAncestor.restype = wintypes.HWND
kernel32.GetCurrentThreadId.argtypes = []
kernel32.GetCurrentThreadId.restype = wintypes.DWORD

# Object / system events that can accompany a visible UI change.  The list is
# intentionally broad; the pixel check filters wake-ups that changed nothing.
EVENT_NAMES = {
    0x0003: "SYSTEM_FOREGROUND",
    0x000B: "SYSTEM_MOVESIZEEND",
    0x0016: "SYSTEM_MINIMIZESTART",
    0x0017: "SYSTEM_MINIMIZEEND",
    0x8000: "OBJECT_CREATE",
    0x8001: "OBJECT_DESTROY",
    0x8002: "OBJECT_SHOW",
    0x8003: "OBJECT_HIDE",
    0x8004: "OBJECT_REORDER",
    0x8005: "OBJECT_FOCUS",
    0x8006: "OBJECT_SELECTION",
    0x8007: "OBJECT_SELECTIONADD",
    0x8008: "OBJECT_SELECTIONREMOVE",
    0x8009: "OBJECT_SELECTIONWITHIN",
    0x800A: "OBJECT_STATECHANGE",
    0x800B: "OBJECT_LOCATIONCHANGE",
    0x800C: "OBJECT_NAMECHANGE",
    0x800D: "OBJECT_DESCRIPTIONCHANGE",
    0x800E: "OBJECT_VALUECHANGE",
    0x800F: "OBJECT_PARENTCHANGE",
    0x8010: "OBJECT_HELPCHANGE",
    0x8013: "OBJECT_INVOKED",
    0x8014: "OBJECT_TEXTSELECTIONCHANGED",
    0x8015: "OBJECT_CONTENTSCROLLED",
}
RELEVANT_EVENTS = frozenset(EVENT_NAMES)

# 64x48 grayscale: enough to see a changed label/button, tiny enough to capture
# and compare in a few milliseconds.
THUMB_SIZE = (64, 48)
TILE_COLS = 8
TILE_ROWS = 6
DEFAULT_DIFF_THRESH = 0.008


def _event_hwnd_matches(event_hwnd, target_hwnd, target_pid, target_tid):
    if not event_hwnd:
        return False
    eh = int(event_hwnd)
    if eh == int(target_hwnd):
        return True
    try:
        root = int(user32.GetAncestor(eh, 2) or 0)  # GA_ROOT
        if root == int(target_hwnd):
            return True
    except Exception:
        pass
    try:
        tid, pid = win32process.GetWindowThreadProcessId(eh)
        if target_tid and int(tid) == int(target_tid):
            return True
        if target_pid and int(pid) == int(target_pid):
            # Same process: menus/popups/dialogs owned by the target process
            # can belong to the target interaction.  Thumbnail verification in
            # wait_change still rejects pixels that did not change.
            return True
    except Exception:
        pass
    return False


def _default_thumb(hwnd):
    try:
        import engine as E
        return E.grab_thumbnail(hwnd)
    except Exception:
        return None


def _as_gray(im):
    """Normalize a PIL image to the fixed RGB-independent comparison size."""
    try:
        if im is None:
            return None
        if im.mode != "L":
            im = im.convert("L")
        if im.size != THUMB_SIZE:
            im = im.resize(THUMB_SIZE)
        return im
    except Exception:
        return None


def frame_diff(a, b):
    """Return ``max(global_mean, tile_max)`` in 0..1 between two thumbnails."""
    if a is None or b is None:
        return 1.0
    try:
        from PIL import ImageChops, ImageStat
        a = _as_gray(a)
        b = _as_gray(b)
        if a is None or b is None:
            return 1.0
        d = ImageChops.difference(a, b)
        global_mean = float(ImageStat.Stat(d).mean[0]) / 255.0
        tw = max(1, THUMB_SIZE[0] // TILE_COLS)
        th = max(1, THUMB_SIZE[1] // TILE_ROWS)
        tile_max = 0.0
        for ty in range(TILE_ROWS):
            for tx in range(TILE_COLS):
                box = (tx * tw, ty * th, (tx + 1) * tw, (ty + 1) * th)
                m = float(ImageStat.Stat(d.crop(box)).mean[0]) / 255.0
                if m > tile_max:
                    tile_max = m
        return max(global_mean, tile_max)
    except Exception:
        return 1.0


class WindowStateWatcher:
    """Observe one window's state changes (WinEvent wake-up + pixel verify)."""

    def __init__(self, hwnd, *, poll_ms=35, settle_ms=80, diff_thresh=DEFAULT_DIFF_THRESH,
                 thumb_fn=None, settle_cap_ms=900, use_hook=True):
        self.hwnd = int(hwnd)
        self.poll_s = max(0.01, float(poll_ms) / 1000.0)
        self.settle_s = max(0.0, float(settle_ms) / 1000.0)
        self.settle_cap_s = max(0.0, float(settle_cap_ms) / 1000.0)
        self.diff_thresh = float(diff_thresh)
        self._thumb_fn = thumb_fn or _default_thumb
        self._use_hook = bool(use_hook)
        self.target_pid = 0
        self.target_tid = 0
        try:
            self.target_tid, self.target_pid = win32process.GetWindowThreadProcessId(self.hwnd)
            self.target_tid = int(self.target_tid or 0)
            self.target_pid = int(self.target_pid or 0)
        except Exception:
            pass
        self._lock = threading.RLock()
        self._wake = threading.Event()
        self._signal = threading.Event()
        self._gen = 0
        self._events = 0
        self._kinds = {}
        self._last_event_ts = 0.0
        self._stop = False
        self._hook = None
        self._cb = None
        self._thread = None
        self._tid = 0
        self._ready = threading.Event()
        self.hook_ok = False
        self.hook_error = ""
        self._started = False
        self.thumb_ok = 0
        self.thumb_fail = 0

    # -- lifecycle ----------------------------------------------------------
    def start(self):
        if self._started:
            return self.hook_ok
        self._started = True
        if not self._use_hook:
            return False
        self._stop = False
        self._ready.clear()
        self._signal.clear()
        self._thread = threading.Thread(target=self._hook_loop,
                                        name="cu-window-watch-hook", daemon=True)
        self._thread.start()
        self._ready.wait(timeout=1.5)
        return self.hook_ok

    def stop(self):
        self._stop = True
        th = self._thread
        tid = self._tid
        if th is not None and th.is_alive() and th is not threading.current_thread():
            try:
                if tid:
                    user32.PostThreadMessageW(tid, WM_QUIT, 0, 0)
            except Exception:
                pass
            th.join(timeout=1.0)
        self._thread = None
        self._started = False

    def __enter__(self):
        self.start()
        return self

    def __exit__(self, exc_type, exc, tb):
        self.stop()
        return False

    def _hook_loop(self):
        msg = wintypes.MSG()
        hook = None
        try:
            # Create this thread's message queue before installing the hook.
            user32.PeekMessageW(ctypes.byref(msg), None, 0, 0, 0)
            self._tid = int(kernel32.GetCurrentThreadId())
            self._cb = WINEVENTPROC(self._on_event)
            hook = user32.SetWinEventHook(
                EVENT_MIN, EVENT_MAX, None, self._cb, 0, 0,
                WINEVENT_OUTOFCONTEXT | WINEVENT_SKIPOWNPROCESS)
            if not hook:
                self.hook_error = "SetWinEventHook failed: Win32 %s" % ctypes.get_last_error()
                self.hook_ok = False
                self._ready.set()
                return
            self._hook = hook
            self.hook_ok = True
            self._ready.set()
            while True:
                r = user32.GetMessageW(ctypes.byref(msg), None, 0, 0)
                if r <= 0:
                    break
                user32.TranslateMessage(ctypes.byref(msg))
                user32.DispatchMessageW(ctypes.byref(msg))
        except Exception as e:
            self.hook_ok = False
            self.hook_error = "%s: %s" % (type(e).__name__, e)
            self._ready.set()
        finally:
            try:
                if hook:
                    user32.UnhookWinEvent(hook)
            except Exception:
                pass
            self._hook = None

    def _on_event(self, _hook, event, event_hwnd, _id_object, _id_child, _thread, _time):
        try:
            code = int(event)
            if code not in RELEVANT_EVENTS:
                return
            if not _event_hwnd_matches(event_hwnd, self.hwnd, self.target_pid, self.target_tid):
                return
            now = time.monotonic()
            name = EVENT_NAMES.get(code, "0x%X" % code)
            with self._lock:
                self._events += 1
                self._kinds[name] = self._kinds.get(name, 0) + 1
                self._last_event_ts = now
                self._gen += 1
            self._wake.set()
            self._signal.set()
        except Exception:
            pass

    def wait_signal(self, timeout_s):
        """Block up to ``timeout_s`` for a matching WinEvent (not pixel state).

        Used by an always-on capture loop to wake up as soon as the target
        window changes instead of waiting for the next fixed tick.  Returns
        True when a matching event arrived.
        """
        try:
            if self._signal.wait(timeout=max(0.0, float(timeout_s))):
                self._signal.clear()
                return True
        except Exception:
            pass
        return False

    # -- observation --------------------------------------------------------
    @property
    def generation(self):
        with self._lock:
            return self._gen

    def stats(self):
        with self._lock:
            return {
                "hwnd": self.hwnd,
                "hook_ok": bool(self.hook_ok),
                "hook_error": self.hook_error,
                "events": self._events,
                "event_kinds": dict(self._kinds),
                "last_event_age_s": (round(time.monotonic() - self._last_event_ts, 3)
                                     if self._last_event_ts else None),
                "thumb_ok": self.thumb_ok,
                "thumb_fail": self.thumb_fail,
            }

    def window_signature(self):
        """Cheap geometry/title/visibility signature; catches move/resize/close."""
        try:
            if not user32.IsWindow(self.hwnd):
                return ("closed",)
            visible = bool(user32.IsWindowVisible(self.hwnd))
            iconic = bool(user32.IsIconic(self.hwnd))
            rc = wintypes.RECT()
            ok = user32.GetWindowRect(self.hwnd, ctypes.byref(rc))
            rect = (int(rc.left), int(rc.top), int(rc.right), int(rc.bottom)) if ok else (0, 0, 0, 0)
            buf = ctypes.create_unicode_buffer(256)
            user32.GetWindowTextW(self.hwnd, buf, 256)
            return (visible, iconic, rect, buf.value)
        except Exception:
            return ("error",)

    def _signature_dict(self, sig):
        if not sig:
            return {}
        if sig[0] == "closed":
            return {"closed": True}
        if sig[0] == "error":
            return {"error": True}
        return {"visible": sig[0], "minimized": sig[1], "rect": list(sig[2]), "title": sig[3]}

    def thumb(self):
        try:
            im = self._thumb_fn(self.hwnd)
        except Exception:
            im = None
        im = _as_gray(im)
        if im is not None:
            self.thumb_ok += 1
        else:
            self.thumb_fail += 1
        return im

    def snapshot(self):
        """Capture the pre-action baseline (signature + thumbnail + counters).

        Call this *before* executing an action, then pass it to ``wait_change``
        so the comparison is against the screenshot the model actually saw.
        """
        sig = self.window_signature()
        thumb = self.thumb()
        with self._lock:
            events = self._events
            kinds = dict(self._kinds)
            gen = self._gen
        return {"sig": sig, "thumb": thumb, "events": events,
                "kinds": kinds, "gen": gen, "ts": time.monotonic()}

    def wait_change(self, after_ts=None, timeout_ms=400, settle_ms=None,
                    poll_ms=None, min_wait_ms=0, baseline=None):
        """Wait for a visible window change and return once it has settled.

        Returns a dict: ``changed`` is True only when a pixel/geometry/title
        change was actually observed.  ``waited_ms`` is how long the caller
        waited; on a quick UI update this is typically much shorter than the
        old fixed sleep.  ``events`` counts matching WinEvents that woke the
        watcher during the wait (diagnostics only; pixels decide).
        """
        t0 = time.monotonic()
        timeout_s = max(0.0, float(timeout_ms) / 1000.0)
        settle_s = self.settle_s if settle_ms is None else max(0.0, float(settle_ms) / 1000.0)
        poll_s = self.poll_s if poll_ms is None else max(0.01, float(poll_ms) / 1000.0)
        min_wait_s = max(0.0, float(min_wait_ms) / 1000.0)
        if baseline is None:
            self._wake.clear()
            baseline = self.snapshot()
        events0 = int(baseline.get("events") or 0)
        kinds0 = dict(baseline.get("kinds") or {})
        sig0 = baseline.get("sig")
        base = _as_gray(baseline.get("thumb"))
        prev = base
        changed = False
        reason = ""
        diff = 0.0
        first_change_ms = None
        last_change = t0
        closed = bool(sig0 and sig0[0] == "closed")
        # Observe the window until it has been quiet for settle_s after the
        # first change, or until timeout_s when nothing changes at all.
        hard_deadline = t0 + timeout_s + settle_s + self.settle_cap_s
        while True:
            now = time.monotonic()
            elapsed = now - t0
            sig = self.window_signature()
            if sig != sig0:
                if sig and sig[0] == "closed":
                    closed = True
                    changed = True
                    reason = "closed"
                else:
                    changed = True
                    if not reason:
                        reason = "window"
                if first_change_ms is None:
                    first_change_ms = int(round(elapsed * 1000))
                last_change = now
            thumb = self.thumb()
            if base is not None and thumb is not None:
                d = frame_diff(base, thumb)
                if d >= self.diff_thresh:
                    changed = True
                    if not reason or reason == "window":
                        reason = "pixels"
                    if d > diff:
                        diff = d
                    if first_change_ms is None:
                        first_change_ms = int(round(elapsed * 1000))
                    if prev is not None and frame_diff(prev, thumb) >= self.diff_thresh:
                        last_change = now
                elif changed and prev is not None:
                    # compare with the previous frame to keep extending while
                    # an animation/scroll is still visibly moving
                    if frame_diff(prev, thumb) >= self.diff_thresh:
                        last_change = now
                prev = thumb
            elif thumb is None and changed:
                # window vanished or cannot be captured; let settle finish
                pass
            if changed:
                if closed:
                    break
                if (now - last_change) >= settle_s and elapsed >= min_wait_s:
                    break
            elif elapsed >= timeout_s:
                break
            if now >= hard_deadline:
                break
            # Sleep until the next poll boundary or a WinEvent wake-up.
            wait_s = poll_s
            if not changed:
                left = timeout_s - (time.monotonic() - t0)
                if left <= 0:
                    continue
                wait_s = min(poll_s, max(0.005, left))
            else:
                left = (last_change + settle_s) - time.monotonic()
                if left <= 0:
                    continue
                wait_s = min(poll_s, max(0.005, left))
            self._wake.wait(timeout=wait_s)
            self._wake.clear()
        with self._lock:
            events = self._events - events0
            kinds = {}
            for k, v in self._kinds.items():
                d = v - kinds0.get(k, 0)
                if d:
                    kinds[k] = d
        now = time.monotonic()
        return {
            "changed": bool(changed),
            "settled": bool((not changed) or closed or (now - last_change) >= settle_s),
            "reason": reason or ("none" if not changed else "window"),
            "closed": closed,
            "waited_ms": int(round((now - t0) * 1000)),
            "first_change_ms": first_change_ms,
            "settle_ms": int(round(settle_s * 1000)),
            "poll_ms": int(round(poll_s * 1000)),
            "frame_diff": round(float(diff), 4),
            "threshold": self.diff_thresh,
            "events": int(events),
            "event_kinds": kinds,
            "hook_ok": bool(self.hook_ok),
            "baseline_ok": base is not None,
        }

    def wait_until_stable(self, timeout_ms=1200, settle_ms=80, poll_ms=None,
                          min_wait_ms=0):
        """Wait for any in-flight change to stop; returns the same info dict."""
        return self.wait_change(timeout_ms=timeout_ms, settle_ms=settle_ms,
                                poll_ms=poll_ms, min_wait_ms=min_wait_ms)
