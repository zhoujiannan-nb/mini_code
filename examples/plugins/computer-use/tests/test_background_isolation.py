# -*- coding: utf-8 -*-
"""Background isolation: no system input, no pointer/foreground change, fresh frames.

Real Win32 fixture window + monkeypatched system-input entry points that raise
if anything tries to touch the host mouse/keyboard/foreground.
"""
import base64
import io
import json
import os
import shutil
import sys
import tempfile
import time
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from _util import A, E, WW, Fixture, wait_for  # noqa: E402

from PIL import Image  # noqa: E402
import win32con  # noqa: E402
import win32gui  # noqa: E402


def _decode(data_url):
    raw = base64.b64decode(data_url.split(",", 1)[1])
    im = Image.open(io.BytesIO(raw))
    im.load()
    return im.convert("RGB")


def _gray_thumb(im, size=WW.THUMB_SIZE):
    return im.convert("L").resize(size)


def _system_guards():
    """Patch every system-input / foreground entry point to fail loudly."""
    calls = []

    def boom(name):
        def _f(*a, **k):
            calls.append(name)
            raise AssertionError("system input path called in background mode: " + name)
        return _f

    patches = [
        mock.patch.object(E, "_send_inputs", side_effect=boom("_send_inputs")),
        mock.patch.object(E, "_click", side_effect=boom("_click")),
        mock.patch.object(E, "_drag", side_effect=boom("_drag")),
        mock.patch.object(E, "send_text", side_effect=boom("send_text")),
        mock.patch.object(E, "send_key_combo", side_effect=boom("send_key_combo")),
        mock.patch.object(E, "bring_to_front", side_effect=boom("bring_to_front")),
        mock.patch.object(E, "_tap_vk", side_effect=boom("_tap_vk")),
    ]
    return calls, patches


class BackgroundIsolationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp(prefix="cu-adapter-shots-")
        cls._old_shots, cls._old_last = A.SHOTS, A.LAST
        A.SHOTS = cls.tmp
        A.LAST = os.path.join(cls.tmp, "last.json")
        cls.fx = Fixture(title="MiniCode CU BgTest")

    @classmethod
    def tearDownClass(cls):
        cls.fx.close()
        A.SHOTS, A.LAST = cls._old_shots, cls._old_last
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def _win(self):
        w = E.find_window(hwnd=self.fx.hwnd)
        self.assertIsNotNone(w)
        return w

    # -- capture ------------------------------------------------------------
    def test_capture_is_background_and_keeps_pointer_and_foreground(self):
        fg = win32gui.GetForegroundWindow()
        cur = win32gui.GetCursorPos()
        cap = E.capture_window(self._win(), max_side=640, input_mode="background")
        self.assertIn(cap["backend"], ("printwindow", "wgc"))
        self.assertEqual(cap["input_mode"], "background")
        self.assertLessEqual(max(cap["frame_w"], cap["frame_h"]), 640)
        im = _decode(cap["data_url"])
        self.assertGreaterEqual(im.size[0], 64)
        self.assertGreaterEqual(im.size[1], 64)
        lo, hi = im.convert("L").getextrema()
        self.assertGreater(hi - lo, 20)  # not a blank/black frame
        self.assertEqual(win32gui.GetForegroundWindow(), fg)
        self.assertEqual(win32gui.GetCursorPos(), cur)

    def test_occluded_window_capture_returns_its_own_content(self):
        # Main window is bumped to a different background colour, then covered
        # by another window at the exact same position/size.
        st0 = self.fx.state()
        self.fx.bump()
        st1 = self.fx.wait_state(lambda s: s.get("changes", 0) > st0.get("changes", 0))
        self.assertGreater(st1["changes"], st0["changes"])
        time.sleep(0.15)
        cover = Fixture(x=380, y=260, w=420, h=260, title="MiniCode CU Cover")
        try:
            win32gui.SetWindowPos(cover.hwnd, win32con.HWND_TOP, 0, 0, 0, 0,
                                  win32con.SWP_NOMOVE | win32con.SWP_NOSIZE | win32con.SWP_NOACTIVATE)
            time.sleep(0.15)
            fg = win32gui.GetForegroundWindow()
            cur = win32gui.GetCursorPos()
            main_cap = E.capture_window(self._win(), max_side=640, input_mode="background")
            cover_cap = E.capture_window(E.find_window(hwnd=cover.hwnd), max_side=640,
                                         input_mode="background")
            self.assertIn(main_cap["backend"], ("printwindow", "wgc"))
            main_im = _decode(main_cap["data_url"])
            cover_im = _decode(cover_cap["data_url"])
            d = WW.frame_diff(_gray_thumb(main_im), _gray_thumb(cover_im))
            # Main shows its own (bumped) content, not the cover window's.
            self.assertGreater(d, 0.02)
            self.assertEqual(win32gui.GetForegroundWindow(), fg)
            self.assertEqual(win32gui.GetCursorPos(), cur)
        finally:
            cover.close()
            time.sleep(0.15)

    def test_minimized_window_raises_and_is_not_restored(self):
        try:
            win32gui.ShowWindow(self.fx.hwnd, win32con.SW_MINIMIZE)
            self.assertTrue(wait_for(lambda: win32gui.IsIconic(self.fx.hwnd), 2.0))
            with self.assertRaises(RuntimeError) as cm:
                E.capture_window(E.find_window(hwnd=self.fx.hwnd) or {"hwnd": self.fx.hwnd},
                                 max_side=640, input_mode="background")
            self.assertIn("WINDOW_MINIMIZED", str(cm.exception))
            self.assertTrue(win32gui.IsIconic(self.fx.hwnd))  # not auto-restored
        finally:
            win32gui.ShowWindow(self.fx.hwnd, win32con.SW_SHOWNOACTIVATE)
            self.assertTrue(wait_for(lambda: not win32gui.IsIconic(self.fx.hwnd), 2.0))
            time.sleep(0.25)

    # -- adapter: cu_screen / cu_act ---------------------------------------
    def test_adapter_screen_and_act_are_isolated_and_return_fresh_frame(self):
        calls, patches = _system_guards()
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        fg = win32gui.GetForegroundWindow()
        cur = win32gui.GetCursorPos()
        st0 = self.fx.state()
        try:
            text = A.cmd_screen({"hwnd": self.fx.hwnd, "max_side": 640})
            self.assertIsInstance(text, str)
            info = json.loads(text.split("\n")[1])
            self.assertTrue(info["ok"])
            self.assertEqual(info["input_mode"], "background")
            self.assertIn(info["backend"], ("printwindow", "wgc"))
            before_file = info["file"]
            self.assertTrue(os.path.exists(before_file))
            fw, fh = info["frame"]

            res = json.loads(A.cmd_act({"hwnd": self.fx.hwnd, "action": "click",
                                        "x": fw // 2, "y": fh // 2,
                                        "max_side": 640, "observe_ms": 500}))
            self.assertTrue(res["executed"], res)
            self.assertEqual(res["input_mode"], "background")
            self.assertTrue(res["window_changed"], res)
            self.assertIn("watch", res)
            self.assertTrue(res["watch"]["changed"])
            self.assertTrue(res["watch"]["settled"])
            # watcher returns when settled, well before the 500 ms budget
            self.assertLess(res["watch"]["waited_ms"], 350, res["watch"])
            self.assertIn("after", res)
            after_file = res["after"]["file"]
            self.assertTrue(os.path.exists(after_file))
            with open(before_file, "rb") as f:
                b1 = f.read()
            with open(after_file, "rb") as f:
                b2 = f.read()
            self.assertNotEqual(b1, b2)  # the new screenshot is really new
            st1 = self.fx.wait_state(lambda s: s.get("clicks", 0) > st0.get("clicks", 0))
            self.assertGreater(st1["clicks"], st0["clicks"])
            self.assertGreater(st1["changes"], st0["changes"])
            # last.json now points at the fresh frame for the next action
            with open(A.LAST, "r", encoding="utf-8") as f:
                last = json.load(f)
            self.assertEqual(last["file"], after_file)
            self.assertEqual(last["input_mode"], "background")

            res2 = json.loads(A.cmd_act({"hwnd": self.fx.hwnd, "action": "type",
                                         "text": "hey", "max_side": 640, "observe_ms": 500}))
            self.assertTrue(res2["executed"], res2)
            self.assertEqual(res2["input_mode"], "background")
            self.assertTrue(res2.get("window_changed"), res2)
            st2 = self.fx.wait_state(lambda s: "hey" in (s.get("chars") or ""))
            self.assertIn("hey", st2["chars"])
        finally:
            self.assertEqual(calls, [], "system input was touched: %r" % (calls,))
            self.assertEqual(win32gui.GetForegroundWindow(), fg)
            self.assertEqual(win32gui.GetCursorPos(), cur)

    def test_adapter_resolve_never_brings_window_to_front(self):
        calls, patches = _system_guards()
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        win, err = A.resolve({"hwnd": self.fx.hwnd})
        self.assertEqual(err, "")
        self.assertEqual(int(win["hwnd"]), self.fx.hwnd)
        self.assertEqual(calls, [])

    # -- engine: cu_run-style step loop ------------------------------------
    def test_engine_step_waits_via_watcher_and_next_frame_is_new(self):
        calls, patches = _system_guards()
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        fg = win32gui.GetForegroundWindow()
        cur = win32gui.GetCursorPos()
        frames = []
        answers = []

        def fake_request(cfg, cap, instruction, history):
            fw, fh = cap["frame_w"], cap["frame_h"]
            n = len(answers)
            if n == 0:
                ans = json.dumps({"action": "click", "x": fw // 2, "y": fh // 2})
            elif n == 1:
                ans = json.dumps({"action": "click", "x": fw // 2, "y": fh // 2})
            else:
                ans = json.dumps({"action": "done", "summary": "ok"})
            answers.append(ans)
            frames.append(cap["data_url"])
            return ans, 4, {}

        eng = E.Engine(cfg={"api_key": "x"}, input_mode="background", watch=True)
        old_req = E.request_action
        E.request_action = fake_request
        try:
            s1 = eng.step(instruction="go", hwnd=self.fx.hwnd, max_side=640,
                          watch_timeout_ms=600, watch_settle_ms=60)
            self.assertTrue(s1["executed"], s1)
            self.assertEqual(s1["input_mode"], "background")
            self.assertTrue(s1["exec"].get("window_changed"), s1["exec"])
            w1 = s1.get("watch") or {}
            self.assertTrue(w1.get("changed"), w1)
            self.assertTrue(w1.get("settled"), w1)
            self.assertLess(w1["waited_ms"], 400, w1)

            s2 = eng.step(instruction="go", hwnd=self.fx.hwnd, max_side=640,
                          history=[E.describe_action(s1["action"])],
                          watch_timeout_ms=600, watch_settle_ms=60)
            self.assertTrue(s2["executed"], s2)
            w2 = s2.get("watch") or {}
            self.assertTrue(w2.get("changed"), w2)
            self.assertLess(w2["waited_ms"], 400, w2)
            # the screenshot handed to the model on step 2 is new, not a stale copy
            self.assertNotEqual(frames[0], frames[1])
            f1 = _gray_thumb(_decode(frames[0]))
            f2 = _gray_thumb(_decode(frames[1]))
            self.assertGreaterEqual(WW.frame_diff(f1, f2), w1["threshold"])

            s3 = eng.step(instruction="go", hwnd=self.fx.hwnd, max_side=640,
                          history=[E.describe_action(s2["action"])])
            self.assertTrue(s3["executed"], s3)
            self.assertEqual(s3["action"]["action"], "done")
            self.assertIsNone(s3.get("watch"))
        finally:
            E.request_action = old_req
            eng.close_watchers()
            self.assertEqual(calls, [], "system input was touched: %r" % (calls,))
            self.assertEqual(win32gui.GetForegroundWindow(), fg)
            self.assertEqual(win32gui.GetCursorPos(), cur)

    def test_engine_background_run_uses_watch_instead_of_fixed_sleep(self):
        calls, patches = _system_guards()
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        seq = []

        def fake_request(cfg, cap, instruction, history):
            fw, fh = cap["frame_w"], cap["frame_h"]
            n = len(seq)
            if n < 2:
                ans = json.dumps({"action": "click", "x": fw // 2, "y": fh // 2})
            else:
                ans = json.dumps({"action": "done", "summary": "完成"})
            seq.append(ans)
            return ans, 3, {}

        old_req = E.request_action
        E.request_action = fake_request
        eng = E.Engine(cfg={"api_key": "x"}, input_mode="background", watch=True)
        try:
            eng.start_run(goal="do it", max_steps=4, execute=True, hwnd=self.fx.hwnd,
                          max_side=640, settle_ms=900)  # large fixed sleep budget
            self.assertTrue(wait_for(lambda: not eng.running, 8.0, 0.05))
            st = eng.state()
            self.assertEqual(st.get("error"), "")
            self.assertTrue(st["result"]["done"], st)
            self.assertEqual(st["result"]["final"], "完成")
            steps = st["steps"]
            self.assertEqual(len(steps), 3)
            for s in steps[:2]:
                w = s.get("watch") or {}
                self.assertTrue(w.get("changed"), s)
                self.assertLess(w["waited_ms"], 500, w)
            self.assertIsNone(steps[2].get("watch"))
            # watch-driven: the two actions did not wait the 900 ms fixed budget
            self.assertLess(steps[0]["watch"]["waited_ms"], 500)
            self.assertLess(steps[1]["watch"]["waited_ms"], 500)
        finally:
            E.request_action = old_req
            eng.close_watchers()
            self.assertEqual(calls, [])

    # -- real plugin invocation (stdin JSON -> stdout JSON, new process) ----
    def test_adapter_cli_act_end_to_end_in_background(self):
        import subprocess
        shots = tempfile.mkdtemp(prefix="cu-cli-shots-")
        self.addCleanup(shutil.rmtree, shots, True)
        env = dict(os.environ)
        env["CU_SHOTS_DIR"] = shots
        adapter_py = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                                  "adapter.py")
        fg = win32gui.GetForegroundWindow()
        cur = win32gui.GetCursorPos()
        st0 = self.fx.state()
        # 1) cu_screen via plugin CLI
        p1 = subprocess.run([sys.executable, adapter_py, "screen"],
                            input=json.dumps({"hwnd": self.fx.hwnd, "max_side": 640}),
                            capture_output=True, text=True, encoding="utf-8", cwd=shots,
                            env=env, timeout=60)
        self.assertEqual(p1.returncode, 0, p1.stderr)
        self.assertIn("截图已保存", p1.stdout)
        info = json.loads(p1.stdout.split("\n")[1])
        self.assertTrue(info["ok"])
        self.assertEqual(info["input_mode"], "background")
        fw, fh = info["frame"]
        # 2) cu_act click via plugin CLI: background, watcher-driven new frame
        p2 = subprocess.run([sys.executable, adapter_py, "act"],
                            input=json.dumps({"hwnd": self.fx.hwnd, "action": "click",
                                              "x": fw // 2, "y": fh // 2,
                                              "max_side": 640, "observe_ms": 500}),
                            capture_output=True, text=True, encoding="utf-8", cwd=shots,
                            env=env, timeout=60)
        self.assertEqual(p2.returncode, 0, p2.stderr)
        res = json.loads(p2.stdout)
        self.assertTrue(res["executed"], res)
        self.assertEqual(res["input_mode"], "background")
        self.assertTrue(res.get("window_changed"), res)
        self.assertLess(res["watch"]["waited_ms"], 400, res["watch"])
        self.assertTrue(res["after"]["file"].startswith(shots))
        self.assertTrue(os.path.exists(res["after"]["file"]))
        st1 = self.fx.wait_state(lambda s: s.get("clicks", 0) > st0.get("clicks", 0))
        self.assertGreater(st1["clicks"], st0["clicks"])
        self.assertEqual(win32gui.GetForegroundWindow(), fg)
        self.assertEqual(win32gui.GetCursorPos(), cur)
        # repo shots/ folder was not polluted
        repo_shots = os.path.join(os.path.dirname(adapter_py), "shots", "last.json")
        if os.path.exists(repo_shots):
            with open(repo_shots, "r", encoding="utf-8") as f:
                self.assertNotIn(shots, f.read())


if __name__ == "__main__":
    unittest.main(verbosity=2)
