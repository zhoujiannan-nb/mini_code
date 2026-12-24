# -*- coding: utf-8 -*-
"""Window-state watcher: WinEvent wake-ups + pixel/geometry verification."""
import os
import sys
import threading
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from _util import E, WW, Fixture  # noqa: E402

from PIL import Image  # noqa: E402
import win32con  # noqa: E402
import win32gui  # noqa: E402


class FrameDiffTests(unittest.TestCase):
    def test_identical_frames_diff_zero(self):
        a = Image.new("L", (64, 48), 120)
        b = Image.new("L", (64, 48), 120)
        self.assertEqual(WW.frame_diff(a, b), 0.0)

    def test_different_frames_exceed_threshold(self):
        a = Image.new("L", (64, 48), 0)
        b = Image.new("L", (64, 48), 255)
        d = WW.frame_diff(a, b)
        self.assertGreater(d, 0.5)
        # A small local change (one tile) must still register above threshold.
        c = a.copy()
        for x in range(0, 16):
            for y in range(0, 12):
                c.putpixel((x, y), 255)
        self.assertGreater(WW.frame_diff(a, c), WW.DEFAULT_DIFF_THRESH)


class WatcherTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.fx = Fixture(title="MiniCode CU Watch")
        cls.hwnd = cls.fx.hwnd

    @classmethod
    def tearDownClass(cls):
        cls.fx.close()

    def _watcher(self, **kw):
        w = WW.WindowStateWatcher(self.hwnd, thumb_fn=E.grab_thumbnail, **kw)
        w.start()
        self.addCleanup(w.stop)
        return w

    def test_no_change_times_out_without_claiming_change(self):
        w = self._watcher()
        snap = w.snapshot()
        self.assertIsNotNone(snap["thumb"])
        r = w.wait_change(timeout_ms=220, settle_ms=50, baseline=snap)
        self.assertFalse(r["changed"])
        self.assertEqual(r["reason"], "none")
        self.assertTrue(r["baseline_ok"])
        self.assertGreaterEqual(r["waited_ms"], 190)
        self.assertLess(r["waited_ms"], 450)
        self.assertEqual(r["events"], 0)
        self.assertFalse(r["closed"])

    def test_window_change_is_seen_and_settles_fast(self):
        w = self._watcher()
        snap = w.snapshot()
        st0 = self.fx.state()
        t0 = time.monotonic()
        self.assertTrue(E.user32.PostMessageW(self.hwnd, 0x8000 + 1, 0, 0))
        r = w.wait_change(timeout_ms=600, settle_ms=60, baseline=snap)
        wall_ms = (time.monotonic() - t0) * 1000.0
        self.assertTrue(r["changed"], r)
        self.assertTrue(r["settled"], r)
        self.assertFalse(r["closed"])
        self.assertIn(r["reason"], ("pixels", "window"))
        self.assertGreaterEqual(r["frame_diff"], r["threshold"])
        # The watcher returns when the UI settles; it must not burn the whole
        # observe budget (600 ms) on an immediate, single change.
        self.assertLess(r["waited_ms"], 350, r)
        self.assertLess(wall_ms, 450, r)
        self.assertIsNotNone(r["first_change_ms"])
        self.assertLess(r["first_change_ms"], 250, r)
        # hook state is reported honestly; on this host the WinEvent hook works
        if r["hook_ok"]:
            self.assertGreaterEqual(r["events"], 1, r)
            self.assertTrue(any(k in r["event_kinds"] for k in
                                ("OBJECT_VALUECHANGE", "OBJECT_NAMECHANGE")), r)
        st1 = self.fx.wait_state(lambda s: s.get("changes", 0) > st0.get("changes", 0))
        self.assertGreater(st1["changes"], st0["changes"])
        # The next screenshot really differs from the baseline the model saw.
        after = E.grab_thumbnail(self.hwnd)
        d = WW.frame_diff(snap["thumb"], after)
        self.assertGreaterEqual(d, r["threshold"])

    def test_wait_signal_wakes_on_matching_event(self):
        w = self._watcher()

        def fire():
            time.sleep(0.06)
            E.user32.PostMessageW(self.hwnd, 0x8000 + 1, 0, 0)

        th = threading.Thread(target=fire, daemon=True)
        th.start()
        t0 = time.monotonic()
        woke = w.wait_signal(0.8)
        elapsed = time.monotonic() - t0
        th.join(timeout=1.0)
        if w.hook_ok:
            self.assertTrue(woke)
            self.assertLess(elapsed, 0.5)
        else:
            self.assertFalse(woke)
            self.assertGreaterEqual(elapsed, 0.7)

    def test_animation_extends_settle_until_window_is_quiet(self):
        w = self._watcher()
        snap = w.snapshot()

        def fire():
            E.user32.PostMessageW(self.hwnd, 0x8000 + 1, 0, 0)
            time.sleep(0.045)  # second change lands inside the settle window
            E.user32.PostMessageW(self.hwnd, 0x8000 + 1, 0, 0)

        th = threading.Thread(target=fire, daemon=True)
        t0 = time.monotonic()
        th.start()
        r = w.wait_change(timeout_ms=800, settle_ms=100, baseline=snap)
        th.join(timeout=1.0)
        self.assertTrue(r["changed"], r)
        self.assertTrue(r["settled"], r)
        # second change ~45ms + 100ms quiet before returning (a single change
        # would only need ~100ms, so the animation clearly extended the wait)
        self.assertGreaterEqual(r["waited_ms"], 125, r)
        self.assertLess(r["waited_ms"], 700, r)
        self.assertGreater((time.monotonic() - t0), 0.12)

    def test_minimized_signature_is_detected(self):
        w = self._watcher()
        snap = w.snapshot()
        try:
            win32gui.ShowWindow(self.hwnd, win32con.SW_MINIMIZE)
            r = w.wait_change(timeout_ms=700, settle_ms=50, baseline=snap)
            self.assertTrue(r["changed"], r)
            self.assertEqual(r["reason"], "window")
            sig = w.window_signature()
            self.assertTrue(sig[1], sig)  # iconic/minimized flag
        finally:
            win32gui.ShowWindow(self.hwnd, win32con.SW_SHOWNOACTIVATE)
            time.sleep(0.25)

    def test_stats_shape(self):
        w = self._watcher()
        st = w.stats()
        for k in ("hwnd", "hook_ok", "events", "event_kinds", "thumb_ok", "thumb_fail"):
            self.assertIn(k, st)
        self.assertEqual(st["hwnd"], self.hwnd)
        self.assertIsInstance(st["hook_ok"], bool)


class WatcherCloseTests(unittest.TestCase):
    def test_vanished_window_is_reported_closed(self):
        fx = Fixture(title="MiniCode CU Watch Close")
        try:
            w = WW.WindowStateWatcher(fx.hwnd, thumb_fn=E.grab_thumbnail)
            w.start()
            try:
                snap = w.snapshot()
                E.user32.PostMessageW(fx.hwnd, 0x0010, 0, 0)  # WM_CLOSE
                r = w.wait_change(timeout_ms=1200, settle_ms=50, baseline=snap)
                self.assertTrue(r["changed"], r)
                self.assertTrue(r["closed"], r)
                self.assertEqual(r["reason"], "closed")
            finally:
                w.stop()
        finally:
            fx.close()


if __name__ == "__main__":
    unittest.main(verbosity=2)
