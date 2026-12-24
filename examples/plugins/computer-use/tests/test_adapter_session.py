# -*- coding: utf-8 -*-
"""Adapter routing for cu_live / cu_task: isolated session only, no real-input fallback."""
import json
import os
import sys
import time
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from _util import A  # noqa: E402


class InputModeTests(unittest.TestCase):
    def test_default_is_background(self):
        self.assertEqual(A.input_mode_of({}), "background")
        self.assertEqual(A.input_mode_of({"input_mode": "background"}), "background")
        self.assertEqual(A.input_mode_of({"input_mode": "  BACKGROUND "}), "background")

    def test_explicit_system_aliases_are_gated(self):
        for name in ("system", "foreground", "sendinput", "gated", "system_gated"):
            self.assertEqual(A.input_mode_of({"input_mode": name}), "system_gated", name)

    def test_unknown_mode_falls_back_to_background(self):
        self.assertEqual(A.input_mode_of({"input_mode": "whatever"}), "background")


class LiveRoutingTests(unittest.TestCase):
    def test_cu_live_default_uses_isolated_browser_session(self):
        calls = []

        def fake(method, path, body=None, timeout=120):
            calls.append((method, path, body))
            return {"ok": True, "session_id": "omni-1", "link": True, "input_mode": "cdp"}

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_live({"url": "https://example.com/x", "fps": 12})
        self.assertTrue(out["ok"])
        self.assertTrue(out["isolated"])
        self.assertEqual(out["mode"], "isolated_browser")
        self.assertEqual(len(calls), 1)
        method, path, body = calls[0]
        self.assertEqual((method, path), ("POST", "/live/session/start"))
        self.assertIs(body.get("browser"), True)
        self.assertEqual(body.get("browser_url"), "https://example.com/x")
        self.assertEqual(body.get("fps"), 12)
        # never the legacy real-Chrome / SendInput live endpoints
        self.assertNotIn("/live/browser", [c[1] for c in calls])
        self.assertNotIn("/live/start", [c[1] for c in calls])

    def test_cu_live_explicit_window_uses_background_window_session(self):
        calls = []

        def fake(method, path, body=None, timeout=120):
            calls.append((method, path, body))
            return {"ok": True, "session_id": "omni-2", "input_mode": "background"}

        win = {"hwnd": 4242, "title": "T", "proc": "p.exe", "rect": [0, 0, 10, 10],
               "w": 10, "h": 10, "class": "C", "pid": 1, "minimized": False}
        with mock.patch.object(A, "resolve", return_value=(win, "")) as res, \
                mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_live({"hwnd": 4242, "max_side": 800})
        self.assertTrue(out["ok"])
        self.assertEqual(out["mode"], "background_window")
        res.assert_called_once()
        method, path, body = calls[0]
        self.assertEqual(path, "/live/session/start")
        self.assertEqual(body.get("hwnd"), 4242)
        self.assertNotIn("browser", body)
        self.assertEqual(body.get("max_side"), 800)

    def test_cu_live_failure_is_reported_without_unsafe_fallback(self):
        calls = []

        def fake(method, path, body=None, timeout=120):
            calls.append((method, path, body))
            return {"ok": False, "error": "启动会话失败: sidecar 502"}

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_live({})
        self.assertFalse(out["ok"])
        self.assertIn("502", out["error"])
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][1], "/live/session/start")


def _state(**kw):
    st = {"ok": True, "active": True, "session_id": "omni-x",
          "link": {"connected": True, "ws_url": "ws://x", "error": ""},
          "remote": {}, "local_events": [], "last_error": ""}
    st.update(kw)
    return st


class TaskStatusTests(unittest.TestCase):
    def test_no_activity_yet_is_not_done(self):
        st = _state(remote={})
        s = A._session_task_status(st, time.time() - 1, "do x")
        self.assertFalse(s["done"])

    def test_old_task_output_without_activity_is_not_mistaken_for_ours(self):
        remote = {"task": {"id": "old", "instruction": "old task", "active": False,
                           "busy": False, "summary": "旧结果"},
                  "steps": [{"action": "click"}, {"action": "done"}]}
        st = _state(remote=remote)
        s = A._session_task_status(st, time.time() - 1, "new task", seen_active=False,
                                   steps_before=2)
        self.assertFalse(s["done"], s)

    def test_active_then_idle_with_steps_is_done(self):
        ts = time.time()
        st1 = _state(remote={"task": {"instruction": "do x", "active": True, "busy": True},
                             "steps": []})
        s1 = A._session_task_status(st1, ts, "do x")
        self.assertFalse(s1["done"])
        self.assertTrue(s1["seen_active"])
        st2 = _state(remote={"task": {"instruction": "do x", "active": False, "busy": False},
                             "steps": [{"action": "done"}]})
        s2 = A._session_task_status(st2, ts, "do x", seen_active=s1["seen_active"],
                                    steps_before=0)
        self.assertTrue(s2["done"], s2)
        self.assertEqual(A._session_result(s2), "")
        st3 = _state(remote={"task": {"instruction": "do x", "active": False,
                                      "summary": "已打开"},
                             "steps": [{"action": "done"}]})
        s3 = A._session_task_status(st3, ts, "do x", seen_active=True, steps_before=0)
        self.assertEqual(A._session_result(s3), "已打开")

    def test_same_instruction_remote_summary_is_done(self):
        remote = {"task": {"instruction": "do x", "active": False, "summary": "ok"},
                  "steps": [{"action": "done"}]}
        s = A._session_task_status(_state(remote=remote), time.time() - 1, "do x")
        self.assertTrue(s["done"])

    def test_recent_done_event_is_done_and_result_parsed(self):
        now = time.time()
        ev = [{"seq": 3, "ts": now, "kind": "done", "text": "任务完成: 点了个赞"}]
        s = A._session_task_status(_state(remote={}, local_events=ev), now - 2, "do x")
        self.assertTrue(s["done"])
        self.assertEqual(A._session_result(s), "点了个赞")

    def test_old_done_event_is_ignored(self):
        now = time.time()
        ev = [{"seq": 1, "ts": now - 100, "kind": "done", "text": "任务完成: 旧的"}]
        s = A._session_task_status(_state(remote={}, local_events=ev), now - 1, "do x")
        self.assertFalse(s["done"])


class TaskPollingTests(unittest.TestCase):
    def setUp(self):
        self._old_min = A.MIN_TASK_WAIT_S
        A.MIN_TASK_WAIT_S = 0.2

    def tearDown(self):
        A.MIN_TASK_WAIT_S = self._old_min

    def test_cu_task_refuses_when_no_active_session(self):
        calls = []

        def fake(method, path, body=None, timeout=120):
            calls.append((method, path, body))
            return {"ok": True, "active": False, "session_id": ""}

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_task({"instruction": "do x"})
        self.assertFalse(out["ok"])
        self.assertIn("cu_live", out["error"])
        self.assertEqual([c[1] for c in calls], ["/live/session/state"])

    def test_cu_task_polls_session_state_until_done(self):
        seq = [
            _state(remote={}),  # state before sending
            {"ok": True, "sent": True, "instruction": "搜索上海天气"},  # POST task
            _state(remote={"task": {"instruction": "搜索上海天气", "active": True, "busy": True},
                           "steps": []}),
            _state(remote={"task": {"instruction": "搜索上海天气", "active": True, "busy": True},
                           "steps": [{"action": "click"}, {"action": "type"}]}),
            _state(remote={"task": {"instruction": "搜索上海天气", "active": False, "busy": False,
                                    "summary": "已搜索"},
                           "steps": [{"action": "click"}, {"action": "type"},
                                     {"action": "done", "summary": "已搜索"}]}),
        ]
        calls = []

        def fake(method, path, body=None, timeout=120):
            calls.append((method, path, body))
            if not seq:
                return _state(remote={"task": {"instruction": "搜索上海天气", "active": False,
                                               "summary": "已搜索"},
                                      "steps": [{"action": "done"}]})
            return seq.pop(0)

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_task({"instruction": "搜索上海天气", "wait_s": 3})
        self.assertTrue(out["ok"], out)
        self.assertEqual(out["result"], "已搜索")
        self.assertEqual(len(out["steps"]), 3)
        self.assertFalse(out["waiting"])
        self.assertFalse(out["timed_out"])
        self.assertTrue(out["isolated"])
        self.assertEqual(out["error"], "")
        paths = [c[1] for c in calls]
        self.assertEqual(paths[:2], ["/live/session/state", "/live/session/task"])
        self.assertEqual(calls[1][2], {"instruction": "搜索上海天气"})
        self.assertTrue(all(p in ("/live/session/state", "/live/session/task") for p in paths))

    def test_cu_task_times_out_with_waiting_flag(self):
        polls = {"n": 0}

        def fake(method, path, body=None, timeout=120):
            if path == "/live/session/task":
                return {"ok": True, "sent": True}
            if polls["n"] == 0:
                polls["n"] += 1
                return _state(remote={})  # before: active session
            return _state(remote={"task": {"instruction": "do x", "active": True, "busy": True},
                                  "steps": []})

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_task({"instruction": "do x", "wait_s": 0.3})
        self.assertFalse(out["ok"])
        self.assertTrue(out["waiting"])
        self.assertTrue(out["timed_out"])

    def test_cu_task_reports_disconnect(self):
        calls = {"n": 0}

        def fake(method, path, body=None, timeout=120):
            if path == "/live/session/task":
                return {"ok": True, "sent": True}
            calls["n"] += 1
            if calls["n"] == 1:
                return _state(remote={}, active=True)
            return _state(active=False, last_error="sidecar 连接断开: 502",
                          link={"connected": False, "error": "502"})

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_task({"instruction": "do x", "wait_s": 3})
        self.assertFalse(out["ok"])
        self.assertIn("502", out["error"])
        self.assertFalse(out["waiting"])

    def test_cu_task_send_failure_is_reported(self):
        def fake(method, path, body=None, timeout=120):
            if path == "/live/session/task":
                return {"ok": False, "error": "会话未连接，请先开始会话"}
            return _state(remote={})

        with mock.patch.object(A, "live_call", side_effect=fake):
            out = A.cmd_task({"instruction": "do x"})
        self.assertFalse(out["ok"])
        self.assertIn("会话未连接", out["error"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
