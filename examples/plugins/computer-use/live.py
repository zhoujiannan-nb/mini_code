#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Live "always-on video stream" computer-use engine.

Design (matches the product requirement):

  * A dedicated thread captures the user's own browser window with PrintWindow
    at ~10 fps and pushes JPEG frames to the gpu8 vision sidecar
    (``POST /streams/{id}/frame``).  The sidecar gates redundant frames and
    keeps encoding visual embeddings, so the model always has a *fresh* frame.
  * The model is **not** called while the stream is idle: no text instruction ->
    no LLM work at all (only the sidecar's ViT keyframe gate).
  * When a text instruction arrives (``POST /live/task``), the agent loop reuses
    the stream: fresh frame -> sidecar ``/ask`` (~0.4 s) -> one tiny JSON action
    -> real SendInput -> fresh frame -> ... until ``done``, then it goes back to
    waiting.  No re-capture/upload per step, no per-step model warm-up.
  * ``POST /live/browser`` opens the user's real Chrome profile (visible window,
    never headless) and navigates deterministically (Ctrl+L + URL + Enter).

Everything is exposed over the local HTTP service in ``engine.py serve`` so the
MiniCode 7500 plugin tools and the 7510 /omni console can drive it.
"""
import io
import json
import os
import re
import subprocess
import threading
import time
import urllib.error
import urllib.request

import win32gui
import win32con
import win32process
from PIL import Image, ImageDraw, ImageFont

import engine as E

_LIKE_NUM = re.compile(r"([0-9一二两三四五六七八九十]+)\s*个?\s*(?:赞|点赞|like)", re.IGNORECASE)
_CN_DIGITS = {"零": 0, "一": 1, "二": 2, "两": 2, "三": 3, "四": 4, "五": 5,
              "六": 6, "七": 7, "八": 8, "九": 9}


def _parse_count(tok):
    tok = (tok or "").strip()
    if not tok:
        return None
    if tok.isdigit():
        return int(tok)
    if tok == "十":
        return 10
    if "十" in tok:
        a, _, b = tok.partition("十")
        tens = _CN_DIGITS.get(a, 1) if a else 1
        ones = _CN_DIGITS.get(b, 0) if b else 0
        return tens * 10 + ones
    if len(tok) == 1 and tok in _CN_DIGITS:
        return _CN_DIGITS[tok]
    return None


def _like_count_of(instruction):
    m = _LIKE_NUM.search(instruction or "")
    if not m:
        return None
    return _parse_count(m.group(1))

SIDECAR_DEFAULT = os.environ.get("OMNI_SIDECAR") or "http://115.231.162.180:9011"
CHROME_EXE = os.environ.get("OMNI_CHROME") or r"C:\Program Files\Google\Chrome\Application\chrome.exe"
CHROME_PROFILE = os.environ.get("OMNI_CHROME_PROFILE") or os.path.join(
    os.environ.get("LOCALAPPDATA") or os.path.expanduser(r"~\AppData\Local"),
    "Google", "Chrome", "User Data")
# secondary monitor origin (tests never touch the primary screen)
SECOND_SCREEN_X = int(os.environ.get("OMNI_SCREEN_X") or 2880)
SECOND_SCREEN_Y = int(os.environ.get("OMNI_SCREEN_Y") or 163)
# the agent only ever drives a window of this fixed size, parked at a fixed
# origin on the secondary screen: the vision->pixel mapping stays constant and
# small window chrome text stays large relative to the frame.
FIXED_WIN_W = int(os.environ.get("OMNI_WIN_W") or 1000)
FIXED_WIN_H = int(os.environ.get("OMNI_WIN_H") or 1240)

LIVE_SYSTEM = (
    "你是一个电脑操作 Agent 的视觉控制模块。你看到的是用户 Windows 桌面上一个应用窗口的实时画面（一帧）。"
    "如果是浏览器，顶层是标签栏和地址栏，下面是网页内容。画面是缩放后的截图。\n"
    "坐标使用 0 到 1000 的归一化整数（x=0 最左、x=1000 最右；y=0 最上、y=1000 最下）；"
    "画面上叠有参考网格：细线每隔 100 个归一化单位一条，顶端黄色数字=横坐标、左端青色数字=纵坐标。"
    "请给出元素中心对应的归一化坐标（不要给像素值）。\n"
    "只输出一个 JSON 对象，不要输出任何解释、markdown 或多余文字。可选动作：\n"
    '{"action":"click","x":整数,"y":整数,"tag":"like|comment|publish|nav"}  点击；点赞赞同按钮时 tag=like，点评论按钮时 tag=comment，点发布时 tag=publish\n'
    '{"action":"scroll","x":整数,"y":整数,"dy":整数}  滚轮滚动，dy>0 向下\n'
    '{"action":"type","text":"要输入的文本"}\n'
    '{"action":"key","key":"Enter|Ctrl+A|Esc..."}\n'
    '{"action":"wait"}\n'
    '{"action":"done","summary":"一句话说明"}  任务已完成时使用\n'
    "判断要基于画面里真实可见的元素（文字、按钮），不要臆测画面外的东西。"
)


LIVE_VERIFY = (
    "你是视觉校验模块。画面里的网格是坐标参考线，与回答无关，请忽略它。"
    "只根据用户给的一张当前屏幕截图回答问题，只回答一个汉字：是 或 否。不要输出任何解释或标点。"
)


def _grid_step(frame_h, target_lines=16):
    """Pick a grid step so a 1080px-tall frame gets ~16 lines (60-80px apart)."""
    raw = max(40, int(frame_h) / float(target_lines))
    for step in (40, 50, 60, 80, 100, 120, 150, 200, 250):
        if step >= raw:
            return step
    return 250


def _frame_looks_real(im):
    """Reject captures that are unusable as a control frame.

    Two failure modes we hit in practice:
      * all black  -> PrintWindow on a hidden/minimized window;
      * all (near) white -> a blank browser surface while the desktop is locked
        or the page is mid-repaint; the model correctly reports “一片空白” but
        no action can be grounded in such a frame.
    A real page always has a dark title/toolbar strip and mixed content, so the
    mean brightness of a genuine frame stays well below a blank white canvas.
    """
    if im is None:
        return False
    try:
        g = im.convert("L")
        lo, hi = g.getextrema()
        if hi < 10:
            return False
        h = g.histogram()
        n = sum(h) or 1
        mean = sum(i * c for i, c in enumerate(h)) / float(n)
        white = sum(h[245:]) / float(n)
        if mean > 235 and white > 0.80:
            return False
        return True
    except Exception:
        return False


def _load_font(size=13):
    try:
        return ImageFont.truetype(r"C:\Windows\Fonts\consola.ttf", int(size))
    except Exception:
        try:
            return ImageFont.load_default()
        except Exception:
            return None


def draw_reference_grid(im):
    """Overlay a 0..1000 normalized coordinate reference frame onto a frame.

    The vision model does NOT answer in frame pixels: it answers in a 0..1000
    normalized grid (x=0 left .. 1000 right, y=0 top .. 1000 bottom).  Verified
    on synthetic frames: pixel prompts gave ~100-320px error, while decoding the
    same answers as 0..1000 normalized gave 0-9px error.  So the ruler drawn on
    the frame is labelled in the SAME 0..1000 units the model emits, one line
    every 100 units (10x10 grid).  ``execute_action(..., coord_space="norm1000")``
    maps those values onto the real screen pixels.
    """
    if im is None:
        return None
    try:
        im = im.convert("RGB")
        W, H = im.size
        layer = Image.new("RGB", (W, H), (0, 0, 0))
        mask = Image.new("L", (W, H), 0)
        d = ImageDraw.Draw(layer)
        md = ImageDraw.Draw(mask)
        for v in range(100, 1000, 100):
            x = int(round(v / 1000.0 * W))
            y = int(round(v / 1000.0 * H))
            strong = (v % 500 == 0)
            d.line([(x, 0), (x, H)], fill=(255, 220, 0) if strong else (255, 255, 255), width=1)
            md.line([(x, 0), (x, H)], fill=90 if strong else 46, width=1)
            d.line([(0, y), (W, y)], fill=(0, 235, 255) if strong else (255, 255, 255), width=1)
            md.line([(0, y), (W, y)], fill=90 if strong else 46, width=1)
        im = Image.composite(layer, im, mask)
        font = _load_font(13)
        dr = ImageDraw.Draw(im)
        for v in range(0, 1000, 100):
            x = int(round(v / 1000.0 * W))
            y = int(round(v / 1000.0 * H))
            tx = min(max(0, x + 2), W - 34)
            ty = min(max(0, y + 2), H - 16)
            dr.rectangle([tx, 0, tx + 32, 16], fill=(0, 0, 0))
            dr.text((tx + 2, 1), str(v), fill=(255, 230, 60), font=font)
            dr.rectangle([0, ty, 32, ty + 16], fill=(0, 0, 0))
            dr.text((2, ty + 1), str(v), fill=(0, 235, 255), font=font)
        dr.text((2, 18), "x→0..1000", fill=(255, 230, 60), font=font)
        dr.text((2, 34), "y↓0..1000", fill=(0, 235, 255), font=font)
        return im
    except Exception:
        return im



def _overlay_num(v, default=None):
    try:
        n = float(v)
    except (TypeError, ValueError):
        return default
    if n != n:  # NaN
        return default
    return max(0.0, min(1000.0, n))


def _overlay_num_text(v):
    try:
        f = float(v)
    except (TypeError, ValueError):
        return "?"
    return ("%d" % round(f)) if abs(f - round(f)) < 0.05 else ("%.1f" % f)


def _overlay_point(im, action, xk="x", yk="y"):
    x = _overlay_num(action.get(xk))
    y = _overlay_num(action.get(yk))
    if x is None or y is None:
        return None
    w, h = im.size
    return int(round(x / 1000.0 * w)), int(round(y / 1000.0 * h))


def _overlay_text_box(d, text, font, W, H, anchor, color, *, prefer="above",
                      fill=(12, 16, 22, 230), text_fill=None):
    """Draw a readable dark callout and keep it inside the frame."""
    bbox = d.textbbox((0, 0), text, font=font)
    tw, th = bbox[2] - bbox[0], bbox[3] - bbox[1]
    pad_x, pad_y = 9, 6
    bw, bh = tw + pad_x * 2, th + pad_y * 2 + 2
    px, py = anchor
    if prefer == "above":
        bx, by = px + 24, py - bh - 18
        if bx + bw > W - 6:
            bx = px - bw - 24
        if by < 6:
            by = py + 22
    else:  # bottom centre, used for keyboard/text actions
        bx, by = (W - bw) // 2, H - bh - max(16, H // 40)
    bx = max(6, min(W - bw - 6, int(bx)))
    by = max(6, min(H - bh - 6, int(by)))
    d.rounded_rectangle([bx, by, bx + bw, by + bh], radius=7,
                        fill=fill, outline=color, width=2)
    d.text((bx + pad_x, by + pad_y - bbox[1]), text, font=font,
           fill=text_fill or color)
    return bx, by, bw, bh


def _overlay_pointer(d, px, py, W, H, color, scale=1.0):
    """A cursor arrow whose tip is exactly on the click point, plus a ring."""
    r = max(12, int(round(min(W, H) * 0.023)))
    d.ellipse([px - r, py - r, px + r, py + r], outline=(8, 12, 16, 255), width=6)
    d.ellipse([px - r, py - r, px + r, py + r], outline=color, width=3)
    d.ellipse([px - 3, py - 3, px + 3, py + 3], fill=color)
    # Tip at the target; body down-right (mirror at the edges so it stays visible).
    s = max(0.85, min(1.7, min(W, H) / 700.0)) * scale
    base = [(0, 0), (0, 24), (6, 18), (11, 29), (17, 26), (12, 16), (21, 15)]
    dx = 1 if px < W - 28 else -1
    dy = 1 if py < H - 34 else -1
    pts = [(int(round(px + dx * x * s)), int(round(py + dy * y * s)))
           for x, y in base]
    d.polygon(pts, fill=(255, 255, 255, 250), outline=(0, 0, 0, 255))
    d.line(pts + [pts[0]], fill=(0, 0, 0, 255), width=2)
    return pts[0]


def draw_action_overlay(im, action, executed=True):
    """Burn a transparent feedback layer for the *previous* action into a frame.

    The glyph is deliberately labelled VIRTUAL: it is not part of the target
    app, not a clickable element and not the host pointer.  Its tip/ring is at
    the normalized coordinate the model just sent, so it helps it connect the
    last action with the visible result.  No exception from drawing is allowed
    to break the capture loop; failure simply leaves the frame untouched.
    """
    if im is None or not isinstance(action, dict):
        return im
    try:
        name = str(action.get("action") or "").strip()
        if not name or name == "done":
            return im
        rgb = im.convert("RGB")
        W, H = rgb.size
        layer = Image.new("RGBA", (W, H), (0, 0, 0, 0))
        d = ImageDraw.Draw(layer)
        ok = bool(executed)
        color = (255, 209, 64, 250) if ok else (255, 96, 104, 250)
        fs = max(15, min(26, int(round(min(W, H) / 36.0))))
        font = _load_font(fs)
        if font is None:
            return im
        repeat = 1
        try:
            repeat = max(1, min(20, int(round(float(action.get("repeat", 1))))))
        except (TypeError, ValueError):
            pass
        coord = "(%s,%s)" % (_overlay_num_text(action.get("x")),
                             _overlay_num_text(action.get("y")))
        if name in ("click", "double_click", "right_click"):
            title = {"click": "CLICK", "double_click": "DOUBLE CLICK",
                     "right_click": "RIGHT CLICK"}[name]
            label = ("VIRTUAL " + title + " " + coord) if ok else ("NOT EXECUTED " + title)
            p = _overlay_point(rgb, action)
            if p is not None:
                _overlay_pointer(d, p[0], p[1], W, H, color)
                _overlay_text_box(d, label, font, W, H, p, color)
        elif name == "drag":
            p1, p2 = _overlay_point(rgb, action), _overlay_point(rgb, action, "x2", "y2")
            label = "VIRTUAL DRAG " + coord + " -> (%s,%s)" % (
                _overlay_num_text(action.get("x2")), _overlay_num_text(action.get("y2")))
            if p1 is not None and p2 is not None:
                d.line([p1, p2], fill=(8, 12, 16, 240), width=max(6, fs // 3))
                d.line([p1, p2], fill=color, width=max(3, fs // 5))
                _overlay_pointer(d, p1[0], p1[1], W, H, color, 0.8)
                _overlay_pointer(d, p2[0], p2[1], W, H, color, 0.8)
                _overlay_text_box(d, label, font, W, H,
                                  ((p1[0] + p2[0]) // 2, min(p1[1], p2[1])), color)
            else:
                _overlay_text_box(d, label, font, W, H, (W // 2, H // 2), color, prefer="bottom")
        elif name == "key":
            key = str(action.get("key") or "?")
            label = "VIRTUAL KEY  %s" % key
            if repeat > 1:
                label += "  x%d" % repeat
            if not ok:
                label = "NOT EXECUTED  " + label[len("VIRTUAL "):]
            _overlay_text_box(d, label, font, W, H, (W // 2, H - 1), color, prefer="bottom")
        elif name == "type":
            text = " ".join(str(action.get("text") or "").split())
            if len(text) > 68:
                text = text[:65] + "..."
            label = ('VIRTUAL TYPE  "%s"' % text) if ok else ('NOT EXECUTED  TYPE  "%s"' % text)
            _overlay_text_box(d, label, font, W, H, (W // 2, H - 1), color, prefer="bottom")
        elif name == "scroll":
            dy = _overlay_num_text(action.get("dy", 3))
            label = "VIRTUAL SCROLL dy=%s %s" % (dy, coord)
            p = _overlay_point(rgb, action)
            if p is not None:
                _overlay_pointer(d, p[0], p[1], W, H, color)
                _overlay_text_box(d, label, font, W, H, p, color)
            else:
                _overlay_text_box(d, label, font, W, H, (W // 2, H // 2), color, prefer="bottom")
        elif name == "wait":
            label = "VIRTUAL WAIT" if ok else "WAIT NOT EXECUTED"
            _overlay_text_box(d, label, font, W, H, (W // 2, H - 1), color, prefer="bottom")
        else:
            _overlay_text_box(d, "VIRTUAL " + name.upper(), font, W, H,
                              (W // 2, H // 2), color, prefer="bottom")
        return Image.alpha_composite(rgb.convert("RGBA"), layer).convert("RGB")
    except Exception:
        return im


# ---------------------------------------------------------------------------
# tiny HTTP client for the vision sidecar
# ---------------------------------------------------------------------------
class Sidecar:
    def __init__(self, base=SIDECAR_DEFAULT, timeout=20.0):
        self.base = (base or SIDECAR_DEFAULT).rstrip("/")
        self.timeout = float(timeout)

    def _request(self, method, path, body=None, data=None, timeout=None):
        url = self.base + path
        headers = {}
        payload = data
        if body is not None:
            payload = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=payload, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=float(timeout or self.timeout)) as r:
                raw = r.read()
        except urllib.error.HTTPError as e:
            detail = e.read().decode("utf-8", "replace")[:400]
            raise RuntimeError("sidecar HTTP %s %s: %s" % (e.code, path, detail))
        except Exception as e:
            raise RuntimeError("sidecar %s %s: %s: %s" % (method, path, type(e).__name__, e))
        try:
            return json.loads(raw)
        except Exception:
            return {"raw": raw[:400].decode("utf-8", "replace")}

    def get(self, path, timeout=None):
        return self._request("GET", path, timeout=timeout)

    def post(self, path, body=None, timeout=None):
        return self._request("POST", path, body=body if body is not None else {}, timeout=timeout)

    def post_bytes(self, path, data, timeout=None):
        return self._request("POST", path, data=data, timeout=timeout)


# ---------------------------------------------------------------------------
# browser control (user's real profile, visible window, deterministic)
# ---------------------------------------------------------------------------
def _chrome_windows():
    out = []
    for w in E.list_windows():
        if "chrome" in (w.get("proc") or "").lower():
            out.append(w)
    return out


def pick_chrome_window():
    """Prefer a Chrome window already sitting on the secondary screen."""
    wins = _chrome_windows()
    if not wins:
        return None
    wins.sort(key=lambda w: (w.get("minimized"), -w["w"] * w["h"]))
    for w in wins:
        if w["rect"][0] >= SECOND_SCREEN_X - 40:
            return w
    return wins[0]


def spawn_chrome(url=None, left=None, top=None, width=FIXED_WIN_W, height=FIXED_WIN_H):
    """Launch the user's real Chrome profile (visible, never headless).

    Tries WMI Win32_Process.Create first (a detached launch that survives the
    request thread), then falls back to a detached ``subprocess.Popen`` if WMI
    throws.  ``--window-position`` is scaled by the display DPI, so the caller
    (``_wait_chrome_window``) always re-parks the window with SetWindowPos.
    """
    import win32com.client

    left = SECOND_SCREEN_X if left is None else int(left)
    top = SECOND_SCREEN_Y if top is None else int(top)
    parts = [
        '"%s"' % CHROME_EXE,
        '--user-data-dir="%s"' % CHROME_PROFILE,
        "--profile-directory=Default",
        "--no-first-run", "--no-default-browser-check",
        "--disable-features=Translate",
        "--window-position=%d,%d" % (left, top),
        "--window-size=%d,%d" % (int(width), int(height)),
        "--new-window",
    ]
    if url:
        parts.append('"%s"' % url)
    cmd = " ".join(parts)
    err = ""
    try:
        wmi = win32com.client.GetObject("winmgmts:")
        proc = wmi.Get("Win32_Process")
        inp = proc.Methods_("Create").InParameters.SpawnInstance_()
        inp.CommandLine = cmd
        res = proc.ExecMethod_("Create", inp)
        rv = int(res.ReturnValue)
        pid = int(res.ProcessId or 0)
        if rv == 0:
            return {"cmd": cmd, "return_value": rv, "pid": pid, "via": "wmi"}
        err = "wmi return_value=%d" % rv
    except Exception as e:
        err = "wmi %s: %s" % (type(e).__name__, e)
    try:
        p = subprocess.Popen(cmd, shell=False, close_fds=True,
                             creationflags=getattr(subprocess, "DETACHED_PROCESS", 0))
        return {"cmd": cmd, "return_value": 0, "pid": int(p.pid or 0), "via": "popen", "wmi_error": err}
    except Exception as e:
        return {"cmd": cmd, "return_value": -1, "pid": 0,
                "error": "%s; popen %s: %s" % (err, type(e).__name__, e)}


def _place_secondary(hwnd, width=FIXED_WIN_W, height=FIXED_WIN_H):
    """Park the driven window at one fixed size/origin on the secondary screen.

    Every task runs against the same rectangle, so the vision->screen mapping is
    constant across frames and tasks.  Chrome scales ``--window-position`` by
    the display scale factor, so the spawn flag alone lands off-screen on a
    150% DPI setup; fix it with SetWindowPos (SWP_NOZORDER | SWP_NOACTIVATE ->
    0x0014).
    """
    try:
        win32gui.SetWindowPos(int(hwnd), 0, SECOND_SCREEN_X, SECOND_SCREEN_Y,
                              int(width), int(height), 0x0004 | 0x0010)
        return True
    except Exception:
        return False


def constrain_window(win, width=FIXED_WIN_W, height=FIXED_WIN_H):
    """Force a window into the fixed control rectangle (idempotent)."""
    if not win:
        return None
    hwnd = win["hwnd"]
    try:
        if win32gui.IsIconic(hwnd):
            win32gui.ShowWindow(hwnd, win32con.SW_RESTORE)
        cur = win32gui.GetWindowRect(hwnd)
        want = (SECOND_SCREEN_X, SECOND_SCREEN_Y,
                SECOND_SCREEN_X + int(width), SECOND_SCREEN_Y + int(height))
        if tuple(int(v) for v in cur) != want:
            _place_secondary(hwnd, width, height)
            time.sleep(0.25)
    except Exception:
        pass
    return E.find_window(hwnd=hwnd)


def _window_on_secondary(win):
    try:
        l, t, r, b = win["rect"]
        return l >= SECOND_SCREEN_X - 40 and r <= SECOND_SCREEN_X + 2400
    except Exception:
        return False


def _window_in_control_rect(win, width=FIXED_WIN_W, height=FIXED_WIN_H):
    try:
        rect = win32gui.GetWindowRect(win["hwnd"])
        want = (SECOND_SCREEN_X, SECOND_SCREEN_Y,
                SECOND_SCREEN_X + int(width), SECOND_SCREEN_Y + int(height))
        return tuple(int(v) for v in rect) == want
    except Exception:
        return False


def navigate(win, url, settle_s=1.2):
    """Open ``url`` in the user's already-running Chrome profile.

    Preferred path: shell-open the URL (``os.startfile``).  It reuses the
    running profile's window (same login/cookies, still visible) and lands on
    the page in ~0.5-0.9 s.  The address-bar keystroke path (Ctrl+L, type,
    Enter) proved flaky — focus can stay on the renderer and Enter is
    swallowed — so it is kept only as a fallback when the shell open did not
    change the window title.
    """
    hwnd = win["hwnd"] if isinstance(win, dict) else win
    old_title = ((win or {}).get("title") if isinstance(win, dict) else "") or ""
    E.bring_to_front(hwnd, maximize=False)
    changed = False
    try:
        os.startfile(url)
        t0 = time.time()
        while time.time() - t0 < max(0.6, settle_s):
            cur = E.find_window(hwnd=hwnd)
            ttl = (cur or {}).get("title") or ""
            if ttl and ttl != old_title and "无标题" not in ttl and "新标签页" not in ttl:
                changed = True
                break
            time.sleep(0.1)
    except Exception:
        changed = False
    if not changed:
        E.bring_to_front(hwnd, maximize=False)
        E.send_key_combo("Ctrl+L")
        time.sleep(0.12)
        E.send_text(url)
        time.sleep(0.08)
        E.send_key_combo("Enter")
        t0 = time.time()
        while time.time() - t0 < settle_s:
            time.sleep(0.1)
    cur = E.find_window(hwnd=hwnd) or win
    return {"ok": True, "url": url, "via": "shell" if changed else "keys",
            "window": E._public_win(cur)}


def _wait_chrome_window(timeout=25.0):
    """Wait for a visible Chrome window and park it on the secondary screen
    at the fixed control rectangle (FIXED_WIN_W/H)."""
    deadline = time.time() + float(timeout)
    win = None
    while time.time() < deadline:
        win = pick_chrome_window()
        if win:
            break
        time.sleep(0.5)
    if win is None:
        return None
    _place_secondary(win["hwnd"], FIXED_WIN_W, FIXED_WIN_H)
    time.sleep(0.4)
    E.bring_to_front(win["hwnd"])
    win = E.find_window(hwnd=win["hwnd"]) or win
    # wait for the first page to paint (title stops being the blank/new-tab one)
    t0 = time.time()
    while time.time() - t0 < 3.0:
        cur = E.find_window(hwnd=win["hwnd"])
        if cur and cur.get("title") and ("无标题" not in cur.get("title") or time.time() - t0 > 1.5):
            win = cur
            break
        time.sleep(0.25)
    return win


def open_browser(url="https://www.zhihu.com/"):
    """Open/navigate the user's own visible Chrome to ``url``."""
    win = pick_chrome_window()
    if win:
        win = constrain_window(win) or win
        E.bring_to_front(win["hwnd"])
        win = E.find_window(hwnd=win["hwnd"]) or win
        nav = navigate(win, url)
        return {"reused": True, "window": E._public_win(win), "nav": nav}
    sp = spawn_chrome(url)
    win = _wait_chrome_window(25.0)
    if win is None:
        return {"reused": False, "window": None, "spawn": sp, "error": "chrome window not found"}
    if "需要重新启动" in (win.get("title") or "") or "Restart" in (win.get("title") or ""):
        # Chrome was already running with the same profile: it opens the URL in
        # the existing process, so make sure the address bar really navigates.
        navigate(win, url)
    return {"reused": False, "window": E._public_win(win), "spawn": sp}


# ---------------------------------------------------------------------------
# the always-on video stream
# ---------------------------------------------------------------------------
WAIT_TOKEN_GROUP = 16
WAIT_FILLER = "待"


def _group_tokens(tokens):
    """Group token ids into fixed WAIT_TOKEN_GROUP-token chunks for cache eviction."""
    return [list(tokens[i:i + WAIT_TOKEN_GROUP]) for i in range(0, len(tokens), WAIT_TOKEN_GROUP)]


def waiting_group_tokens(group=WAIT_TOKEN_GROUP):
    """Return one ``group``-token array of waiting-filler tokens.

    The agent emits a stream of waiting signals while idle; the KV cache is
    evicted in fixed 16-token groups so idle waiting never grows the context
    (one group in flight, the previous group discarded when the next arrives).
    """
    group = max(1, int(group))
    try:
        import tiktoken
        enc = tiktoken.get_encoding("cl100k_base")
        base = enc.encode(WAIT_FILLER)
        if not base:
            base = [0]
        out = []
        while len(out) < group:
            out.extend(base)
        return out[:group]
    except Exception:
        pass
    try:
        # encode the filler char with the model's own tokenizer via vLLM
        cfg = E.default_cfg()
        url = cfg["base_url"].rstrip("/") + "/tokenize"
        body = {"model": cfg["model"], "messages": [{"role": "user", "content": WAIT_FILLER * group}]}
        req = urllib.request.Request(
            url, data=json.dumps(body).encode("utf-8"),
            headers={"Content-Type": "application/json",
                     "Authorization": "Bearer " + (cfg.get("api_key") or "")})
        with urllib.request.urlopen(req, timeout=3.0) as r:
            raw = json.loads(r.read().decode("utf-8"))
        ids = raw.get("tokens") or []
        if ids:
            out = []
            while len(out) < group:
                out.extend(ids)
            return out[:group]
    except Exception:
        pass
    return [ord(".")] * group


class LiveStream:
    """10 fps window -> JPEG -> sidecar push stream (keeps the model fed)."""

    def __init__(self, sidecar=None, stream_id="desktop-live", fps=10.0,
                 max_side=1080, crop_top=0, jpeg_quality=72, frame_tokens=448,
                 max_encode_fps=8.0, max_interval=0.25, push_fps=10.0, grid=True,
                 fixed_w=FIXED_WIN_W, fixed_h=FIXED_WIN_H):
        self.sidecar = Sidecar(sidecar or SIDECAR_DEFAULT)
        self.stream_id = stream_id
        self.fps = float(fps)
        self.max_side = int(max_side)
        self.crop_top = int(crop_top)
        self.jpeg_quality = int(jpeg_quality)
        self.frame_tokens = int(frame_tokens)
        self.max_encode_fps = float(max_encode_fps)
        self.max_interval = float(max_interval)
        self.push_fps = float(push_fps)
        self.grid = bool(grid)
        self.fixed_w = int(fixed_w or FIXED_WIN_W)
        self.fixed_h = int(fixed_h or FIXED_WIN_H)
        self.control_rect = None

        self.win = None
        self.rect_frame = None      # frame area in screen coords (after crop)
        self.frame_size = None      # (w, h) of the pushed frame
        self.hwnd = None

        self._stop = threading.Event()
        self._new = threading.Event()
        self._lock = threading.RLock()
        self._jpeg = None
        self._jpeg_ts = 0.0
        self._cap_thread = None
        self._send_thread = None
        self.ready = False
        self.error = ""
        self._window_gone = False
        self._last_action_ts = 0.0
        self.last_fresh_ms = 0
        self.captured = 0
        self.pushed = 0
        self.waits = 0
        self.wait_tokens = 0
        self.dropped_wait_tokens = 0
        self.keepalive_dropped = 0
        self.push_ms_ema = 0.0
        self.cap_ms_ema = 0.0
        self.cap_fps_ema = 0.0
        self._last_push_ts = 0.0

    # -- sidecar stream lifecycle -------------------------------------------
    def stream_config(self):
        return {
            "id": self.stream_id, "kind": "push", "name": "desktop-live",
            "target_fps": self.fps, "frame_tokens": self.frame_tokens,
            "window": 1, "max_window_tokens": max(1024, self.frame_tokens * 2),
            "window_span": 0.0, "max_encode_fps": self.max_encode_fps,
            "static_thresh": 0.012, "change_thresh": 0.04,
            "max_interval": self.max_interval, "narration_interval": 0.0,
            "keep_keyframes": 16,
        }

    def ensure_stream(self):
        cfg = self.stream_config()
        st = None
        try:
            st = self.sidecar.get("/streams/" + self.stream_id)
        except RuntimeError:
            st = None
        cur = (st or {}).get("config") or {}
        same = (st and cur.get("frame_tokens") == cfg["frame_tokens"]
                and cur.get("max_encode_fps") == cfg["max_encode_fps"]
                and cur.get("max_interval") == cfg["max_interval"])
        if same:
            return st
        if st:
            try:
                self.sidecar.post("/streams/%s/stop" % self.stream_id)
            except Exception:
                pass
        return self.sidecar.post("/streams", cfg)

    def sidecar_state(self):
        return self.sidecar.get("/streams/" + self.stream_id)

    def keyframe_meta(self):
        """Return (capture_ts, encoded_count) of the newest encoded keyframe."""
        try:
            st = self.sidecar_state()
            kf = st.get("keyframe") or {}
            ts = float((kf.get("last") or {}).get("ts") or 0.0)
            return ts, int(kf.get("encoded") or 0)
        except Exception:
            return 0.0, None

    def encoded_count(self):
        ts, enc = self.keyframe_meta()
        return -1 if enc is None else enc

    def wait_fresh(self, after_ts, timeout=0.9, fallback_push=0.45, grace=0.10):
        """Wait until the always-on stream has encoded a keyframe captured after
        ``after_ts + grace`` (used right after executing an action, so the next
        question is answered against a frame that shows the action's effect).

        The stream is already pushing at ~8 fps and the sidecar gate encodes
        changes within ~200 ms, so this usually returns in 100-400 ms and no
        extra manual push is needed.  When the scene is static and no fresh
        keyframe shows up before ``timeout``, one frame is pushed by hand.
        """
        if not after_ts:
            return True
        want = float(after_ts) + max(0.0, float(grace))
        deadline = time.time() + float(timeout)
        pushed = False
        while True:
            ts, _enc = self.keyframe_meta()
            if ts > want:
                return True
            now = time.time()
            if now >= deadline:
                if pushed:
                    return False
                if now < want:
                    time.sleep(want - now)
                if not self.push_now():
                    return False
                pushed = True
                deadline = time.time() + float(fallback_push)
                continue
            time.sleep(0.03)

    # -- capture ------------------------------------------------------------
    def _grab(self):
        win = self.win
        if not win:
            return None
        hwnd = win["hwnd"]
        try:
            l, t, r, b = [int(v) for v in win32gui.GetWindowRect(hwnd)]
        except Exception:
            return None
        W, H = r - l, b - t
        if W < 80 or H < 80:
            return None
        im = E._print_window_bitmap(hwnd, W, H)
        if im is None or not _frame_looks_real(im):
            # PrintWindow can return black (or a blank white canvas while the
            # desktop is locked / the compositor rebuilt) for a moment.  Fall
            # back to a real screen grab of the same rect before giving up.
            try:
                im = E.ImageGrab.grab(bbox=(l, t, r, b), all_screens=True)
            except Exception:
                im = None
        if im is None or not _frame_looks_real(im):
            return None
        ct = min(self.crop_top, max(0, H // 4))
        if ct > 0:
            im = im.crop((0, ct, W, H))
        sw, sh = im.size
        scale = min(1.0, float(self.max_side) / float(max(sw, sh)))
        fw = max(64, int(round(sw * scale)))
        fh = max(64, int(round(sh * scale)))
        if (fw, fh) != (sw, sh):
            im = im.resize((fw, fh), E.Image.BILINEAR)
        if self.grid:
            im = draw_reference_grid(im.convert("RGB"))
        else:
            im = im.convert("RGB")
        buf = io.BytesIO()
        im.save(buf, format="JPEG", quality=self.jpeg_quality)
        with self._lock:
            self.frame_size = (fw, fh)
            self.rect_frame = [l, t + ct, r, b]
            self.crop_top = ct
        return buf.getvalue()

    def _capture_loop(self):
        period = 1.0 / max(self.fps, 0.5)
        next_t = time.time()
        misses = 0
        while not self._stop.is_set():
            t0 = time.time()
            jpg = self._grab()
            if jpg:
                misses = 0
                with self._lock:
                    self._jpeg = jpg
                    self._jpeg_ts = t0
                    self.captured += 1
                    self.ready = True
                self.error = ""
                self._new.set()
                cap_ms = (time.time() - t0) * 1000.0
                self.cap_ms_ema = cap_ms if self.cap_ms_ema == 0 else 0.9 * self.cap_ms_ema + 0.1 * cap_ms
                self.cap_fps_ema = self.cap_fps_ema * 0.9 + (1.0 / max(period, 1e-3)) * 0.1
            else:
                misses += 1
                self.error = "capture failed (window gone/minimized)"
                with self._lock:
                    self.ready = False
                # the target window really disappeared -> stop driving, drop the
                # stream (never keep acting on / streaming a dead window)
                if misses >= 8:
                    win = self.win
                    hwnd = (win or {}).get("hwnd")
                    gone = True
                    if hwnd:
                        try:
                            gone = not (win32gui.IsWindow(hwnd) and win32gui.IsWindowVisible(hwnd))
                        except Exception:
                            gone = True
                    if gone:
                        self._window_gone = True
                        self.error = "目标窗口已关闭，已停止视频流"
                        self._stop.set()
                        self._new.set()
                        try:
                            self.sidecar.post("/streams/%s/stop" % self.stream_id)
                        except Exception:
                            pass
                        break
            next_t += period
            delay = next_t - time.time()
            if delay < -period:
                next_t = time.time()
                delay = 0.0
            if delay > 0:
                self._stop.wait(delay)

    def _send_loop(self):
        min_gap = 1.0 / max(self.push_fps, 0.5)
        while not self._stop.is_set():
            self._new.wait(0.2)
            self._new.clear()
            with self._lock:
                jpg = self._jpeg
                ts = self._jpeg_ts
            if not jpg or ts <= self._last_push_ts:
                continue
            if time.time() - self._last_push_ts < min_gap:
                self._stop.wait(min_gap / 2)
            try:
                t0 = time.time()
                self.sidecar.post_bytes("/streams/%s/frame" % self.stream_id, jpg, timeout=10)
                dt = (time.time() - t0) * 1000.0
                self.push_ms_ema = dt if self.push_ms_ema == 0 else 0.9 * self.push_ms_ema + 0.1 * dt
                self.pushed += 1
                self._last_push_ts = ts
            except Exception as e:
                self.error = "push: %s" % e
                self._stop.wait(0.5)

    # -- public API ---------------------------------------------------------
    def start(self, win=None, hwnd=None):
        if win is None:
            cur = hwnd or (self.win or {}).get("hwnd")
            win = E.find_window(hwnd=cur) if cur else None
            if win is None:
                win = pick_chrome_window()
        if win is None:
            raise RuntimeError("找不到可用的浏览器窗口")
        # Always drive the window at ONE fixed size parked at a fixed origin:
        # the vision->screen mapping is then constant, and window chrome / page
        # text stays readable in the 0..1000 grid the model answers in.
        try:
            constrain_window(win, self.fixed_w, self.fixed_h)
            win = E.find_window(hwnd=win["hwnd"]) or win
            self.control_rect = [int(v) for v in win32gui.GetWindowRect(win["hwnd"])]
        except Exception:
            self.control_rect = list(win.get("rect") or [])
        E.bring_to_front(win["hwnd"])
        win = E.find_window(hwnd=win["hwnd"]) or win
        with self._lock:
            self.win = win
            self.hwnd = win["hwnd"]
            self.error = ""
            self._window_gone = False
        info = self.ensure_stream()
        if self._cap_thread is None or not self._cap_thread.is_alive():
            self._stop.clear()
            self._cap_thread = threading.Thread(target=self._capture_loop, name="live-cap", daemon=True)
            self._cap_thread.start()
            self._send_thread = threading.Thread(target=self._send_loop, name="live-push", daemon=True)
            self._send_thread.start()
        # wait for the first frames to actually land in the sidecar
        deadline = time.time() + 6.0
        while time.time() < deadline:
            if self.pushed > 0 and self.encoded_count() > 0:
                break
            time.sleep(0.1)
        return {"window": E._public_win(win), "stream": info.get("config") or info,
                "frame": self.frame_size, "pushed": self.pushed}

    def stop(self):
        self._stop.set()
        self._new.set()
        for t in (self._cap_thread, self._send_thread):
            if t is not None and t.is_alive():
                t.join(timeout=2.0)
        self._cap_thread = None
        self._send_thread = None
        try:
            self.sidecar.post("/streams/%s/stop" % self.stream_id)
        except Exception:
            pass
        self.ready = False
        with self._lock:
            self._jpeg = None
            self._jpeg_ts = 0.0
            self.win = None
            self.hwnd = None

    def push_now(self):
        """Capture + push one frame right now (last-resort manual refresh)."""
        jpg = self._grab()
        if not jpg:
            return False
        try:
            self.sidecar.post_bytes("/streams/%s/frame" % self.stream_id, jpg, timeout=10)
            self.pushed += 1
            return True
        except Exception as e:
            self.error = "push: %s" % e
            return False

    def mark_action(self, ts=None):
        """Remember when we last touched the screen (for freshness checks)."""
        with self._lock:
            self._last_action_ts = float(ts if ts is not None else time.time())

    def ask(self, question, system_prompt=LIVE_SYSTEM, k=1, max_tokens=200, timeout=60):
        body = {"question": question, "k": int(k), "max_tokens": int(max_tokens),
                "use_events": False, "system_prompt": system_prompt, "span_s": 0.0}
        return self.sidecar.post("/streams/%s/ask" % self.stream_id, body, timeout=timeout)

    def ask_fresh(self, question, system_prompt=LIVE_SYSTEM, k=1, max_tokens=200,
                  wait_timeout=0.9, timeout=60):
        """Ask the always-on stream once its newest keyframe is newer than the
        last executed action.

        The 10 fps stream already feeds the sidecar; a manual re-capture +
        re-upload per question only added ~300 ms.  So we simply wait for the
        stream's own freshly encoded keyframe (typically 50-350 ms after an
        action, 0 ms when nothing changed), with one manual push as fallback if
        nothing new shows up.  A dead/vanished window is still fatal: we never
        drive input from a frame we could not confirm.
        """
        if not self.alive():
            raise RuntimeError("目标窗口已关闭或不可见，已停止操作")
        with self._lock:
            after_ts = float(self._last_action_ts or 0.0)
        t_wait = time.time()
        ok = self.wait_fresh(after_ts, timeout=wait_timeout)
        self.last_fresh_ms = int(round((time.time() - t_wait) * 1000))
        if not ok and not self.alive():
            raise RuntimeError("目标窗口已关闭或不可见，已停止操作")
        if not self.alive():
            raise RuntimeError("目标窗口已关闭或不可见，已停止操作")
        res = self.ask(question, system_prompt=system_prompt, k=k,
                       max_tokens=max_tokens, timeout=timeout)
        try:
            res = dict(res)
            res["fresh_ms"] = self.last_fresh_ms
        except Exception:
            pass
        return res

    def verify(self, question, max_tokens=8, wait_timeout=2.5, timeout=30):
        """Push a fresh frame and ask a yes/no question (short answer)."""
        if not self.alive():
            raise RuntimeError("目标窗口已关闭或不可见，已停止操作")
        res = self.ask_fresh(question, system_prompt=LIVE_VERIFY, max_tokens=max_tokens,
                             wait_timeout=wait_timeout, timeout=timeout)
        ans = (res.get("answer") or "").strip()
        res["yes"] = ans.startswith("是") or ans.lower().startswith("yes")
        return res

    def alive(self):
        """True when the target window still exists, is visible and the frame is fresh."""
        win = self.win
        if not win:
            return False
        try:
            hwnd = win["hwnd"]
            if not win32gui.IsWindow(hwnd) or not win32gui.IsWindowVisible(hwnd):
                return False
        except Exception:
            return False
        with self._lock:
            jt = self._jpeg_ts
            fs = self.frame_size
        if not fs:
            return False
        return (time.time() - jt) < 3.0

    def latest_jpeg(self):
        with self._lock:
            return self._jpeg

    def state(self):
        with self._lock:
            fs = self.frame_size
            jt = self._jpeg_ts
        out = {
            "stream_id": self.stream_id,
            "ready": bool(self.ready),
            "window_gone": bool(getattr(self, "_window_gone", False)),
            "hwnd": self.hwnd,
            "window": E._public_win(self.win) if self.win else None,
            "frame": fs,
            "grid": self.grid,
            "control_rect": self.control_rect,
            "fps": round(self.cap_fps_ema, 2),
            "captured": self.captured,
            "pushed": self.pushed,
            "cap_ms": round(self.cap_ms_ema, 1),
            "push_ms": round(self.push_ms_ema, 1),
            "frame_age_s": round(time.time() - jt, 3) if jt else None,
            "frame_tokens": self.frame_tokens,
            "sidecar": self.sidecar.base,
            "error": self.error,
        }
        try:
            st = self.sidecar_state()
            kf = st.get("keyframe") or {}
            out["encode"] = {k: kf.get(k) for k in ("encoded", "skipped", "encode_fps", "encode_ms", "window_tokens")}
            out["last_keyframe"] = kf.get("last")
        except Exception as e:
            out["encode_error"] = str(e)
        return out


# ---------------------------------------------------------------------------
# the agent (only runs when a text instruction arrives)
# ---------------------------------------------------------------------------
def _jparse(answer):
    act = E.parse_control_json(answer)
    if act is not None:
        return act
    return _parse_loose(answer)


def _parse_loose(text):
    """Last-resort parser for slightly malformed JSON like ``"x": 355, 151``.

    The vision model occasionally emits ``{"action": "click", "x": 355, 151,
    "tag": "publish"}`` (missing the ``"y":`` key).  Pull the fields out with
    regexes so one bad token does not waste a step.
    """
    t = (text or "").strip()
    if "{" not in t:
        return None
    m = re.search(r'"action"\s*:\s*"([a-zA-Z_]+)"', t)
    if not m:
        return None
    act = {"action": m.group(1)}

    def num_after(key):
        mm = re.search(r'"%s"\s*:\s*(-?\d+)' % key, t)
        return int(mm.group(1)) if mm else None

    def xy_pair_after(key):
        mm = re.search(r'"%s"\s*:\s*(-?\d+)\s*,\s*(-?\d+)' % key, t)
        return (int(mm.group(1)), int(mm.group(2))) if mm else (None, None)

    x = num_after("x")
    y = num_after("y")
    if x is not None and y is None:
        # "x": 355, 151  ->  x=355, y=151
        px, py = xy_pair_after("x")
        if px is not None and py is not None:
            x, y = px, py
    if "x2" in t:
        px, py = xy_pair_after("x2")
        if px is not None:
            act["x2"], act["y2"] = px, py
    for k, v in (("x", x), ("y", y), ("dy", num_after("dy"))):
        if v is not None:
            act[k] = v
    for k in ("tag", "key", "summary"):
        mm = re.search(r'"%s"\s*:\s*"([^"]*)"' % k, t)
        if mm:
            act[k] = mm.group(1)
    mm = re.search(r'"text"\s*:\s*"([^"]*)"', t)
    if mm:
        act["text"] = mm.group(1)
    return act


class LiveAgent:
    def __init__(self, stream, cfg=None, on_idle=None):
        self.stream = stream
        self.cfg = dict(cfg or E.default_cfg())
        self.on_idle = on_idle
        self.lock = threading.RLock()
        self.running = False
        self.instruction = ""
        self.phase = ""
        self.steps = []
        self.result = None
        self.error = ""
        self.likes = 0
        self.commented = False
        self._like_target = 0
        self._stop = threading.Event()
        self._thread = None
        self.started_at = None
        self.finished_at = None

    # -- helpers ------------------------------------------------------------
    def _rect(self):
        with self.stream._lock:
            return self.stream.rect_frame, self.stream.frame_size

    def _run_action(self, act, execute=True):
        win = self.stream.win
        with self.stream._lock:
            rect = list(self.stream.rect_frame) if self.stream.rect_frame else None
            fs = self.stream.frame_size
        if not fs:
            return {"executed": False, "error": "no frame size"}
        if win is None:
            return {"executed": False, "error": "no target window"}
        if not self.stream.alive():
            return {"executed": False, "error": "目标窗口已关闭或不可见"}
        if not execute:
            # dry run: report the mapped target only, never touch the real mouse/keyboard
            res = {"executed": False, "dry_run": True, "action": str(act.get("action") or ""),
                   "describe": E.describe_action(act)}
            try:
                l, t, r, b = rect or win.get("rect") or []
                if l is not None and (str(act.get("action") or "") in ("click", "double_click", "right_click", "scroll")):
                    fx, fy = float(act.get("x") or 0), float(act.get("y") or 0)
                    px = l + int(round(fx / 1000.0 * (r - l)))
                    py = t + int(round(fy / 1000.0 * (b - t)))
                    res["target"] = {"x": max(l + 1, min(r - 2, px)), "y": max(t + 1, min(b - 2, py))}
            except Exception:
                pass
            return res
        # rect_frame is already the cropped region the frame was captured from;
        # trust it (fixed_rect) so model coordinates map exactly onto the image.
        # The vision model answers in 0..1000 normalized coordinates, so the
        # ruler on the frame is drawn in those units and the mapping uses them.
        t_act = time.time()
        res = E.execute_action(act, win, fs[0], fs[1], rect=rect, fixed_rect=True,
                               coord_space="norm1000")
        res["exec_ms"] = int(round((time.time() - t_act) * 1000))
        # mark when the screen was touched: the next question waits for a
        # keyframe captured after this moment (see wait_fresh/ask_fresh)
        self.stream.mark_action(t_act)
        return res

    def _record(self, phase, answer, act, exec_res, model):
        rec = {
            "i": len(self.steps) + 1,
            "phase": phase,
            "answer": (answer or "")[:400],
            "action": act,
            "exec": exec_res,
            "ask_ms": int(round(float(model.get("latency_s") or 0) * 1000)),
            "fresh_ms": model.get("fresh_ms"),
            "t": round(time.time() - (self.started_at or time.time()), 2),
        }
        with self.lock:
            self.steps.append(rec)
        return rec

    def _history_text(self, limit=8):
        out = []
        for s in self.steps[-limit:]:
            a = s.get("action") or {}
            if a:
                out.append(E.describe_action(a))
        return " ; ".join(out)

    def _guard(self, s):
        """Abort immediately when the target window is gone (never act blindly)."""
        if self._stop.is_set():
            raise RuntimeError("任务已中止")
        if not s.alive():
            raise RuntimeError("目标窗口已关闭或不可见，已停止操作")

    def _ask_action(self, phase, question, max_tokens=200, with_history=True):
        self._guard(self.stream)
        # Append a short action log so the model does not repeat the same click
        # on a feed where every card looks alike.  Phases that must NOT copy the
        # previous click location (e.g. comment button right after liking) pass
        # with_history=False, otherwise the model parrots the like coordinates.
        hist = self._history_text(6) if with_history else ""
        q = question
        if hist:
            q = question + "\n最近几步已执行的动作（供参考，不要重复无效动作）：" + hist
        res = self.stream.ask_fresh(q, max_tokens=max_tokens)
        ans = res.get("answer") or ""
        act = _jparse(ans)
        return ans, act, res

    def _after_likes(self, s, execute, settle):
        """Like cards until ``like_target`` is reached (verified per click)."""
        like_target = self._like_target
        like_tries = 0
        while (self.likes < like_target) and not self._stop.is_set() and like_tries < max(4, like_target * 4):
            like_tries += 1
            self._guard(s)
            self._set_phase("点赞 %d/%d" % (self.likes, like_target))
            q = (
                "任务：在知乎信息流里给内容点赞，已完成 %d/%d 个。\n"
                "请在画面里找到一条内容卡片底部操作栏里的『赞同』按钮（向上箭头图标 + 文字“赞同”，通常还带一个数字，如“123 赞同”）。"
                "输出 click，坐标落在该『赞同』按钮上，并带上 \"tag\":\"like\"。\n"
                "如果画面里能看到的卡片都已经点赞（按钮显示“已赞同”或蓝色高亮），就改为输出 scroll（dy=4）继续往下刷。\n"
                "不要点击标题、正文或作者名，只点操作栏里的『赞同』。"
            ) % (self.likes, like_target)
            ans, act, res = self._ask_action("点赞", q)
            self._record("点赞", ans, act, None, res)
            if not act:
                time.sleep(0.2)
                continue
            a = act.get("action")
            if a == "done":
                break
            ex = self._run_action(act, execute=execute)
            self.steps[-1]["exec"] = ex
            if a != "click":
                time.sleep(min(settle, 0.08))
                continue
            # no long fixed sleep: ask_fresh() already waits for the stream's
            # newest keyframe to be captured after this click
            time.sleep(0.05)
            vres = s.verify("画面上是否出现了『已赞同』字样，或者某个赞同按钮变成了蓝色高亮状态？")
            self._record("点赞校验", vres.get("answer") or "", None, None, vres)
            if not vres.get("yes"):
                # the like state can take a beat to repaint after the click:
                # wait for one more fresh keyframe and check once more before
                # giving up (otherwise we scroll away from a like that worked)
                time.sleep(0.28)
                self.stream.mark_action(time.time())
                vres = s.verify("画面上是否出现了『已赞同』字样，或者某个赞同按钮变成了蓝色高亮状态？")
                self._record("点赞校验", vres.get("answer") or "", None, None, vres)
            if vres.get("yes"):
                with self.lock:
                    self.likes += 1
            else:
                # not confirmed: scroll a bit so the next try uses another card
                ex = self._run_action({"action": "scroll", "x": 400, "y": 500, "dy": 3}, execute=execute)
                self._record("点赞", "滚动换一条", {"action": "scroll", "dy": 3}, ex, {})
                time.sleep(0.05)

    def _after_comment(self, s, execute, settle, comment_text):
        self._guard(s)
        like_done = self._like_target and self.likes >= self._like_target
        base_q = ("任务：在一条内容下发表评论。"
                  + ("刚才给这条内容点了赞（画面里它的操作栏显示“已赞同”或蓝色高亮）。\n" if like_done else "")
                  + "第 1 步——在画面里找到这条内容卡片底部操作栏里的『评论』按钮：它是气泡/对话框图标，"
                    "位于『赞同』按钮的右侧（在 0-1000 归一化坐标里，『赞同』通常在 x≈100-180，"
                    "『评论』通常在 x≈260-360，比赞同更靠右）。\n"
                    "输出 click，坐标落在『评论』按钮（气泡图标）正中央，并带 \"tag\":\"comment\"。\n"
                    "严禁再点『赞同/已赞同』（它在左侧，x<200），也不要点标题、正文或“收起评论”。")
        ans, act, res = self._ask_action("评论", base_q, with_history=False)
        self._record("评论", ans, act, None, res)

        def _click_looks_like_like(a):
            # model parrot: the same x as the like button (left column) -> wrong target
            return a and a.get("action") == "click" and float(a.get("x") or 1000) < 200

        def _open_box(a):
            ex = self._run_action(a, execute=execute)
            self.steps[-1]["exec"] = ex
            time.sleep(0.06)
            return ex

        def _confirm():
            vres = s.verify("画面上是否有评论输入框处于展开状态（有输入光标/“写评论…”提示）？")
            self._record("评论校验", vres.get("answer") or "", None, None, vres)
            return vres.get("yes")

        if act and act.get("action") == "click":
            _open_box(act)
            if _confirm():
                self._finish_comment(s, execute, settle, comment_text)
                return

        # ---- strategies when the model click did not open the comment box -----
        tried = set()
        if act and act.get("action") == "click":
            tried.add((round(float(act.get("x") or 0)), round(float(act.get("y") or 0))))

        # (a) ask again, explicitly excluding the like column, no action history
        hint = ("上一次点击的坐标 x=%s 落在『赞同』按钮那一列（左侧），所以评论框没有展开。"
                % (act.get("x") if act else "?"))
        ans_b, act_b, res_b = self._ask_action(
            "评论",
            base_q + "\n" + hint +
            "\n请重新定位气泡图标的『评论』按钮（在赞同右侧的同一行），输出 click + \"tag\":\"comment\"。",
            with_history=False)
        self._record("评论", ans_b, act_b, None, res_b)
        if act_b and act_b.get("action") == "click":
            key = (round(float(act_b.get("x") or 0)), round(float(act_b.get("y") or 0)))
            if key not in tried and not _click_looks_like_like(act_b):
                tried.add(key)
                _open_box(act_b)
                if _confirm():
                    self._finish_comment(s, execute, settle, comment_text)
                    return

        # (b) deterministic fallback: same row as the like button, to its right.
        # Verified layout on the 1000-wide frame: 赞同 x≈100-180, 评论 x≈260-360.
        rows = []
        if act and act.get("action") == "click":
            rows.append(float(act.get("y") or 0))
        if act_b and act_b.get("action") == "click":
            rows.append(float(act_b.get("y") or 0))
        for st in self.steps:
            a = st.get("action") or {}
            if st.get("phase") == "点赞" and a.get("action") == "click":
                rows.append(float(a.get("y") or 0))
        for y in rows[:3]:
            y = int(round(y))
            for x in (290, 330, 260, 360):
                key = (round(x), round(y))
                if key in tried:
                    continue
                tried.add(key)
                ex = self._run_action({"action": "click", "x": x, "y": y, "tag": "comment"}, execute=execute)
                self._record("评论", "候选坐标重试 评论按钮 (%d,%d)" % (x, y),
                             {"action": "click", "x": x, "y": y, "tag": "comment"}, ex, {})
                time.sleep(0.06)
                if _confirm():
                    self._finish_comment(s, execute, settle, comment_text)
                    return
        self._record("评论", "未找到评论按钮/评论框未展开", None, None, {})

    def _finish_comment(self, s, execute, settle, comment_text):
        """Comment box is open: type the text, submit (Ctrl+Enter), verify,
        with a model-driven publish-button fallback."""
        if execute:
            E.send_text(comment_text)
            time.sleep(0.12)
            E.send_key_combo("Ctrl+Enter")
            time.sleep(0.25)
            self.stream.mark_action(time.time())
        self._record("评论", "输入评论并提交: %s" % comment_text,
                     {"action": "type", "text": comment_text}, {"executed": bool(execute)}, {})
        vres = s.verify("画面里这条内容下面是否已经出现了刚发布的评论文字，或者提示“发布成功”？")
        self._record("评论校验", vres.get("answer") or "", None, None, vres)
        if vres.get("yes"):
            with self.lock:
                self.commented = True
            return
        # fallback: let the model find the publish button
        ans2, act2, res2 = self._ask_action(
            "评论", "评论输入框里应该已经输入好文字了。请找到『发布』按钮并点击，输出 click 并带 \"tag\":\"publish\"。",
            with_history=False)
        self._record("评论", ans2, act2, None, res2)
        if act2 and act2.get("action") in ("click", "key"):
            ex = self._run_action(act2, execute=execute)
            self.steps[-1]["exec"] = ex
            time.sleep(0.08)
            v2 = s.verify("评论是否已经发布成功（画面里出现了刚发布的评论文字）？")
            self._record("评论校验", v2.get("answer") or "", None, None, v2)
            with self.lock:
                self.commented = v2.get("yes", False)

    # -- generic instruction follower ---------------------------------------
    def _run_generic(self, s, instruction, execute, settle, max_steps):
        """Follow an arbitrary text instruction turn by turn, using the live
        video stream (fresh frame -> sidecar ask -> one JSON action -> execute).
        Stops on ``done``, after ``max_steps``, on user abort, or when the
        target window disappears.  This is the "listen to text + watch the
        screen in real time" mode."""
        self._set_phase("执行指令")
        self._record("指令", instruction[:200], None, None, {})
        done = False
        last_sig = ""
        repeat = 0
        for i in range(max_steps):
            if self._stop.is_set():
                break
            self._guard(s)
            step_no = i + 1
            self._set_phase("执行指令 %d/%d" % (step_no, max_steps))
            hist = self._history_text(6)
            q = ("用户指令：%s\n" % instruction)
            if hist:
                q += "最近已执行动作：" + hist + "\n"
            q += ("请根据当前画面输出下一步唯一一个动作 JSON（click/scroll/type/key/wait/done）。"
                  "完成后输出 {\"action\":\"done\",\"summary\":\"...\"}。")
            ans, act, res = self._ask_action("指令", q)
            self._record("指令", ans, act, None, res)
            if not act:
                time.sleep(0.25)
                continue
            a = act.get("action")
            if a == "done":
                with self.lock:
                    self.result = {
                        "done": True,
                        "summary": act.get("summary") or "已完成",
                        "elapsed_s": round(time.time() - (self.started_at or time.time()), 2),
                    }
                done = True
                break
            ex = self._run_action(act, execute=execute)
            self.steps[-1]["exec"] = ex
            if a == "wait":
                time.sleep(max(0.6, settle * 2))
                continue
            sig = E.describe_action(act)
            if sig == last_sig:
                repeat += 1
            else:
                last_sig, repeat = sig, 1
            if repeat >= 3:
                with self.lock:
                    self.result = {"done": False, "summary": "连续 3 次相同动作，已停止",
                                   "elapsed_s": round(time.time() - (self.started_at or time.time()), 2)}
                return
            # no fixed sleep here: ask_fresh() waits for a keyframe captured
            # after the action we just executed
            time.sleep(0.04)
        if not done and not self._stop.is_set():
            with self.lock:
                self.result = {"done": False, "summary": "达到最大步数 %d" % max_steps,
                               "elapsed_s": round(time.time() - (self.started_at or time.time()), 2)}

    # -- task loop ----------------------------------------------------------
    def start(self, instruction, max_steps=18, execute=True, settle_ms=120,
              like_target=2, comment_text="", scroll_first=True, url=None):
        with self.lock:
            if self.running:
                raise RuntimeError("已有任务在运行")
            self.running = True
            self.instruction = instruction or ""
            self.steps = []
            self.result = None
            self.error = ""
            self.phase = "准备"
            self.likes = 0
            self.commented = False
            self._stop.clear()
            self.started_at = time.time()
            self.finished_at = None
        kwargs = dict(instruction=instruction or "", max_steps=max(1, min(40, int(max_steps))),
                      execute=execute, settle_ms=settle_ms,
                      like_target=max(0, int(like_target or 0)),
                      comment_text=comment_text or "", scroll_first=scroll_first,
                      url=url or "")
        self._thread = threading.Thread(target=self._run, kwargs=kwargs, daemon=True)
        self._thread.start()

    def stop(self):
        self._stop.set()

    def _set_phase(self, phase):
        with self.lock:
            self.phase = phase

    def _run(self, **kw):
        try:
            self._loop(**kw)
        except RuntimeError as e:
            with self.lock:
                self.error = str(e)
        except Exception as e:
            with self.lock:
                self.error = "%s: %s" % (type(e).__name__, e)
        finally:
            with self.lock:
                self.running = False
                self.finished_at = time.time()
                if not self.result:
                    self.result = {
                        "done": False,
                        "summary": ("已停止：%s" % self.error) if self.error else "任务结束",
                        "likes": self.likes, "commented": bool(self.commented),
                        "elapsed_s": round((self.finished_at - (self.started_at or self.finished_at)), 2),
                    }
                self.phase = "待命" if self.stream.alive() else "窗口已关闭"
            if self.on_idle:
                try:
                    self.on_idle()
                except Exception:
                    pass
            if not self.stream.alive():
                # never leave a dead window being "controlled" or streamed
                self.stream.stop()

    def _loop(self, instruction, max_steps, execute, settle_ms, like_target,
              comment_text, scroll_first, url):
        s = self.stream
        if not s.ready:
            raise RuntimeError("视频流尚未就绪，先用 /live/start 启动")
        with self.lock:
            self._like_target = like_target
        settle = max(0.0, settle_ms / 1000.0)
        zhihu = ("知乎" in instruction) or ("zhihu" in instruction.lower())
        generic = not zhihu and not comment_text and not url and like_target <= 0

        def _on_zhihu_feed():
            title = (s.win or {}).get("title") or ""
            # 知乎首页标题形如「(8 条消息) 首页 - 知乎 - Google Chrome」；
            # 文章/问题详情页标题是「如何评价… - 知乎 - Google Chrome」，那里没有
            # 多条信息流卡片，必须先回到首页信息流。
            return ("知乎" in title) and ("首页" in title)

        # ---- phase 1: make sure we are on the right page -------------------
        self._set_phase("打开页面")
        if url:
            if execute:
                navigate(s.win, url)
                time.sleep(settle)
            else:
                self._record("打开页面", "dry-run: 不导航到 %s" % url, None, {"executed": False, "dry_run": True}, {})
        elif zhihu and not _on_zhihu_feed():
            if execute:
                navigate(s.win, "https://www.zhihu.com/")
                t0 = time.time()
                while time.time() - t0 < 3.0:
                    cur = E.find_window(hwnd=s.win["hwnd"])
                    if cur:
                        s.win = cur
                    if _on_zhihu_feed():
                        break
                    time.sleep(0.2)
                time.sleep(0.5)
            self._record("打开页面", "导航到知乎首页信息流", None,
                         {"executed": bool(execute), "dry_run": not execute}, {})
        else:
            self._record("打开页面", "已在目标页面: %s" % ((s.win or {}).get("title") or "")[:60], None, None, {})

        # ---- generic mode: follow the user's instruction directly ----------
        if generic:
            self._run_generic(s, instruction, execute, settle, max_steps)
            return

        # ---- phase 2: 刷 (scroll the feed deterministically, no LLM cost) ---
        if scroll_first and like_target > 0:
            self._set_phase("刷一刷")
            rect, fs = self._rect()
            cx = (fs[0] // 2) if fs else 400
            cy = int((fs[1] or 800) * 0.55)
            for k in range(2):
                if self._stop.is_set():
                    break
                ex = self._run_action({"action": "scroll", "x": cx, "y": cy, "dy": 4}, execute=execute)
                self._record("刷一刷", "滚动信息流", {"action": "scroll", "dy": 4}, ex, {})
                time.sleep(settle)

        # ---- phase 3: 点赞 N 个 -------------------------------------------
        if like_target > 0 and not self._stop.is_set():
            self._after_likes(s, execute, settle)

        # ---- phase 4: 评论 -------------------------------------------------
        if comment_text and not self._stop.is_set():
            self._set_phase("评论")
            self._after_comment(s, execute, settle, comment_text)

        # ---- done ----------------------------------------------------------
        self._set_phase("完成")
        summary = "已点赞 %d/%d 个" % (self.likes, like_target) if like_target else ""
        if comment_text:
            summary += ("；评论%s" % ("已发布" if self.commented else "未确认"))
        with self.lock:
            self.result = {
                "done": self.likes >= like_target if like_target else True,
                "summary": summary.strip("；"),
                "likes": self.likes,
                "commented": bool(self.commented),
                "elapsed_s": round((self.finished_at or time.time()) - (self.started_at or time.time()), 2),
            }
        # back to idle: the video stream keeps feeding, the model is not called
        self._set_phase("待命")

    # -- state --------------------------------------------------------------
    def state(self):
        with self.lock:
            st = {
                "running": self.running,
                "instruction": self.instruction,
                "phase": self.phase,
                "likes": self.likes,
                "commented": self.commented,
                "steps": list(self.steps),
                "result": self.result,
                "error": self.error,
                "elapsed_s": round(((self.finished_at or time.time()) - self.started_at), 2) if self.started_at else 0,
            }
        return st


# ---------------------------------------------------------------------------
# idle "waiting" heartbeat: keeps emitting a waiting signal after a task is
# done (or before the first instruction) so the agent knows it is idle and the
# UI/API always sees a live pulse.  The waiting KV cache is evicted in fixed
# 16-token groups: one group is in flight at a time and the previous group is
# discarded as soon as the next one is produced.
# ---------------------------------------------------------------------------
class WaitHeartbeat:
    def __init__(self, interval=2.0, group=WAIT_TOKEN_GROUP, on_tick=None, is_idle=None):
        self.interval = max(0.2, float(interval))
        self.group = max(1, int(group))
        self.on_tick = on_tick
        self.is_idle = is_idle
        self._stop = threading.Event()
        self._thread = None
        self.lock = threading.RLock()
        self.count = 0
        self.tokens = 0
        self.dropped_tokens = 0
        self.dropped_groups = 0
        self.last = None
        self._last_ts = 0.0
        self._group_tokens = None

    def group_tokens(self):
        if self._group_tokens is None:
            self._group_tokens = waiting_group_tokens(self.group)
        return list(self._group_tokens)

    def _tick(self, reason="idle"):
        g = self.group_tokens()
        with self.lock:
            now = time.time()
            dropped = len(g) if self.count > 0 else 0
            self.count += 1
            self.tokens += len(g)
            if dropped:
                self.dropped_tokens += dropped
                self.dropped_groups += 1
            self.last = {
                "seq": self.count,
                "ts": round(now, 3),
                "signal": "waiting",
                "reason": reason,
                "group_tokens": len(g),
                "group_index": self.count,
                "cache": {
                    "group_size": self.group,
                    "kept": len(g),
                    "dropped": dropped,
                    "dropped_groups": self.dropped_groups,
                    "dropped_tokens": self.dropped_tokens,
                    "policy": "evict 16-token group",
                },
                "tokens_preview": g[:4],
            }
            self._last_ts = now
        if self.on_tick:
            try:
                self.on_tick(self.last)
            except Exception:
                pass
        return self.last

    def start(self):
        if self._thread is not None and self._thread.is_alive():
            return
        self._stop.clear()
        self._thread = threading.Thread(target=self._loop, name="live-wait", daemon=True)
        self._thread.start()

    def _loop(self):
        while not self._stop.is_set():
            idle = True
            if self.is_idle is not None:
                try:
                    idle = bool(self.is_idle())
                except Exception:
                    idle = True
            if idle:
                self._tick("idle")
            if self._stop.wait(self.interval):
                break

    def stop(self):
        self._stop.set()
        t = self._thread
        if t is not None and t.is_alive():
            t.join(timeout=1.5)
        self._thread = None

    def reset(self):
        with self.lock:
            self.count = 0
            self.tokens = 0
            self.dropped_tokens = 0
            self.dropped_groups = 0
            self.last = None
            self._last_ts = 0.0

    def state(self):
        with self.lock:
            return {
                "active": bool(self._thread is not None and self._thread.is_alive()),
                "interval_s": self.interval,
                "group_size": self.group,
                "ticks": self.count,
                "wait_tokens_emitted": self.tokens,
                "dropped_groups": self.dropped_groups,
                "dropped_tokens": self.dropped_tokens,
                "kept_tokens": self.count * self.group - self.dropped_tokens,
                "last": self.last,
                "age_s": round(time.time() - self._last_ts, 2) if self._last_ts else None,
            }


# ---------------------------------------------------------------------------
# service wrapper used by engine.py serve (/live/*)
# ---------------------------------------------------------------------------
class LiveService:
    def __init__(self, cfg=None):
        self.cfg = dict(cfg or E.default_cfg())
        self.stream = None
        self.agent = None
        self.lock = threading.RLock()
        self.wait_interval = float(os.environ.get("OMNI_WAIT_INTERVAL") or 2.0)
        self.events = []
        self.events_lock = threading.Lock()
        self.heartbeat = WaitHeartbeat(interval=self.wait_interval, is_idle=self._is_idle,
                                       on_tick=self._on_wait)
        self.heartbeat.start()

    def _stream(self, **kw):
        with self.lock:
            if self.stream is None:
                self.stream = LiveStream(**kw)
                self.agent = LiveAgent(self.stream, self.cfg, on_idle=self._resume_wait)
            return self.stream

    def _log_event(self, kind, text, **extra):
        ev = {"seq": len(self.events) + 1, "ts": round(time.time(), 3), "kind": kind, "text": text}
        ev.update(extra)
        with self.events_lock:
            self.events.append(ev)
            if len(self.events) > 200:
                del self.events[:-200]
        return ev

    def _on_wait(self, tick):
        self._log_event("waiting", "等待新指令…", group=tick.get("group_tokens"),
                        dropped=tick.get("cache", {}).get("dropped_tokens"))

    def events_since(self, since=0, limit=100):
        with self.events_lock:
            evs = [e for e in self.events if e["seq"] > int(since or 0)]
        return evs[-int(limit or 100):]

    def _is_idle(self):
        with self.lock:
            if self.agent is not None:
                return not self.agent.running
        return True

    def _resume_wait(self):
        """A task just finished: emit one waiting signal immediately."""
        self.heartbeat._tick("task_done")

    def state(self):
        with self.lock:
            st = self.stream.state() if self.stream else {"ready": False}
            ag = self.agent.state() if self.agent else {"running": False}
        out = {"ok": True, "stream": st, "agent": ag, "waiting": self.heartbeat.state()}
        return out

    def handle_get(self, path, query=None):
        if path == "/live/state":
            return self.state()
        if path == "/live/frame":
            jpg = self.stream.latest_jpeg() if self.stream else None
            return {"jpeg": jpg}
        if path == "/live/window":
            win = pick_chrome_window()
            return {"ok": True, "window": E._public_win(win)}
        if path == "/live/events":
            q = query or {}
            since = 0
            try:
                since = int(q.get("since") or 0)
            except Exception:
                since = 0
            return {"ok": True, "events": self.events_since(since),
                    "waiting": self.heartbeat.state(),
                    "last_seq": self.events[-1]["seq"] if self.events else 0}
        return None

    def handle_post(self, path, body):
        body = body or {}
        if path == "/live/browser":
            return {"ok": True, **open_browser((body.get("url") or "https://www.zhihu.com/").strip())}
        if path == "/live/start":
            kw = {}
            for k in ("stream_id", "max_side", "crop_top", "jpeg_quality", "fps",
                      "frame_tokens", "max_encode_fps", "max_interval", "push_fps", "grid",
                      "fixed_w", "fixed_h"):
                if body.get(k) is not None:
                    kw[k] = body[k]
            if body.get("sidecar"):
                kw["sidecar"] = body["sidecar"]
            s = self._stream(**kw)
            win = None
            if body.get("hwnd"):
                win = E.find_window(hwnd=body["hwnd"])
            if win is None and body.get("window"):
                win = E.find_window(selector={"title": body["window"]})
            info = s.start(win=win, hwnd=win["hwnd"] if win else None)
            return {"ok": True, **info, "state": self.state()}
        if path == "/live/stop":
            with self.lock:
                if self.agent:
                    self.agent.stop()
                if self.stream:
                    self.stream.stop()
                    self.stream = None
                    self.agent = None
            return {"ok": True, "stopped": True}
        if path == "/live/abort":
            with self.lock:
                if self.agent:
                    self.agent.stop()
            return {"ok": True, "aborting": True}
        if path == "/live/task":
            instr = (body.get("instruction") or body.get("goal") or body.get("prompt") or "").strip()
            if not instr:
                return {"ok": False, "error": "需要 instruction（一句话要做什么）"}
            with self.lock:
                s = self.stream
                ag = self.agent
            if s is None or not s.ready:
                s = self._stream()
                win = pick_chrome_window()
                if win is None:
                    sp = spawn_chrome(body.get("url") or "https://www.zhihu.com/")
                    win = _wait_chrome_window(20.0)
                    if win is None:
                        return {"ok": False, "error": "无法打开 Chrome 窗口", "spawn": sp}
                s.start(win=win)
                ag = self.agent
            if body.get("url"):
                if body.get("execute", True) is not False:
                    navigate(s.win, body["url"])
                    time.sleep(0.6)
            # social-flow parameters (zhihu like/comment) are derived from the
            # instruction; anything else is a generic "follow my text" task
            like_target = body.get("like_target")
            if like_target is None:
                parsed = _like_count_of(instr)
                like_target = parsed if parsed is not None else 0
            comment_text = body.get("comment_text")
            if comment_text is None:
                comment_text = "写得不错，学习了" if ("评论" in instr or "comment" in instr.lower()) else ""
            try:
                ag.start(instr,
                         max_steps=body.get("max_steps") or (18 if like_target else 12),
                         execute=body.get("execute", True) is not False,
                         settle_ms=body.get("settle_ms") or 120,
                         like_target=like_target,
                         comment_text=comment_text or "",
                         scroll_first=body.get("scroll_first", True) is not False,
                         url=body.get("nav_url") or "")
            except RuntimeError as e:
                return {"ok": False, "error": str(e)}
            self._log_event("task", "开始指令: %s" % instr[:120])
            return {"ok": True, "started": True, "instruction": instr}
        return None
