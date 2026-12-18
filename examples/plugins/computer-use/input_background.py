#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Low-interruption Windows input primitives for Omni.

The default path posts mouse/keyboard messages to the selected window.  It
does not move the host pointer, touch the keyboard queue or change foreground.
The optional system path uses the existing engine helpers and must pass a
user-activity quiet-gap check first.

The quiet-gap policy follows DeepSeek Harness computer-use: before a system
input, wait for 500 ms without external keyboard/mouse input, but no longer
than 1000 ms.  A still-active user makes the action fail before any side
effect (USER_ACTIVE).
"""
from __future__ import annotations

import ctypes
import threading
import time
import traceback
from ctypes import wintypes

import win32con
import win32gui
import win32process

user32 = ctypes.WinDLL("user32", use_last_error=True)
kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)

LRESULT = ctypes.c_ssize_t
HOOKPROC = ctypes.WINFUNCTYPE(LRESULT, ctypes.c_int, wintypes.WPARAM, wintypes.LPARAM)

WH_KEYBOARD_LL = 13
WH_MOUSE_LL = 14

WM_QUIT = 0x0012

_QUIET_MS = 500
_MAX_WAIT_MS = 1000

# Explicit signatures keep the Win32 error code meaningful (and avoid
# truncating HWND/LPARAM values on 64-bit Python).
user32.AttachThreadInput.argtypes = [wintypes.DWORD, wintypes.DWORD, wintypes.BOOL]
user32.AttachThreadInput.restype = wintypes.BOOL
user32.PeekMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND,
                                wintypes.UINT, wintypes.UINT, wintypes.UINT]
user32.PeekMessageW.restype = wintypes.BOOL
user32.SetFocus.argtypes = [wintypes.HWND]
user32.SetFocus.restype = wintypes.HWND
user32.GetGUIThreadInfo.argtypes = [wintypes.DWORD, ctypes.c_void_p]
user32.GetGUIThreadInfo.restype = wintypes.BOOL
user32.PostMessageW.argtypes = [wintypes.HWND, wintypes.UINT,
                                wintypes.WPARAM, wintypes.LPARAM]
user32.PostMessageW.restype = wintypes.BOOL
user32.CallNextHookEx.argtypes = [wintypes.HHOOK, ctypes.c_int,
                                  wintypes.WPARAM, wintypes.LPARAM]
user32.CallNextHookEx.restype = LRESULT
user32.GetMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND,
                               wintypes.UINT, wintypes.UINT]
user32.GetMessageW.restype = ctypes.c_int
user32.TranslateMessage.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.TranslateMessage.restype = wintypes.BOOL
user32.DispatchMessageW.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.DispatchMessageW.restype = LRESULT
user32.SetKeyboardState.argtypes = [ctypes.POINTER(wintypes.BYTE)]
user32.SetKeyboardState.restype = wintypes.BOOL
user32.GetKeyboardState.argtypes = [ctypes.POINTER(wintypes.BYTE)]
user32.GetKeyboardState.restype = wintypes.BOOL


def _post_message(hwnd: int, msg: int, wparam: int = 0, lparam: int = 0) -> None:
    """Post through the BOOL-returning Win32 API.

    pywin32's win32gui.PostMessage returns None even on success, so `if not
    win32gui.PostMessage(...)` misreports delivered messages as failures.
    Also declare the 64-bit LPARAM signature explicitly.
    """
    if not user32.PostMessageW(int(hwnd), int(msg), int(wparam), int(lparam)):
        raise RuntimeError("DISPATCH_FAILED: PostMessage 失败 (msg=0x%04X, "
                           "Win32 错误 %s)" % (int(msg), ctypes.get_last_error()))


class _KBDLLHOOKSTRUCT(ctypes.Structure):
    _fields_ = [
        ("vkCode", wintypes.DWORD),
        ("scanCode", wintypes.DWORD),
        ("flags", wintypes.DWORD),
        ("time", wintypes.DWORD),
        ("dwExtraInfo", ctypes.c_size_t),
    ]


class _MSLLHOOKSTRUCT(ctypes.Structure):
    _fields_ = [
        ("pt", wintypes.POINT),
        ("mouseData", wintypes.DWORD),
        ("flags", wintypes.DWORD),
        ("time", wintypes.DWORD),
        ("dwExtraInfo", ctypes.c_size_t),
    ]


class _UserActivity:
    """Records only timestamps of physical input; key values are never stored."""

    def __init__(self) -> None:
        self.started = threading.Event()
        self.last_all = 0.0
        self.last_keyboard = 0.0
        self.error = ""
        self._lock = threading.Lock()
        self._thread: threading.Thread | None = None
        self._ready = threading.Event()
        self._start_lock = threading.Lock()
        self._hook_kb = None
        self._hook_mouse = None
        # Keep the callbacks alive.  These names must not shadow the
        # _keyboard_proc/_mouse_proc bound methods used to create them.
        self._kb_cb = None
        self._mouse_cb = None

    def ensure_started(self) -> bool:
        with self._start_lock:
            if self._thread is not None and self._thread.is_alive():
                return self._ready.is_set() and not self.error
            if self._thread is not None:
                return self._ready.is_set() and not self.error
            self.error = ""
            self.started.clear()
            self._ready.clear()
            t = threading.Thread(target=self._run, name="omni-user-activity-hook",
                                 daemon=True)
            self._thread = t
            t.start()
        self._ready.wait(timeout=2.0)
        return self._ready.is_set() and not self.error

    def _mark(self, keyboard: bool) -> None:
        now = time.monotonic()
        with self._lock:
            self.last_all = now
            if keyboard:
                self.last_keyboard = now

    def _keyboard_proc(self, n_code, w_param, l_param):
        try:
            if n_code >= 0:
                info = ctypes.cast(l_param, ctypes.POINTER(_KBDLLHOOKSTRUCT)).contents
                # LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED.  Our own SendInput
                # events are injected as well, so they do not suppress the next
                # action as user activity.
                if not (int(info.flags) & 0x13):
                    self._mark(True)
        except Exception:
            pass
        return user32.CallNextHookEx(None, n_code, w_param, l_param)

    def _mouse_proc(self, n_code, w_param, l_param):
        try:
            if n_code >= 0 and w_param in (0x0200, 0x0201, 0x0202, 0x0203, 0x0204,
                                           0x0205, 0x0206, 0x0207, 0x0208, 0x0209,
                                           0x020A, 0x020E, 0x0100, 0x0101):
                info = ctypes.cast(l_param, ctypes.POINTER(_MSLLHOOKSTRUCT)).contents
                if not (int(info.flags) & 0x3):
                    self._mark(False)
        except Exception:
            pass
        return user32.CallNextHookEx(None, n_code, w_param, l_param)

    def _run(self) -> None:
        try:
            # Create this thread's message queue before installing the hooks.
            msg = wintypes.MSG()
            user32.PeekMessageW(ctypes.byref(msg), None, 0, 0, 0)
            self._kb_cb = HOOKPROC(self._keyboard_proc)
            self._mouse_cb = HOOKPROC(self._mouse_proc)
            user32.SetWindowsHookExW.argtypes = [ctypes.c_int, HOOKPROC,
                                                 wintypes.HINSTANCE, wintypes.DWORD]
            user32.SetWindowsHookExW.restype = wintypes.HHOOK
            self._hook_kb = user32.SetWindowsHookExW(WH_KEYBOARD_LL, self._kb_cb,
                                                      None, 0)
            self._hook_mouse = user32.SetWindowsHookExW(WH_MOUSE_LL, self._mouse_cb,
                                                         None, 0)
            if not self._hook_kb or not self._hook_mouse:
                err = ctypes.get_last_error()
                raise OSError("SetWindowsHookExW failed: %s" % err)
            self._ready.set()
            self.started.set()
            while True:
                r = user32.GetMessageW(ctypes.byref(msg), None, 0, 0)
                if r <= 0:
                    break
                user32.TranslateMessage(ctypes.byref(msg))
                user32.DispatchMessageW(ctypes.byref(msg))
        except Exception as e:
            self.error = "%s: %s" % (type(e).__name__, e)
            try:
                traceback.print_exc()
            except Exception:
                pass
            self._ready.set()
            self.started.set()
        finally:
            try:
                if self._hook_kb:
                    user32.UnhookWindowsHookEx(self._hook_kb)
                if self._hook_mouse:
                    user32.UnhookWindowsHookEx(self._hook_mouse)
            except Exception:
                pass

    def wait_for_quiet(self, quiet_ms: int = _QUIET_MS,
                       max_wait_ms: int = _MAX_WAIT_MS,
                       keyboard_only: bool = False):
        """Return (ok, info).  The check fails closed if input cannot be sampled."""
        if not self.ensure_started():
            return False, {"code": "USER_ACTIVITY_UNAVAILABLE",
                           "error": "无法采样本机键鼠活动（用户输入保护未启用）："
                                    + (self.error or "hook unavailable")}
        t0 = time.monotonic()
        deadline = t0 + max(0, int(max_wait_ms)) / 1000.0
        last = self.last_keyboard if keyboard_only else self.last_all
        while True:
            now = time.monotonic()
            with self._lock:
                last = self.last_keyboard if keyboard_only else self.last_all
            gap_ms = (now - last) * 1000.0 if last else 10 ** 9
            if gap_ms >= quiet_ms:
                return True, {"waited_ms": int(round((now - t0) * 1000.0)),
                              "quiet_ms": int(quiet_ms)}
            if now >= deadline:
                return False, {"code": "USER_ACTIVE",
                               "error": "用户仍在操作本机键鼠（最近 %.0f ms 内有输入）；" \
                                        "未执行系统输入，请稍后再试" % gap_ms,
                               "waited_ms": int(round((now - t0) * 1000.0))}
            time.sleep(min(0.02, max(0.001, deadline - now)))


ACTIVITY = _UserActivity()


def activity() -> _UserActivity:
    return ACTIVITY


# -- background mouse -------------------------------------------------------
_MOUSE = {
    "left": (win32con.MK_LBUTTON, 0x0201, 0x0202, 0x0203),
    "right": (win32con.MK_RBUTTON, 0x0204, 0x0205, 0x0206),
    "middle": (win32con.MK_MBUTTON, 0x0207, 0x0208, 0x0209),
}


def _require_window(hwnd: int) -> None:
    if not win32gui.IsWindow(hwnd):
        raise RuntimeError("WINDOW_CHANGED: 目标窗口已关闭")
    if win32gui.IsIconic(hwnd):
        raise RuntimeError("WINDOW_MINIMIZED: 窗口已最小化；请先手动恢复窗口，后台模式不会改动它")


def _client_point(recipient: int, screen_x: int, screen_y: int):
    p = win32gui.ScreenToClient(recipient, (int(screen_x), int(screen_y)))
    if isinstance(p, int):
        raise RuntimeError("WINDOW_CHANGED: ScreenToClient 返回无效坐标")
    x, y = int(p[0]), int(p[1])
    if x < -32768 or x > 32767 or y < -32768 or y > 32767:
        raise RuntimeError("INVALID_ARGUMENT: 鼠标坐标超出窗口消息坐标范围")
    return x, y


def _mouse_recipient(hwnd: int, screen_x: int, screen_y: int) -> int:
    recipient = int(hwnd)
    flags = (win32con.CWP_SKIPINVISIBLE | win32con.CWP_SKIPDISABLED
             | win32con.CWP_SKIPTRANSPARENT)
    for _ in range(64):
        cx, cy = _client_point(recipient, screen_x, screen_y)
        child = win32gui.ChildWindowFromPointEx(recipient, (cx, cy), flags)
        if not child:
            raise RuntimeError("UNSUPPORTED: 后台鼠标需要坐标位于窗口客户区内")
        if int(child) == recipient:
            return recipient
        recipient = int(child)
    raise RuntimeError("UNSUPPORTED: 窗口子控件层级过深")


def _post_mouse(recipient: int, msg: int, buttons: int, screen_x: int, screen_y: int):
    cx, cy = _client_point(recipient, screen_x, screen_y)
    lparam = ((cy & 0xFFFF) << 16) | (cx & 0xFFFF)
    _post_message(recipient, msg, int(buttons), int(lparam))


def _has_dblclks(recipient: int) -> bool:
    try:
        # pywin32 does not expose GetClassLongPtr on all versions. GCL_STYLE is
        # a small DWORD (CS_DBLCLKS=0x8), so GetClassLong retrieves it fine on
        # both 32- and 64-bit Windows.
        return bool(win32gui.GetClassLong(recipient, -16) & 0x0008)
    except Exception:
        return False


def _mouse_recipient_for_path(hwnd: int, x1: int, y1: int, x2: int, y2: int) -> int:
    _require_window(hwnd)
    r1 = _mouse_recipient(hwnd, x1, y1)
    r2 = _mouse_recipient(hwnd, x2, y2)
    if r1 != r2:
        raise RuntimeError("UNSUPPORTED: 拖拽起点与终点位于不同子控件，后台拖拽没有可靠路径")
    return r1


def click(hwnd: int, screen_x: int, screen_y: int, button: str = "left",
          count: int = 1) -> dict:
    """Post one or more clicks without using the host pointer."""
    _require_window(hwnd)
    msg = _MOUSE.get(button)
    if msg is None:
        raise RuntimeError("INVALID_ARGUMENT: unknown mouse button")
    mask, down, up, dbl = msg
    recipient = _mouse_recipient(hwnd, screen_x, screen_y)
    dblclks = _has_dblclks(recipient)
    _post_mouse(recipient, win32con.WM_MOUSEMOVE, 0, screen_x, screen_y)
    for i in range(max(1, int(count))):
        _post_mouse(recipient, dbl if (dblclks and i % 2 == 1) else down,
                    mask, screen_x, screen_y)
        time.sleep(0.025)
        # Win32/WinForms buttons only commit the click when they see a
        # held-button move while pressed.  A real mouse always produces one (the
        # mouse moves by at least a few units); a lone down→up pair often only
        # focuses the button.  The official CUA click omits this, and misses
        # ordinary WinForms push buttons; include it here.
        _post_mouse(recipient, win32con.WM_MOUSEMOVE, mask, screen_x, screen_y)
        time.sleep(0.02)
        _post_mouse(recipient, up, 0, screen_x, screen_y)
        if i + 1 < count:
            time.sleep(0.05)
    return {"post_recipient": int(recipient), "message_target": "window",
            "button": button, "count": int(count)}


def drag(hwnd: int, x1: int, y1: int, x2: int, y2: int, steps: int = 12) -> dict:
    """Post a left-button drag; the button-up is in a finally block."""
    _require_window(hwnd)
    recipient = _mouse_recipient_for_path(hwnd, x1, y1, x2, y2)
    steps = max(1, min(64, int(steps)))
    _post_mouse(recipient, win32con.WM_MOUSEMOVE, 0, x1, y1)
    _post_mouse(recipient, _MOUSE["left"][1], win32con.MK_LBUTTON, x1, y1)
    last_x, last_y = x1, y1
    try:
        for i in range(1, steps + 1):
            sx = int(round(x1 + (x2 - x1) * i / steps))
            sy = int(round(y1 + (y2 - y1) * i / steps))
            _post_mouse(recipient, win32con.WM_MOUSEMOVE, win32con.MK_LBUTTON, sx, sy)
            last_x, last_y = sx, sy
            time.sleep(0.015)
    finally:
        try:
            _post_mouse(recipient, _MOUSE["left"][2], 0, last_x, last_y)
        except Exception:
            pass
    return {"post_recipient": int(recipient), "message_target": "window",
            "steps": steps}


# -- background keyboard ----------------------------------------------------
VK_SHIFT = 0x10
VK_CONTROL = 0x11
VK_MENU = 0x12
VK_LWIN = 0x5B
VK_RWIN = 0x5C

_EXTENDED = {0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x2D, 0x2E, 0x5B, 0x5C}


def _scan(vk: int) -> int:
    try:
        return int(user32.MapVirtualKeyW(int(vk), 0)) & 0xFF
    except Exception:
        return 0


def _key_lparam(vk: int, up: bool) -> int:
    scan = _scan(vk)
    val = 1 | (scan << 16)
    if vk in _EXTENDED:
        val |= 1 << 24
    if up:
        val |= (1 << 30) | (1 << 31)
    return val


class _AttachedInput:
    """Attach this thread to the target GUI thread and find its focus child."""

    def __init__(self, hwnd: int) -> None:
        self.hwnd = int(hwnd)
        self.target_tid = 0
        self.attached = False
        self.recipient = self.hwnd
        self.saved_state = None

    def __enter__(self):
        _require_window(self.hwnd)
        self.target_tid, _ = win32process.GetWindowThreadProcessId(self.hwnd)
        if not self.target_tid:
            raise RuntimeError("WINDOW_CHANGED: 目标窗口线程不可用")
        current = kernel32.GetCurrentThreadId()
        # UWP processes reject AttachThreadInput; fail visibly instead of
        # silently switching to system input.
        if self.target_tid != current:
            # AttachThreadInput requires the calling thread to already own a
            # message queue.  A tool call usually runs on a worker thread with
            # none; create it (a PeekMessage is enough) before attaching.
            msg = wintypes.MSG()
            user32.PeekMessageW(ctypes.byref(msg), None, 0, 0, 0)
            ok = user32.AttachThreadInput(current, self.target_tid, True)
            if not ok:
                err = ctypes.get_last_error()
                raise RuntimeError("UNSUPPORTED: 无法附加目标 UI 输入线程"
                                   "（Win32 错误 %s）；该窗口（常见于 UWP）不支持后台窗口消息输入" % err)
            self.attached = True
        try:
            # Refocus only within the target thread.  Foreground is untouched.
            user32.SetFocus(self.hwnd)
            info = _GUI_THREAD_INFO()
            info.cbSize = ctypes.sizeof(info)
            if user32.GetGUIThreadInfo(self.target_tid, ctypes.byref(info)):
                if info.hwndFocus:
                    self.recipient = int(info.hwndFocus)
        except Exception:
            self.recipient = self.hwnd
        return self

    def __exit__(self, exc_type, exc, tb):
        if self.attached:
            try:
                user32.AttachThreadInput(kernel32.GetCurrentThreadId(),
                                         self.target_tid, False)
            except Exception:
                pass
        return False


class _GUI_THREAD_INFO(ctypes.Structure):
    _fields_ = [
        ("cbSize", wintypes.DWORD),
        ("flags", wintypes.DWORD),
        ("hwndActive", wintypes.HWND),
        ("hwndFocus", wintypes.HWND),
        ("hwndCapture", wintypes.HWND),
        ("hwndMenuOwner", wintypes.HWND),
        ("hwndMoveSize", wintypes.HWND),
        ("hwndCaret", wintypes.HWND),
        ("rcCaret", wintypes.RECT),
    ]


def _set_thread_state(state) -> None:
    try:
        user32.SetKeyboardState(ctypes.cast(state, ctypes.POINTER(wintypes.BYTE)))
    except Exception:
        pass


def _get_thread_state():
    state = (wintypes.BYTE * 256)()
    try:
        if user32.GetKeyboardState(ctypes.cast(state, ctypes.POINTER(wintypes.BYTE))):
            return state
    except Exception:
        pass
    return None


def key_combo(hwnd: int, combo: str) -> dict:
    """Post a key chord to the target window's focus control."""
    parts = [p.strip() for p in str(combo).replace(" ", "").split("+") if p.strip()]
    if not parts:
        raise RuntimeError("INVALID_ARGUMENT: empty key")
    try:
        from engine import _vk_of
    except Exception:
        _vk_of = None
    vks = []
    for p in parts:
        vk = _vk_of(p) if _vk_of else None
        if vk is None:
            raise RuntimeError("INVALID_ARGUMENT: unknown key %r" % p)
        vks.append(int(vk))
    mods, main = vks[:-1], vks[-1]
    with _AttachedInput(hwnd) as attached:
        recipient = attached.recipient
        saved = _get_thread_state()
        state = saved
        try:
            # A posted key message does not update GetKeyState for the target
            # thread.  Set the attached thread's shared state for the chord.
            if state is not None and mods:
                state = (wintypes.BYTE * 256)(*list(state))
                for vk in mods:
                    state[vk] = 0x80
                _set_thread_state(state)
            for vk in mods:
                _post_message(recipient, win32con.WM_KEYDOWN, vk,
                              _key_lparam(vk, False))
                time.sleep(0.02)
            _post_message(recipient, win32con.WM_KEYDOWN, main,
                          _key_lparam(main, False))
            time.sleep(0.03)
            _post_message(recipient, win32con.WM_KEYUP, main,
                          _key_lparam(main, True))
            time.sleep(0.02)
            for vk in reversed(mods):
                _post_message(recipient, win32con.WM_KEYUP, vk,
                              _key_lparam(vk, True))
                time.sleep(0.02)
        finally:
            if state is not None:
                _set_thread_state(state if state is saved else saved)
    return {"post_recipient": int(recipient), "message_target": "window",
            "chord": str(combo)}


def type_text(hwnd: int, text: str) -> dict:
    """Post WM_CHAR to the focus control.  No clipboard, no system queue."""
    if not isinstance(text, str) or not text:
        raise RuntimeError("INVALID_ARGUMENT: type needs non-empty text")
    if "\x00" in text:
        raise RuntimeError("INVALID_ARGUMENT: 文本不能包含 NUL")
    with _AttachedInput(hwnd) as attached:
        recipient = attached.recipient
        for ch in text:
            raw = ch.encode("utf-16-le")
            for i in range(0, len(raw), 2):
                unit = int.from_bytes(raw[i:i + 2], "little")
                _post_message(recipient, win32con.WM_CHAR, unit, 1)
                time.sleep(0.01)
    return {"post_recipient": int(recipient), "message_target": "window",
            "characters": len(text)}


def background_scroll(hwnd: int, screen_x: int, screen_y: int, dy: int) -> dict:
    """Post WM_MOUSEWHEEL to the target (unofficial, conservative default)."""
    _require_window(hwnd)
    recipient = _mouse_recipient(hwnd, screen_x, screen_y)
    # WM_MOUSEWHEEL carries screen coordinates in lParam.  Vertical wheel
    # delta is in high-order words of wParam; positive scrolls up.
    notches = max(1, min(30, abs(int(dy))))
    delta = -120 if int(dy) > 0 else 120
    lparam = ((int(screen_y) & 0xFFFF) << 16) | (int(screen_x) & 0xFFFF)
    wparam = (delta & 0xFFFF) << 16
    for _ in range(notches):
        _post_message(recipient, win32con.WM_MOUSEWHEEL, wparam, lparam)
        time.sleep(0.01)
    return {"post_recipient": int(recipient), "message_target": "window",
            "dy": int(dy), "notches": notches}
