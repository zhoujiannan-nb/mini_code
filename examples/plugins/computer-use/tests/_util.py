# -*- coding: utf-8 -*-
"""Shared helpers for the computer-use plugin tests.

The tests drive a tiny raw-Win32 fixture window in a child process (``fixture.py``)
so background capture / input / window-state watching are exercised for real,
without depending on the live 7500 instance, the sidecar or the network.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
PLUGIN = os.path.dirname(HERE)
if PLUGIN not in sys.path:
    sys.path.insert(0, PLUGIN)

import engine as E  # noqa: E402
import window_watch as WW  # noqa: E402
import adapter as A  # noqa: E402

WM_CLOSE = 0x0010
WM_APP_CHANGE = 0x8000 + 1


class Fixture:
    """A real top-level Win32 window in its own process, driven by messages."""

    def __init__(self, x=380, y=260, w=420, h=260, title="MiniCode CU Fixture"):
        self.dir = tempfile.mkdtemp(prefix="cu-fx-")
        self.state_path = os.path.join(self.dir, "state.json")
        cmd = [sys.executable, os.path.join(HERE, "fixture.py"), self.state_path,
               "--x", str(int(x)), "--y", str(int(y)), "--w", str(int(w)),
               "--h", str(int(h)), "--title", str(title)]
        self.proc = subprocess.Popen(cmd)
        self.hwnd = 0
        self.title = title
        deadline = time.time() + 10.0
        while time.time() < deadline:
            if os.path.exists(self.state_path):
                try:
                    with open(self.state_path, "r", encoding="utf-8") as f:
                        st = json.load(f)
                    if st.get("hwnd"):
                        self.hwnd = int(st["hwnd"])
                        break
                except Exception:
                    pass
            if self.proc.poll() is not None:
                break
            time.sleep(0.03)
        if not self.hwnd:
            self.close()
            raise RuntimeError("fixture window did not start")
        # let the first paint land
        time.sleep(0.15)

    def state(self):
        try:
            with open(self.state_path, "r", encoding="utf-8") as f:
                return json.load(f)
        except Exception:
            return {}

    def wait_state(self, pred, timeout=3.0):
        deadline = time.time() + timeout
        st = self.state()
        while time.time() < deadline:
            st = self.state()
            if pred(st):
                return st
            time.sleep(0.02)
        return st

    def bump(self):
        E.user32.PostMessageW(self.hwnd, WM_APP_CHANGE, 0, 0)

    def close(self):
        try:
            if self.hwnd:
                E.user32.PostMessageW(self.hwnd, WM_CLOSE, 0, 0)
        except Exception:
            pass
        try:
            self.proc.wait(timeout=2.0)
        except Exception:
            try:
                self.proc.terminate()
            except Exception:
                pass
            try:
                self.proc.wait(timeout=2.0)
            except Exception:
                pass
        try:
            shutil.rmtree(self.dir, ignore_errors=True)
        except Exception:
            pass


def wait_for(pred, timeout=3.0, step=0.02):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if pred():
            return True
        time.sleep(step)
    return bool(pred())
