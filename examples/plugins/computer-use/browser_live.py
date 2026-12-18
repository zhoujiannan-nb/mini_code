"""An isolated browser target for the Omni session.

This is deliberately a different input path from :mod:`engine`:

* the window is a dedicated Chrome process with its own user-data-dir and a
  loopback-only CDP port;
* frames come from ``Page.captureScreenshot`` over CDP (the page viewport,
  without browser chrome or the real desktop);
* mouse / wheel / keyboard events are injected into that page with CDP
  ``Input.dispatch*`` through Playwright.  Nothing calls ``SendInput``,
  ``SetCursorPos`` or touches the foreground window.

The browser and its page deliberately survive an Omni session: stopping a
session only disconnects Playwright.  A later session reattaches to the same
window, so a game in progress is not closed by pressing "结束会话".
"""
from __future__ import annotations

import io
import json
import os
import queue
import subprocess
import threading
import time
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any

from PIL import Image
from playwright.sync_api import TimeoutError as PlaywrightTimeoutError, sync_playwright

from session_live import SessionStream


DEFAULT_CHROME = r"C:\Program Files\Google\Chrome\Application\chrome.exe"


_HOME_HTML = """<!doctype html>
<html><head><meta charset="utf-8"><title>Omni 隔离浏览器</title>
<style>
html,body{margin:0;background:#f3f6fb;color:#182230;font-family:"Microsoft YaHei",Arial,sans-serif}
main{max-width:900px;margin:70px auto;padding:0 32px}
h1{font-size:42px;margin:0 0 8px}
p{font-size:20px;color:#50617a;margin:0 0 30px}
form{display:flex;gap:12px}
input{flex:1;font-size:26px;padding:16px 18px;border:2px solid #9fb2ca;border-radius:10px}
button{font-size:24px;padding:0 26px;border:0;border-radius:10px;background:#2563eb;color:white}
.links{display:flex;gap:14px;flex-wrap:wrap;margin-top:28px}
a{font-size:22px;padding:14px 20px;background:white;border:1px solid #b8c7da;border-radius:10px;color:#1d4ed8;text-decoration:none}
.hint{margin-top:26px;font-size:18px;color:#68788e}
</style></head><body><main>
<h1>Omni 隔离浏览器</h1>
<p>这里的鼠标、滚轮和键盘由虚拟输入控制，不会移动宿主机的指针。</p>
<form onsubmit="go();return false"><input id="u" autofocus placeholder="输入网址，例如 lichess.org" autocomplete="off"><button type="submit">打开</button></form>
<div class="links">
<a href="https://lichess.org/">Lichess 国际象棋</a>
<a href="https://www.chess.com/play/computer">Chess.com 对电脑</a>
<a href="https://www.bing.com/">Bing</a>
<a href="https://www.baidu.com/">百度</a>
</div>
<p class="hint">输入带空格的文字会搜索；也可以用 Omni 页面上方的启动网址直接打开。</p>
</main><script>
function go(){
  var v=document.getElementById('u').value.trim();
  if(!v)return;
  if(!/^[a-z]+:\\/\\//i.test(v)){
    v = v.indexOf(' ') < 0 ? 'https://'+v : 'https://www.bing.com/search?q='+encodeURIComponent(v);
  }
  location.href=v;
}
</script></body></html>"""
HOME_URL = "data:text/html;charset=utf-8," + urllib.parse.quote(_HOME_HTML)


def _display_url(url: str) -> str:
    if url == HOME_URL:
        return "Omni 隔离浏览器首页"
    if url.startswith("data:"):
        return "内嵌测试页面"
    return url


def _repo_root() -> Path:
    # examples/plugins/computer-use/browser_live.py -> repo root
    return Path(__file__).resolve().parents[3]


def _env_bool(name: str, default: bool = False) -> bool:
    raw = os.environ.get(name)
    if raw is None:
        return default
    return raw.strip().lower() in ("1", "true", "yes", "on")


def browser_port() -> int:
    try:
        return int(os.environ.get("OMNI_BROWSER_CDP_PORT") or 9333)
    except Exception:
        return 9333


def browser_profile() -> Path:
    raw = os.environ.get("OMNI_BROWSER_PROFILE") or ""
    return Path(raw) if raw else _repo_root() / "build" / "omni" / "isolated-browser-profile"


def cdp_url(port: int | None = None) -> str:
    return "http://127.0.0.1:%d" % int(port or browser_port())


_LOCAL = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def _cdp_version(port: int | None = None, timeout: float = 1.0) -> dict[str, Any] | None:
    try:
        with _LOCAL.open(cdp_url(port) + "/json/version", timeout=timeout) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except Exception:
        return None


def _version_is_headless(version: dict[str, Any] | None) -> bool:
    v = version or {}
    return ("headless" in str(v.get("Browser") or "").lower()
            or "headless" in str(v.get("User-Agent") or "").lower())


def close_browser(port: int | None = None, timeout: float = 8.0) -> bool:
    """Close only the dedicated Chrome on the loopback CDP port.

    Used when switching between a headless regression instance and the real
    window, and by tests for cleanup.  It sends CDP Browser.close, never
    taskkill/Stop-Process on a possibly shared chrome.exe.
    """
    port = int(port or browser_port())
    version = _cdp_version(port)
    if version is None:
        return True
    ws_url = version.get("webSocketDebuggerUrl")
    if not ws_url:
        return False
    try:
        from websockets.sync.client import connect
        with connect(ws_url, open_timeout=2.0, close_timeout=1.0) as ws:
            ws.send(json.dumps({"id": 1, "method": "Browser.close"}))
            try:
                ws.recv(timeout=1.0)
            except Exception:
                pass
    except Exception:
        return False
    deadline = time.time() + max(1.0, float(timeout))
    while time.time() < deadline:
        if _cdp_version(port, timeout=0.3) is None:
            return True
        time.sleep(0.2)
    return False


def _normalize_url(url: str) -> str:
    url = (url or "").strip()
    if not url:
        return ""
    low = url.lower()
    if low.startswith(("http://", "https://", "file://", "about:", "chrome://", "data:")):
        return url
    return "https://" + url


def ensure_browser(url: str = "", headless: bool | None = None, *,
                   port: int | None = None, profile: str | os.PathLike | None = None,
                   timeout: float = 30.0) -> dict[str, Any]:
    """Start the dedicated Chrome if needed and wait for its loopback CDP port.

    A normal Chrome window is the default.  ``OMNI_BROWSER_HEADLESS=1`` (or
    the explicit argument) exists for automated regression tests; it does not
    produce a window and is never the production default.
    """
    port = int(port or browser_port())
    if headless is None:
        headless = _env_bool("OMNI_BROWSER_HEADLESS", False)
    existing = _cdp_version(port)
    if existing is not None:
        existing_headless = _version_is_headless(existing)
        if existing_headless != bool(headless):
            # The port/profile belong to this Omni isolated browser, never to
            # the user's normal Chrome.  Switching from a headless test to the
            # requested real window must not silently attach to a hidden
            # browser, so restart just this dedicated instance.
            if not close_browser(port):
                raise RuntimeError(
                    "隔离浏览器当前%s，但请求%s；且无法自动关闭它（CDP %s）"
                    % ("为无头模式" if existing_headless else "为可见窗口",
                       "无头模式" if headless else "可见窗口", cdp_url(port)))
        else:
            return {"ok": True, "started": False, "port": port,
                    "cdp": cdp_url(port), "headless": existing_headless,
                    "version": existing}

    chrome = os.environ.get("OMNI_BROWSER_CHROME") or DEFAULT_CHROME
    if not Path(chrome).is_file():
        raise RuntimeError("找不到 Chrome 可执行文件: %s" % chrome)

    prof = Path(profile) if profile is not None else browser_profile()
    prof.mkdir(parents=True, exist_ok=True)
    # The window flags only affect the OS window.  The model always sees the
    # fixed page viewport configured by BrowserStream (1280x800 by default).
    try:
        left = int(os.environ.get("OMNI_BROWSER_LEFT") or 30)
        top = int(os.environ.get("OMNI_BROWSER_TOP") or 10)
        width = int(os.environ.get("OMNI_BROWSER_WIDTH") or 1320)
        height = int(os.environ.get("OMNI_BROWSER_HEIGHT") or 880)
    except Exception:
        left, top, width, height = 30, 10, 1320, 880

    args = [
        chrome,
        "--user-data-dir=%s" % prof,
        "--remote-debugging-port=%d" % port,
        "--remote-debugging-address=127.0.0.1",
        "--remote-allow-origins=*",
        "--no-first-run",
        "--no-default-browser-check",
        "--disable-features=Translate,CalculateNativeWinOcclusion",
        "--disable-background-timer-throttling",
        "--disable-backgrounding-occluded-windows",
        "--disable-renderer-backgrounding",
        "--disable-session-crashed-bubble",
        "--hide-crash-restore-bubble",
    ]
    if headless:
        args.append("--headless=new")
    else:
        args.extend([
            "--window-position=%d,%d" % (left, top),
            "--window-size=%d,%d" % (width, height),
        ])
    args.append(_normalize_url(url) or "about:blank")

    creationflags = 0
    if os.name == "nt":
        creationflags = (getattr(subprocess, "DETACHED_PROCESS", 0)
                         | getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0))
    log_path = prof / "chrome-launch.log"
    log_file = None
    try:
        log_file = open(log_path, "ab")
        proc = subprocess.Popen(args, stdin=subprocess.DEVNULL,
                                stdout=log_file, stderr=log_file,
                                close_fds=True, creationflags=creationflags)
    finally:
        if log_file is not None:
            log_file.close()

    deadline = time.time() + max(2.0, float(timeout))
    version = None
    while time.time() < deadline:
        version = _cdp_version(port, timeout=0.6)
        if version is not None:
            break
        if proc.poll() is not None:
            break
        time.sleep(0.2)
    if version is None:
        raise RuntimeError("隔离 Chrome 未在 %.0fs 内开放 CDP 端口 %d（pid=%s，exit=%s，日志 %s）"
                           % (float(timeout), port, proc.pid, proc.poll(), log_path))
    return {"ok": True, "started": True, "pid": proc.pid, "port": port,
            "cdp": cdp_url(port), "profile": str(prof),
            "headless": bool(headless), "version": version}


_PW_KEYS = {
    "enter": "Enter", "tab": "Tab", "esc": "Escape", "escape": "Escape",
    "backspace": "Backspace", "delete": "Delete", "del": "Delete",
    "insert": "Insert", "home": "Home", "end": "End",
    "pageup": "PageUp", "pgup": "PageUp",
    "pagedown": "PageDown", "pgdn": "PageDown",
    "up": "ArrowUp", "down": "ArrowDown", "left": "ArrowLeft", "right": "ArrowRight",
    "arrowup": "ArrowUp", "arrowdown": "ArrowDown",
    "arrowleft": "ArrowLeft", "arrowright": "ArrowRight",
    "space": "Space", "capslock": "CapsLock",
    "printscreen": "PrintScreen", "pause": "Pause",
    "ctrl": "Control", "control": "Control", "alt": "Alt",
    "shift": "Shift", "win": "Meta", "meta": "Meta",
    "plus": "Plus",
    "f1": "F1", "f2": "F2", "f3": "F3", "f4": "F4", "f5": "F5", "f6": "F6",
    "f7": "F7", "f8": "F8", "f9": "F9", "f10": "F10", "f11": "F11", "f12": "F12",
}


def _playwright_key(combo: str) -> str:
    raw = str(combo or "").strip()
    if not raw:
        raise ValueError("empty key")
    parts = [p.strip() for p in raw.replace(" ", "").split("+") if p.strip()]
    if not parts:
        # A lone plus key is a legal key.  The old SendInput mapping accepted
        # it too; splitting above intentionally drops the empty side.
        if raw == "+":
            return "Plus"
        raise ValueError("empty key")
    out: list[str] = []
    for part in parts:
        key = _PW_KEYS.get(part.lower())
        if key is not None:
            out.append(key)
        elif len(part) == 1:
            out.append(part.upper() if part.isalpha() else part)
        else:
            raise ValueError("unknown key %r" % part)
    return "+".join(out)


def _number(value: Any) -> float | None:
    try:
        n = float(value)
        if n != n or n in (float("inf"), float("-inf")):
            return None
        return n
    except Exception:
        return None


def _repeat_count(action: dict[str, Any], maximum: int = 20) -> int:
    n = _number(action.get("repeat"))
    if n is None:
        return 1
    return max(1, min(maximum, int(round(n))))


class _BrowserCommand:
    __slots__ = ("action", "meta", "done", "result")

    def __init__(self, action: dict[str, Any], meta: dict[str, Any]) -> None:
        self.action = action
        self.meta = meta
        self.done = threading.Event()
        self.result: dict[str, Any] | None = None


class BrowserStream(SessionStream):
    """One CDP attachment to the persistent isolated Chrome window."""

    kind = "browser"
    virtual_input = True
    host_input = False

    def __init__(self, url: str = "", *, fps: float = 15.0,
                 max_side: int = 1080, jpeg_quality: int = 72,
                 grid: bool = True, on_frame=None, on_fatal=None,
                 cdp_port: int | None = None, headless: bool | None = None,
                 viewport: tuple[int, int] = (1280, 800)) -> None:
        # hwnd=1 keeps SessionStream from treating this as the whole desktop.
        # We immediately replace it: this stream has no HWND and no screen rect.
        super().__init__(hwnd=1, screen=False, fps=fps, max_side=max_side,
                         jpeg_quality=jpeg_quality, grid=grid,
                         on_frame=on_frame, on_fatal=on_fatal)
        self.hwnd = 0
        self.screen = False
        self.start_url = _normalize_url(url)
        self.cdp_port = int(cdp_port or browser_port())
        self.cdp = cdp_url(self.cdp_port)
        self.headless = (_env_bool("OMNI_BROWSER_HEADLESS", False)
                         if headless is None else bool(headless))
        self.viewport = [max(320, int(viewport[0])), max(240, int(viewport[1]))]
        self.capture_backend = "cdp-screenshot"
        self.navigation_error = ""
        self.commands = 0
        self.last_action_ms = 0.0
        self._page = None
        self._context = None
        self._browser = None
        self._playwright = None
        self._init = threading.Event()
        self._wake = threading.Event()
        self._commands: queue.Queue[_BrowserCommand] = queue.Queue()
        self._pending: dict[int, _BrowserCommand] = {}
        self._pending_lock = threading.RLock()
        self._next_command_id = 1
        self._page_title = ""
        self._page_url = ""
        self._last_info_at = 0.0
        self.win = {
            "hwnd": 0, "title": "隔离浏览器", "class": "BrowserPage",
            "proc": "chrome-cdp", "rect": [0, 0, self.viewport[0], self.viewport[1]],
            "w": self.viewport[0], "h": self.viewport[1],
            "virtual": True, "browser": True,
        }

    # -- lifecycle ----------------------------------------------------------
    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        self.started_at = time.time()
        self._stop.clear()
        self._init.clear()
        self._thread = threading.Thread(target=self._browser_loop, daemon=True,
                                        name="omni-browser-capture")
        self._thread.start()
        if not self._init.wait(25.0):
            self.stop()
            raise RuntimeError("隔离浏览器初始化超时（CDP %s）" % self.cdp)
        if self.error and not self.ready:
            err = self.error
            self.stop()
            raise RuntimeError(err)
        self._sender = threading.Thread(target=self._send_loop, daemon=True,
                                        name="omni-browser-send")
        self._sender.start()

    def stop(self) -> None:
        self._stop.set()
        self._wake.set()
        self._fail_pending("隔离浏览器已停止")
        self._commands.put(_BrowserCommand({"action": "__stop__"}, {}))
        t = self._thread
        if t is not None and t.is_alive() and t is not threading.current_thread():
            t.join(timeout=5.0)
        s = self._sender
        if s is not None and s.is_alive() and s is not threading.current_thread():
            s.join(timeout=1.0)

    # -- browser thread -----------------------------------------------------
    def _browser_loop(self) -> None:
        try:
            self._playwright = sync_playwright().start()
            self._browser = self._playwright.chromium.connect_over_cdp(
                self.cdp, timeout=15000)
            contexts = self._browser.contexts
            self._context = contexts[0] if contexts else self._browser.new_context()
            pages = [p for p in self._context.pages if not p.is_closed()]
            page = pages[-1] if pages else self._context.new_page()
            self._page = page
            try:
                page.set_viewport_size({"width": self.viewport[0],
                                        "height": self.viewport[1]})
            except Exception:
                # A browser can refuse viewport emulation for certain pages.
                # The actual screenshot size is authoritative in that case.
                pass
            self._refresh_info(force=True)
            self.capture_backend = "cdp-screenshot"
            self._init.set()
            if self.start_url:
                self._navigate(self.start_url)
            else:
                # First run (or a fresh about:blank page) gets a local home
                # page with an address field.  A real page already open from
                # an earlier session is never replaced.
                try:
                    current = str(page.url or "")
                except Exception:
                    current = ""
                if current in ("about:blank", "chrome://newtab/", "chrome://newtab"):
                    self._navigate(HOME_URL)
            period = 1.0 / self.fps
            next_t = time.time()
            while not self._stop.is_set():
                self._drain_commands()
                if self._stop.is_set():
                    break
                self._capture_page()
                next_t += period
                delay = next_t - time.time()
                if delay < -period:
                    next_t = time.time()
                    delay = 0.0
                if delay > 0:
                    self._wake.wait(delay)
                    self._wake.clear()
        except Exception as e:
            if not self._stop.is_set():
                self.error = "%s: %s" % (type(e).__name__, e)
                self.ready = False
                self._init.set()
                try:
                    if self.on_fatal:
                        self.on_fatal(self.error)
                except Exception:
                    pass
        finally:
            self._fail_pending("隔离浏览器连接已关闭")
            self._init.set()
            # Never browser.close(): this is an externally launched Chrome.
            # Stopping the Playwright driver only disconnects; the window and
            # its page state remain for the next session.
            pw, self._playwright = self._playwright, None
            self._browser = None
            self._context = None
            self._page = None
            try:
                if pw is not None:
                    pw.stop()
            except Exception:
                pass

    def _navigate(self, url: str) -> None:
        page = self._page
        if page is None:
            return
        try:
            self.navigation_error = ""
            page.goto(_normalize_url(url), wait_until="domcontentloaded", timeout=30000)
        except Exception as e:
            # DNS/timeout failures still leave a potentially usable page (e.g.
            # Chrome's error page or the previous page).  Keep the session up
            # and surface this in the UI instead of making start fail forever.
            self.navigation_error = "%s: %s" % (type(e).__name__, e)
        finally:
            self._last_info_at = 0.0

    def _refresh_info(self, force: bool = False) -> None:
        page = self._page
        if page is None:
            return
        now = time.time()
        if not force and now - self._last_info_at < 1.0:
            return
        self._last_info_at = now
        try:
            self._page_url = str(page.url or "")
        except Exception:
            pass
        try:
            self._page_title = str(page.title() or "")
        except Exception:
            pass
        with self._lock:
            title = "隔离浏览器"
            if self._page_title:
                title += " · " + self._page_title
            self.win.update({
                "title": title, "url": _display_url(self._page_url),
                "rect": [0, 0, self.viewport[0], self.viewport[1]],
                "w": self.viewport[0], "h": self.viewport[1],
            })

    def _capture_page(self) -> None:
        page = self._page
        if page is None or page.is_closed():
            raise RuntimeError("隔离浏览器页面已关闭")
        t0 = time.time()
        try:
            raw = page.screenshot(type="jpeg", quality=90, timeout=5000)
        except PlaywrightTimeoutError:
            raise RuntimeError(
                "隔离浏览器窗口被最小化或无法渲染，Chrome 暂停了画面抓取。"
                "请保持该窗口可见（可以不在前台），恢复后重新开始会话。") from None
        im = Image.open(io.BytesIO(raw))
        im.load()
        im = im.convert("RGB")
        sw, sh = im.size
        rect = [0, 0, int(sw), int(sh)]
        enc = self._encode(im, rect)
        if enc is None:
            raise RuntimeError("隔离浏览器画面为空")
        jpg, fs, rect_frame = enc
        self._refresh_info()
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

    # -- actions ------------------------------------------------------------
    def execute_action(self, action: dict[str, Any], meta: dict[str, Any],
                       timeout: float = 30.0) -> dict[str, Any]:
        thread = self._thread
        if thread is None or not thread.is_alive() or self._stop.is_set():
            raise RuntimeError("隔离浏览器未启动")
        cmd = _BrowserCommand(dict(action or {}), dict(meta or {}))
        with self._pending_lock:
            cid = self._next_command_id
            self._next_command_id += 1
            self._pending[cid] = cmd
        self._commands.put(cmd)
        self._wake.set()
        if not cmd.done.wait(max(0.1, float(timeout))):
            with self._pending_lock:
                self._pending.pop(cid, None)
            if not cmd.done.is_set():
                cmd.result = {"executed": False, "action": str(cmd.action.get("action") or ""),
                              "error": "隔离浏览器动作超时"}
                cmd.done.set()
        result = cmd.result or {"executed": False, "error": "隔离浏览器没有返回动作结果"}
        return dict(result)

    def _drain_commands(self) -> None:
        while not self._stop.is_set():
            try:
                cmd = self._commands.get_nowait()
            except queue.Empty:
                return
            if cmd.done.is_set() or cmd.action.get("action") == "__stop__":
                continue
            try:
                res = self._run_action(cmd.action, cmd.meta)
            except Exception as e:
                res = {"executed": False, "action": str(cmd.action.get("action") or ""),
                       "error": "%s: %s" % (type(e).__name__, e)}
            cmd.result = res
            cmd.done.set()
            with self._pending_lock:
                # Drop the command from the pending map by identity; ids are
                # only held to guard the timeout path.
                for k, v in list(self._pending.items()):
                    if v is cmd:
                        self._pending.pop(k, None)

    def _fail_pending(self, why: str) -> None:
        with self._pending_lock:
            pending = list(self._pending.values())
            self._pending.clear()
        for cmd in pending:
            if not cmd.done.is_set():
                cmd.result = {"executed": False,
                              "action": str(cmd.action.get("action") or ""),
                              "error": why}
                cmd.done.set()

    def _run_action(self, action: dict[str, Any], meta: dict[str, Any]) -> dict[str, Any]:
        a = str(action.get("action") or "").strip()
        page = self._page
        if page is None or page.is_closed():
            return {"executed": False, "action": a, "error": "隔离浏览器页面已关闭"}
        t0 = time.time()

        def point(xkey: str = "x", ykey: str = "y") -> tuple[int, int] | None:
            x = _number(action.get(xkey))
            y = _number(action.get(ykey))
            if x is None or y is None:
                return None
            rect = meta.get("rect") or [0, 0, self.viewport[0], self.viewport[1]]
            w, h = max(1, int(rect[2])), max(1, int(rect[3]))
            px = max(0, min(w - 1, int(round(x / 1000.0 * w))))
            py = max(0, min(h - 1, int(round(y / 1000.0 * h))))
            return px, py

        try:
            if a in ("click", "double_click", "right_click"):
                p = point()
                if p is None:
                    return {"executed": False, "action": a, "error": "%s needs numeric x/y" % a}
                page.mouse.click(p[0], p[1],
                                 button=("right" if a == "right_click" else "left"),
                                 click_count=(2 if a == "double_click" else 1))
                res = {"executed": True, "action": a, "target": {"x": p[0], "y": p[1]}}
            elif a == "drag":
                p1, p2 = point(), point("x2", "y2")
                if p1 is None or p2 is None:
                    return {"executed": False, "action": a,
                            "error": "drag needs numeric x/y/x2/y2"}
                page.mouse.move(p1[0], p1[1])
                page.mouse.down()
                page.mouse.move(p2[0], p2[1], steps=12)
                page.mouse.up()
                res = {"executed": True, "action": a,
                       "target": {"x": p1[0], "y": p1[1]},
                       "target2": {"x": p2[0], "y": p2[1]}}
            elif a == "type":
                text = action.get("text")
                if not isinstance(text, str) or text == "":
                    return {"executed": False, "action": a, "error": "type needs non-empty text"}
                # insertText is the browser-level equivalent of WM_CHAR for
                # Unicode.  Newlines/tabs become real Enter/Tab key presses so
                # textareas and web forms see the same structure as before.
                buf = ""
                for ch in text:
                    if ch in ("\n", "\t"):
                        if buf:
                            page.keyboard.insert_text(buf)
                            buf = ""
                        page.keyboard.press("Enter" if ch == "\n" else "Tab")
                    elif ch != "\r":
                        buf += ch
                if buf:
                    page.keyboard.insert_text(buf)
                res = {"executed": True, "action": a, "text": text}
            elif a == "key":
                key = action.get("key")
                if not isinstance(key, str) or not key.strip():
                    return {"executed": False, "action": a, "error": "key needs a key name"}
                pwkey = _playwright_key(key)
                repeat = _repeat_count(action)
                for i in range(repeat):
                    page.keyboard.press(pwkey)
                    if i + 1 < repeat:
                        time.sleep(0.012)
                res = {"executed": True, "action": a, "key": key,
                       "browser_key": pwkey, "repeat": repeat}
            elif a == "scroll":
                p = point() if action.get("x") is not None and action.get("y") is not None else None
                if p is None:
                    w, h = self.viewport
                    p = (w // 2, h // 2)
                dy = _number(action.get("dy"))
                if dy is None:
                    dy = 3
                # Match the old target's limit of 30 notches.  Chromium gets
                # one wheel event with the equivalent pixel delta.
                notches = max(1, min(30, abs(int(dy)) or 1))
                page.mouse.move(p[0], p[1])
                page.mouse.wheel(0, (120 * notches) if dy > 0 else (-120 * notches))
                res = {"executed": True, "action": a,
                       "target": {"x": p[0], "y": p[1]}, "dy": dy}
            elif a == "wait":
                waited = 250
                self._stop.wait(waited / 1000.0)
                res = {"executed": True, "action": a, "waited_ms": waited}
            elif a == "done":
                res = {"executed": True, "action": a, "done": True,
                       "summary": action.get("summary", "")}
            else:
                res = {"executed": False, "action": a,
                       "error": "unsupported action %r" % a}
        except Exception as e:
            res = {"executed": False, "action": a,
                   "error": "%s: %s" % (type(e).__name__, e)}
        elapsed = int(round((time.time() - t0) * 1000))
        res["exec_ms"] = elapsed
        self.commands += 1
        self.last_action_ms = float(elapsed)
        return res

    # -- observation --------------------------------------------------------
    def state(self) -> dict[str, Any]:
        out = super().state()
        out.update({
            "kind": "browser",
            "target_kind": "browser",
            "virtual_input": True,
            "host_input": False,
            "browser": {
                "url": _display_url(self._page_url),
                "title": self._page_title,
                "viewport": list(self.viewport),
                "cdp": self.cdp,
                "headless": bool(self.headless),
                "driver": "playwright-cdp",
                "navigation_error": self.navigation_error,
                "commands": self.commands,
                "last_action_ms": self.last_action_ms,
            },
        })
        return out
