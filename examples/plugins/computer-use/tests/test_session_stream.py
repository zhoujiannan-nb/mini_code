# -*- coding: utf-8 -*-
"""SessionStream: background capture stream woken by window-state events."""
import os
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from _util import E, Fixture, wait_for  # noqa: E402

import session_live as SL  # noqa: E402
import win32gui  # noqa: E402


class SessionStreamTests(unittest.TestCase):
    def test_stream_is_background_and_wakes_on_window_change(self):
        fx = Fixture(title="MiniCode CU Stream")
        frames = []
        stream = SL.SessionStream(
            hwnd=fx.hwnd, fps=12, max_side=480, jpeg_quality=60, grid=True,
            on_frame=lambda ts, seq, jpg: frames.append((ts, seq, jpg)),
            input_mode="background")
        fg = win32gui.GetForegroundWindow()
        cur = win32gui.GetCursorPos()

        def no_foreground(*a, **k):
            raise AssertionError("SessionStream must not call bring_to_front")

        try:
            with mock.patch.object(E, "bring_to_front", side_effect=no_foreground):
                stream.start()
                self.assertTrue(wait_for(lambda: len(frames) >= 2, 8.0, 0.05), "no frames pushed")
                st0 = stream.state()
                self.assertTrue(st0["ready"], st0)
                self.assertEqual(st0["input_mode"], "background")
                self.assertFalse(st0["allow_system_input"])
                self.assertIn(st0["capture_backend"], ("printwindow", "wgc"))
                watch = st0.get("watch")
                self.assertIsNotNone(watch, st0)
                self.assertTrue(watch["drives_capture"])
                hook_ok = bool(watch.get("hook_ok"))
                n_before = st0["captured"]
                seq_before = len(frames)
                fx.bump()
                self.assertTrue(wait_for(lambda: stream.state()["captured"] > n_before,
                                         3.0, 0.02))
                if hook_ok:
                    # WinEvent wakes the capture loop immediately after a change
                    self.assertTrue(wait_for(lambda: stream.state()["watch"]["wakeups"] >= 1,
                                             3.0, 0.02), stream.state().get("watch"))
                # the pushed frames after the bump carry new pixels
                base_frame = frames[seq_before - 1][2]
                self.assertTrue(wait_for(
                    lambda: len(frames) > seq_before and frames[-1][2] != base_frame,
                    3.0, 0.02))
                self.assertNotEqual(frames[-1][2], base_frame)
        finally:
            stream.stop()
            fx.close()
            # The stream must never make the captured window the foreground.
            self.assertNotEqual(win32gui.GetForegroundWindow(), fx.hwnd)
            self.assertEqual(win32gui.GetCursorPos(), cur)

    def test_stop_releases_watcher_and_threads(self):
        fx = Fixture(title="MiniCode CU Stream Stop")
        try:
            stream = SL.SessionStream(hwnd=fx.hwnd, fps=8, max_side=400, jpeg_quality=55,
                                      on_frame=lambda ts, seq, jpg: None)
            stream.start()
            self.assertTrue(wait_for(lambda: stream.state()["ready"], 8.0, 0.05))
            self.assertIsNotNone(stream.watcher)
            w = stream.watcher
            stream.stop()
            self.assertIsNone(stream.watcher)
            self.assertFalse(w._started)
            self.assertIsNone(stream.state()["watch"])
        finally:
            fx.close()


if __name__ == "__main__":
    unittest.main(verbosity=2)
