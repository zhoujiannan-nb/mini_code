# -*- coding: utf-8 -*-
"""Unit tests for the UIA accessibility-tree helpers and their session API.

Fake controls mimic the small ``uiautomation`` Control surface used by
ax_tree.py, so these tests do not need a live desktop, a fixture window or the
sidecar.  The real UIA path is exercised manually against Windows apps; the
tests here lock down limits, staleness checks, pattern fallback order and the
SessionService snapshot lifecycle.
"""
import os
import sys
import unittest
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
PLUGIN = os.path.dirname(HERE)
if PLUGIN not in sys.path:
    sys.path.insert(0, PLUGIN)

import ax_tree as AX  # noqa: E402
import session_live as SL  # noqa: E402

P = AX.PATTERN_IDS


class Pat:
    """One fake UIA pattern; records calls and can raise to test fallback."""

    def __init__(self, log, kind, fail=False, readonly=False, state=0, value="",
                 default_action=""):
        self.log = log
        self.kind = kind
        self.fail = fail
        self.IsReadOnly = readonly
        self.ExpandCollapseState = state
        self.Value = value
        self.DefaultAction = default_action

    def _do(self, action, *args):
        self.log.append((self.kind, action, args))
        if self.fail:
            raise RuntimeError(self.kind + " failed")

    def Invoke(self):
        self._do("Invoke")

    def Toggle(self):
        self._do("Toggle")

    def Select(self):
        self._do("Select")

    def Expand(self):
        self._do("Expand")

    def Collapse(self):
        self._do("Collapse")

    def DoDefaultAction(self):
        self._do("DoDefaultAction")

    def SetValue(self, v):
        self._do("SetValue", v)


class FakeControl:
    def __init__(self, ctype, name="", children=None, automation_id="", class_name="",
                 enabled=True, offscreen=False, runtime_id=None, patterns=None):
        self.ControlTypeName = ctype
        self.Name = name
        self.AutomationId = automation_id
        self.ClassName = class_name
        self.IsEnabled = enabled
        self.IsOffscreen = offscreen
        self._runtime_id = runtime_id
        self._patterns = dict(patterns or {})
        self._children = list(children or [])
        self.pattern_requests = []

    def GetChildren(self):
        return list(self._children)

    def GetRuntimeId(self):
        if self._runtime_id is None:
            raise RuntimeError("no runtime id")
        return tuple(self._runtime_id)

    def GetPattern(self, pid):
        self.pattern_requests.append(pid)
        return self._patterns.get(pid)


def make_tree(log=None):
    """root(Window) -> pane(Pane) -> [save(Button), edit(Edit), check(CheckBox), text(Text)]"""
    log = log if log is not None else []
    text = FakeControl("TextControl", "Hello", runtime_id=[1, 0, 4])
    edit = FakeControl("EditControl", "", automation_id="nameBox", runtime_id=[1, 0, 3],
                       patterns={P["ValuePattern"]: Pat(log, "value", value="old")})
    check = FakeControl("CheckBoxControl", "Remember", runtime_id=[1, 0, 2],
                        patterns={P["TogglePattern"]: Pat(log, "toggle")})
    save = FakeControl("ButtonControl", "Save", automation_id="saveBtn", class_name="Button",
                       runtime_id=[1, 0, 1],
                       patterns={P["InvokePattern"]: Pat(log, "invoke")})
    pane = FakeControl("PaneControl", "main", automation_id="mainPane",
                       children=[save, edit, check, text], runtime_id=[1, 0])
    root = FakeControl("WindowControl", "Demo", class_name="Win",
                       children=[pane], runtime_id=[1])
    return {"root": root, "pane": pane, "save": save, "edit": edit, "check": check, "text": text, "log": log}


class SnapshotTests(unittest.TestCase):
    def test_build_snapshot_ids_paths_and_metadata(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"])
        self.assertEqual(snap["element_count"], 6)
        self.assertFalse(snap["truncated"])
        self.assertEqual((snap["max_depth"], snap["max_elements"]), (6, 150))
        root = snap["tree"]
        self.assertEqual((root["id"], root["path"], root["type"], root["name"]),
                         ("e1", [], "Window", "Demo"))
        pane = root["children"][0]
        self.assertEqual((pane["id"], pane["path"], pane["type"]), ("e2", [0], "Pane"))
        save, edit, check, text = pane["children"]
        self.assertEqual((save["id"], save["path"], save["type"], save["name"]), ("e3", [0, 0], "Button", "Save"))
        self.assertEqual(save["automation_id"], "saveBtn")
        self.assertEqual(save["class_name"], "Button")
        self.assertEqual((edit["id"], edit["path"]), ("e4", [0, 1]))
        self.assertEqual((check["id"], check["path"]), ("e5", [0, 2]))
        self.assertEqual((text["id"], text["path"]), ("e6", [0, 3]))
        # details=false skips pattern probing entirely
        self.assertNotIn("actions", save)
        self.assertEqual([n["id"] for n in (save, edit, check, text)], ["e3", "e4", "e5", "e6"])
        idx = snap["index"]
        self.assertEqual(idx["e3"]["path"], [0, 0])
        self.assertEqual(idx["e3"]["runtime_id"], [1, 0, 1])
        self.assertEqual(idx["e3"]["control_type"], "ButtonControl")
        self.assertEqual(idx["e6"]["runtime_id"], [1, 0, 4])

    def test_build_snapshot_depth_limit_marks_truncation(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"], max_depth=1)
        self.assertTrue(snap["truncated"])
        pane = snap["tree"]["children"][0]
        self.assertEqual(pane["children"], [])
        self.assertTrue(pane["truncated"])
        self.assertNotIn("truncated", snap["tree"])
        self.assertEqual(snap["element_count"], 2)
        # depth is clamped to at least 1 instead of returning only the root
        snap0 = AX.build_snapshot(t["root"], max_depth=0)
        self.assertEqual(snap0["max_depth"], 1)
        self.assertEqual(snap0["element_count"], 2)

    def test_build_snapshot_element_limit(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"], max_elements=2)
        self.assertTrue(snap["truncated"])
        self.assertEqual(snap["element_count"], 2)
        pane = snap["tree"]["children"][0]
        self.assertEqual(pane["children"], [])
        self.assertTrue(pane["truncated"])
        # limits are clamped to the supported range
        big = AX.build_snapshot(t["root"], max_depth=999, max_elements=99999)
        self.assertEqual((big["max_depth"], big["max_elements"]), (AX.MAX_DEPTH_LIMIT, AX.MAX_ELEMENTS_LIMIT))

    def test_build_snapshot_details_actions_and_pattern_probe_cache(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"], details=True)
        pane = snap["tree"]["children"][0]
        save, edit, check, text = pane["children"]
        self.assertEqual(save["actions"], ["invoke"])
        self.assertEqual(edit["actions"], ["set_value"])
        self.assertEqual(check["actions"], ["invoke", "toggle"])
        self.assertEqual(text["actions"], [])
        self.assertEqual(snap["index"]["e3"]["actions"], ["invoke"])
        self.assertIn("actions", snap["index"]["e6"])

        # LegacyIAccessible alone implies invoke when it has a default action
        # and set_value only for value-like controls; the probe result is
        # cached per node so the pattern is requested only once.
        log = []
        legacy = FakeControl("EditControl", "Legacy", runtime_id=[9],
                             patterns={P["LegacyIAccessiblePattern"]: Pat(
                                 log, "legacy", default_action="Edit")})
        snap2 = AX.build_snapshot(legacy, details=True)
        self.assertEqual(snap2["tree"]["actions"], ["invoke", "set_value"])
        self.assertEqual(legacy.pattern_requests.count(P["LegacyIAccessiblePattern"]), 1)

        # A button-like control exposing only Legacy (no value semantics, no
        # legacy default action) advertises no actions; Legacy alone must not
        # make set_value look supported on every Win32 element.
        log2 = []
        button_legacy = FakeControl("ButtonControl", "B", runtime_id=[10],
                                    patterns={P["LegacyIAccessiblePattern"]: Pat(log2, "legacy")})
        snap3 = AX.build_snapshot(button_legacy, details=True)
        self.assertEqual(snap3["tree"]["actions"], [])
        # ...but with a DefaultAction it advertises invoke only.
        log3 = []
        button_action = FakeControl("ButtonControl", "B", runtime_id=[11],
                                    patterns={P["LegacyIAccessiblePattern"]: Pat(
                                        log3, "legacy", default_action="Press")})
        snap4 = AX.build_snapshot(button_action, details=True)
        self.assertEqual(snap4["tree"]["actions"], ["invoke"])

    def test_render_tree_compact_and_details(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"])
        lines = AX.render_tree(snap).splitlines()
        self.assertEqual(lines[0], 'e1 Window "Demo"')
        self.assertEqual(lines[1], '  e2 Pane "main" auto=mainPane')
        self.assertEqual(lines[2], '    e3 Button "Save" auto=saveBtn')
        self.assertEqual(lines[3], '    e4 Edit auto=nameBox')
        self.assertEqual(lines[4], '    e5 CheckBox "Remember"')
        self.assertEqual(lines[5], '    e6 Text "Hello"')

        snapd = AX.build_snapshot(t["root"], details=True)
        dlines = AX.render_tree(snapd).splitlines()
        self.assertEqual(dlines[2], '    e3 Button "Save" auto=saveBtn class=Button actions=invoke')
        self.assertEqual(dlines[3], '    e4 Edit auto=nameBox actions=set_value')

        # disabled / offscreen / truncated annotations
        grand = FakeControl("ButtonControl", "Deep", runtime_id=[2, 1, 1])
        child = FakeControl("ButtonControl", "Off", enabled=False, offscreen=True,
                            runtime_id=[2, 1], children=[grand])
        parent = FakeControl("PaneControl", "P", children=[child], runtime_id=[2])
        s = AX.build_snapshot(parent, max_depth=1)
        out = AX.render_tree(s)
        lines = out.splitlines()
        self.assertEqual(lines[0], 'e1 Pane "P"')
        self.assertEqual(lines[1], '  e2 Button "Off" [disabled] [offscreen] …')
        self.assertEqual(len(lines), 2)

    def test_render_escapes_names_and_handles_whitespace(self):
        c = FakeControl("WindowControl", '  A  "B"\nC  ', runtime_id=[5])
        snap = AX.build_snapshot(c)
        self.assertEqual(snap["tree"]["name"], 'A "B" C')
        self.assertEqual(AX.render_tree(snap), 'e1 Window "A \\"B\\" C"')
        long = FakeControl("TextControl", "x" * 300, runtime_id=[6])
        snap2 = AX.build_snapshot(long)
        self.assertEqual(len(snap2["tree"]["name"]), AX.MAX_NAME_CHARS)
        self.assertTrue(snap2["tree"]["name"].endswith("…"))


class FindControlTests(unittest.TestCase):
    def test_find_control_by_path(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"])
        self.assertIs(AX.find_control(t["root"], snap["index"]["e1"]), t["root"])
        self.assertIs(AX.find_control(t["root"], snap["index"]["e3"]), t["save"])
        self.assertIs(AX.find_control(t["root"], snap["index"]["e6"]), t["text"])

    def test_find_control_rejects_changed_ui(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"])
        entry = snap["index"]["e4"]
        # Same position/type but a different control identity (runtime id).
        t["pane"]._children[1] = FakeControl("EditControl", "", automation_id="nameBox",
                                             runtime_id=[1, 9, 9])
        with self.assertRaises(AX.ElementStale):
            AX.find_control(t["root"], entry)

        # Child list shrank / reordered.
        t2 = make_tree()
        snap2 = AX.build_snapshot(t2["root"])
        t2["pane"]._children.pop(0)
        with self.assertRaises(AX.ElementStale):
            AX.find_control(t2["root"], snap2["index"]["e6"])
        # Different control type at the same path.
        t3 = make_tree()
        snap3 = AX.build_snapshot(t3["root"])
        t3["pane"]._children[2] = FakeControl("ButtonControl", "Remember", runtime_id=[1, 0, 2])
        with self.assertRaises(AX.ElementStale):
            AX.find_control(t3["root"], snap3["index"]["e5"])
        # Missing path step / missing root.
        with self.assertRaises(AX.ElementStale):
            AX.find_control(t3["root"], {"path": [0, 99], "control_type": "ButtonControl"})
        with self.assertRaises(AX.ElementStale):
            AX.find_control(None, snap3["index"]["e1"])

    def test_find_control_without_runtime_ids_still_checks_type_and_path(self):
        parent = FakeControl("PaneControl", "P", children=[
            FakeControl("ButtonControl", "A", runtime_id=None),
        ])
        snap = AX.build_snapshot(parent)
        self.assertEqual(snap["index"]["e2"]["runtime_id"], [])
        # No runtime id available: path + control type are the identity check.
        self.assertIs(AX.find_control(parent, snap["index"]["e2"]), parent._children[0])


class InvokeTests(unittest.TestCase):
    def _ctl(self, patterns):
        log = []
        built = {}
        for name, kwargs in patterns.items():
            built[P[name]] = Pat(log, name.replace("Pattern", "").lower(), **kwargs)
        return FakeControl("ButtonControl", "X", patterns=built), log

    def test_invoke_priority_uses_first_available_pattern(self):
        ctl, log = self._ctl({"InvokePattern": {}})
        ctl._patterns[P["TogglePattern"]] = Pat(log, "toggle")
        self.assertEqual(AX._invoke_control(ctl), "invoke")
        self.assertEqual(log, [("invoke", "Invoke", ())])

    def test_invoke_toggle_selection_expand_legacy_fallbacks(self):
        ctl, log = self._ctl({"TogglePattern": {}})
        self.assertEqual(AX._invoke_control(ctl), "toggle")
        self.assertEqual(log[-1], ("toggle", "Toggle", ()))

        ctl, log = self._ctl({"SelectionItemPattern": {}})
        self.assertEqual(AX._invoke_control(ctl), "select")

        ctl, log = self._ctl({"ExpandCollapsePattern": {"state": 0}})
        self.assertEqual(AX._invoke_control(ctl), "expand")
        self.assertEqual(log[-1][1], "Expand")

        ctl, log = self._ctl({"ExpandCollapsePattern": {"state": 1}})
        self.assertEqual(AX._invoke_control(ctl), "collapse")
        self.assertEqual(log[-1][1], "Collapse")

        # partially expanded counts as expanded for toggling purposes
        ctl, log = self._ctl({"ExpandCollapsePattern": {"state": 2}})
        self.assertEqual(AX._invoke_control(ctl), "collapse")

        ctl, log = self._ctl({"LegacyIAccessiblePattern": {}})
        self.assertEqual(AX._invoke_control(ctl), "legacy_default_action")
        self.assertEqual(log[-1][1], "DoDefaultAction")

    def test_invoke_failing_pattern_falls_back_and_reports_errors(self):
        ctl, log = self._ctl({"InvokePattern": {"fail": True}, "TogglePattern": {}})
        self.assertEqual(AX._invoke_control(ctl), "toggle")
        self.assertEqual([e[1] for e in log], ["Invoke", "Toggle"])

        ctl, log = self._ctl({"InvokePattern": {"fail": True}})
        with self.assertRaises(AX.ActionFailed) as ctx:
            AX._invoke_control(ctl)
        self.assertIn("invoke failed", str(ctx.exception))
        self.assertIn("RuntimeError: invoke failed", str(ctx.exception))

    def test_invoke_without_pattern_is_unsupported(self):
        ctl, log = self._ctl({})
        with self.assertRaises(AX.ActionUnsupported) as ctx:
            AX._invoke_control(ctl)
        self.assertIn("no invoke", str(ctx.exception))


class SetValueTests(unittest.TestCase):
    def _ctl(self, patterns):
        log = []
        built = {}
        for name, kwargs in patterns.items():
            built[P[name]] = Pat(log, name.replace("Pattern", "").lower(), **kwargs)
        return FakeControl("EditControl", "X", patterns=built), log

    def test_value_pattern_preferred(self):
        ctl, log = self._ctl({"ValuePattern": {}})
        self.assertEqual(AX._set_control_value(ctl, "hello"), "value")
        self.assertEqual(log, [("value", "SetValue", ("hello",))])

    def test_readonly_value_falls_back_to_range_value_numeric(self):
        ctl, log = self._ctl({"ValuePattern": {"readonly": True}, "RangeValuePattern": {}})
        self.assertEqual(AX._set_control_value(ctl, "42.5"), "range_value")
        self.assertEqual(log, [("rangevalue", "SetValue", (42.5,))])

    def test_range_value_requires_numeric_text(self):
        ctl, log = self._ctl({"RangeValuePattern": {}})
        with self.assertRaises(AX.ActionFailed) as ctx:
            AX._set_control_value(ctl, "abc")
        self.assertIn("not a number", str(ctx.exception))
        self.assertEqual(log, [])
        # Numeric text works with a non-Value control.
        self.assertEqual(AX._set_control_value(ctl, "7"), "range_value")
        self.assertEqual(log, [("rangevalue", "SetValue", (7.0,))])

    def test_legacy_value_fallback(self):
        ctl, log = self._ctl({"LegacyIAccessiblePattern": {}})
        self.assertEqual(AX._set_control_value(ctl, "legacy text"), "legacy_set_value")
        self.assertEqual(log, [("legacyiaccessible", "SetValue", ("legacy text",))])

    def test_readonly_only_and_no_patterns(self):
        ctl, log = self._ctl({"ValuePattern": {"readonly": True}})
        with self.assertRaises(AX.ActionFailed) as ctx:
            AX._set_control_value(ctl, "x")
        self.assertIn("read-only", str(ctx.exception))
        ctl, log = self._ctl({})
        with self.assertRaises(AX.ActionUnsupported):
            AX._set_control_value(ctl, "x")

    def test_perform_action_result_contract(self):
        t = make_tree()
        snap = AX.build_snapshot(t["root"])
        idx = snap["index"]

        out = AX.perform_action(0, idx["e3"], "invoke", root=t["root"])
        self.assertTrue(out["ok"])
        self.assertTrue(out["executed"])
        self.assertEqual(out["action"], "invoke")
        self.assertEqual(out["element"], {"id": "e3", "type": "Button", "name": "Save"})
        self.assertIsInstance(out["exec_ms"], int)

        out = AX.perform_action(0, idx["e4"], "set_value", "new name", root=t["root"])
        self.assertTrue(out["ok"])
        self.assertEqual(out["action"], "value")
        self.assertEqual(t["log"][-1], ("value", "SetValue", ("new name",)))

        # Text control has neither invoke nor value patterns.
        out = AX.perform_action(0, idx["e6"], "invoke", root=t["root"])
        self.assertFalse(out["ok"])
        self.assertEqual(out["error_code"], "UNSUPPORTED_ACTION")
        out = AX.perform_action(0, idx["e5"], "set_value", "x", root=t["root"])
        self.assertFalse(out["ok"])
        self.assertEqual(out["error_code"], "UNSUPPORTED_ACTION")

        # Unknown op, stale snapshot and missing window.
        out = AX.perform_action(0, idx["e3"], "click", root=t["root"])
        self.assertEqual(out["error_code"], "UNSUPPORTED_ACTION")
        t["save"]._runtime_id = [1, 5, 5]
        out = AX.perform_action(0, idx["e3"], "invoke", root=t["root"])
        self.assertFalse(out["ok"])
        self.assertEqual(out["error_code"], "ELEMENT_STALE")
        self.assertIn("omni_tree", out["error"])
        out = AX.perform_action(0, None, "invoke", root=t["root"])
        self.assertEqual(out["error_code"], "ELEMENT_STALE")
        out = AX.perform_action(0, idx["e3"], "invoke")
        self.assertEqual(out["error_code"], "WINDOW_GONE")
        out = AX.capture_tree(0)
        self.assertEqual(out["error_code"], "WINDOW_GONE")


class FakeStream:
    def __init__(self, hwnd=4242, input_mode="background", virtual_input=False, screen=False):
        self.win = {"hwnd": hwnd, "title": "Fake App", "proc": "fake.exe",
                    "rect": [10, 20, 650, 500], "screen": screen}
        self.input_mode = input_mode
        self.virtual_input = virtual_input
        self.meta = None

    def current_window(self):
        return dict(self.win)

    def state(self):
        return {"window": self.current_window()}

    def lookup_meta(self, ts):
        return dict(self.meta) if self.meta else None


def _fake_tree_result(tree_id="ax-test1", text='e1 Window "Fake App"\n  e2 Button "OK"'):
    return {
        "ok": True,
        "tree_id": tree_id,
        "index": {
            "e1": {"id": "e1", "path": [], "control_type": "WindowControl", "runtime_id": [1],
                   "name": "Fake App"},
            "e2": {"id": "e2", "path": [0], "control_type": "ButtonControl", "runtime_id": [1, 2],
                   "name": "OK"},
        },
        "text": text,
        "element_count": 2,
        "truncated": False,
        "details": False,
        "max_depth": 6,
        "max_elements": 150,
        "capture_ms": 5,
        "captured_at": 1766000000.5,
    }


class SessionTreeServiceTests(unittest.TestCase):
    def _svc(self, stream=None):
        svc = SL.SessionService()
        svc.stream = stream
        return svc

    def test_tree_requires_background_window_session(self):
        svc = self._svc(None)
        out = svc.tree({})
        self.assertFalse(out["ok"])
        self.assertIn("没有正在运行", out["error"])

        out = self._svc(FakeStream(virtual_input=True)).tree({})
        self.assertFalse(out["ok"])
        self.assertIn("只支持原生窗口", out["error"])
        out = self._svc(FakeStream(input_mode="system_gated")).tree({})
        self.assertFalse(out["ok"])
        self.assertIn("后台窗口消息", out["error"])
        out = self._svc(FakeStream(hwnd=0, screen=True)).tree({})
        self.assertFalse(out["ok"])
        self.assertIn("具体窗口", out["error"])

    def test_tree_window_gone_or_minimized(self):
        svc = self._svc(FakeStream())
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=False):
            out = svc.tree({})
        self.assertEqual(out["error_code"], "WINDOW_CHANGED")
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=True):
            out = svc.tree({})
        self.assertEqual(out["error_code"], "WINDOW_MINIMIZED")

    def test_tree_stores_snapshot_and_forwards_limits(self):
        svc = self._svc(FakeStream())
        captured = {}

        def fake_capture(hwnd, max_depth, max_elements, details):
            captured.update(hwnd=hwnd, max_depth=max_depth, max_elements=max_elements, details=details)
            res = _fake_tree_result()
            res.update(details=details, max_depth=7, max_elements=60)
            return res

        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)), \
                mock.patch.object(SL.AX, "capture_tree", side_effect=fake_capture):
            out = svc.tree({"max_depth": 7, "max_elements": 60, "details": "true"})
        self.assertTrue(out["ok"], out)
        self.assertEqual(captured, {"hwnd": 4242, "max_depth": 7, "max_elements": 60, "details": True})
        self.assertEqual(out["tree_id"], "ax-test1")
        self.assertEqual(out["window"]["title"], "Fake App")
        self.assertIn('e2 Button "OK"', out["text"])
        self.assertEqual(out["element_count"], 2)
        self.assertTrue(out["details"])
        self.assertEqual(out["max_depth"], 7)
        self.assertEqual(out["max_elements"], 60)
        self.assertNotIn("index", out)  # COM/index state stays server-side
        snap = svc._ax_snapshot
        self.assertIsNotNone(snap)
        self.assertEqual(snap["rect"], [10, 20, 650, 500])
        self.assertIn("e2", snap["index"])
        st = svc.state()
        self.assertEqual(st["ax_tree"]["tree_id"], "ax-test1")

    def test_element_lifecycle_errors_and_consumption(self):
        svc = self._svc(FakeStream())
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)), \
                mock.patch.object(SL.AX, "capture_tree", return_value=_fake_tree_result()):
            out = svc.tree({})
        self.assertTrue(out["ok"], out)
        source = out["tree_id"]

        # missing snapshot
        empty = self._svc(FakeStream())
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)):
            out = empty.element({"element_id": "e2"})
        self.assertEqual(out["error_code"], "NO_TREE_SNAPSHOT")

        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)), \
                mock.patch.object(SL.AX, "perform_action") as act:
            # wrong tree_id / unknown id / missing id / bad op / missing text
            out = svc.element({"element_id": "e2", "tree_id": "ax-other"})
            self.assertEqual(out["error_code"], "ELEMENT_STALE")
            out = svc.element({"element_id": "e99", "tree_id": source})
            self.assertEqual(out["error_code"], "ELEMENT_STALE")
            out = svc.element({})
            self.assertIn("缺少 element_id", out["error"])
            out = svc.element({"element_id": "e2", "op": "hover"})
            self.assertEqual(out["error_code"], "UNSUPPORTED_ACTION")
            out = svc.element({"element_id": "e2", "op": "set_value"})
            self.assertIn("需要 text", out["error"])
            self.assertEqual(act.call_count, 0)
            self.assertIsNotNone(svc._ax_snapshot)

            # window moved after snapshot -> WINDOW_CHANGED, snapshot cleared
            with mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(90, 20, 650, 500)):
                out = svc.element({"element_id": "e2"})
            self.assertEqual(out["error_code"], "WINDOW_CHANGED")
            self.assertIsNone(svc._ax_snapshot)
            self.assertEqual(act.call_count, 0)

        # Retake the tree, then execute invoke successfully.
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)), \
                mock.patch.object(SL.AX, "capture_tree", return_value=_fake_tree_result()), \
                mock.patch.object(SL.AX, "perform_action",
                                  return_value={"ok": True, "executed": True, "action": "invoke",
                                                "element": {"id": "e2", "type": "Button", "name": "OK"},
                                                "exec_ms": 6}) as act:
            svc.tree({})
            out = svc.element({"element_id": "e2", "tree_id": source, "op": "invoke"})
            self.assertTrue(out["ok"], out)
            self.assertEqual(out["action"], "invoke")
            self.assertEqual(out["element"], {"id": "e2", "type": "Button", "name": "OK"})
            self.assertEqual(out["window"]["title"], "Fake App")
            self.assertIsNone(svc._ax_snapshot)
            act.assert_called_once()
            args = act.call_args[0]
            self.assertEqual(args[0], 4242)
            self.assertEqual(args[1]["path"], [0])
            self.assertEqual(args[2:], ("invoke", ""))

        # Snapshot consumed: next call needs a fresh tree.
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)):
            out = svc.element({"element_id": "e2"})
        self.assertEqual(out["error_code"], "NO_TREE_SNAPSHOT")

    def test_element_failure_keeps_or_clears_snapshot_by_error_code(self):
        svc = self._svc(FakeStream())
        svc._ax_snapshot = {
            "tree_id": "ax-test1", "hwnd": 4242, "rect": [10, 20, 650, 500],
            "captured_at": 1.0, "index": _fake_tree_result()["index"],
            "text": "", "element_count": 2, "truncated": False, "details": False,
        }
        win_patches = [
            mock.patch.object(SL.win32gui, "IsWindow", return_value=True),
            mock.patch.object(SL.win32gui, "IsIconic", return_value=False),
            mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)),
        ]
        for p in win_patches:
            p.start()
        try:
            # UNSUPPORTED_ACTION / ACTION_FAILED do not discard the snapshot so
            # the model can try another op on the same tree.
            with mock.patch.object(SL.AX, "perform_action",
                                   return_value={"ok": False, "error_code": "UNSUPPORTED_ACTION",
                                                 "error": "no pattern", "exec_ms": 2}):
                out = svc.element({"element_id": "e2"})
            self.assertFalse(out["ok"])
            self.assertEqual(out["error_code"], "UNSUPPORTED_ACTION")
            self.assertEqual(out["tree_id"], "ax-test1")
            self.assertIsNotNone(svc._ax_snapshot)

            # ELEMENT_STALE means the UI changed: discard.
            with mock.patch.object(SL.AX, "perform_action",
                                   return_value={"ok": False, "error_code": "ELEMENT_STALE",
                                                 "error": "changed", "exec_ms": 2}):
                out = svc.element({"element_id": "e2"})
            self.assertEqual(out["error_code"], "ELEMENT_STALE")
            self.assertIsNone(svc._ax_snapshot)
        finally:
            for p in win_patches:
                p.stop()

    def test_act_local_stop_and_window_switch_invalidate_snapshot(self):
        stream = FakeStream()
        stream.meta = {"ts": 111.5, "seq": 3, "frame": [640, 480], "rect": [10, 20, 650, 500],
                       "hwnd": 4242, "backend": "wgc", "screen": False}
        svc = self._svc(stream)
        svc._ax_snapshot = {"tree_id": "ax-test1", "hwnd": 4242, "rect": [10, 20, 650, 500],
                            "index": {}, "text": "", "element_count": 0}
        with mock.patch.object(SL, "_visible_frame_rect", return_value=[10, 20, 650, 500]), \
                mock.patch.object(SL.E, "execute_action", return_value={"executed": True}):
            out = svc.act_local({"action": "click", "x": 10, "y": 10}, 111.5)
        self.assertTrue(out["ok"], out)
        self.assertIsNone(svc._ax_snapshot)

        # Switching the current window invalidates the snapshot at element().
        svc._ax_snapshot = {"tree_id": "ax-test1", "hwnd": 4242, "rect": [10, 20, 650, 500],
                            "index": _fake_tree_result()["index"], "text": "", "element_count": 2}
        stream.win["hwnd"] = 9999
        with mock.patch.object(SL.win32gui, "IsWindow", return_value=True), \
                mock.patch.object(SL.win32gui, "IsIconic", return_value=False), \
                mock.patch.object(SL.win32gui, "GetWindowRect", return_value=(10, 20, 650, 500)):
            out = svc.element({"element_id": "e2"})
        self.assertEqual(out["error_code"], "ELEMENT_STALE")
        self.assertIsNone(svc._ax_snapshot)

        # stop() clears any snapshot as part of _stop_locked().
        svc._ax_snapshot = {"tree_id": "ax-test1"}
        with mock.patch.object(SL, "SessionClient", side_effect=RuntimeError("no ws")):
            svc.stop()
        self.assertIsNone(svc._ax_snapshot)


if __name__ == "__main__":
    unittest.main()
