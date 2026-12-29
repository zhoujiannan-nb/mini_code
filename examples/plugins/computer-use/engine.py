#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Computer-use engine for MiniCode Omni.

Takes over one application window on this Windows desktop:
  * enumerate visible top-level windows (hwnd / title / process / rect)
  * capture the target window as a downscaled JPEG (PrintWindow with a
    screen-grab fallback)
  * ask a vision model (OpenAI-compatible /chat/completions) for ONE tiny
    JSON control action (click / double_click / right_click / drag / type /
    key / scroll / wait / done)
  * execute it for real with SendInput / SetCursorPos / mouse_event

Two front-ends share the same core:
  * `engine.py serve --port 9022` -> local HTTP JSON service (used by the
    MiniCode web demo on /omni)
  * `adapter.py <windows|screen|act|run>` -> stdin JSON / stdout text
    (used by the MiniCode plugin tools on the 7500 instance)
"""
import base64
import ctypes
import io
import json
import os
import sys
import threading
import time
import urllib.request
from ctypes import wintypes
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

# ---------------------------------------------------------------------------
# DPI / win32 setup
# ---------------------------------------------------------------------------
try:
    ctypes.windll.shcore.SetProcessDpiAwareness(2)  # per-monitor DPI aware
except Exception:
    try:
        ctypes.windll.user32.SetProcessDPIAware()
    except Exception:
        pass

import win32gui
import win32ui
import win32con
import win32process
import win32api
import psutil
from PIL import Image, ImageGrab

import input_background as BI
import window_watch as WW

user32 = ctypes.windll.user32
user32.PrintWindow.argtypes = [wintypes.HWND, wintypes.HDC, wintypes.UINT]
user32.PrintWindow.restype = wintypes.BOOL
user32.GetWindowRect.argtypes = [wintypes.HWND, ctypes.POINTER(wintypes.RECT)]
user32.GetWindowRect.restype = wintypes.BOOL
user32.IsIconic.argtypes = [wintypes.HWND]
user32.IsIconic.restype = wintypes.BOOL

ULONG_PTR = ctypes.c_size_t


class MOUSEINPUT(ctypes.Structure):
    _fields_ = [("dx", wintypes.LONG), ("dy", wintypes.LONG),
                ("mouseData", wintypes.DWORD), ("dwFlags", wintypes.DWORD),
                ("time", wintypes.DWORD), ("dwExtraInfo", ULONG_PTR)]


class KEYBDINPUT(ctypes.Structure):
    _fields_ = [("wVk", wintypes.WORD), ("wScan", wintypes.WORD),
                ("dwFlags", wintypes.DWORD), ("time", wintypes.DWORD),
                ("dwExtraInfo", ULONG_PTR)]


class HARDWAREINPUT(ctypes.Structure):
    _fields_ = [("uMsg", wintypes.DWORD), ("wParamL", wintypes.WORD),
                ("wParamH", wintypes.WORD)]


class _INPUTUNION(ctypes.Union):
    _fields_ = [("mi", MOUSEINPUT), ("ki", KEYBDINPUT), ("hi", HARDWAREINPUT)]


class INPUT(ctypes.Structure):
    _fields_ = [("type", wintypes.DWORD), ("u", _INPUTUNION)]


INPUT_MOUSE = 0
INPUT_KEYBOARD = 1

KEYEVENTF_KEYUP = 0x0002
KEYEVENTF_UNICODE = 0x0004

MOUSEEVENTF_LEFTDOWN = 0x0002
MOUSEEVENTF_LEFTUP = 0x0004
MOUSEEVENTF_RIGHTDOWN = 0x0008
MOUSEEVENTF_RIGHTUP = 0x0010
MOUSEEVENTF_WHEEL = 0x0800

SW_RESTORE = 9


def _send_inputs(inps):
    n = len(inps)
    arr = (INPUT * n)(*inps)
    user32.SendInput(n, ctypes.byref(arr), ctypes.sizeof(INPUT))


def _key_input(vk=0, scan=0, flags=0):
    return INPUT(type=INPUT_KEYBOARD,
                 u=_INPUTUNION(ki=KEYBDINPUT(wVk=vk, wScan=scan, dwFlags=flags,
                                             time=0, dwExtraInfo=0)))


def _mouse_input(flags, data=0):
    return INPUT(type=INPUT_MOUSE,
                 u=_INPUTUNION(mi=MOUSEINPUT(dx=0, dy=0, mouseData=data,
                                             dwFlags=flags, time=0, dwExtraInfo=0)))


# ---------------------------------------------------------------------------
# Window enumeration / targeting
# ---------------------------------------------------------------------------
SKIP_TITLES = {"Program Manager", "Windows 输入体验", "Windows Input Experience",
               "Default IME", "MSCTFIME UI"}


def list_windows():
    out = []

    def cb(hwnd, _):
        if not win32gui.IsWindowVisible(hwnd):
            return
        title = win32gui.GetWindowText(hwnd)
        if not title or title in SKIP_TITLES:
            return
        try:
            cls = win32gui.GetClassName(hwnd)
            rect = win32gui.GetWindowRect(hwnd)
        except Exception:
            return
        l, t, r, b = [int(v) for v in rect]
        # skip fully off-screen / minimized (-32000) windows
        if r <= l or b <= t:
            return
        if l <= -16000 or t <= -16000:
            return
        try:
            _, pid = win32process.GetWindowThreadProcessId(hwnd)
        except Exception:
            pid = 0
        try:
            proc = psutil.Process(pid).name()
        except Exception:
            proc = "?"
        out.append({
            "hwnd": int(hwnd), "title": title, "class": cls,
            "rect": [l, t, r, b], "w": r - l, "h": b - t,
            "pid": int(pid), "proc": proc,
            "minimized": bool(win32gui.IsIconic(hwnd)),
        })

    win32gui.EnumWindows(cb, None)
    return out


def find_window(selector=None, hwnd=None):
    """Resolve a window from an explicit hwnd, or by title/proc/class substring."""
    wins = list_windows()
    if hwnd:
        for w in wins:
            if w["hwnd"] == int(hwnd):
                return w
        return None
    if isinstance(selector, dict):
        sel = selector
    elif selector:
        sel = {"title": str(selector)}
    else:
        sel = {}
    want_hwnd = sel.get("hwnd")
    if want_hwnd:
        for w in wins:
            if w["hwnd"] == int(want_hwnd):
                return w
    title = (sel.get("title") or "").strip().lower()
    proc = (sel.get("proc") or "").strip().lower()
    if title or proc:
        hits = []
        for w in wins:
            ok = True
            if title and title not in w["title"].lower():
                ok = False
            if proc and proc not in w["proc"].lower():
                ok = False
            if ok:
                hits.append(w)
        if hits:
            # prefer non-minimized, then largest window
            hits.sort(key=lambda w: (w["minimized"], -w["w"] * w["h"]))
            return hits[0]
        return None
    # fall back to the current foreground window
    h = win32gui.GetForegroundWindow()
    for w in wins:
        if w["hwnd"] == h:
            return w
    if wins:
        wins.sort(key=lambda w: (w["minimized"], -w["w"] * w["h"]))
        return wins[0]
    return None


def bring_to_front(hwnd, maximize=False):
    try:
        if win32gui.IsIconic(hwnd):
            win32gui.ShowWindow(hwnd, SW_RESTORE)
        if maximize and not win32gui.IsZoomed(hwnd):
            win32gui.ShowWindow(hwnd, win32con.SW_MAXIMIZE)
        # Fast path: already the foreground window and no resize requested ->
        # nothing to do (the old unconditional sleeps cost ~170 ms per action).
        if win32gui.GetForegroundWindow() == hwnd:
            return True
    except Exception:
        pass
    if win32gui.GetForegroundWindow() != hwnd:
        try:
            fg = win32gui.GetForegroundWindow()
            cur_tid = ctypes.windll.kernel32.GetCurrentThreadId()
            fg_tid, _ = win32process.GetWindowThreadProcessId(fg)
            attached = False
            if fg_tid and fg_tid != cur_tid:
                attached = bool(win32process.AttachThreadInput(fg_tid, cur_tid, True))
            try:
                user32.SetForegroundWindow(hwnd)
                user32.BringWindowToTop(hwnd)
                user32.SetActiveWindow(hwnd)
            finally:
                if attached:
                    win32process.AttachThreadInput(fg_tid, cur_tid, False)
        except Exception:
            pass
    time.sleep(0.03)
    return win32gui.GetForegroundWindow() == hwnd


# ---------------------------------------------------------------------------
# Capture
# ---------------------------------------------------------------------------
def _print_window_bitmap(hwnd, w, h):
    hwnd_dc = win32gui.GetWindowDC(hwnd)
    if not hwnd_dc:
        return None
    mfc_dc = win32ui.CreateDCFromHandle(hwnd_dc)
    save_dc = mfc_dc.CreateCompatibleDC()
    bmp = win32ui.CreateBitmap()
    try:
        bmp.CreateCompatibleBitmap(mfc_dc, w, h)
        save_dc.SelectObject(bmp)
        ok = ctypes.windll.user32.PrintWindow(hwnd, save_dc.GetSafeHdc(), 2)  # PW_RENDERFULLCONTENT
        info = bmp.GetInfo()
        bits = bmp.GetBitmapBits(True)
        im = Image.frombuffer("RGB", (info["bmWidth"], info["bmHeight"]), bits,
                              "raw", "BGRX", 0, 1)
        if ok:
            return im
        return None
    except Exception:
        return None
    finally:
        try:
            win32gui.DeleteObject(bmp.GetHandle())
        except Exception:
            pass
        try:
            save_dc.DeleteDC()
        except Exception:
            pass
        try:
            mfc_dc.DeleteDC()
        except Exception:
            pass
        try:
            win32gui.ReleaseDC(hwnd, hwnd_dc)
        except Exception:
            pass


def _is_blank(im):
    """True for an all-black capture (PrintWindow failed on a hidden/minimized window)."""
    try:
        g = im.convert("L")
        lo, hi = g.getextrema()
        return hi < 10
    except Exception:
        return True


def _dwm_visible_rect(hwnd):
    """DWM visible frame bounds: the pixels Windows Graphics Capture returns."""
    try:
        rc = wintypes.RECT()
        hr = ctypes.windll.dwmapi.DwmGetWindowAttribute(
            wintypes.HWND(int(hwnd)), wintypes.DWORD(9), ctypes.byref(rc), ctypes.sizeof(rc))
        if hr == 0 and rc.right - rc.left > 30 and rc.bottom - rc.top > 30:
            return [int(rc.left), int(rc.top), int(rc.right), int(rc.bottom)]
    except Exception:
        pass
    return None


def _grab_wgc_once(hwnd, timeout=0.8):
    """Try one Windows Graphics Capture frame; returns a PIL image or None."""
    try:
        from windows_capture import WindowsCapture
    except Exception:
        return None
    got = {}
    ev = threading.Event()
    try:
        cap = WindowsCapture(window_hwnd=int(hwnd), cursor_capture=False,
                             draw_border=False, minimum_update_interval=10)

        @cap.event
        def on_frame_arrived(frame, capture_control):
            try:
                arr = frame.frame_buffer
                if getattr(arr, "shape", None) is not None and len(arr.shape) == 3 and arr.shape[2] == 4:
                    im = Image.frombuffer("RGB", (int(frame.width), int(frame.height)),
                                          arr.tobytes(), "raw", "BGRX", 0, 1).copy()
                else:
                    im = Image.fromarray(arr).convert("RGB")
                if "im" not in got:
                    got["im"] = im
            except Exception as e:
                got.setdefault("error", "%s: %s" % (type(e).__name__, e))
            finally:
                ev.set()

        @cap.event
        def on_closed():
            got.setdefault("error", "WGC capture session closed")
            ev.set()

        ctrl = cap.start_free_threaded()
        ev.wait(timeout)
        try:
            ctrl.stop()
            ctrl.wait()
        except Exception:
            pass
        return got.get("im")
    except Exception:
        return None


def grab_thumbnail(hwnd, size=WW.THUMB_SIZE):
    """Cheap background thumbnail used by WindowStateWatcher pixel checks."""
    try:
        if win32gui.IsIconic(hwnd):
            return None
        rect = win32gui.GetWindowRect(hwnd)
        l, t, r, b = [int(v) for v in rect]
        w, h = r - l, b - t
        if w < 2 or h < 2:
            return None
        im = _print_window_bitmap(hwnd, w, h)
        if im is None or _is_blank(im):
            im = _grab_wgc_once(hwnd)
        if im is None or _is_blank(im):
            return None
        return im.convert("L").resize(tuple(size))
    except Exception:
        return None


def capture_window(win, max_side=1280, maximize=False, jpeg_quality=78,
                   input_mode=None, allow_screen_fallback=None):
    """Capture the window without stealing focus/foreground in background mode.

    Background mode never calls SetForegroundWindow or moves the pointer; it
    captures the window's own surface with PrintWindow(PW_RENDERFULLCONTENT)
    and falls back to a one-shot Windows Graphics Capture frame when
    PrintWindow returns blank.  A foreground screen-grab crop is only used for
    explicit legacy system mode (or when the caller allows it) because it can
    contain occluding windows and would not be the target's own surface.
    ``maximize=True`` is an explicit request and still resizes/activates the
    window; the default does neither.
    """
    hwnd = win["hwnd"]
    mode = str(input_mode or "background")
    background = mode != "system"
    if allow_screen_fallback is None:
        allow_screen_fallback = not background
    if maximize:
        bring_to_front(hwnd, maximize=True)
    if win32gui.IsIconic(hwnd):
        raise RuntimeError("WINDOW_MINIMIZED: 目标窗口已最小化；后台模式不会把它恢复到前台，请先手动恢复窗口")
    rect = win32gui.GetWindowRect(hwnd)
    l, t, r, b = [int(v) for v in rect]
    w, h = max(1, r - l), max(1, b - t)
    im = _print_window_bitmap(hwnd, w, h)
    backend = "printwindow"
    cap_rect = [l, t, r, b]
    if im is None or _is_blank(im):
        wgc_im = _grab_wgc_once(hwnd)
        if wgc_im is not None and not _is_blank(wgc_im) and wgc_im.width >= 2 and wgc_im.height >= 2:
            im = wgc_im
            backend = "wgc"
            cap_rect = _dwm_visible_rect(hwnd) or [l, t, r, b]
        else:
            im = None
    if im is None and allow_screen_fallback:
        try:
            im = ImageGrab.grab(bbox=(l, t, r, b), all_screens=True)
            backend = "grab"
            cap_rect = [l, t, r, b]
        except Exception:
            im = None
    if im is None:
        raise RuntimeError("capture failed for hwnd %s: background capture returned blank "
                           "(window hidden/minimized/DRM or unsupported renderer)" % hwnd)
    if im.width < 2 or im.height < 2:
        raise RuntimeError("captured empty frame")
    sw, sh = im.size
    scale = min(1.0, float(max_side) / max(sw, sh))
    fw = max(64, int(round(sw * scale)))
    fh = max(64, int(round(sh * scale)))
    if (fw, fh) != (sw, sh):
        im = im.resize((fw, fh), Image.BILINEAR)
    buf = io.BytesIO()
    im.save(buf, format="JPEG", quality=jpeg_quality)
    data_url = "data:image/jpeg;base64," + base64.b64encode(buf.getvalue()).decode("ascii")
    return {
        "data_url": data_url,
        "frame_w": fw, "frame_h": fh,
        "win_w": sw, "win_h": sh,
        "rect": cap_rect,
        "backend": backend,
        "input_mode": mode,
    }


def save_frame_jpeg(cap, path):
    b64 = cap["data_url"].split(",", 1)[1]
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    with open(path, "wb") as f:
        f.write(base64.b64decode(b64))
    return path


# ---------------------------------------------------------------------------
# Real input synthesis
# ---------------------------------------------------------------------------
VK = {
    "enter": 0x0D, "return": 0x0D, "tab": 0x09, "esc": 0x1B, "escape": 0x1B,
    "space": 0x20, "backspace": 0x08, "delete": 0x2E, "del": 0x2E,
    "insert": 0x2D, "home": 0x24, "end": 0x23,
    "pageup": 0x21, "pgup": 0x21, "pagedown": 0x22, "pgdn": 0x22,
    "up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27,
    "ctrl": 0x11, "control": 0x11, "alt": 0x12, "shift": 0x10, "win": 0x5B,
    "capslock": 0x14, "printscreen": 0x2C, "pause": 0x13,
    "f1": 0x70, "f2": 0x71, "f3": 0x72, "f4": 0x73, "f5": 0x74, "f6": 0x75,
    "f7": 0x76, "f8": 0x77, "f9": 0x78, "f10": 0x79, "f11": 0x7A, "f12": 0x7B,
    "+": 0xBB, "-": 0xBD, "=": 0xBB, ",": 0xBC, ".": 0xBE, "/": 0xBF,
    ";": 0xBA, "'": 0xDE, "[": 0xDB, "]": 0xDD, "\\": 0xDC, "`": 0xC0,
}


def _vk_of(name):
    k = (name or "").strip().lower()
    if not k:
        return None
    if k in VK:
        return VK[k]
    if len(k) == 1:
        c = k.upper()
        if "A" <= c <= "Z" or "0" <= c <= "9":
            return ord(c)
    return None


def _tap_vk(vk, hold=0.03):
    _send_inputs([_key_input(vk=vk)])
    time.sleep(hold)
    _send_inputs([_key_input(vk=vk, flags=KEYEVENTF_KEYUP)])
    time.sleep(0.02)


def send_key_combo(combo):
    parts = [p.strip() for p in str(combo).replace(" ", "").split("+") if p.strip()]
    if not parts:
        raise ValueError("empty key")
    vks = []
    for p in parts:
        vk = _vk_of(p)
        if vk is None:
            raise ValueError("unknown key %r" % p)
        vks.append(vk)
    mods, main = vks[:-1], vks[-1]
    for m in mods:
        _send_inputs([_key_input(vk=m)])
        time.sleep(0.02)
    try:
        _tap_vk(main)
    finally:
        for m in reversed(mods):
            _send_inputs([_key_input(vk=m, flags=KEYEVENTF_KEYUP)])
            time.sleep(0.01)


def send_text(text):
    text = str(text)
    for ch in text:
        if ch == "\n":
            _tap_vk(0x0D)
            continue
        if ch == "\r":
            continue
        if ch == "\t":
            _tap_vk(0x09)
            continue
        code = ord(ch)
        if code > 0xFFFF:
            code -= 0x10000
            units = [0xD800 + (code >> 10), 0xDC00 + (code & 0x3FF)]
        else:
            units = [code]
        for u in units:
            _send_inputs([_key_input(scan=u, flags=KEYEVENTF_UNICODE)])
            time.sleep(0.006)
            _send_inputs([_key_input(scan=u, flags=KEYEVENTF_UNICODE | KEYEVENTF_KEYUP)])
            time.sleep(0.006)


def _click(px, py, right=False, count=1):
    user32.SetCursorPos(int(px), int(py))
    time.sleep(0.04)
    down = MOUSEEVENTF_RIGHTDOWN if right else MOUSEEVENTF_LEFTDOWN
    up = MOUSEEVENTF_RIGHTUP if right else MOUSEEVENTF_LEFTUP
    for i in range(count):
        _send_inputs([_mouse_input(down)])
        time.sleep(0.02)
        _send_inputs([_mouse_input(up)])
        if i + 1 < count:
            time.sleep(0.08)
    time.sleep(0.03)


def _cursor_pos():
    p = wintypes.POINT()
    user32.GetCursorPos(ctypes.byref(p))
    return int(p.x), int(p.y)


def _drag(px1, py1, px2, py2):
    user32.SetCursorPos(int(px1), int(py1))
    time.sleep(0.05)
    _send_inputs([_mouse_input(MOUSEEVENTF_LEFTDOWN)])
    time.sleep(0.06)
    steps = 12
    for i in range(1, steps + 1):
        x = int(px1 + (px2 - px1) * i / steps)
        y = int(py1 + (py2 - py1) * i / steps)
        user32.SetCursorPos(x, y)
        time.sleep(0.015)
    time.sleep(0.05)
    _send_inputs([_mouse_input(MOUSEEVENTF_LEFTUP)])
    time.sleep(0.05)


# ---------------------------------------------------------------------------
# Action parsing + execution
# ---------------------------------------------------------------------------
def parse_control_json(text):
    t = (text or "").strip()
    if t.startswith("```"):
        i = t.find("\n")
        if i >= 0:
            t = t[i + 1:]
        j = t.rfind("```")
        if j >= 0:
            t = t[:j]
        t = t.strip()
    start = t.find("{")
    if start < 0:
        return None
    depth = 0
    in_str = False
    esc = False
    for i in range(start, len(t)):
        c = t[i]
        if in_str:
            if esc:
                esc = False
            elif c == "\\":
                esc = True
            elif c == '"':
                in_str = False
            continue
        if c == '"':
            in_str = True
        elif c == "{":
            depth += 1
        elif c == "}":
            depth -= 1
            if depth == 0:
                try:
                    act = json.loads(t[start:i + 1])
                except Exception:
                    return None
                if not isinstance(act, dict):
                    return None
                a = str(act.get("action") or "").strip()
                if not a:
                    return None
                act["action"] = a
                return act
    return None


def describe_action(act):
    a = act.get("action", "")
    if a in ("click", "double_click", "right_click"):
        return "%s at (%s,%s)" % (a, act.get("x"), act.get("y"))
    if a == "drag":
        return "drag (%s,%s)->(%s,%s)" % (act.get("x"), act.get("y"), act.get("x2"), act.get("y2"))
    if a == "type":
        return "type %s" % act.get("text", "")
    if a == "key":
        return "key %s" % act.get("key", "")
    if a == "scroll":
        return "scroll at (%s,%s) dy=%s" % (act.get("x"), act.get("y"), act.get("dy"))
    if a == "wait":
        return "wait"
    if a == "done":
        return "done: %s" % act.get("summary", "")
    return a


def _as_int(v):
    try:
        return int(round(float(v)))
    except Exception:
        return None


def _repeat_count(act, maximum=20):
    """Clamp the optional key-batch count; malformed values mean one press."""
    n = _as_int((act or {}).get("repeat")) if isinstance(act, dict) else None
    if n is None:
        return 1
    return max(1, min(int(maximum), n))


def execute_action(act, win, frame_w, frame_h, rect=None, fixed_rect=False, coord_space="pixel",
                   input_mode="background"):
    """Execute one control action against the target window. Returns a dict.

    ``rect`` is the screen region the captured frame covers (it may be cropped,
    e.g. browser chrome stripped).  When ``fixed_rect`` is true that region is
    trusted as-is; otherwise the live window rect is re-read (the window may
    have moved since it was enumerated).  ``coord_space`` is either "pixel"
    (x/y in frame pixels) or "norm1000" (x/y in 0..1000 normalized units,
    which is how the vision model actually answers).

    ``input_mode`` defaults to "background": PostMessage window messages; it
    never moves the host pointer, never uses the system keyboard queue and
    never changes the foreground window.  "system_gated" uses SendInput only
    after an explicit opt-in and a user-activity quiet gap check; the legacy
    "system" mode is kept for explicit old callers only.
    """
    a = str(act.get("action") or "").strip()
    input_mode = str(input_mode or "background")
    res = {"executed": False, "action": a, "describe": describe_action(act),
           "input_mode": input_mode}
    if rect is None:
        rect = list(win["rect"]) if win else list(win32gui.GetWindowRect(win32gui.GetForegroundWindow()))
    l, t, r, b = rect
    if win and not fixed_rect:
        # re-read the live rect: the window may have moved since enumeration
        try:
            rl, rt, rr, rb = win32gui.GetWindowRect(win["hwnd"])
            l, t, r, b = int(rl), int(rt), int(rr), int(rb)
            rect = [l, t, r, b]
        except Exception:
            pass

    def to_phys(x, y):
        fx = _as_int(x)
        fy = _as_int(y)
        if fx is None or fy is None:
            return None
        if coord_space == "norm1000":
            # model answers in a 0..1000 grid: map onto the frame, then onto screen
            fx = int(round(fx / 1000.0 * (frame_w or 1000)))
            fy = int(round(fy / 1000.0 * (frame_h or 1000)))
        if frame_w and frame_h:
            fpsx = l + int(round(fx * (r - l) / float(frame_w)))
            fpsy = t + int(round(fy * (b - t) / float(frame_h)))
        else:
            fpsx, fpsy = fx, fy
        fpsx = max(l + 1, min(r - 2, fpsx))
        fpsy = max(t + 1, min(b - 2, fpsy))
        return fpsx, fpsy

    def background_failed(exc):
        res.update(executed=False, dispatched=False,
                   error=str(exc), error_code=str(exc).split(":", 1)[0])
        return res

    def system_gate():
        """Check the quiet gap before the first system side effect."""
        if input_mode != "system_gated":
            return None
        ok, info = BI.activity().wait_for_quiet(500, 1000, keyboard_only=False)
        if not ok:
            res.update(executed=False, dispatched=False, error=info.get("error", "USER_ACTIVE"),
                       error_code=info.get("code", "USER_ACTIVE"), user_gap=info)
            return False
        if win and int(win.get("hwnd") or 0):
            hwnd = int(win["hwnd"])
            if win32gui.GetForegroundWindow() != hwnd:
                bring_to_front(hwnd)
                ok, info = BI.activity().wait_for_quiet(500, 1000, keyboard_only=False)
                if not ok:
                    res.update(executed=False, dispatched=False,
                               error=info.get("error", "USER_ACTIVE"),
                               error_code=info.get("code", "USER_ACTIVE"), user_gap=info)
                    return False
            if win32gui.GetForegroundWindow() != hwnd:
                res.update(executed=False, dispatched=False,
                           error="WINDOW_NOT_FOREGROUND: 系统输入要求目标窗口位于前台；"
                                 "未能激活它，未发送输入",
                           error_code="WINDOW_NOT_FOREGROUND")
                return False
        res["user_gap"] = info
        return True

    try:
        if a in ("click", "double_click", "right_click"):
            p = to_phys(act.get("x"), act.get("y"))
            if p is None:
                res["error"] = "%s needs numeric x/y" % a
                return res
            if input_mode == "background":
                if not win:
                    res.update(error="UNSUPPORTED: 后台点击需要具体窗口，不能用于整个桌面")
                    return res
                try:
                    detail = BI.click(int(win["hwnd"]), int(p[0]), int(p[1]),
                                      button=("right" if a == "right_click" else "left"),
                                      count=(2 if a == "double_click" else 1))
                    res.update(executed=True, dispatched=True, target={"x": p[0], "y": p[1]}, **detail)
                except Exception as e:
                    background_failed(e)
                return res
            gate = system_gate()
            if gate is False:
                return res
            if win:
                bring_to_front(win["hwnd"])
            _click(p[0], p[1], right=(a == "right_click"), count=(2 if a == "double_click" else 1))
            res.update(executed=True, dispatched=True, target={"x": p[0], "y": p[1]})
            return res
        if a == "drag":
            p1 = to_phys(act.get("x"), act.get("y"))
            p2 = to_phys(act.get("x2"), act.get("y2"))
            if p1 is None or p2 is None:
                res["error"] = "drag needs numeric x/y/x2/y2"
                return res
            if input_mode == "background":
                if not win:
                    res.update(error="UNSUPPORTED: 后台拖拽需要具体窗口，不能用于整个桌面")
                    return res
                try:
                    detail = BI.drag(int(win["hwnd"]), int(p1[0]), int(p1[1]),
                                     int(p2[0]), int(p2[1]))
                    res.update(executed=True, dispatched=True,
                               target={"x": p1[0], "y": p1[1]},
                               target2={"x": p2[0], "y": p2[1]}, **detail)
                except Exception as e:
                    background_failed(e)
                return res
            gate = system_gate()
            if gate is False:
                return res
            if win:
                bring_to_front(win["hwnd"])
            _drag(p1[0], p1[1], p2[0], p2[1])
            res.update(executed=True, dispatched=True, target={"x": p1[0], "y": p1[1]},
                       target2={"x": p2[0], "y": p2[1]})
            return res
        if a == "type":
            text = act.get("text")
            if not isinstance(text, str) or text == "":
                res["error"] = "type needs non-empty text"
                return res
            if input_mode == "background":
                if not win:
                    res.update(error="UNSUPPORTED: 后台键入需要具体窗口，不能用于整个桌面")
                    return res
                try:
                    detail = BI.type_text(int(win["hwnd"]), text)
                    res.update(executed=True, dispatched=True, text=text, **detail)
                except Exception as e:
                    background_failed(e)
                return res
            gate = system_gate()
            if gate is False:
                return res
            if win:
                bring_to_front(win["hwnd"])
            send_text(text)
            res.update(executed=True, dispatched=True, text=text)
            return res
        if a == "key":
            key = act.get("key")
            if not isinstance(key, str) or not key.strip():
                res["error"] = "key needs a key name"
                return res
            repeat = _repeat_count(act)
            if input_mode == "background":
                if not win:
                    res.update(error="UNSUPPORTED: 后台按键需要具体窗口，不能用于整个桌面")
                    return res
                try:
                    detail = None
                    for i in range(repeat):
                        detail = BI.key_combo(int(win["hwnd"]), key)
                        if i + 1 < repeat:
                            time.sleep(0.015)
                    res.update(executed=True, dispatched=True, key=key,
                               repeat=repeat, **detail)
                except Exception as e:
                    background_failed(e)
                return res
            gate = system_gate()
            if gate is False:
                return res
            if win:
                bring_to_front(win["hwnd"])
            for i in range(repeat):
                send_key_combo(key)
                if i + 1 < repeat:
                    time.sleep(0.015)
            res.update(executed=True, dispatched=True, key=key, repeat=repeat)
            return res
        if a == "scroll":
            p = to_phys(act.get("x"), act.get("y")) if (act.get("x") is not None and act.get("y") is not None) else None
            if p is None:
                p = ((l + r) // 2, (t + b) // 2)
            dy = _as_int(act.get("dy"))
            if dy is None:
                dy = 3
            if input_mode == "background":
                if not win:
                    res.update(error="UNSUPPORTED: 后台滚轮需要具体窗口，不能用于整个桌面")
                    return res
                try:
                    detail = BI.background_scroll(int(win["hwnd"]), int(p[0]), int(p[1]), dy)
                    res.update(executed=True, dispatched=True,
                               target={"x": p[0], "y": p[1]}, **detail)
                except Exception as e:
                    background_failed(e)
                return res
            gate = system_gate()
            if gate is False:
                return res
            if win:
                bring_to_front(win["hwnd"])
            user32.SetCursorPos(int(p[0]), int(p[1]))
            time.sleep(0.02)
            # dy > 0 means scroll down
            notches = max(1, min(30, abs(dy)))
            for _ in range(notches):
                _send_inputs([_mouse_input(MOUSEEVENTF_WHEEL, -120 if dy > 0 else 120)])
                # 20ms per notch made a dy=300 scroll take 600ms on its own.
                # Keep a small pacing gap so Chrome does not coalesce/drop the
                # events, without making every scroll step slower than 1s.
                time.sleep(0.01)
            res.update(executed=True, dispatched=True, target={"x": p[0], "y": p[1]}, dy=dy)
            return res
        if a == "wait":
            time.sleep(0.25)
            res.update(executed=True, waited_ms=250)
            return res
        if a == "done":
            res.update(executed=True, done=True, summary=act.get("summary", ""))
            return res
    except Exception as e:
        res["error"] = "%s: %s" % (type(e).__name__, e)
        return res
    res["error"] = "unsupported action %r" % a
    return res


# ---------------------------------------------------------------------------
# Vision model client
# ---------------------------------------------------------------------------
SCREEN_SYSTEM = (
    "你是一个电脑操作 Agent 的视觉前端。用户给出当前应用窗口的截图，以及一条操作指令（可能为空）。"
    "请只输出一个极简的 JSON 控制字段，不要输出任何其他文字、markdown 或解释。必须严格符合下列格式之一：\n"
    '{"action":"click","x":整数,"y":整数}  屏幕坐标(像素，左上角为0,0，相对于这张截图)点击\n'
    '{"action":"double_click","x":整数,"y":整数}\n'
    '{"action":"right_click","x":整数,"y":整数}\n'
    '{"action":"drag","x":整数,"y":整数,"x2":整数,"y2":整数}\n'
    '{"action":"type","text":"要输入的文本"}\n'
    '{"action":"key","key":"Enter"}  按键，如 Enter/Tab/Esc/Ctrl+C/Alt+F4\n'
    '{"action":"scroll","x":整数,"y":整数,"dy":整数}  dy>0向下滚\n'
    '{"action":"wait"}  不确定时等待\n'
    '{"action":"done","summary":"一句话说明已完成"}\n'
    "坐标必须落在截图分辨率范围内（用户消息里会给出截图宽高）。只输出一个 JSON 对象。"
)


def default_cfg():
    return {
        "base_url": os.environ.get("OMNI_BASE_URL") or "http://127.0.0.1:19007/v1",
        "api_key": os.environ.get("OMNI_API_KEY") or "demo",
        "model": os.environ.get("OMNI_MODEL") or "qwen3.8-flash-next",
        "max_tokens": int(os.environ.get("OMNI_MAX_TOKENS") or 160),
        "timeout_sec": int(os.environ.get("OMNI_TIMEOUT_SEC") or 90),
    }


def request_action(cfg, frame, instruction, history):
    fw, fh = frame["frame_w"], frame["frame_h"]
    user_text = "截图尺寸 %dx%d（窗口: %s）。" % (fw, fh, frame.get("window_title") or "")
    if history:
        user_text += "已执行动作： " + " ; ".join(history[-6:]) + "。"
    if instruction:
        user_text += "操作指令：" + instruction + "。"
    else:
        user_text += "根据画面给出下一步最合理的控制字段。"
    parts = [
        {"type": "text", "text": user_text},
        {"type": "image_url", "image_url": {"url": frame["data_url"]}},
    ]
    messages = [{"role": "system", "content": SCREEN_SYSTEM},
                {"role": "user", "content": parts}]
    body = {
        "model": cfg["model"], "messages": messages,
        "max_tokens": int(cfg.get("max_tokens") or 160), "temperature": 0,
        "chat_template_kwargs": {"enable_thinking": False},
    }
    headers = {"Content-Type": "application/json"}
    if cfg.get("api_key"):
        headers["Authorization"] = "Bearer " + cfg["api_key"]
    url = cfg["base_url"].rstrip("/") + "/chat/completions"
    req = urllib.request.Request(url, data=json.dumps(body).encode("utf-8"), headers=headers)
    t0 = time.time()
    with urllib.request.urlopen(req, timeout=float(cfg.get("timeout_sec") or 90)) as resp:
        raw = json.loads(resp.read().decode("utf-8"))
    answer = ""
    try:
        answer = (raw["choices"][0]["message"]["content"] or "").strip()
    except Exception:
        pass
    return answer, int((time.time() - t0) * 1000), raw.get("usage")


# ---------------------------------------------------------------------------
# High-level single step + autonomous loop (shared by HTTP service and plugin)
# ---------------------------------------------------------------------------
class Engine:
    def __init__(self, cfg=None, input_mode="background", watch=True):
        self.cfg = dict(cfg or default_cfg())
        self.lock = threading.RLock()
        self.target = None          # window dict
        self.steps = []
        self.running = False
        self.goal = ""
        self.error = ""
        self.stop_evt = threading.Event()
        self.last_frame = None
        self._run_thread = None
        # Model-facing plugin tools default to background window messages:
        # no host pointer/keyboard, no foreground change.  "system_gated" is
        # only used when a caller explicitly opts in.
        self.input_mode = str(input_mode or "background")
        self.watch = bool(watch)
        self.watch_timeout_ms = 400
        self.watch_settle_ms = 80
        self._watchers = {}
        self._watchers_lock = threading.Lock()

    # -- window-state observation ------------------------------------------
    def _watcher_for(self, hwnd):
        if not self.watch or not hwnd:
            return None
        hwnd = int(hwnd)
        with self._watchers_lock:
            w = self._watchers.get(hwnd)
            if w is not None and getattr(w, "_started", False):
                return w
            try:
                w = WW.WindowStateWatcher(hwnd, settle_ms=self.watch_settle_ms,
                                          thumb_fn=grab_thumbnail)
                w.start()
            except Exception:
                w = None
            if w is not None:
                self._watchers[hwnd] = w
            return w

    def close_watchers(self):
        with self._watchers_lock:
            ws = list(self._watchers.values())
            self._watchers = {}
        for w in ws:
            try:
                w.stop()
            except Exception:
                pass

    def _observe_baseline(self, hwnd):
        w = self._watcher_for(hwnd)
        if w is None:
            return None, None
        try:
            return w, w.snapshot()
        except Exception:
            return w, None

    def _observe_change(self, watcher, baseline, timeout_ms=None, settle_ms=None):
        if watcher is None or baseline is None:
            return None
        try:
            return watcher.wait_change(
                timeout_ms=int(timeout_ms if timeout_ms is not None else self.watch_timeout_ms),
                settle_ms=(self.watch_settle_ms if settle_ms is None else settle_ms),
                baseline=baseline)
        except Exception as e:
            return {"changed": False, "error": "%s: %s" % (type(e).__name__, e)}

    # -- window targeting ---------------------------------------------------
    def select(self, selector=None, hwnd=None, maximize=False, activate=False):
        win = find_window(selector=selector, hwnd=hwnd)
        if not win:
            return None
        # Background by default: selecting a window for observation must not
        # bring it to the foreground or steal focus from the user.
        if maximize:
            bring_to_front(win["hwnd"], maximize=True)
            win = find_window(hwnd=win["hwnd"]) or win
        elif activate:
            bring_to_front(win["hwnd"])
            win = find_window(hwnd=win["hwnd"]) or win
        with self.lock:
            self.target = win
        return win

    def resolve_target(self, selector=None, hwnd=None):
        if selector or hwnd:
            win = self.select(selector=selector, hwnd=hwnd)
            if not win:
                raise RuntimeError("找不到目标窗口: %r" % (selector or hwnd))
            return win
        with self.lock:
            tgt = self.target
        if tgt:
            win = find_window(hwnd=tgt["hwnd"])
            if win:
                with self.lock:
                    self.target = win
                return win
        win = self.select()
        if not win:
            raise RuntimeError("没有可用窗口")
        return win

    # -- capture ------------------------------------------------------------
    def shot(self, selector=None, hwnd=None, maximize=False, max_side=1280):
        win = self.resolve_target(selector=selector, hwnd=hwnd)
        t0 = time.time()
        cap = capture_window(win, max_side=max_side or 1280, maximize=maximize,
                             input_mode=self.input_mode)
        with self.lock:
            self.last_frame = cap
            self.current_window = win
        cap["window"] = _public_win(win)
        cap["window_title"] = win["title"]
        cap["capture_ms"] = int((time.time() - t0) * 1000)
        return cap

    # -- one model step -----------------------------------------------------
    def _recent_history(self):
        out = []
        for s in self.steps[-6:]:
            if isinstance(s, dict) and s.get("action"):
                out.append(describe_action(s["action"]))
        return out

    VISUAL_ACTIONS = frozenset(("click", "double_click", "right_click", "drag",
                                "type", "key", "scroll"))

    def step(self, instruction="", execute=True, selector=None, hwnd=None,
             maximize=False, max_side=1280, history=None, input_mode=None,
             watch=None, watch_timeout_ms=None, watch_settle_ms=None):
        t0 = time.time()
        mode = str(input_mode or self.input_mode or "background")
        do_watch = self.watch if watch is None else bool(watch)
        win = self.resolve_target(selector=selector, hwnd=hwnd)
        with self.lock:
            hist = list(history) if history is not None else self._recent_history()
        cap = self.shot(selector=None, hwnd=win["hwnd"], maximize=maximize, max_side=max_side)
        answer, model_ms, usage = request_action(self.cfg, cap, instruction, hist)
        act = parse_control_json(answer)
        step = {
            "answer": answer, "action": act, "model_ms": model_ms,
            "capture_ms": cap["capture_ms"],
            "window": cap["window"],
            "usage": usage,
            "executed": False,
            "input_mode": mode,
        }
        if act is None:
            step["error"] = "模型输出未能解析为控制字段"
        else:
            a = str(act.get("action") or "")
            # Snapshot the window *before* acting, so the comparison after the
            # action is against the exact frame the model just looked at.
            watcher = baseline = None
            if execute and do_watch and a in self.VISUAL_ACTIONS:
                watcher, baseline = self._observe_baseline(win["hwnd"])
            t_act = time.time()
            if execute:
                ex = execute_action(act, win, cap["frame_w"], cap["frame_h"],
                                    rect=cap["rect"], input_mode=mode)
                step["exec"] = ex
                step["executed"] = bool(ex.get("executed"))
                if ex.get("error"):
                    step["error"] = ex["error"]
            else:
                step["exec"] = {"executed": False, "describe": describe_action(act),
                                "note": "execute=false (dry run)"}
            step["exec_ms"] = int(round((time.time() - t_act) * 1000))
            if execute and watcher is not None and step["executed"]:
                info = self._observe_change(watcher, baseline,
                                            timeout_ms=watch_timeout_ms,
                                            settle_ms=watch_settle_ms)
                if info is not None:
                    step["watch"] = info
                    if info.get("changed") and not info.get("closed"):
                        if isinstance(step["exec"], dict):
                            step["exec"]["window_changed"] = True
            if execute and a == "wait":
                time.sleep(0.25)
        step["latency_ms"] = int((time.time() - t0) * 1000)
        step["image"] = cap["data_url"]
        step["frame_w"] = cap["frame_w"]
        step["frame_h"] = cap["frame_h"]
        return step

    # -- autonomous loop ----------------------------------------------------
    def start_run(self, goal, max_steps=8, execute=True, selector=None, hwnd=None,
                  maximize=False, max_side=1280, settle_ms=350):
        with self.lock:
            if self.running:
                raise RuntimeError("已有任务在运行")
            self.running = True
            self.goal = goal or ""
            self.steps = []
            self.error = ""
            self.stop_evt.clear()
        self._run_thread = threading.Thread(
            target=self._run_loop,
            kwargs=dict(goal=goal, max_steps=max(1, min(40, int(max_steps))),
                        execute=execute, selector=selector, hwnd=hwnd,
                        maximize=maximize, max_side=max_side, settle_ms=settle_ms),
            daemon=True)
        self._run_thread.start()

    def _run_loop(self, goal, max_steps, execute, selector, hwnd, maximize, max_side, settle_ms):
        done = False
        final = ""
        try:
            win = self.resolve_target(selector=selector, hwnd=hwnd)
            last_acts = []
            for i in range(max_steps):
                if self.stop_evt.is_set():
                    break
                hist = self._recent_history()
                st = self.step(instruction=goal,
                               execute=execute, hwnd=win["hwnd"],
                               maximize=(maximize and i == 0), max_side=max_side, history=hist,
                               watch_timeout_ms=settle_ms)
                st["index"] = i + 1
                with self.lock:
                    self.steps.append({k: v for k, v in st.items() if k != "image"})
                    self.last_frame = {
                        "data_url": st["image"], "frame_w": st["frame_w"],
                        "frame_h": st["frame_h"],
                    }
                act = st.get("action") or {}
                a = act.get("action")
                if a == "done":
                    done = True
                    final = act.get("summary") or "已完成"
                    break
                if a in ("wait", "done"):
                    pass
                else:
                    last_acts.append(json.dumps({k: act.get(k) for k in ("action", "x", "y", "text", "key", "dy", "summary") if act.get(k) is not None}, ensure_ascii=False))
                    # stuck: same single action three times in a row
                    if len(last_acts) >= 3 and last_acts[-1] == last_acts[-2] == last_acts[-3]:
                        final = "连续 3 次相同动作，已停止"
                        break
                if self.stop_evt.is_set():
                    break
                # When the state watcher observed the action's effect and the
                # UI already settled, do not sleep the old fixed settle_ms.
                if st.get("watch") is None and a not in ("done", "wait"):
                    time.sleep(max(0, settle_ms) / 1000.0)
            if not done and not final:
                if self.stop_evt.is_set():
                    final = "已手动停止"
                else:
                    final = "达到最大步数 %d" % max_steps
            with self.lock:
                self.result = {"done": done, "final": final}
        except Exception as e:
            with self.lock:
                self.error = "%s: %s" % (type(e).__name__, e)
        finally:
            with self.lock:
                self.running = False
            self.close_watchers()

    def stop(self):
        self.stop_evt.set()

    def state(self, with_image=False):
        with self.lock:
            out = {
                "running": self.running,
                "goal": self.goal,
                "error": self.error,
                "steps": list(self.steps),
                "target": _public_win(self.target) if self.target else None,
                "result": getattr(self, "result", None),
                "cfg": {"base_url": self.cfg.get("base_url"), "model": self.cfg.get("model"),
                        "max_tokens": self.cfg.get("max_tokens")},
            }
            lf = self.last_frame
        if lf is not None:
            out["frame_w"] = lf.get("frame_w")
            out["frame_h"] = lf.get("frame_h")
            if with_image:
                out["image"] = lf.get("data_url")
        return out


def _public_win(w):
    if not w:
        return None
    return {k: w.get(k) for k in ("hwnd", "title", "class", "proc", "pid", "rect", "w", "h", "minimized")}


# ---------------------------------------------------------------------------
# HTTP service
# ---------------------------------------------------------------------------
def make_handler(engine, live=None, session=None):
    class H(BaseHTTPRequestHandler):
        server_version = "MiniCodeCU/1.0"

        def log_message(self, fmt, *args):
            pass

        def _send(self, code, obj):
            body = json.dumps(obj, ensure_ascii=False).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def _body(self):
            n = int(self.headers.get("Content-Length") or 0)
            if n <= 0:
                return {}
            try:
                return json.loads(self.rfile.read(n).decode("utf-8"))
            except Exception:
                return {}

        def do_GET(self):
            path = self.path.split("?", 1)[0]
            try:
                if path == "/health":
                    self._send(200, {"ok": True, "service": "computer-use",
                                     "pid": os.getpid(),
                                     "target": _public_win(engine.target)})
                    return
                if path == "/windows":
                    wins = list_windows()
                    self._send(200, {"ok": True, "windows": wins})
                    return
                if path == "/processes":
                    q = self.path.split("?", 1)[1] if "?" in self.path else ""
                    limit = 80
                    want = ""
                    for kv in q.split("&"):
                        if kv.startswith("limit="):
                            try:
                                limit = max(1, min(400, int(kv.split("=", 1)[1])))
                            except Exception:
                                pass
                        if kv.startswith("q="):
                            want = kv.split("=", 1)[1].strip().lower()
                    rows = []
                    for p in psutil.process_iter(["pid", "name", "memory_info", "cpu_percent"]):
                        try:
                            info = p.info
                            name = info.get("name") or ""
                            if want and want not in name.lower() and want not in str(info.get("pid")):
                                continue
                            mi = info.get("memory_info")
                            rows.append({
                                "pid": int(info.get("pid") or 0),
                                "name": name,
                                "mem_mb": round((mi.rss if mi else 0) / 1048576.0, 1),
                            })
                        except Exception:
                            continue
                    rows.sort(key=lambda r: -r["mem_mb"])
                    self._send(200, {"ok": True, "count": len(rows), "processes": rows[:limit]})
                    return
                if path == "/state":
                    q = self.path.split("?", 1)[1] if "?" in self.path else ""
                    self._send(200, engine.state(with_image=("image=1" in q)))
                    return
                if path == "/shot":
                    cap = engine.shot()
                    self._send(200, {"ok": True, **cap})
                    return
                if session is not None and path == "/live/session/state":
                    self._send(200, session.state())
                    return
                if session is not None and path == "/live/session/frame":
                    snap = session.snapshot()
                    if not snap or not snap.get("jpeg"):
                        self._send(404, {"ok": False, "error": "no session frame"})
                        return
                    jpg = snap["jpeg"]
                    snap_ts, snap_seq = snap["ts"], snap["seq"]
                    rect = snap.get("rect") or []
                    frm = snap.get("frame") or [0, 0]
                    self.send_response(200)
                    self.send_header("Content-Type", "image/jpeg")
                    self.send_header("Content-Length", str(len(jpg)))
                    self.send_header("Cache-Control", "no-store")
                    # The original MiniCode session's omni_look/omni_act tools
                    # need the geometry belonging to these exact JPEG bytes.
                    self.send_header("X-Omni-Snapshot-Ts", format(float(snap_ts), ".17g"))
                    self.send_header("X-Omni-Snapshot-Seq", str(int(snap_seq)))
                    self.send_header("X-Omni-Frame-Width", str(int(frm[0] or 0)))
                    self.send_header("X-Omni-Frame-Height", str(int(frm[1] or 0)))
                    self.send_header("X-Omni-Window-Rect", ",".join(str(int(v)) for v in rect))
                    self.send_header("X-Omni-Window-Hwnd", str(int(snap.get("hwnd") or 0)))
                    self.send_header("X-Omni-Input-Mode", str(snap.get("input_mode") or ""))
                    self.send_header("X-Omni-Capture-Backend", str(snap.get("capture_backend") or ""))
                    self.end_headers()
                    self.wfile.write(jpg)
                    return
                if path == "/live/frame":
                    jpg = live.stream.latest_jpeg() if (live and live.stream) else None
                    if not jpg:
                        self._send(404, {"ok": False, "error": "no frame"})
                        return
                    self.send_response(200)
                    self.send_header("Content-Type", "image/jpeg")
                    self.send_header("Content-Length", str(len(jpg)))
                    self.end_headers()
                    self.wfile.write(jpg)
                    return
                if live is not None and path.startswith("/live/"):
                    query = {}
                    if "?" in self.path:
                        try:
                            from urllib.parse import parse_qs
                            query = {k: v[0] for k, v in parse_qs(self.path.split("?", 1)[1]).items()}
                        except Exception:
                            query = {}
                    try:
                        out = live.handle_get(path, query)
                    except TypeError:
                        out = live.handle_get(path)
                    if out is not None:
                        self._send(200, out)
                        return
                self._send(404, {"ok": False, "error": "not found"})
            except Exception as e:
                self._send(200, {"ok": False, "error": "%s: %s" % (type(e).__name__, e)})

        def do_POST(self):
            path = self.path.split("?", 1)[0]
            body = self._body()
            try:
                if path == "/select":
                    win = engine.select(selector=body.get("selector"), hwnd=body.get("hwnd"),
                                        maximize=bool(body.get("maximize")))
                    if not win:
                        self._send(200, {"ok": False, "error": "找不到目标窗口"})
                        return
                    self._send(200, {"ok": True, "window": _public_win(win)})
                    return
                if path == "/config":
                    with engine.lock:
                        for k in ("base_url", "api_key", "model"):
                            if isinstance(body.get(k), str) and body.get(k).strip():
                                engine.cfg[k] = body[k].strip()
                        for k in ("max_tokens", "timeout_sec"):
                            if isinstance(body.get(k), (int, float)) and body[k] > 0:
                                engine.cfg[k] = int(body[k])
                        cfg = dict(engine.cfg)
                    self._send(200, {"ok": True, "cfg": {k: cfg.get(k) for k in ("base_url", "model", "max_tokens", "timeout_sec")},
                                     "has_key": bool(cfg.get("api_key"))})
                    return
                if path == "/shot":
                    cap = engine.shot(selector=body.get("selector"), hwnd=body.get("hwnd"),
                                      maximize=bool(body.get("maximize")))
                    self._send(200, {"ok": True, **cap})
                    return
                if path == "/step":
                    st = engine.step(instruction=(body.get("prompt") or "").strip(),
                                     execute=bool(body.get("execute", True)),
                                     selector=body.get("selector"), hwnd=body.get("hwnd"),
                                     maximize=bool(body.get("maximize")))
                    self._send(200, {"ok": True, **st})
                    return
                if path == "/run":
                    try:
                        engine.start_run(goal=(body.get("goal") or "").strip(),
                                         max_steps=body.get("max_steps") or 8,
                                         execute=bool(body.get("execute", True)),
                                         selector=body.get("selector"), hwnd=body.get("hwnd"),
                                         maximize=bool(body.get("maximize")))
                    except RuntimeError as e:
                        self._send(409, {"ok": False, "error": str(e)})
                        return
                    self._send(200, {"ok": True, "started": True})
                    return
                if path == "/stop":
                    engine.stop()
                    self._send(200, {"ok": True, "stopping": True})
                    return
                if session is not None and path.startswith("/live/session/"):
                    if path == "/live/session/start":
                        out = session.start(body)
                    elif path == "/live/session/task":
                        out = session.send_task(str(body.get("instruction") or body.get("text") or ""))
                    elif path == "/live/session/act":
                        out = session.act_local(body.get("action"), body.get("snapshot_ts"))
                    elif path == "/live/session/tree":
                        out = session.tree(body)
                    elif path == "/live/session/element":
                        out = session.element(body)
                    elif path == "/live/session/abort":
                        out = session.abort()
                    elif path == "/live/session/stop":
                        out = session.stop()
                    else:
                        out = None
                    if out is not None:
                        self._send(200, out)
                        return
                if live is not None and path.startswith("/live/"):
                    out = live.handle_post(path, body)
                    if out is not None:
                        self._send(200, out)
                        return
                self._send(404, {"ok": False, "error": "not found"})
            except Exception as e:
                self._send(200, {"ok": False, "error": "%s: %s" % (type(e).__name__, e)})

    return H


def serve(port=9022, host="127.0.0.1"):
    eng = Engine()
    live = None
    try:
        import live as live_mod
        live = live_mod.LiveService(eng.cfg)
    except Exception as e:  # pragma: no cover
        print("live stream service disabled: %s: %s" % (type(e).__name__, e), flush=True)
    session = None
    try:
        import session_live
        session = session_live.SessionService()
    except Exception as e:  # pragma: no cover
        print("session live service disabled: %s: %s" % (type(e).__name__, e), flush=True)
    srv = ThreadingHTTPServer((host, int(port)), make_handler(eng, live, session))
    print("computer-use engine listening on http://%s:%d" % (host, int(port)), flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        if session is not None:
            try:
                session.stop()
            except Exception:
                pass
        srv.server_close()


def main(argv):
    if len(argv) >= 2 and argv[1] == "serve":
        port = 9022
        if "--port" in argv:
            try:
                port = int(argv[argv.index("--port") + 1])
            except Exception:
                pass
        serve(port=port)
        return 0
    print("usage: engine.py serve [--port 9022]", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
