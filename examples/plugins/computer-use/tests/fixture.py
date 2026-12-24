#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Raw Win32 fixture window for computer-use tests.

Modes:
  python fixture.py <state.json> [--x 200 --y 200 --w 420 --h 260] [--title TEXT]

The window is a plain Win32 top-level window that paints itself with GDI. It
records posted input messages (mouse/keyboard/wheel) and state changes into a
JSON file, and can be changed from outside via PostMessage(WM_APP+1) or by
background mouse/keyboard messages. No third-party UI toolkit; no focus needed.
"""
import ctypes
import json
import os
import sys
import time
from ctypes import wintypes

user32 = ctypes.WinDLL("user32", use_last_error=True)
gdi32 = ctypes.WinDLL("gdi32", use_last_error=True)
kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)

try:
    ctypes.windll.shcore.SetProcessDpiAwareness(2)
except Exception:
    try:
        user32.SetProcessDPIAware()
    except Exception:
        pass

LRESULT = ctypes.c_ssize_t
WNDPROC = ctypes.WINFUNCTYPE(LRESULT, wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM)

WS_OVERLAPPEDWINDOW = 0x00CF0000
WS_VISIBLE = 0x10000000
WS_EX_APPWINDOW = 0x00040000
WM_DESTROY = 0x0002
WM_PAINT = 0x000F
WM_CLOSE = 0x0010
WM_TIMER = 0x0113
WM_KEYDOWN = 0x0100
WM_KEYUP = 0x0101
WM_CHAR = 0x0102
WM_MOUSEMOVE = 0x0200
WM_LBUTTONDOWN = 0x0201
WM_LBUTTONUP = 0x0202
WM_RBUTTONDOWN = 0x0204
WM_RBUTTONUP = 0x0205
WM_MOUSEWHEEL = 0x020A
WM_APP = 0x8000
WM_APP_CHANGE = WM_APP + 1

EVENT_OBJECT_NAMECHANGE = 0x800C
EVENT_OBJECT_VALUECHANGE = 0x800E
EVENT_OBJECT_STATECHANGE = 0x800A


class WNDCLASSW(ctypes.Structure):
    _fields_ = [
        ("style", wintypes.UINT),
        ("lpfnWndProc", WNDPROC),
        ("cbClsExtra", ctypes.c_int),
        ("cbWndExtra", ctypes.c_int),
        ("hInstance", wintypes.HINSTANCE),
        ("hIcon", wintypes.HICON),
        ("hCursor", wintypes.HANDLE),
        ("hbrBackground", wintypes.HBRUSH),
        ("lpszMenuName", wintypes.LPCWSTR),
        ("lpszClassName", wintypes.LPCWSTR),
    ]


class PAINTSTRUCT(ctypes.Structure):
    _fields_ = [
        ("hdc", wintypes.HDC),
        ("fErase", wintypes.BOOL),
        ("rcPaint", wintypes.RECT),
        ("fRestore", wintypes.BOOL),
        ("fIncUpdate", wintypes.BOOL),
        ("rgbReserved", ctypes.c_byte * 32),
    ]


user32.DefWindowProcW.argtypes = [wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM]
user32.DefWindowProcW.restype = LRESULT
user32.BeginPaint.argtypes = [wintypes.HWND, ctypes.POINTER(PAINTSTRUCT)]
user32.BeginPaint.restype = wintypes.HDC
user32.EndPaint.argtypes = [wintypes.HWND, ctypes.POINTER(PAINTSTRUCT)]
user32.FillRect.argtypes = [wintypes.HDC, ctypes.POINTER(wintypes.RECT), wintypes.HBRUSH]
user32.DrawTextW.argtypes = [wintypes.HDC, wintypes.LPCWSTR, ctypes.c_int,
                             ctypes.POINTER(wintypes.RECT), wintypes.UINT]
gdi32.CreateSolidBrush.argtypes = [wintypes.COLORREF]
gdi32.CreateSolidBrush.restype = wintypes.HBRUSH
user32.PostMessageW.argtypes = [wintypes.HWND, wintypes.UINT, wintypes.WPARAM, wintypes.LPARAM]
user32.NotifyWinEvent.argtypes = [wintypes.DWORD, wintypes.HWND, wintypes.LONG, wintypes.LONG]
gdi32.SetTextColor.argtypes = [wintypes.HDC, wintypes.COLORREF]
gdi32.DeleteObject.argtypes = [wintypes.HGDIOBJ]
user32.GetClientRect.argtypes = [wintypes.HWND, ctypes.POINTER(wintypes.RECT)]
user32.InvalidateRect.argtypes = [wintypes.HWND, ctypes.POINTER(wintypes.RECT), wintypes.BOOL]
user32.ShowWindow.argtypes = [wintypes.HWND, ctypes.c_int]
user32.UpdateWindow.argtypes = [wintypes.HWND]
user32.DestroyWindow.argtypes = [wintypes.HWND]
user32.LoadCursorW.argtypes = [wintypes.HINSTANCE, ctypes.c_void_p]
user32.LoadCursorW.restype = wintypes.HANDLE
user32.RegisterClassW.argtypes = [ctypes.POINTER(WNDCLASSW)]
user32.RegisterClassW.restype = wintypes.ATOM
user32.CreateWindowExW.argtypes = [wintypes.DWORD, wintypes.LPCWSTR, wintypes.LPCWSTR, wintypes.DWORD,
                                   ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_int,
                                   wintypes.HWND, wintypes.HMENU, wintypes.HINSTANCE, wintypes.LPVOID]
user32.CreateWindowExW.restype = wintypes.HWND
user32.GetMessageW.argtypes = [ctypes.POINTER(wintypes.MSG), wintypes.HWND, wintypes.UINT, wintypes.UINT]
user32.TranslateMessage.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.DispatchMessageW.argtypes = [ctypes.POINTER(wintypes.MSG)]
user32.DispatchMessageW.restype = LRESULT
user32.PostQuitMessage.argtypes = [ctypes.c_int]
kernel32.GetModuleHandleW.argtypes = [wintypes.LPCWSTR]
kernel32.GetModuleHandleW.restype = wintypes.HMODULE


def main():
    state_path = sys.argv[1]
    x, y, w, h = 220, 180, 440, 280
    title = "MiniCode CU Fixture"
    args = sys.argv[2:]
    for i, a in enumerate(args):
        if a in ("--x", "--y", "--w", "--h", "--title") and i + 1 < len(args):
            val = args[i + 1]
            if a == "--x": x = int(val)
            elif a == "--y": y = int(val)
            elif a == "--w": w = int(val)
            elif a == "--h": h = int(val)
            elif a == "--title": title = val
    state = {"clicks": 0, "right_clicks": 0, "moves": 0, "wheel": 0,
             "keys": [], "chars": "", "changes": 0, "bg": 0, "hwnd": 0, "pid": os.getpid()}
    hwnd_holder = {"hwnd": 0}
    proc_ref = {}

    def dump():
        tmp = state_path + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(state, f)
        os.replace(tmp, state_path)

    def on_paint(hwnd):
        ps = PAINTSTRUCT()
        hdc = user32.BeginPaint(hwnd, ctypes.byref(ps))
        try:
            rc = wintypes.RECT()
            user32.GetClientRect(hwnd, ctypes.byref(rc))
            colors = [(32, 64, 128), (64, 160, 96), (160, 96, 64), (128, 64, 160)]
            r, g, b = colors[state["bg"] % len(colors)]
            brush = gdi32.CreateSolidBrush(r | (g << 8) | (b << 16))
            user32.FillRect(hdc, ctypes.byref(rc), brush)
            gdi32.DeleteObject(brush)
            gdi32.SetTextColor(hdc, 0xFFFFFF)
            text = "CLICKS %d  CHANGES %d  BG %d" % (state["clicks"], state["changes"], state["bg"])
            user32.DrawTextW(hdc, "MiniCode CU Fixture", -1, ctypes.byref(rc), 0x00000001 | 0x00000020 | 0x00000024)
            rc2 = wintypes.RECT(0, 80, rc.right, rc.bottom)
            user32.DrawTextW(hdc, text, -1, ctypes.byref(rc2), 0x00000001 | 0x00000020 | 0x00000024)
            rc3 = wintypes.RECT(0, 150, rc.right, rc.bottom)
            user32.DrawTextW(hdc, state["chars"][-40:], -1, ctypes.byref(rc3), 0x00000001 | 0x00000020 | 0x00000024)
        finally:
            user32.EndPaint(hwnd, ctypes.byref(ps))

    def bump(kind):
        state["changes"] += 1
        state["bg"] = (state["bg"] + 1) % 4
        dump()
        hwnd = hwnd_holder["hwnd"]
        try:
            user32.NotifyWinEvent(EVENT_OBJECT_VALUECHANGE, hwnd, -4, 0)
            user32.NotifyWinEvent(EVENT_OBJECT_NAMECHANGE, hwnd, -4, 0)
        except Exception:
            pass
        user32.InvalidateRect(hwnd, None, True)

    def wndproc(hwnd, msg, wparam, lparam):
        try:
            if msg == WM_PAINT:
                on_paint(hwnd)
                return 0
            if msg == WM_LBUTTONDOWN:
                state["clicks"] += 1
                bump("click")
                return 0
            if msg == WM_RBUTTONDOWN:
                state["right_clicks"] += 1
                bump("rclick")
                return 0
            if msg == WM_MOUSEMOVE:
                state["moves"] += 1
                return 0
            if msg == WM_MOUSEWHEEL:
                state["wheel"] += 1
                bump("wheel")
                return 0
            if msg == WM_KEYDOWN:
                state["keys"].append(int(wparam))
                return 0
            if msg == WM_CHAR:
                ch = chr(int(wparam) & 0x10FFFF)
                state["chars"] += ch
                bump("char")
                return 0
            if msg == WM_APP_CHANGE:
                bump("app")
                return 0
            if msg == WM_CLOSE:
                user32.DestroyWindow(hwnd)
                return 0
            if msg == WM_DESTROY:
                user32.PostQuitMessage(0)
                return 0
        except Exception as e:
            try:
                with open(state_path + ".err", "a", encoding="utf-8") as f:
                    f.write("%s: %s\n" % (type(e).__name__, e))
            except Exception:
                pass
        return user32.DefWindowProcW(hwnd, msg, wparam, lparam)

    wndproc_ref = WNDPROC(wndproc)
    proc_ref["wndproc"] = wndproc_ref
    hinst = kernel32.GetModuleHandleW(None)
    wc = WNDCLASSW()
    wc.style = 0
    wc.lpfnWndProc = wndproc_ref
    wc.hInstance = hinst
    wc.hCursor = user32.LoadCursorW(None, 32512)  # IDC_ARROW
    wc.lpszClassName = "MiniCodeCUFix"
    atom = user32.RegisterClassW(ctypes.byref(wc))
    if not atom:
        err = ctypes.get_last_error()
        print("RegisterClassW failed", err, file=sys.stderr)
        return 2
    hwnd = user32.CreateWindowExW(
        WS_EX_APPWINDOW, "MiniCodeCUFix", title,
        WS_OVERLAPPEDWINDOW | WS_VISIBLE, x, y, w, h,
        None, None, hinst, None)
    if not hwnd:
        print("CreateWindowExW failed", ctypes.get_last_error(), file=sys.stderr)
        return 3
    hwnd_holder["hwnd"] = int(hwnd)
    state["hwnd"] = int(hwnd)
    user32.ShowWindow(hwnd, 5)
    user32.UpdateWindow(hwnd)
    dump()
    msg = wintypes.MSG()
    while user32.GetMessageW(ctypes.byref(msg), None, 0, 0) > 0:
        user32.TranslateMessage(ctypes.byref(msg))
        user32.DispatchMessageW(ctypes.byref(msg))
    return 0


if __name__ == "__main__":
    sys.exit(main())
